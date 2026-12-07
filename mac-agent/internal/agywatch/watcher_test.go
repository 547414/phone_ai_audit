package agywatch

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"phone-ai-audit/mac-agent/internal/proto"
	"phone-ai-audit/mac-agent/internal/term"
)

func TestParsePermissionPromptMatchesRealAgyCaptures(t *testing.T) {
	// 1. Exact reproduction of real AGY SSH + Docker prompt in macOS Terminal.app (wrapped options 2 & 3, Reason block, same-line status bar)
	screenshotCap := `
● Ran 8 commands (ssh -o ConnectTimeou... ×6 · curl --noproxy '*' -... ×2)
● Ran 4 commands, checked 1 task (ssh -o ConnectTimeout=8 -o ClearAllForwardings=yes demo-app-server 'ls -la /d...) (ctrl+o to expand)

Command
──────────────────────────────────────────────────────────────────────────────────────────────────────────────────

Reason: Runs via SSH on remote host demo-app-server to force-remove Docker containers, recreate a Docker network, and start
persistent (--restart unless-stopped) database and storage services under /data/projects/prod/demo_app and
/data/demo_app_preview, mutating remote host configuration.
Requesting permission for:
  ssh -o ConnectTimeout=8 -o ClearAllForwardings=yes demo-app-server 'bash -s' <<'REMOTE'
  set -euo pipefail

  # 1. 重建隔离桥接网络 (允许本机 127.0.0.1 端口映射供 Nginx 转发，同时隔离出站)
  … (86 lines hidden)

Run this command?
> 1. Yes, run command
  2. Yes, and always allow in this conversation for commands that start with 'ssh -o ConnectTimeout=8 -o ClearAllForwardings=yes demo-
app-server 'bash -s' <<'RE...'
  3. Yes, and always allow for commands that start with 'ssh -o ConnectTimeout=8 -o ClearAllForwardings=yes demo-app-server 'bash -s'
<<'RE...' (Persist to settings.json)
  4. No, cancel

  ↑/↓ Navigate · tab Amend · ctrl+g edit/expand command · ctrl+r Review
  esc to cancel                                                     auto · Gemini 4 Neon · xhigh
`
	ds, ok := ParsePermissionPrompt(screenshotCap, screenshotCap)
	if !ok {
		t.Fatal("expected ParsePermissionPrompt to detect real AGY screenshot prompt")
	}
	if ds.SelectedIndex != 1 {
		t.Fatalf("expected SelectedIndex=1, got %d", ds.SelectedIndex)
	}
	if ds.DefaultOption != 3 {
		t.Fatalf("expected DefaultOption=3 (highest permission Persist to settings.json), got %d (options=%+v)", ds.DefaultOption, ds.AllowOptions)
	}
	if ds.DenyOptionIndex != 4 {
		t.Fatalf("expected DenyOptionIndex=4, got %d", ds.DenyOptionIndex)
	}
	if len(ds.AllowOptions) != 3 {
		t.Fatalf("expected 3 allow options, got %d: %+v", len(ds.AllowOptions), ds.AllowOptions)
	}
	if ds.AllowOptions[0].Kind != "once" || ds.AllowOptions[1].Kind != "session" || ds.AllowOptions[2].Kind != "persist" {
		t.Fatalf("unexpected option kinds: %+v", ds.AllowOptions)
	}
	if !strings.Contains(ds.AllowOptions[1].Label, "demo-app-server") {
		t.Fatalf("expected wrapped line joined without space after hyphen in option 2, got %q", ds.AllowOptions[1].Label)
	}
	if !strings.Contains(ds.AllowOptions[2].Label, "Persist to settings.json") {
		t.Fatalf("expected wrapped Persist to settings.json joined into option 3, got %q", ds.AllowOptions[2].Label)
	}
	if !strings.Contains(ds.Reason, "mutating remote host configuration") {
		t.Fatalf("expected Reason extracted, got %q", ds.Reason)
	}
	if ds.RiskLevel != "high" {
		t.Fatalf("expected high risk for prod/SSH command, got %q", ds.RiskLevel)
	}

	// 2. Real AGY git commit/push prompt with only 2 options -> DefaultOption=1
	cap1 := `
● Ran (cd /tmp/demo-app/web && npx vue-tsc --noEmit)

Command
──────────────────────────────────────────────────────────────────────────
Requesting permission for:
  cd /tmp/demo-app/web && npx vue-tsc --noEmit && git commit -m "feat: test" && git push

Run this command?
> 1. Yes, run command
  2. No, cancel

↑/↓ Navigate · tab Amend · ctrl+g edit/expand command
esc to cancel                                               auto · Gemini 4 Neon · xhigh
phone-3c2ce1 | 0:agy*                                       08:28
`
	d1, ok := ParsePermissionPrompt(cap1, cap1)
	if !ok {
		t.Fatal("expected ParsePermissionPrompt to detect real AGY git command prompt")
	}
	if d1.SelectedIndex != 1 || d1.DefaultOption != 1 || d1.DenyOptionIndex != 2 {
		t.Fatalf("unexpected 2-option indices: sel=%d def=%d deny=%d", d1.SelectedIndex, d1.DefaultOption, d1.DenyOptionIndex)
	}
	if !strings.Contains(d1.Body, "npx vue-tsc --noEmit") || !strings.Contains(d1.Body, "git push") {
		t.Fatalf("unexpected extracted body: %q", d1.Body)
	}
	if d1.Question != "Run this command?" {
		t.Fatalf("unexpected question: %q", d1.Question)
	}

	// 3. Numbered list inside command body above Run this command? MUST NOT poison option 1
	numberedBodyCap := `
Requesting permission for:
  cat <<'EOF' > notes.txt
  1. First unrelated bullet in command body
  2. Second unrelated bullet in command body
  EOF

Run this command?
> 1. Yes, run command
  2. Yes, and always allow in this conversation for commands that start with 'cat'
  3. No, cancel

↑/↓ Navigate · esc to cancel
auto · Gemini 4 Neon · xhigh
`
	dn, ok := ParsePermissionPrompt(numberedBodyCap, numberedBodyCap)
	if !ok {
		t.Fatal("expected ParsePermissionPrompt to ignore numbered lines in command body")
	}
	if dn.DefaultOption != 2 || len(dn.AllowOptions) != 2 || dn.DenyOptionIndex != 3 {
		t.Fatalf("unexpected numbered body parse: def=%d deny=%d opts=%+v", dn.DefaultOption, dn.DenyOptionIndex, dn.AllowOptions)
	}

	// 4. URL / MCP permission prompt without "Run this command?"
	urlCap := `
Requesting permission for:
  https://api.github.com/repos/foo/bar

Allow access to this URL?
> 1. Yes, allow once
  2. Yes, and always allow in this conversation for 'api.github.com'
  3. Yes, and always allow for 'api.github.com' (Persist to settings.json)
  4. No, cancel

↑/↓ Navigate · esc to cancel
auto · Gemini 4 Neon · xhigh
`
	du, ok := ParsePermissionPrompt(urlCap, urlCap)
	if !ok {
		t.Fatal("expected ParsePermissionPrompt to detect URL access permission prompt")
	}
	if du.DefaultOption != 3 || du.Question != "Allow access to this URL?" {
		t.Fatalf("unexpected URL prompt parse: def=%d q=%q", du.DefaultOption, du.Question)
	}

	// Negative test 1: completed turn with idle input box MUST NOT trigger
	idleScreen := `
● Ran (cd /tmp/demo-app/web && npm run build)
All builds succeeded.

> 

auto · Gemini 4 Neon · xhigh
`
	if _, ok := ParsePermissionPrompt(idleScreen, idleScreen); ok {
		t.Fatal("idle terminal screen must not trigger permission prompt")
	}

	// Negative test 2: normal ask_question design poll MUST NOT trigger
	designPoll := `
Which database engine should we use for the prototype?
> 1. PostgreSQL (Recommended)
  2. SQLite
  3. DuckDB

↑/↓ Navigate · Enter to select
auto · Gemini 4 Neon · xhigh
`
	if _, ok := ParsePermissionPrompt(designPoll, designPoll); ok {
		t.Fatal("design question poll must not be misclassified as permission prompt")
	}

	// Negative test 3: Yes/No ask_question without permission cues MUST NOT trigger
	yesNoPoll := `
Should we also refactor the legacy module right now?
> 1. Yes, refactor it together
  2. No, keep it as is

↑/↓ Navigate · Enter to select
auto · Gemini 4 Neon · xhigh
`
	if _, ok := ParsePermissionPrompt(yesNoPoll, yesNoPoll); ok {
		t.Fatal("yes/no design poll without permission cues must not trigger permission prompt")
	}
}

