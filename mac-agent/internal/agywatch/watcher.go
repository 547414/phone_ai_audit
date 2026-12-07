package agywatch

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"phone-ai-audit/mac-agent/internal/proto"
	"phone-ai-audit/mac-agent/internal/risk"
	"phone-ai-audit/mac-agent/internal/term"
)

// DetectedPrompt represents an active Antigravity CLI interactive permission prompt
// captured live from a tmux pane, macOS Terminal.app tab, or iTerm2 session.
type DetectedPrompt struct {
	Summary         string
	Body            string
	Reason          string
	Question        string
	SelectedIndex   int
	Option1Text     string
	AllowOptions    []proto.ApprovalOption
	DefaultOption   int // highest-permission allow option index (e.g. 3 for Persist to settings.json)
	DenyOptionIndex int // index of "No, cancel" option if present
	Fingerprint     string
	RiskLevel       string
	RiskReasons     []string
}

type Callbacks struct {
	// Legacy tmux callbacks (kept for backward compatibility & unit tests)
	ListPanes   func() []term.AgyPane
	CapturePane func(paneID string, extraHistoryLines int) (string, error)
	SendKeys    func(paneID string, keys ...string) error

	// Native macOS Terminal.app / iTerm2 callbacks (optional; auto-wired when ListPanes is nil)
	ListNativeTargets     func() []TerminalTarget
	CaptureNativeTarget   func(target TerminalTarget, extraHistoryLines int) (string, error)
	SendNativeDecision    func(target TerminalTarget, currentIdx, targetIdx int, cancel bool) error
	IsHookActive          func(sessionName string) bool
	WasRecentHookFallback func(sessionName string) bool
	RequestApproval       func(ctx context.Context, a proto.Approval) (proto.Approval, error)
}

type Watcher struct {
	cb Callbacks

	mu                  sync.Mutex
	activeTargets       map[string]bool
	handledFingerprints map[string]string
}

func New(cb Callbacks) *Watcher {
	customTmuxOnly := cb.ListPanes != nil && cb.ListNativeTargets == nil
	if cb.ListPanes == nil {
		cb.ListPanes = term.ListAgyPanes
	}
	if cb.CapturePane == nil {
		cb.CapturePane = term.CapturePane
	}
	if cb.SendKeys == nil {
		cb.SendKeys = term.SendPaneKeys
	}
	if !customTmuxOnly && cb.ListNativeTargets == nil {
		cb.ListNativeTargets = ListNativeMacAgyTargets
	}
	if cb.CaptureNativeTarget == nil {
		cb.CaptureNativeTarget = CaptureNativeMacTarget
	}
	if cb.SendNativeDecision == nil {
		cb.SendNativeDecision = SendNativeMacDecision
	}
	return &Watcher{
		cb:                  cb,
		activeTargets:       make(map[string]bool),
		handledFingerprints: make(map[string]string),
	}
}

func (w *Watcher) Run(ctx context.Context) {
	ticker := time.NewTicker(1000 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			w.scanOnce(ctx)
		}
	}
}

func (w *Watcher) listTargets() []TerminalTarget {
	var targets []TerminalTarget
	for _, p := range w.cb.ListPanes() {
		targets = append(targets, TerminalTarget{
			ID:          "tmux:" + p.PaneID,
			Backend:     "tmux",
			SessionName: p.SessionName,
			PaneID:      p.PaneID,
			TTY:         p.PaneTTY,
			Cwd:         p.Cwd,
			ProjectName: p.ProjectName,
			Title:       p.Title,
		})
	}
	if w.cb.ListNativeTargets != nil {
		targets = append(targets, w.cb.ListNativeTargets()...)
	}
	return targets
}

func (w *Watcher) captureTarget(target TerminalTarget, extraHistoryLines int) (string, error) {
	if target.Backend == "tmux" {
		return w.cb.CapturePane(target.PaneID, extraHistoryLines)
	}
	return w.cb.CaptureNativeTarget(target, extraHistoryLines)
}

