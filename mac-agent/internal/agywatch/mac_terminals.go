package agywatch

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"phone-ai-audit/mac-agent/internal/term"
)

// TerminalTarget unifies a live AGY terminal across tmux, macOS Terminal.app, and iTerm2.
type TerminalTarget struct {
	ID          string // unique identifier, e.g. "tmux:%1", "terminal:/dev/ttys003", "iterm:/dev/ttys004"
	Backend     string // "tmux" | "terminal_app" | "iterm2"
	SessionName string // tmux session name (empty for plain Terminal.app / iTerm2)
	PaneID      string // tmux pane id or backend-local id
	TTY         string // e.g. /dev/ttys003
	Cwd         string
	ProjectName string
	Title       string
}

type ttyAgyProc struct {
	pid string
	tty string // normalized "/dev/ttysXXX"
}

// findNonTmuxAgyTTYs runs a single lightweight `ps` scan to find live `agy` CLI processes
// attached to real TTYs that are NOT inside tmux (nor tmux clients).
// When no standalone AGY process is running, this returns nil in ~3ms with zero AppleScript calls.
func findNonTmuxAgyTTYs(tmuxTTYs map[string]bool) []ttyAgyProc {
	if runtime.GOOS != "darwin" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 900*time.Millisecond)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/bin/ps", "-eo", "pid=,tty=,args=").Output()
	if err != nil {
		return nil
	}
	return parseNonTmuxAgyTTYs(string(out), tmuxTTYs)
}

func parseNonTmuxAgyTTYs(psOutput string, tmuxTTYs map[string]bool) []ttyAgyProc {
	seenTTY := make(map[string]bool)
	var res []ttyAgyProc
	for _, line := range strings.Split(psOutput, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		pid := fields[0]
		rawTTY := fields[1]
		if rawTTY == "??" || rawTTY == "?" || rawTTY == "-" {
			continue
		}
		argv0 := strings.ToLower(fields[2])
		base := filepath.Base(argv0)
		isAgy := base == "agy" ||
			base == "antigravity" ||
			base == "antigravity-cli" ||
			strings.Contains(argv0, "/antigravity-cli/")
		if !isAgy {
			continue
		}
		// Skip non-interactive subcommands like `agy -p`, `agy changelog`, `agy plugin`, `agy acp`, etc.
		if isNonInteractiveAgySubcmd(fields[3:]) {
			continue
		}
		ttyPath := rawTTY
		if !strings.HasPrefix(ttyPath, "/dev/") {
			ttyPath = "/dev/" + ttyPath
		}
		if tmuxTTYs[ttyPath] || tmuxTTYs[rawTTY] || seenTTY[ttyPath] {
			continue
		}
		seenTTY[ttyPath] = true
		res = append(res, ttyAgyProc{pid: pid, tty: ttyPath})
	}
	return res
}

func isNonInteractiveAgySubcmd(args []string) bool {
	for _, a := range args {
		al := strings.ToLower(strings.TrimSpace(a))
		switch al {
		case "-p", "--print", "--prompt", "--help", "-h", "acp", "changelog", "help", "install", "mcp", "models", "plugin", "plugins", "update", "usage", "conversations":
			return true
		}
	}
	return false
}

func resolveProcCwd(pid string) string {
	if pid == "" {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 600*time.Millisecond)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/usr/sbin/lsof", "-a", "-p", pid, "-d", "cwd", "-Fn").Output()
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(line, "n/") {
			return strings.TrimSpace(line[1:])
		}
	}
	return ""
}

func isProcessRunning(name string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	return exec.CommandContext(ctx, "/usr/bin/pgrep", "-x", name).Run() == nil
}