func TestWatcherExecutesDefaultMaxPermissionAndExplicitOption(t *testing.T) {
	makeScreen := func(sel int) string {
		p1, p2, p3 := "  ", "  ", "  "
		switch sel {
		case 1:
			p1 = "> "
		case 2:
			p2 = "> "
		case 3:
			p3 = "> "
		}
		return "\nCommand\n──────────────────────────\nRequesting permission for:\n  ssh demo-app-server 'docker ps'\n\nRun this command?\n" +
			p1 + "1. Yes, run command\n" +
			p2 + "2. Yes, and always allow in this conversation for commands that start with 'ssh demo-app-server'\n" +
			p3 + "3. Yes, and always allow for commands that start with 'ssh demo-app-server' (Persist to settings.json)\n" +
			"  4. No, cancel\n\n↑/↓ Navigate · tab Amend · esc to cancel\nauto · Gemini 4 Neon · xhigh\n"
	}

	// Case A: timeout / empty scope -> defaults to max permission option #3 (Down, Down, Enter)
	t.Run("DefaultMaxPermissionOption3", func(t *testing.T) {
		var mu sync.Mutex
		sel := 1
		cleared := false
		var sentKeys []string
		var gotApproval proto.Approval

		w := New(Callbacks{
			ListPanes: func() []term.AgyPane {
				return []term.AgyPane{{SessionName: "phone-1", PaneID: "%1", Cwd: "/tmp/demo", ProjectName: "demo"}}
			},
			CapturePane: func(paneID string, extra int) (string, error) {
				mu.Lock()
				defer mu.Unlock()
				if cleared {
					return "● Ran (ssh demo-app-server)\n> \n", nil
				}
				return makeScreen(sel), nil
			},
			SendKeys: func(paneID string, keys ...string) error {
				mu.Lock()
				defer mu.Unlock()
				sentKeys = append(sentKeys, keys...)
				for _, k := range keys {
					switch k {
					case "Down":
						sel++
					case "Up":
						sel--
					case "Enter":
						cleared = true
					}
				}
				return nil
			},
			RequestApproval: func(ctx context.Context, a proto.Approval) (proto.Approval, error) {
				mu.Lock()
				gotApproval = a
				mu.Unlock()
				return proto.Approval{Status: "approved", DecisionScope: "once", DecidedBy: "system_timeout"}, nil
			},
		})

		w.scanOnce(context.Background())
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			mu.Lock()
			done := cleared
			mu.Unlock()
			if done {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}

		mu.Lock()
		defer mu.Unlock()
		opts, defOpt := proto.ExtractApprovalOptions(gotApproval.PayloadJSON)
		if len(opts) != 3 || defOpt != 3 {
			t.Fatalf("expected 3 options with default_option=3 in payload, got opts=%+v def=%d", opts, defOpt)
		}
		if sel != 3 {
			t.Fatalf("expected final selection=3 (max permission), got %d (keys=%v)", sel, sentKeys)
		}
		if len(sentKeys) != 3 || sentKeys[0] != "Down" || sentKeys[1] != "Down" || sentKeys[2] != "Enter" {
			t.Fatalf("expected [Down Down Enter], got %v", sentKeys)
		}
	})

	// Case B: user explicitly chooses option 1 ("opt:1") -> sends only Enter
	t.Run("ExplicitOption1", func(t *testing.T) {
		var mu sync.Mutex
		sel := 1
		cleared := false
		var sentKeys []string

		w := New(Callbacks{
			ListPanes: func() []term.AgyPane {
				return []term.AgyPane{{SessionName: "phone-2", PaneID: "%2", Cwd: "/tmp/demo", ProjectName: "demo"}}
			},
			CapturePane: func(paneID string, extra int) (string, error) {
				mu.Lock()
				defer mu.Unlock()
				if cleared {
					return "● Ran\n> \n", nil
				}
				return makeScreen(sel), nil
			},
			SendKeys: func(paneID string, keys ...string) error {
				mu.Lock()
				defer mu.Unlock()
				sentKeys = append(sentKeys, keys...)
				for _, k := range keys {
					if k == "Enter" {
						cleared = true
					}
				}
				return nil
			},
			RequestApproval: func(ctx context.Context, a proto.Approval) (proto.Approval, error) {
				return proto.Approval{Status: "approved", DecisionScope: "opt:1", DecidedBy: "mac_local"}, nil
			},
		})

		w.scanOnce(context.Background())
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			mu.Lock()
			done := cleared
			mu.Unlock()
			if done {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}

		mu.Lock()
		defer mu.Unlock()
		if len(sentKeys) != 1 || sentKeys[0] != "Enter" {
			t.Fatalf("expected [Enter] for explicit opt:1, got %v", sentKeys)
		}
	})

	// Case C: standalone macOS Terminal.app target (non-tmux!) -> detects and dispatches option 3 via SendNativeDecision
	t.Run("NativeTerminalAppTarget", func(t *testing.T) {
		var mu sync.Mutex
		var gotCurrent, gotTarget int
		var gotCancel bool
		doneCh := make(chan struct{}, 1)

		w := New(Callbacks{
			ListPanes: func() []term.AgyPane { return nil },
			ListNativeTargets: func() []TerminalTarget {
				return []TerminalTarget{{
					ID:          "terminal:/dev/ttys003",
					Backend:     "terminal_app",
					PaneID:      "/dev/ttys003",
					TTY:         "/dev/ttys003",
					Cwd:         "/tmp/test",
					ProjectName: "test",
					Title:       "test — agy — 135×35",
				}}
			},
			CaptureNativeTarget: func(target TerminalTarget, extra int) (string, error) {
				return makeScreen(1), nil
			},
			SendNativeDecision: func(target TerminalTarget, currentIdx, targetIdx int, cancel bool) error {
				mu.Lock()
				gotCurrent = currentIdx
				gotTarget = targetIdx
				gotCancel = cancel
				mu.Unlock()
				doneCh <- struct{}{}
				return nil
			},
			RequestApproval: func(ctx context.Context, a proto.Approval) (proto.Approval, error) {
				return proto.Approval{Status: "approved", DecisionScope: "opt:3", DecidedBy: "android_app"}, nil
			},
		})

		w.scanOnce(context.Background())
		select {
		case <-doneCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for native Terminal.app decision dispatch")
		}

		mu.Lock()
		defer mu.Unlock()
		if gotCurrent != 1 || gotTarget != 3 || gotCancel {
			t.Fatalf("expected native decision (cur=1, target=3, cancel=false), got (%d, %d, %v)", gotCurrent, gotTarget, gotCancel)
		}
	})
}

func TestParseNonTmuxAgyTTYs(t *testing.T) {
	psOut := `
  101 ??       /sbin/launchd
  201 ttys001  agy
  202 ttys002  /Users/demo/.local/bin/agy --mode auto
  203 ttys003  agy changelog
  204 ttys004  agy -p "hello"
  205 ttys005  vim /Users/demo/.gemini/antigravity-cli/settings.json
  206 ttys006  agy
`
	tmuxTTYs := map[string]bool{
		"/dev/ttys002": true,
		"ttys002":      true,
	}
	got := parseNonTmuxAgyTTYs(psOut, tmuxTTYs)
	if len(got) != 2 {
		t.Fatalf("expected 2 standalone non-tmux agy TTYs (ttys001 & ttys006), got %+v", got)
	}
	if got[0].tty != "/dev/ttys001" || got[1].tty != "/dev/ttys006" {
		t.Fatalf("unexpected TTYs: %+v", got)
	}
}