func (w *Watcher) scanOnce(ctx context.Context) {
	targets := w.listTargets()
	if len(targets) == 0 {
		w.mu.Lock()
		for tid := range w.handledFingerprints {
			if !w.activeTargets[tid] {
				delete(w.handledFingerprints, tid)
			}
		}
		w.mu.Unlock()
		return
	}

	present := make(map[string]bool, len(targets))
	for _, target := range targets {
		present[target.ID] = true

		w.mu.Lock()
		busy := w.activeTargets[target.ID]
		w.mu.Unlock()
		if busy {
			continue
		}

		vis, err := w.captureTarget(target, 0)
		if err != nil {
			continue
		}
		if !looksLikePromptCandidate(vis) {
			w.clearHandled(target.ID)
			continue
		}

		ext, err := w.captureTarget(target, 100)
		if err != nil || strings.TrimSpace(ext) == "" {
			ext = vis
		}
		detected, ok := ParsePermissionPrompt(vis, ext)
		if !ok {
			w.clearHandled(target.ID)
			continue
		}

		if target.SessionName != "" {
			if w.cb.IsHookActive != nil && w.cb.IsHookActive(target.SessionName) {
				// PreToolUse hook is currently handling an approval on this session; do not duplicate.
				continue
			}
			if w.cb.WasRecentHookFallback != nil && w.cb.WasRecentHookFallback(target.SessionName) {
				// User explicitly sent the PreToolUse approval back to Terminal; remember this prompt so we don't re-pop it.
				w.setHandled(target.ID, detected.Fingerprint)
				continue
			}
		}

		w.mu.Lock()
		if w.activeTargets[target.ID] || w.handledFingerprints[target.ID] == detected.Fingerprint {
			w.mu.Unlock()
			continue
		}
		w.activeTargets[target.ID] = true
		w.handledFingerprints[target.ID] = detected.Fingerprint
		w.mu.Unlock()

		go w.handlePrompt(ctx, target, detected)
	}

	// Clean up stale entries for closed panes/tabs.
	w.mu.Lock()
	for tid := range w.handledFingerprints {
		if !present[tid] && !w.activeTargets[tid] {
			delete(w.handledFingerprints, tid)
		}
	}
	w.mu.Unlock()
}

func (w *Watcher) clearHandled(targetID string) {
	w.mu.Lock()
	delete(w.handledFingerprints, targetID)
	w.mu.Unlock()
}

func (w *Watcher) setHandled(targetID, fp string) {
	w.mu.Lock()
	w.handledFingerprints[targetID] = fp
	w.mu.Unlock()
}