// ListNativeMacAgyTargets discovers standalone AGY processes running in macOS Terminal.app or iTerm2
// (excluding any tab already attached to tmux).
func ListNativeMacAgyTargets() []TerminalTarget {
	if runtime.GOOS != "darwin" {
		return nil
	}
	tmuxTTYs := term.ListTmuxTTYs()
	procs := findNonTmuxAgyTTYs(tmuxTTYs)
	if len(procs) == 0 {
		return nil
	}

	procByTTY := make(map[string]ttyAgyProc, len(procs))
	for _, p := range procs {
		procByTTY[p.tty] = p
	}

	var targets []TerminalTarget
	matched := make(map[string]bool)

	if isProcessRunning("Terminal") {
		if tabInfo, err := listTerminalAppTabs(); err == nil {
			for _, tab := range tabInfo {
				p, ok := procByTTY[tab.tty]
				if !ok {
					continue
				}
				matched[tab.tty] = true
				cwd := resolveProcCwd(p.pid)
				proj := projectBase(cwd, tab.title)
				targets = append(targets, TerminalTarget{
					ID:          "terminal:" + tab.tty,
					Backend:     "terminal_app",
					PaneID:      tab.tty,
					TTY:         tab.tty,
					Cwd:         cwd,
					ProjectName: proj,
					Title:       tab.title,
				})
			}
		}
	}

	// Check iTerm2 only if unmatched standalone AGY TTYs remain and iTerm2 is already running.
	if len(matched) < len(procs) && isProcessRunning("iTerm2") {
		if sessions, err := listITerm2Sessions(); err == nil {
			for _, sess := range sessions {
				if matched[sess.tty] {
					continue
				}
				p, ok := procByTTY[sess.tty]
				if !ok {
					continue
				}
				matched[sess.tty] = true
				cwd := resolveProcCwd(p.pid)
				proj := projectBase(cwd, sess.title)
				targets = append(targets, TerminalTarget{
					ID:          "iterm:" + sess.tty,
					Backend:     "iterm2",
					PaneID:      sess.tty,
					TTY:         sess.tty,
					Cwd:         cwd,
					ProjectName: proj,
					Title:       sess.title,
				})
			}
		}
	}

	return targets
}

func projectBase(cwd, fallbackTitle string) string {
	if cwd != "" {
		b := filepath.Base(filepath.Clean(cwd))
		if b != "" && b != "." && b != "/" {
			return b
		}
	}
	t := strings.TrimSpace(fallbackTitle)
	if idx := strings.Index(t, " — "); idx > 0 {
		return strings.TrimSpace(t[:idx])
	}
	return ""
}

type macTabEntry struct {
	tty   string
	title string
}

func listTerminalAppTabs() ([]macTabEntry, error) {
	script := `
tell application "Terminal"
	set outLines to {}
	repeat with w in every window
		set wName to ""
		try
			set wName to (name of w) as text
		end try
		repeat with t in every tab of w
			try
				set tTTY to (tty of t) as text
				set end of outLines to tTTY & (character id 31) & wName
			end try
		end repeat
	end repeat
	set AppleScript's text item delimiters to linefeed
	return outLines as text
end tell
`
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/usr/bin/osascript", "-e", script).Output()
	if err != nil {
		return nil, err
	}
	return parseTabEntries(string(out)), nil
}

func listITerm2Sessions() ([]macTabEntry, error) {
	script := `
tell application "iTerm2"
	set outLines to {}
	repeat with w in every window
		repeat with tb in every tab of w
			repeat with s in every session of tb
				try
					set sTTY to (tty of s) as text
					set sName to ""
					try
						set sName to (name of s) as text
					end try
					set end of outLines to sTTY & (character id 31) & sName
				end try
			end repeat
		end repeat
	end repeat
	set AppleScript's text item delimiters to linefeed
	return outLines as text
end tell
`
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/usr/bin/osascript", "-e", script).Output()
	if err != nil {
		return nil, err
	}
	return parseTabEntries(string(out)), nil
}

func parseTabEntries(raw string) []macTabEntry {
	var res []macTabEntry
	for _, line := range strings.Split(strings.ReplaceAll(raw, "\r", "\n"), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "\x1f", 2)
		tty := strings.TrimSpace(parts[0])
		if !strings.HasPrefix(tty, "/dev/") {
			continue
		}
		title := ""
		if len(parts) > 1 {
			title = strings.TrimSpace(parts[1])
		}
		res = append(res, macTabEntry{tty: tty, title: title})
	}
	return res
}

// CaptureNativeMacTarget captures visible (extraHistoryLines==0) or extended scrollback text
// from a macOS Terminal.app tab or iTerm2 session identified by its TTY.
func CaptureNativeMacTarget(target TerminalTarget, extraHistoryLines int) (string, error) {
	if target.TTY == "" {
		return "", fmt.Errorf("missing tty for target %s", target.ID)
	}
	safeTTY := escapeAppleScriptString(target.TTY)
	ctx, cancel := context.WithTimeout(context.Background(), 2500*time.Millisecond)
	defer cancel()

	switch target.Backend {
	case "terminal_app":
		prop := "contents"
		if extraHistoryLines > 0 {
			prop = "history"
		}
		script := fmt.Sprintf(`
tell application "Terminal"
	repeat with w in every window
		repeat with t in every tab of w
			try
				if ((tty of t) as text) is "%s" then
					return (%s of t) as text
				end if
			end try
		end repeat
	end repeat
end tell
return ""
`, safeTTY, prop)
		out, err := exec.CommandContext(ctx, "/usr/bin/osascript", "-e", script).Output()
		if err != nil {
			return "", err
		}
		text := normalizeNewlines(string(out))
		if extraHistoryLines > 0 {
			return tailLines(text, extraHistoryLines+60), nil
		}
		return text, nil

	case "iterm2":
		script := fmt.Sprintf(`
tell application "iTerm2"
	repeat with w in every window
		repeat with tb in every tab of w
			repeat with s in every session of tb
				try
					if ((tty of s) as text) is "%s" then
						return (contents of s) as text
					end if
				end try
			end repeat
		end repeat
	end repeat
end tell
return ""
`, safeTTY)
		out, err := exec.CommandContext(ctx, "/usr/bin/osascript", "-e", script).Output()
		if err != nil {
			return "", err
		}
		text := normalizeNewlines(string(out))
		if extraHistoryLines > 0 {
			return tailLines(text, extraHistoryLines+60), nil
		}
		return tailLines(text, 55), nil

	default:
		return "", fmt.Errorf("unsupported native backend: %s", target.Backend)
	}
}

