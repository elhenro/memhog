package main

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/shirou/gopsutil/v3/process"
)

// agent-cleanup: reap idle background coding-agent processes across harnesses
// (opencode, codex, omp, pi, bee, dsh, aider, goose, crush, …).
// keep-rules:
//   - keep daemon roots (`<agent> daemon run|serve|start`)
//   - keep ancestry of memhog itself (parent shell + parent agent session)
//   - keep agent processes with a live tty attached (someone is using them)

func isAgentPtyHost(cmd string) bool {
	return strings.Contains(cmd, "pty-host")
}

func isAgentDaemonRoot(cmd string) bool {
	l := strings.ToLower(cmd)
	return strings.Contains(l, "daemon run") ||
		strings.Contains(l, "daemon serve") ||
		strings.Contains(l, "daemon start")
}

// buildAncestors walks parent pids starting at pid up to 20 hops.
// used at startup so we never reap our own shell/session chain.
func buildAncestors(pid int32) map[int32]bool {
	out := map[int32]bool{pid: true}
	p, err := process.NewProcess(pid)
	if err != nil {
		return out
	}
	for depth := 0; depth < 20; depth++ {
		par, err := p.Parent()
		if err != nil || par == nil || par.Pid <= 1 {
			break
		}
		out[par.Pid] = true
		p = par
	}
	return out
}

// ttyPids reports which of pids have a /dev/ttys* fd open, using a single
// lsof invocation. macOS gopsutil lacks OpenFiles, and one call per pid
// would freeze the UI for up to 800ms per worker.
// lookPath is a test seam for the lsof availability check.
var lookPath = exec.LookPath