func (w *Watcher) handlePrompt(parentCtx context.Context, target TerminalTarget, detected DetectedPrompt) {
	defer func() {
		w.mu.Lock()
		delete(w.activeTargets, target.ID)
		w.mu.Unlock()
	}()

	log.Printf("agywatch: detected live terminal permission prompt backend=%s target=%s session=%s default_opt=%d options=%d summary=%q",
		target.Backend, target.ID, target.SessionName, detected.DefaultOption, len(detected.AllowOptions), detected.Summary)

	reqCtx, cancel := context.WithCancel(parentCtx)
	defer cancel()

	// Monitor the pane/tab while awaiting decision: if user answers directly in Terminal,
	// cancel the remote approval immediately so both Phone notification & Mac HUD disappear.
	monitorDone := make(chan struct{})
	go func() {
		defer close(monitorDone)
		t := time.NewTicker(600 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-reqCtx.Done():
				return
			case <-t.C:
				vis, err := w.captureTarget(target, 0)
				if err != nil {
					continue
				}
				ext := vis
				if looksLikePromptCandidate(vis) {
					if e, eerr := w.captureTarget(target, 100); eerr == nil && strings.TrimSpace(e) != "" {
						ext = e
					}
				}
				cur, ok := ParsePermissionPrompt(vis, ext)
				if !ok || cur.Fingerprint != detected.Fingerprint {
					log.Printf("agywatch: prompt cleared locally in terminal (backend=%s target=%s), canceling remote approval",
						target.Backend, target.ID)
					cancel()
					return
				}
			}
		}
	}()

	payloadMap := map[string]any{
		"source":         "agy_" + target.Backend + "_watcher",
		"backend":        target.Backend,
		"tmux_session":   target.SessionName,
		"pane_id":        target.PaneID,
		"tty":            target.TTY,
		"question":       detected.Question,
		"request":        detected.Body,
		"options":        detected.AllowOptions,
		"default_option": detected.DefaultOption,
	}
	if detected.Reason != "" {
		payloadMap["reason"] = detected.Reason
	}
	payloadBytes, _ := json.MarshalIndent(payloadMap, "", "  ")

	approval := proto.Approval{
		Agent:       "agy",
		TmuxSession: target.SessionName,
		TaskTitle:   detected.Question,
		ProjectName: target.ProjectName,
		Cwd:         target.Cwd,
		ToolName:    "run_command",
		Summary:     detected.Summary,
		PayloadJSON: string(payloadBytes),
		RiskLevel:   detected.RiskLevel,
		RiskReasons: detected.RiskReasons,
	}

	res, err := w.cb.RequestApproval(reqCtx, approval)
	cancel()
	<-monitorDone
	if err != nil {
		return
	}

	if res.Status != "approved" && res.Status != "denied" && res.Status != "expired" {
		// fallback / canceled: leave Terminal prompt untouched for manual handling.
		return
	}

	// Re-verify the exact same prompt is still on screen before injecting keystrokes.
	vis, err := w.captureTarget(target, 0)
	if err != nil {
		return
	}
	ext := vis
	if e, eerr := w.captureTarget(target, 100); eerr == nil && strings.TrimSpace(e) != "" {
		ext = e
	}
	cur, ok := ParsePermissionPrompt(vis, ext)
	if !ok || cur.Fingerprint != detected.Fingerprint {
		log.Printf("agywatch: prompt changed before key injection (backend=%s target=%s), skipping",
			target.Backend, target.ID)
		return
	}

	switch res.Status {
	case "approved":
		targetIdx := ResolveTargetOption(cur, res.DecisionScope)
		if err := w.executeApprove(target, detected.Fingerprint, cur, targetIdx); err != nil {
			log.Printf("agywatch: approve injection failed (backend=%s target=%s opt=%d): %v",
				target.Backend, target.ID, targetIdx, err)
		} else {
			log.Printf("agywatch: approved live agy prompt (backend=%s target=%s opt=%d/%d scope=%q decided_by=%s)",
				target.Backend, target.ID, targetIdx, len(cur.AllowOptions), res.DecisionScope, res.DecidedBy)
		}
	case "denied", "expired":
		if err := w.executeDeny(target, cur); err != nil {
			log.Printf("agywatch: deny injection failed (backend=%s target=%s): %v", target.Backend, target.ID, err)
		} else {
			log.Printf("agywatch: denied live agy prompt (backend=%s target=%s)", target.Backend, target.ID)
		}
	}
}

// ResolveTargetOption picks the exact menu option to execute on approval.
// Explicit "opt:N" scopes select option N (if valid); empty/"once"/"max" defaults to
// DefaultOption (the highest-permission allow option, e.g. #3 Persist to settings.json).
func ResolveTargetOption(cur DetectedPrompt, scope string) int {
	if idx, ok := proto.ParseOptionScope(scope); ok {
		for _, o := range cur.AllowOptions {
			if o.Index == idx {
				return idx
			}
		}
	}
	if cur.DefaultOption > 0 {
		return cur.DefaultOption
	}
	return 1
}

func (w *Watcher) executeApprove(target TerminalTarget, expectedFP string, cur DetectedPrompt, targetIdx int) error {
	if targetIdx <= 0 {
		targetIdx = 1
	}
	if target.Backend != "tmux" {
		return w.cb.SendNativeDecision(target, cur.SelectedIndex, targetIdx, false)
	}

	// tmux path: move step-by-step and verify selection landed on targetIdx before pressing Enter.
	curIdx := cur.SelectedIndex
	if curIdx <= 0 {
		curIdx = 1
	}
	if delta := targetIdx - curIdx; delta != 0 {
		if err := w.sendTmuxMove(target.PaneID, delta); err != nil {
			return err
		}
		time.Sleep(85 * time.Millisecond)
		if vis2, err := w.captureTarget(target, 0); err == nil {
			ext2 := vis2
			if e, eerr := w.captureTarget(target, 100); eerr == nil && strings.TrimSpace(e) != "" {
				ext2 = e
			}
			if cur2, ok2 := ParsePermissionPrompt(vis2, ext2); ok2 {
				if cur2.Fingerprint != expectedFP {
					return fmt.Errorf("prompt changed during cursor navigation")
				}
				if diff := targetIdx - cur2.SelectedIndex; diff != 0 && diff >= -6 && diff <= 6 {
					if err := w.sendTmuxMove(target.PaneID, diff); err != nil {
						return err
					}
					time.Sleep(70 * time.Millisecond)
				}
			}
		}
	}
	return w.cb.SendKeys(target.PaneID, "Enter")
}

