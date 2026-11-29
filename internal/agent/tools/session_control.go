package tools

import (
	"cmp"
	"context"
	_ "embed"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/taigrr/fantasy"

	"github.com/taigrr/crush/internal/session"
	"github.com/taigrr/crush/internal/swarm"
)

// SessionToolName is the tool identifier exposed to the model.
const SessionToolName = "session"

//go:embed session_control.md
var sessionToolDescription string

// SessionControlBackend is what the session tool needs from the
// backend: cluster-wide status, cancel, and listing of sessions.
type SessionControlBackend interface {
	SessionStatus(ctx context.Context, addr string) (SessionStatus, error)
	CancelSession(ctx context.Context, addr string) (SessionStatus, error)
	ListSessions(ctx context.Context, stopReason string, busyOnly bool) ([]SessionListEntry, error)
}

// SessionRunningTool is a tool call executing in a session.
type SessionRunningTool struct {
	Name      string
	StartedAt time.Time
}

// SessionStatus is a session snapshot as reported by its owning node.
type SessionStatus struct {
	SessionID     string
	Address       string
	Title         string
	WorkspaceID   string
	WorkspaceRoot string
	NodeID        string
	NodeName      string
	Busy          bool
	RunningTools  []SessionRunningTool
	QueuedPrompts int
	// PendingPermissions and PendingQuestions count prompts waiting
	// on a human.
	PendingPermissions int
	PendingQuestions   int
	LastActivity       time.Time
	Archived           bool
	StopReason         string
	Canceled           bool
}

// SessionListEntry is one row of the cluster-wide session listing.
type SessionListEntry struct {
	SessionID     string
	Address       string
	Title         string
	WorkspaceRoot string
	NodeName      string
	Attached      bool
	Busy          bool
	LastActivity  time.Time
	StopReason    string
	ReadOnly      bool
}

// SessionParams is the JSON schema exposed to the model.
type SessionParams struct {
	Action     string `json:"action" description:"'status' (one session), 'cancel' (abort its current turn), or 'list' (every session cluster-wide)"`
	Address    string `json:"address,omitempty" description:"With status/cancel: color-animal, color-animal-shorthash, or raw session id. Resolved across the whole cluster."`
	StopReason string `json:"stop_reason,omitempty" description:"With list: only sessions whose last turn ended this way: running, completed, user_canceled, error, or interrupted."`
	BusyOnly   bool   `json:"busy_only,omitempty" description:"With list: only sessions with a turn in flight."`
	Limit      int    `json:"limit,omitempty" description:"With list: max rows (default 50, max 200)."`
}

// NewSessionTool builds the session status/cancel/list tool.
func NewSessionTool(be SessionControlBackend, sessions session.Service) fantasy.AgentTool {
	return fantasy.NewParallelAgentTool(
		SessionToolName,
		sessionToolDescription,
		func(ctx context.Context, params SessionParams, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			return runSessionTool(ctx, be, sessions, params, time.Now())
		},
	)
}

var validStopReasons = []string{"running", "completed", "user_canceled", "error", "interrupted"}

func runSessionTool(ctx context.Context, be SessionControlBackend, sessions session.Service, params SessionParams, now time.Time) (fantasy.ToolResponse, error) {
	action := strings.ToLower(strings.TrimSpace(params.Action))
	address := strings.TrimSpace(params.Address)
	switch action {
	case "list":
		return runSessionList(ctx, be, params, now)
	case "status", "cancel":
	default:
		return fantasy.NewTextErrorResponse(fmt.Sprintf("session: unknown action %q (want status, cancel, or list)", params.Action)), nil
	}
	if address == "" {
		return fantasy.NewTextErrorResponse("session: address is required for " + action), nil
	}
	var (
		st  SessionStatus
		err error
	)
	if action == "cancel" {
		if isOwnSession(ctx, sessions, address) {
			return fantasy.NewTextErrorResponse("session: refusing to cancel your own session"), nil
		}
		st, err = be.CancelSession(ctx, address)
	} else {
		st, err = be.SessionStatus(ctx, address)
	}
	if err != nil {
		if isContextErr(err) {
			return fantasy.ToolResponse{}, err
		}
		return fantasy.NewTextErrorResponse(fmt.Sprintf("session: %s", err)), nil
	}
	var b strings.Builder
	if action == "cancel" {
		if st.Canceled {
			b.WriteString("Canceled the running turn.\n")
		} else {
			b.WriteString("Nothing was running; no turn canceled.\n")
		}
	}
	formatSessionStatus(&b, st, now)
	return fantasy.NewTextResponse(strings.TrimRight(b.String(), "\n")), nil
}