// ttyPids reports pids with a /dev/ttys* fd open. ok=false means detection was
// impossible (no lsof, timeout): callers must then treat every result as live
// rather than reaping sessions they cannot see.
func ttyPids(pids []int32) (map[int32]bool, bool) {
	out := make(map[int32]bool, len(pids))
	if len(pids) == 0 {
		return out, true
	}
	if _, err := lookPath("lsof"); err != nil {
		return nil, false
	}
	parts := make([]string, len(pids))
	for i, pid := range pids {
		parts[i] = strconv.Itoa(int(pid))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	// lsof exits 1 when any requested pid has exited, but still prints the
	// live ones: dropping that output would mark every pty-host idle and let
	// cleanup reap sessions somebody is using. -F gives field output, safe for
	// command names containing spaces.
	raw, err := exec.CommandContext(ctx, "lsof", "-F", "pn", "-p", strings.Join(parts, ",")).Output()
	if ctx.Err() != nil {
		return nil, false
	}
	if err != nil && len(raw) == 0 {
		return nil, false
	}
	var cur int32
	for _, line := range strings.Split(string(raw), "\n") {
		if len(line) < 2 {
			continue
		}
		switch line[0] {
		case 'p':
			if pid, err := strconv.Atoi(line[1:]); err == nil {
				cur = int32(pid)
			}
		case 'n':
			if cur != 0 && strings.HasPrefix(line[1:], "/dev/ttys") {
				out[cur] = true
			}
		}
	}
	return out, true
}

type cleanupPlan struct {
	targets    []procRow
	keptDaemon int
	keptTTY    int
}

// isAgentOwned: broad match for nuke mode. covers any recognised coding-agent
// process: direct binaries, agents running behind node/bun, helper processes
// spawned under an agent's install path, and rows already resolved to an agent
// label. Editors/pagers/shells that merely carry an agent path in their
// arguments are excluded.
func isAgentOwned(p procRow) bool {
	// editors/pagers/shells commonly carry arbitrary file paths as arguments;
	// never treat `vim ~/.opencode/config` as an agent process.
	if isPathToolExe(p.exe) {
		return false
	}
	if _, ok := agentLabel(p.exe, p.cmdline); ok {
		return true
	}
	for _, t := range agentTools {
		for _, n := range []string{p.name, p.rawName, p.displayName()} {
			if n == t.label || strings.HasPrefix(n, t.label+" \u00b7 ") {
				return true
			}
		}
	}
	return false
}

// displayName returns the row label used in the list.
func (p procRow) displayName() string {
	if p.name != "" {
		return p.name
	}
	return p.rawName
}

// isPathToolExe: tools that commonly carry arbitrary file paths as arguments.
func isPathToolExe(exe string) bool {
	switch strings.ToLower(filepath.Base(exe)) {
	case "vim", "nvim", "vi", "nano", "emacs", "pico", "ed",
		"less", "more", "most", "bat", "cat", "tail", "head",
		"grep", "egrep", "fgrep", "rg", "ag", "fd", "find", "ls",
		"open", "code", "cursor", "zed", "subl", "atom":
		return true
	}
	return false
}

type nukePlan struct {
	targets  []procRow
	keptSelf int // memhog pid + ancestor chain (shell, terminal, parent agent)
	totalMB  float64
}

// planAgentNuke: every recognised coding-agent proc except ourselves + ancestors.
// preserving ancestors avoids killing the shell/session that launched memhog.
func planAgentNuke(procs []procRow, selfPid int32, ancestors map[int32]bool) nukePlan {
	pl := nukePlan{}
	for _, p := range procs {
		if !isAgentOwned(p) {
			continue
		}
		if p.pid == selfPid || ancestors[p.pid] {
			pl.keptSelf++
			continue
		}
		pl.targets = append(pl.targets, p)
		pl.totalMB += p.memMB
	}
	return pl
}

// planAgentCleanup reaps idle background coding-agent processes: any recognised
// agent that is not a daemon root, not in memhog's ancestor chain, and has no
// live tty attached. One batched lsof call covers every candidate; if tty
// detection is impossible, every candidate is kept.
func planAgentCleanup(procs []procRow, ancestors map[int32]bool) cleanupPlan {
	pl := cleanupPlan{}
	var candidates []procRow
	for _, p := range procs {
		if !isAgentOwned(p) {
			continue
		}
		if isAgentDaemonRoot(p.cmdline) {
			pl.keptDaemon++
			continue
		}
		if ancestors[p.pid] {
			continue
		}
		candidates = append(candidates, p)
	}
	pids := make([]int32, len(candidates))
	for i, p := range candidates {
		pids[i] = p.pid
	}
	live, ttyKnown := ttyPids(pids)
	for _, p := range candidates {
		if !ttyKnown || live[p.pid] {
			pl.keptTTY++
			continue
		}
		pl.targets = append(pl.targets, p)
	}
	return pl
}

// cleanupTermAll: SIGTERM each target whose pid still names the same process.
// KILL escalation runs as a delayed cmd. Returns how many signals were sent.
func cleanupTermAll(targets []procRow) int {
	sent := 0
	for _, t := range targets {
		if signalVerified(t, actTerm) == nil {
			sent++
		}
	}
	return sent
}

type cleanupEscalateMsg struct{ targets []procRow }

func cleanupEscalateCmd(targets []procRow) tea.Cmd {
	saved := append([]procRow(nil), targets...)
	return tea.Tick(1*time.Second, func(time.Time) tea.Msg {
		return cleanupEscalateMsg{targets: saved}
	})
}

// signalVerified sends act to t only if its pid still names the process the
// row was built for. Guards every signal path (first signal, escalation,
// single-row kill/term/stop/cont, guard) against pid reuse between the refresh
// and the moment the signal is sent.
func signalVerified(t procRow, act signalAction) error {
	if !stillSameProcess(t) {
		return errProcessChanged
	}
	return sendSignal(t.pid, act)
}

var errProcessChanged = errors.New("process gone or pid reused")

// stillSameProcess reports whether t.pid still names the process the row was
// built for. Start times are millisecond-exact and stable for a live process,
// so any difference means pid reuse; unknown start times fail closed.
func stillSameProcess(t procRow) bool {
	p, err := process.NewProcess(t.pid)
	if err != nil {
		return false
	}
	ct, err := p.CreateTime()
	if err != nil || ct == 0 || t.createMs == 0 {
		return false
	}
	return ct == t.createMs
}