func (w *Watcher) sendTmuxMove(paneID string, delta int) error {
	if delta == 0 {
		return nil
	}
	key := "Down"
	count := delta
	if delta < 0 {
		key = "Up"
		count = -delta
	}
	if count > 8 {
		count = 8
	}
	keys := make([]string, count)
	for i := range keys {
		keys[i] = key
	}
	return w.cb.SendKeys(paneID, keys...)
}

func (w *Watcher) executeDeny(target TerminalTarget, cur DetectedPrompt) error {
	if target.Backend != "tmux" {
		return w.cb.SendNativeDecision(target, cur.SelectedIndex, cur.DenyOptionIndex, true)
	}
	return w.cb.SendKeys(target.PaneID, "Escape")
}

var (
	selectedOptRe = regexp.MustCompile(`^\s*[>›❯▸▶→]\s*([1-9])\.\s+(.+)$`)
	plainOptRe    = regexp.MustCompile(`^\s*([1-9])\.\s+(.+)$`)
	approveOpt1Re = regexp.MustCompile(`(?i)^(yes|allow|approve|run|confirm|proceed|accept)\b`)
	rejectOptRe   = regexp.MustCompile(`(?i)^(no\b|deny\b|reject\b|cancel\b)|\b(no,\s*cancel|deny|reject)\b`)
	idlePromptRe  = regexp.MustCompile(`^\s*[>›❯]\s*$`)
	statusBarRe   = regexp.MustCompile(`(?i)(\b(auto|default|accept-edits|plan)\s*·|·\s*(gemini|claude|gpt|xhigh|high|medium|low)\b)`)
	tmuxBarRe     = regexp.MustCompile(`\|\s*\d+:\S+\*?\s+\d{2}:\d{2}`)
)

func looksLikePromptCandidate(visibleScreen string) bool {
	lower := strings.ToLower(visibleScreen)
	if !strings.Contains(lower, "1.") {
		return false
	}
	return strings.Contains(lower, "requesting permission") ||
		strings.Contains(lower, "run this command?") ||
		strings.Contains(lower, "execute this command?") ||
		strings.Contains(lower, "yes, run command") ||
		strings.Contains(lower, "yes, allow") ||
		strings.Contains(lower, "allow access to") ||
		strings.Contains(lower, "allow calling") ||
		strings.Contains(lower, "always allow") ||
		strings.Contains(lower, "esc to cancel") ||
		strings.Contains(lower, "↑/↓ navigate") ||
		strings.Contains(lower, "allow this") ||
		strings.Contains(lower, "persist to settings")
}

type parsedOptEntry struct {
	startLine int
	endLine   int
	num       int
	text      string
	selected  bool
}