// SendNativeMacDecision injects option navigation + confirmation (or cancellation) into
// a macOS Terminal.app tab or iTerm2 session in the background without stealing focus.
func SendNativeMacDecision(target TerminalTarget, currentIdx, targetIdx int, cancel bool) error {
	if target.TTY == "" {
		return fmt.Errorf("missing tty for target %s", target.ID)
	}
	safeTTY := escapeAppleScriptString(target.TTY)
	ctx, cancelCtx := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancelCtx()

	switch target.Backend {
	case "terminal_app":
		// Terminal.app's `do script <str> in t` writes <str> followed by CR (\r) straight to the tab's PTY
		// without activating Terminal.app or stealing focus.
		var seqExpr string
		if cancel && targetIdx <= 0 {
			seqExpr = "(character id 27)"
		} else {
			seqExpr = buildAppleScriptArrowExpr(targetIdx - currentIdx)
		}
		script := fmt.Sprintf(`
tell application "Terminal"
	repeat with w in every window
		repeat with t in every tab of w
			try
				if ((tty of t) as text) is "%s" then
					do script (%s) in t
					return "ok"
				end if
			end try
		end repeat
	end repeat
end tell
error "tab not found"
`, safeTTY, seqExpr)
		return exec.CommandContext(ctx, "/usr/bin/osascript", "-e", script).Run()

	case "iterm2":
		if cancel && targetIdx <= 0 {
			script := fmt.Sprintf(`
tell application "iTerm2"
	repeat with w in every window
		repeat with tb in every tab of w
			repeat with s in every session of tb
				try
					if ((tty of s) as text) is "%s" then
						tell s to write text (character id 27) newline NO
						return "ok"
					end if
				end try
			end repeat
		end repeat
	end repeat
end tell
error "session not found"
`, safeTTY)
			return exec.CommandContext(ctx, "/usr/bin/osascript", "-e", script).Run()
		}
		delta := targetIdx - currentIdx
		var steps strings.Builder
		if delta > 0 {
			for i := 0; i < delta; i++ {
				steps.WriteString("tell s to write text ((character id 27) & \"[B\") newline NO\n")
				steps.WriteString("delay 0.05\n")
			}
		} else if delta < 0 {
			for i := 0; i < -delta; i++ {
				steps.WriteString("tell s to write text ((character id 27) & \"[A\") newline NO\n")
				steps.WriteString("delay 0.05\n")
			}
		}
		steps.WriteString("tell s to write text \"\"\n")
		script := fmt.Sprintf(`
tell application "iTerm2"
	repeat with w in every window
		repeat with tb in every tab of w
			repeat with s in every session of tb
				try
					if ((tty of s) as text) is "%s" then
						%s
						return "ok"
					end if
				end try
			end repeat
		end repeat
	end repeat
end tell
error "session not found"
`, safeTTY, steps.String())
		return exec.CommandContext(ctx, "/usr/bin/osascript", "-e", script).Run()

	default:
		return fmt.Errorf("unsupported native backend: %s", target.Backend)
	}
}

func buildAppleScriptArrowExpr(delta int) string {
	if delta == 0 {
		return `""`
	}
	code := `"[B"`
	n := delta
	if delta < 0 {
		code = `"[A"`
		n = -delta
	}
	if n > 8 {
		n = 8
	}
	parts := make([]string, n)
	for i := 0; i < n; i++ {
		parts[i] = `(character id 27) & ` + code
	}
	return strings.Join(parts, " & ")
}

func escapeAppleScriptString(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	return strings.ReplaceAll(s, `"`, `\"`)
}

func normalizeNewlines(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	return strings.ReplaceAll(s, "\r", "\n")
}

func tailLines(s string, maxLines int) string {
	if maxLines <= 0 {
		return s
	}
	lines := strings.Split(s, "\n")
	if len(lines) <= maxLines {
		return s
	}
	return strings.Join(lines[len(lines)-maxLines:], "\n")
}
