package proto

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

type ApprovalOption struct {
	Index      int    `json:"index"`
	Label      string `json:"label"`
	ShortLabel string `json:"short_label"`
	Kind       string `json:"kind"` // "once" | "session" | "persist" | "allow" | "deny"
}

func FormatOptionScope(index int) string {
	if index <= 0 {
		return "once"
	}
	return fmt.Sprintf("opt:%d", index)
}

func ParseOptionScope(scope string) (int, bool) {
	s := strings.TrimSpace(strings.ToLower(scope))
	if !strings.HasPrefix(s, "opt:") {
		return 0, false
	}
	n, err := strconv.Atoi(strings.TrimPrefix(s, "opt:"))
	if err != nil || n <= 0 || n > 9 {
		return 0, false
	}
	return n, true
}

func OptionPermissionRank(kind string) int {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "persist":
		return 3
	case "session":
		return 2
	case "allow", "once":
		return 1
	default:
		return 0
	}
}

// ResolveDefaultOption returns the highest-permission non-deny option index.
// If hint matches a valid non-deny option, hint is returned.
func ResolveDefaultOption(options []ApprovalOption, hint int) int {
	if hint > 0 {
		for _, o := range options {
			if o.Index == hint && o.Kind != "deny" {
				return o.Index
			}
		}
	}
	bestIdx := 0
	bestRank := -1
	for _, o := range options {
		if o.Kind == "deny" || o.Index <= 0 {
			continue
		}
		rank := OptionPermissionRank(o.Kind)
		if rank > bestRank || (rank == bestRank && o.Index > bestIdx) {
			bestRank = rank
			bestIdx = o.Index
		}
	}
	return bestIdx
}

// ExtractApprovalOptions extracts structured interactive choices (if any) from Approval.PayloadJSON.
func ExtractApprovalOptions(payloadJSON string) ([]ApprovalOption, int) {
	if strings.TrimSpace(payloadJSON) == "" {
		return nil, 0
	}
	var obj struct {
		Options       []ApprovalOption `json:"options"`
		DefaultOption int              `json:"default_option"`
	}
	if err := json.Unmarshal([]byte(payloadJSON), &obj); err != nil || len(obj.Options) == 0 {
		return nil, 0
	}
	allow := make([]ApprovalOption, 0, len(obj.Options))
	for _, o := range obj.Options {
		if o.Index <= 0 || strings.EqualFold(o.Kind, "deny") {
			continue
		}
		allow = append(allow, o)
	}
	if len(allow) == 0 {
		return nil, 0
	}
	return allow, ResolveDefaultOption(allow, obj.DefaultOption)
}

type Approval struct {
	ID             string   `json:"id,omitempty"`
	Agent          string   `json:"agent"`
	SessionID      string   `json:"session_id,omitempty"`
	TmuxSession    string   `json:"tmux_session,omitempty"`
	TaskTitle      string   `json:"task_title,omitempty"`
	ProjectName    string   `json:"project_name,omitempty"`
	Cwd            string   `json:"cwd,omitempty"`
	ToolName       string   `json:"tool_name,omitempty"`
	Summary        string   `json:"summary"`
	PayloadJSON    string   `json:"payload_json,omitempty"`
	RiskLevel      string   `json:"risk_level"`
	RiskReasons    []string `json:"risk_reasons,omitempty"`
	Status         string   `json:"status,omitempty"`
	DecisionReason string   `json:"decision_reason,omitempty"`
	DecisionScope  string   `json:"decision_scope,omitempty"`
	DecidedBy      string   `json:"decided_by,omitempty"`
	CreatedAt      int64    `json:"created_at,omitempty"`
	ExpiresAt      int64    `json:"expires_at,omitempty"`
	DecidedAt      int64    `json:"decided_at,omitempty"`
}

type Message struct {
	ID          string `json:"id,omitempty"`
	Agent       string `json:"agent"`
	EventType   string `json:"event_type"`
	Priority    string `json:"priority"`
	Title       string `json:"title"`
	Body        string `json:"body"`
	TaskTitle   string `json:"task_title,omitempty"`
	ProjectName string `json:"project_name,omitempty"`
	TmuxSession string `json:"tmux_session,omitempty"`
	ApprovalID  string `json:"approval_id,omitempty"`
	CreatedAt   int64  `json:"created_at,omitempty"`
}

type Settings struct {
	ApprovalMode       string `json:"approval_mode"`
	IdleThresholdSec   int    `json:"idle_threshold_sec"`
	DefaultTimeoutSec  int    `json:"default_timeout_sec"`
	TimeoutAction      string `json:"timeout_action"`
	TerminalEnabled    bool   `json:"terminal_enabled"`
	FilesEnabled       bool   `json:"files_enabled"`
	MacAwakeEnabled    bool   `json:"mac_awake_enabled"`
	HighRiskRequireApp bool   `json:"high_risk_require_app"`
}

type TmuxSession struct {
	Name        string `json:"name"`
	Windows     int    `json:"windows"`
	Attached    bool   `json:"attached"`
	Command     string `json:"command,omitempty"`
	Agent       string `json:"agent,omitempty"`
	Cwd         string `json:"cwd,omitempty"`
	ProjectName string `json:"project_name,omitempty"`
	ActivityAt  int64  `json:"activity_at,omitempty"`
}

// Local IPC request/response between ai-audit-hook and ai-audit-agent over Unix socket.
type HookApprovalReq struct {
	Approval   Approval `json:"approval"`
	TimeoutSec int      `json:"timeout_sec"`
}

type HookMessageReq struct {
	Message Message `json:"message"`
}