// ParsePermissionPrompt inspects the live visible terminal screen (and optionally extended scrollback)
// and detects whether Antigravity CLI is currently paused at an interactive permission prompt.
func ParsePermissionPrompt(visibleScreen, extendedScreen string) (DetectedPrompt, bool) {
	visLines := normalizeScreenLines(visibleScreen)
	if len(visLines) == 0 {
		return DetectedPrompt{}, false
	}

	hasFooterHint := false
	hasRejectCue := false

	// Trim bottom status bar / tmux bar / blank lines while STILL preserving footer cues
	// (e.g. "esc to cancel" sharing the same row as "auto · Gemini 4 Neon · xhigh").
	end := len(visLines) - 1
	for end >= 0 {
		trimmed := strings.TrimSpace(visLines[end])
		lower := strings.ToLower(trimmed)
		if isFooterHintText(lower) {
			hasFooterHint = true
			if strings.Contains(lower, "esc to cancel") {
				hasRejectCue = true
			}
		}
		if isIgnorableFooterLine(visLines[end]) {
			end--
			continue
		}
		break
	}
	if end < 1 {
		return DetectedPrompt{}, false
	}

	// Inspect bottom window (up to 42 lines above status bar) so wrapped multi-line options never clip.
	scanStart := end - 42
	if scanStart < 0 {
		scanStart = 0
	}

	var allOpts []parsedOptEntry
	inOptContinuation := false

	for i := scanStart; i <= end; i++ {
		ln := strings.TrimSpace(visLines[i])
		if ln == "" {
			inOptContinuation = false
			continue
		}
		lower := strings.ToLower(ln)
		if isFooterHintText(lower) {
			hasFooterHint = true
			if strings.Contains(lower, "esc to cancel") {
				hasRejectCue = true
			}
			inOptContinuation = false
			continue
		}
		if isHorizontalRule(ln) || idlePromptRe.MatchString(visLines[i]) ||
			strings.HasPrefix(ln, "• ") || strings.HasPrefix(ln, "● ") || strings.HasPrefix(ln, "○ ") {
			inOptContinuation = false
			continue
		}
		if m := selectedOptRe.FindStringSubmatch(visLines[i]); len(m) == 3 {
			n, _ := strconv.Atoi(m[1])
			allOpts = append(allOpts, parsedOptEntry{
				startLine: i,
				endLine:   i,
				num:       n,
				text:      strings.TrimSpace(m[2]),
				selected:  true,
			})
			inOptContinuation = true
			continue
		}
		if m := plainOptRe.FindStringSubmatch(visLines[i]); len(m) == 3 {
			n, _ := strconv.Atoi(m[1])
			allOpts = append(allOpts, parsedOptEntry{
				startLine: i,
				endLine:   i,
				num:       n,
				text:      strings.TrimSpace(m[2]),
				selected:  false,
			})
			inOptContinuation = true
			continue
		}
		if inOptContinuation && len(allOpts) > 0 {
			last := &allOpts[len(allOpts)-1]
			last.text = joinWrappedOptionText(last.text, ln)
			last.endLine = i
		}
	}

	// Extract ONLY the bottom contiguous menu block (1..K) walking backwards from the last option,
	// so any numbered list inside the command body or assistant output above NEVER poisons option 1.
	menuOpts := extractBottomContiguousMenu(allOpts)
	if len(menuOpts) < 2 {
		return DetectedPrompt{}, false
	}
	opt1 := menuOpts[0]
	lastOptLine := menuOpts[len(menuOpts)-1].endLine

	// Ensure nothing looking like a fresh idle input prompt or completed step appears after the option menu.
	for i := lastOptLine + 1; i <= end; i++ {
		ln := strings.TrimSpace(visLines[i])
		if ln == "" {
			continue
		}
		lower := strings.ToLower(ln)
		if isFooterHintText(lower) || isIgnorableFooterLine(visLines[i]) {
			continue
		}
		if idlePromptRe.MatchString(visLines[i]) || strings.HasPrefix(ln, "• ") || strings.HasPrefix(ln, "● ") || strings.HasPrefix(ln, "○ ") {
			return DetectedPrompt{}, false
		}
	}

	// Verify exactly one active selection cursor inside the menu and valid option 1 approval wording.
	selectedIdx := 0
	selectedCount := 0
	for _, o := range menuOpts {
		if o.selected {
			selectedIdx = o.num
			selectedCount++
		}
		if rejectOptRe.MatchString(o.text) {
			hasRejectCue = true
		}
	}
	if selectedCount != 1 || selectedIdx == 0 {
		return DetectedPrompt{}, false
	}
	if !approveOpt1Re.MatchString(opt1.text) {
		return DetectedPrompt{}, false
	}
	if !hasRejectCue && !hasFooterHint {
		return DetectedPrompt{}, false
	}

	// Confirm this is genuinely a PERMISSION prompt (not an `ask_question` poll) using ONLY the active prompt region.
	ctxStart := max(0, opt1.startLine-35)
	activeContextLower := strings.ToLower(strings.Join(visLines[ctxStart:end+1], "\n"))
	if hasFooterHint {
		// Also include the already-trimmed footer lines (e.g. "esc to cancel") in the cue check.
		activeContextLower += "\n" + strings.ToLower(strings.Join(visLines[end+1:], "\n"))
	}
	if !hasPermissionCue(activeContextLower) {
		return DetectedPrompt{}, false
	}

	// Classify options into AllowOptions + DenyOptionIndex and pick DefaultOption (maximum permission).
	allowOpts, defaultOpt, denyIdx := classifyMenuOptions(menuOpts)
	if len(allowOpts) == 0 {
		return DetectedPrompt{}, false
	}

	// Extract full command/request body and optional Reason from extendedScreen.
	if strings.TrimSpace(extendedScreen) == "" {
		extendedScreen = visibleScreen
	}
	extLines := normalizeScreenLines(extendedScreen)
	question, reason, body := extractPromptDetails(extLines, opt1.text)
	if body == "" {
		body = question
	}
	if body == "" {
		body = opt1.text
	}

	summary := oneLineText(body, 150)
	if question != "" && !strings.EqualFold(question, body) && !strings.HasPrefix(summary, "[") {
		summary = "[AGY 授权] " + summary
	}

	evalText := body
	if reason != "" {
		evalText += "\n" + reason
	}
	rk := risk.Evaluate("run_command", evalText, false, false)
	reasons := append([]string(nil), rk.Reasons...)
	reasons = append(reasons, "AGY 终端实时审批捕获")

	fpInput := fmt.Sprintf("%s\n%s\n%s\n%d",
		strings.ToLower(oneLineText(body, 400)),
		strings.ToLower(question),
		strings.ToLower(opt1.text),
		len(menuOpts),
	)
	fpHash := sha256.Sum256([]byte(fpInput))
	return DetectedPrompt{
		Summary:         summary,
		Body:            body,
		Reason:          reason,
		Question:        question,
		SelectedIndex:   selectedIdx,
		Option1Text:     opt1.text,
		AllowOptions:    allowOpts,
		DefaultOption:   defaultOpt,
		DenyOptionIndex: denyIdx,
		Fingerprint:     hex.EncodeToString(fpHash[:16]),
		RiskLevel:       rk.Level,
		RiskReasons:     reasons,
	}, true
}