func isOwnSession(ctx context.Context, sessions session.Service, address string) bool {
	id := GetSessionFromContext(ctx)
	if id == "" {
		return false
	}
	ident := swarm.Identity{}
	if sessions != nil {
		if s, err := sessions.Get(ctx, id); err == nil {
			ident = swarm.Identity{Color: s.Color, Animal: s.Animal}
		}
	}
	return isSelfAddress(address, id, ident)
}

func formatSessionStatus(b *strings.Builder, st SessionStatus, now time.Time) {
	fmt.Fprintf(b, "session: %s (%s)\n", cmp.Or(st.Address, st.SessionID), st.SessionID)
	if st.Title != "" {
		fmt.Fprintf(b, "title: %s\n", st.Title)
	}
	fmt.Fprintf(b, "node: %s\n", cmp.Or(st.NodeName, st.NodeID, "local"))
	fmt.Fprintf(b, "workspace: %s\n", cmp.Or(st.WorkspaceRoot, st.WorkspaceID))
	state := "idle"
	switch {
	case st.PendingPermissions+st.PendingQuestions > 0:
		state = "blocked"
	case st.Busy:
		state = "busy"
	}
	fmt.Fprintf(b, "state: %s\n", state)
	for _, t := range st.RunningTools {
		fmt.Fprintf(b, "current tool: %s (running %s)\n", t.Name, formatAge(now.Sub(t.StartedAt)))
	}
	if st.PendingPermissions > 0 {
		fmt.Fprintf(b, "pending permission requests: %d\n", st.PendingPermissions)
	}
	if st.PendingQuestions > 0 {
		fmt.Fprintf(b, "pending questions: %d\n", st.PendingQuestions)
	}
	if st.QueuedPrompts > 0 {
		fmt.Fprintf(b, "queued prompts: %d\n", st.QueuedPrompts)
	}
	if !st.LastActivity.IsZero() {
		fmt.Fprintf(b, "last activity: %s (%s ago)\n", st.LastActivity.UTC().Format(time.RFC3339), formatAge(now.Sub(st.LastActivity)))
	}
	fmt.Fprintf(b, "stop reason: %s\n", cmp.Or(st.StopReason, "none"))
	if st.Archived {
		b.WriteString("archived: true\n")
	}
}

func runSessionList(ctx context.Context, be SessionControlBackend, params SessionParams, now time.Time) (fantasy.ToolResponse, error) {
	reason := strings.ToLower(strings.TrimSpace(params.StopReason))
	if reason != "" && !slices.Contains(validStopReasons, reason) {
		return fantasy.NewTextErrorResponse(fmt.Sprintf("session: unknown stop_reason %q (want one of %s)", params.StopReason, strings.Join(validStopReasons, ", "))), nil
	}
	limit := params.Limit
	if limit <= 0 {
		limit = 50
	}
	limit = min(limit, 200)
	entries, err := be.ListSessions(ctx, reason, params.BusyOnly)
	if err != nil {
		if isContextErr(err) {
			return fantasy.ToolResponse{}, err
		}
		return fantasy.NewTextErrorResponse(fmt.Sprintf("session: %s", err)), nil
	}
	if len(entries) == 0 {
		return fantasy.NewTextResponse("No matching sessions."), nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d matching session(s)", len(entries))
	if len(entries) > limit {
		fmt.Fprintf(&b, ", showing %d", limit)
		entries = entries[:limit]
	}
	b.WriteString(":\n")
	for _, e := range entries {
		state := "idle"
		if e.Busy {
			state = "busy"
		}
		if !e.Attached {
			state = "asleep"
		}
		fmt.Fprintf(&b, "- %s [%s, stop=%s] node=%s ws=%s", cmp.Or(e.Address, e.SessionID), state, cmp.Or(e.StopReason, "none"), cmp.Or(e.NodeName, "local"), e.WorkspaceRoot)
		if !e.LastActivity.IsZero() {
			fmt.Fprintf(&b, " active %s ago", formatAge(now.Sub(e.LastActivity)))
		}
		if e.ReadOnly {
			b.WriteString(" (replica, owner unreachable)")
		}
		if e.Title != "" {
			fmt.Fprintf(&b, " %q", e.Title)
		}
		b.WriteString("\n")
	}
	return fantasy.NewTextResponse(strings.TrimRight(b.String(), "\n")), nil
}

func formatAge(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
	}
	return fmt.Sprintf("%dd", int(d.Hours()/24))
}