func extractBottomContiguousMenu(allOpts []parsedOptEntry) []parsedOptEntry {
	if len(allOpts) < 2 {
		return nil
	}
	last := allOpts[len(allOpts)-1]
	if last.num < 2 {
		return nil
	}
	rev := []parsedOptEntry{last}
	expected := last.num - 1
	prevStart := last.startLine
	for i := len(allOpts) - 2; i >= 0 && expected >= 1; i-- {
		cand := allOpts[i]
		// Options in the same choice menu sit close together (at most 3 blank/spacing lines apart).
		if cand.num == expected && prevStart-cand.endLine <= 4 {
			rev = append(rev, cand)
			prevStart = cand.startLine
			expected--
		} else if cand.endLine < prevStart-6 {
			break
		}
	}
	if expected != 0 || len(rev) < 2 {
		return nil
	}
	// Reverse to ascending order 1..K.
	out := make([]parsedOptEntry, len(rev))
	for i := range rev {
		out[i] = rev[len(rev)-1-i]
	}
	return out
}

func classifyMenuOptions(menuOpts []parsedOptEntry) (allowOpts []proto.ApprovalOption, defaultOpt int, denyIdx int) {
	for _, o := range menuOpts {
		label := strings.TrimSpace(o.text)
		lower := strings.ToLower(label)
		if rejectOptRe.MatchString(label) {
			if denyIdx == 0 {
				denyIdx = o.num
			}
			continue
		}
		kind, shortLabel := classifyAllowOption(o.num, label, lower)
		allowOpts = append(allowOpts, proto.ApprovalOption{
			Index:      o.num,
			Label:      label,
			ShortLabel: shortLabel,
			Kind:       kind,
		})
	}
	defaultOpt = proto.ResolveDefaultOption(allowOpts, 0)
	return allowOpts, defaultOpt, denyIdx
}

func classifyAllowOption(num int, label, lower string) (kind string, shortLabel string) {
	isSession := strings.Contains(lower, "in this conversation") ||
		strings.Contains(lower, "for this conversation") ||
		strings.Contains(lower, "this session") ||
		strings.Contains(lower, "for this session")

	isPersist := strings.Contains(lower, "persist to settings") ||
		strings.Contains(lower, "settings.json") ||
		strings.Contains(lower, "remote settings") ||
		strings.Contains(lower, "permanently") ||
		(strings.Contains(lower, "always allow") && !isSession)

	switch {
	case isPersist:
		if strings.Contains(lower, "settings") {
			return "persist", "永久允许 (settings.json)"
		}
		return "persist", "永久允许"
	case isSession:
		return "session", "本次会话始终允许"
	case num == 1 || strings.Contains(lower, "yes, run") || strings.Contains(lower, "allow once") || strings.HasPrefix(lower, "yes,"):
		return "once", "仅本次允许"
	default:
		return "allow", fmt.Sprintf("允许 (选项 %d)", num)
	}
}

func joinWrappedOptionText(prev, next string) string {
	prev = strings.TrimRight(prev, " \t")
	next = strings.TrimSpace(next)
	if prev == "" {
		return next
	}
	if next == "" {
		return prev
	}
	lastCh := prev[len(prev)-1]
	if lastCh == '-' || lastCh == '/' || lastCh == '\\' || lastCh == '_' {
		return prev + next
	}
	return prev + " " + next
}

func isFooterHintText(lower string) bool {
	return strings.Contains(lower, "esc to cancel") ||
		strings.Contains(lower, "↑/↓ navigate") ||
		strings.Contains(lower, "ctrl+g edit/expand") ||
		strings.Contains(lower, "tab amend") ||
		strings.Contains(lower, "ctrl+r review")
}

func hasPermissionCue(lower string) bool {
	cues := []string{
		"requesting permission for",
		"run this command?",
		"execute this command?",
		"allow access to",
		"allow calling",
		"create this file?",
		"edit this file?",
		"overwrite this file?",
		"yes, run command",
		"yes, allow",
		"yes, create",
		"yes, edit",
		"yes, write",
		"yes, read",
		"allow once",
		"allow this action",
		"allow this tool",
		"allow reading",
		"allow writing",
		"allow editing",
		"allow creating",
		"allow deleting",
		"always allow in this conversation",
		"always allow for commands",
		"always allow",
		"persist to settings",
		"grant permission",
		"permission required",
		"bypass sandbox",
		"ctrl+g edit/expand command",
		"tab amend",
	}
	for _, c := range cues {
		if strings.Contains(lower, c) {
			return true
		}
	}
	return false
}

func extractPromptDetails(extLines []string, opt1Text string) (question string, reason string, body string) {
	// Locate the bottom option 1 near the end of extLines (matching opt1Text when possible).
	opt1Idx := -1
	opt1Lower := strings.ToLower(strings.TrimSpace(opt1Text))
	for i := len(extLines) - 1; i >= 0; i-- {
		var txt string
		if m := selectedOptRe.FindStringSubmatch(extLines[i]); len(m) == 3 && m[1] == "1" {
			txt = strings.TrimSpace(m[2])
		} else if m := plainOptRe.FindStringSubmatch(extLines[i]); len(m) == 3 && m[1] == "1" {
			txt = strings.TrimSpace(m[2])
		} else {
			continue
		}
		if opt1Lower == "" || strings.HasPrefix(opt1Lower, strings.ToLower(txt)) || strings.HasPrefix(strings.ToLower(txt), opt1Lower) {
			opt1Idx = i
			break
		}
		if opt1Idx < 0 {
			opt1Idx = i
		}
	}
	if opt1Idx <= 0 {
		return "Antigravity 请求授权", "", ""
	}

	// Find optional question line directly above option 1 (e.g. "Run this command?").
	bodyEnd := opt1Idx
	for i := opt1Idx - 1; i >= 0 && i >= opt1Idx-3; i-- {
		ln := strings.TrimSpace(extLines[i])
		if ln == "" {
			continue
		}
		if strings.HasSuffix(ln, "?") || strings.HasSuffix(ln, "？") {
			question = ln
			bodyEnd = i
		}
		break
	}
	if question == "" {
		question = "Antigravity 请求授权"
	}

	// Walk upwards from bodyEnd to find "Requesting permission for:" and optional "Reason:" above it.
	reqHeaderIdx := -1
	boundaryIdx := max(0, bodyEnd-45)
	for i := bodyEnd - 1; i >= boundaryIdx; i-- {
		ln := strings.TrimSpace(extLines[i])
		lower := strings.ToLower(ln)
		if strings.Contains(lower, "requesting permission for") {
			reqHeaderIdx = i
			break
		}
		if isSectionBoundary(ln) {
			boundaryIdx = i + 1
			break
		}
	}

	// Extract optional "Reason: ..." block right above "Requesting permission for:".
	if reqHeaderIdx > 0 {
		reasonStop := reqHeaderIdx
		reasonStart := -1
		minScan := max(0, reqHeaderIdx-12)
		for i := reqHeaderIdx - 1; i >= minScan; i-- {
			ln := strings.TrimSpace(extLines[i])
			if isSectionBoundary(ln) || strings.EqualFold(ln, "Command") {
				break
			}
			if strings.HasPrefix(strings.ToLower(ln), "reason:") {
				reasonStart = i
				break
			}
		}
		if reasonStart >= 0 {
			var rParts []string
			for i := reasonStart; i < reasonStop; i++ {
				ln := strings.TrimSpace(extLines[i])
				if ln == "" {
					continue
				}
				if i == reasonStart {
					ln = strings.TrimSpace(ln[len("reason:"):])
				}
				if ln != "" {
					rParts = append(rParts, ln)
				}
			}
			reason = strings.Join(rParts, " ")
		}
	}

	var collected []string
	start := boundaryIdx
	if reqHeaderIdx >= 0 {
		raw := strings.TrimSpace(extLines[reqHeaderIdx])
		if idx := strings.Index(strings.ToLower(raw), "requesting permission for:"); idx >= 0 {
			after := strings.TrimSpace(raw[idx+len("requesting permission for:"):])
			if after != "" {
				collected = append(collected, after)
			}
		}
		start = reqHeaderIdx + 1
	}

	for i := start; i < bodyEnd; i++ {
		ln := strings.TrimSpace(extLines[i])
		if ln == "" || isHorizontalRule(ln) || strings.EqualFold(ln, "Command") {
			continue
		}
		collected = append(collected, ln)
	}

	if reqHeaderIdx < 0 && len(collected) > 8 {
		collected = collected[len(collected)-8:]
	}
	body = strings.TrimSpace(strings.Join(collected, "\n"))
	return question, reason, body
}

func isSectionBoundary(ln string) bool {
	if ln == "" {
		return false
	}
	if strings.HasPrefix(ln, "• ") || strings.HasPrefix(ln, "● ") || strings.HasPrefix(ln, "○ ") {
		return true
	}
	return isHorizontalRule(ln)
}

func isHorizontalRule(ln string) bool {
	if len(ln) < 8 {
		return false
	}
	for _, r := range ln {
		if r != '─' && r != '━' && r != '-' && r != '=' && r != ' ' {
			return false
		}
	}
	return true
}

func isIgnorableFooterLine(ln string) bool {
	t := strings.TrimSpace(ln)
	if t == "" {
		return true
	}
	if statusBarRe.MatchString(t) || tmuxBarRe.MatchString(t) {
		return true
	}
	return false
}

func normalizeScreenLines(s string) []string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	return strings.Split(s, "\n")
}

func oneLineText(s string, limit int) string {
	cleaned := strings.Join(strings.Fields(s), " ")
	runes := []rune(cleaned)
	if len(runes) > limit {
		return string(runes[:limit]) + "..."
	}
	return cleaned
}
