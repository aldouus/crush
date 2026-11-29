package backend

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/taigrr/crush/internal/agent"
	"github.com/taigrr/crush/internal/proto"
	"github.com/taigrr/crush/internal/session"
	"github.com/taigrr/crush/internal/swarm"
)

// SessionControlBridge is implemented by cluster bridges that can query
// and cancel sessions on another node.
type SessionControlBridge interface {
	SessionStatus(ctx context.Context, nodeID string, req SessionControlRequest) (SessionStatusInfo, error)
	SessionCancel(ctx context.Context, nodeID string, req SessionControlRequest) (SessionStatusInfo, error)
}

// SessionControlRequest names a session on the node serving it.
// WorkspaceID may be empty when the owning node reported the session in
// a detached workspace.
type SessionControlRequest struct {
	WorkspaceID string `json:"workspace_id,omitempty"`
	SessionID   string `json:"session_id"`
}

// SessionRunningTool is a tool call executing in a session.
type SessionRunningTool struct {
	Name       string `json:"name"`
	ToolCallID string `json:"tool_call_id,omitempty"`
	// StartedAt is unix milliseconds.
	StartedAt int64 `json:"started_at"`
}

// SessionStatusInfo is a point-in-time snapshot of a session for the
// session tool.
type SessionStatusInfo struct {
	SessionID     string                `json:"session_id"`
	Address       string                `json:"address,omitempty"`
	Title         string                `json:"title,omitempty"`
	WorkspaceID   string                `json:"workspace_id,omitempty"`
	WorkspaceRoot string                `json:"workspace_root,omitempty"`
	NodeID        string                `json:"node_id,omitempty"`
	NodeName      string                `json:"node_name,omitempty"`
	Busy          bool                  `json:"busy"`
	RunningTools  []SessionRunningTool  `json:"running_tools,omitempty"`
	QueuedPrompts int                   `json:"queued_prompts"`
	Pending       *proto.PendingPrompts `json:"pending,omitempty"`
	// LastActivity is the session's updated_at (unix seconds).
	LastActivity int64  `json:"last_activity"`
	Archived     bool   `json:"archived"`
	StopReason   string `json:"stop_reason,omitempty"`
	// Canceled is set on a cancel reply when a turn was running.
	Canceled bool `json:"canceled,omitempty"`
}

// SessionStatusByAddress resolves addr cluster-wide (like swarm) and
// reports the session's status from the node that owns it.
func (b *Backend) SessionStatusByAddress(ctx context.Context, addr string) (SessionStatusInfo, error) {
	return b.sessionControl(ctx, addr, false)
}

// CancelSessionByAddress resolves addr cluster-wide and cancels the
// session's current turn (and its queued prompts) on the owning node.
func (b *Backend) CancelSessionByAddress(ctx context.Context, addr string) (SessionStatusInfo, error) {
	return b.sessionControl(ctx, addr, true)
}

func (b *Backend) sessionControl(ctx context.Context, addr string, cancel bool) (SessionStatusInfo, error) {
	target, err := b.LookupSwarmAddress(ctx, addr)
	if err != nil {
		return SessionStatusInfo{}, err
	}
	req := SessionControlRequest{WorkspaceID: target.WorkspaceID, SessionID: target.SessionID}
	if target.NodeID != "" && target.NodeID != b.selfNodeID() {
		cb, ok := b.clusterBridge().(SessionControlBridge)
		if !ok {
			return SessionStatusInfo{}, ErrNoCluster
		}
		var info SessionStatusInfo
		if cancel {
			info, err = cb.SessionCancel(ctx, target.NodeID, req)
		} else {
			info, err = cb.SessionStatus(ctx, target.NodeID, req)
		}
		if err != nil {
			return SessionStatusInfo{}, err
		}
		info.NodeID = target.NodeID
		info.NodeName = b.nodeName(target.NodeID)
		info.Archived = info.Archived || target.Archived
		return info, nil
	}
	info, err := b.HandleSessionControl(ctx, req, cancel)
	if err != nil {
		return SessionStatusInfo{}, err
	}
	info.Archived = info.Archived || target.Archived
	return info, nil
}

// HandleSessionControl serves a status (or, when cancel is set, a
// cancel) request for a session owned by this node.
func (b *Backend) HandleSessionControl(ctx context.Context, req SessionControlRequest, cancel bool) (SessionStatusInfo, error) {
	wsID := req.WorkspaceID
	if wsID == "" {
		res, err := b.lookupSwarmAddress(ctx, req.SessionID, false, true)
		if err != nil {
			return SessionStatusInfo{}, err
		}
		wsID = res.WorkspaceID
	}
	ws, err := b.GetWorkspace(wsID)
	if err != nil {
		return SessionStatusInfo{}, err
	}
	if ws.App == nil || ws.Sessions == nil {
		return SessionStatusInfo{}, ErrAgentNotInitialized
	}
	sess, err := ws.Sessions.Get(ctx, req.SessionID)
	if err != nil {
		return SessionStatusInfo{}, fmt.Errorf("session %s: %w", req.SessionID, err)
	}
	if !b.ownedHere(sess.OwnerNode) {
		return SessionStatusInfo{}, ErrSessionNotOwned
	}
	canceled := false
	if cancel && ws.AgentCoordinator != nil {
		canceled = ws.AgentCoordinator.IsSessionBusy(sess.ID) || ws.AgentCoordinator.QueuedPrompts(sess.ID) > 0
		ws.AgentCoordinator.Cancel(sess.ID)
		if canceled {
			_ = waitIdle(ctx, ws, sess.ID, 3*time.Second)
			if fresh, err := ws.Sessions.Get(ctx, sess.ID); err == nil {
				sess = fresh
			}
		}
	}
	info := b.localSessionStatus(ctx, ws, sess)
	info.Canceled = canceled
	return info, nil
}

type runningToolsLister interface {
	RunningTools(sessionID string) []agent.RunningTool
}

func (b *Backend) localSessionStatus(ctx context.Context, ws *Workspace, sess session.Session) SessionStatusInfo {
	info := SessionStatusInfo{
		SessionID:     sess.ID,
		Title:         sess.Title,
		WorkspaceID:   ws.ID,
		WorkspaceRoot: ws.resolvedPath,
		NodeID:        b.selfNodeID(),
		LastActivity:  sess.UpdatedAt,
		Archived:      sess.ArchivedAt != 0,
		StopReason:    string(sess.StopReason),
	}
	if info.NodeID != "" {
		info.NodeName = b.nodeName(info.NodeID)
	}
	if sess.Color != "" && sess.Animal != "" {
		info.Address = swarm.FormatAddress(swarm.Identity{Color: sess.Color, Animal: sess.Animal}, sess.ID)
	}
	if c := ws.AgentCoordinator; c != nil {
		info.Busy = c.IsSessionBusy(sess.ID)
		info.QueuedPrompts = c.QueuedPrompts(sess.ID)
		if rl, ok := c.(runningToolsLister); ok {
			for _, t := range rl.RunningTools(sess.ID) {
				info.RunningTools = append(info.RunningTools, SessionRunningTool{
					Name:       t.Name,
					ToolCallID: t.ToolCallID,
					StartedAt:  t.StartedAt.UnixMilli(),
				})
			}
		}
	}
	if pending, err := b.PendingPrompts(ctx, ws.ID, sess.ID); err == nil && !pending.IsEmpty() {
		info.Pending = &pending
	}
	return info
}

// SessionListFilter narrows [Backend.ListSessionStatuses].
type SessionListFilter struct {
	// StopReason keeps only sessions whose last turn ended this way.
	StopReason string
	// BusyOnly keeps only sessions with a turn in flight.
	BusyOnly bool
}

// SessionListEntry is one session in a cluster-wide status listing.
type SessionListEntry struct {
	SessionID     string `json:"session_id"`
	Address       string `json:"address,omitempty"`
	Title         string `json:"title,omitempty"`
	WorkspaceID   string `json:"workspace_id,omitempty"`
	WorkspaceRoot string `json:"workspace_root,omitempty"`
	NodeID        string `json:"node_id,omitempty"`
	NodeName      string `json:"node_name,omitempty"`
	Attached      bool   `json:"attached"`
	Busy          bool   `json:"busy"`
	LastActivity  int64  `json:"last_activity"`
	StopReason    string `json:"stop_reason,omitempty"`
	ReadOnly      bool   `json:"read_only,omitempty"`
}

// ListSessionStatuses lists every top-level session on this node and
// every reachable cluster node, newest activity first, without waking
// detached workspaces.
func (b *Backend) ListSessionStatuses(ctx context.Context, f SessionListFilter) ([]SessionListEntry, error) {
	ovs, err := b.ListClusterOverviews(ctx)
	if err != nil {
		return nil, err
	}
	want := strings.TrimSpace(strings.ToLower(f.StopReason))
	var out []SessionListEntry
	seen := make(map[string]struct{})
	for _, ov := range ovs {
		for _, s := range ov.Sessions {
			if want != "" && s.StopReason != want {
				continue
			}
			if f.BusyOnly && !s.IsBusy {
				continue
			}
			key := cmp.Or(s.OwnerNode, ov.NodeID) + "\x00" + s.ID
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			e := SessionListEntry{
				SessionID:     s.ID,
				Title:         s.Title,
				WorkspaceID:   ov.WorkspaceID,
				WorkspaceRoot: ov.Root,
				NodeID:        cmp.Or(s.OwnerNode, ov.NodeID),
				NodeName:      cmp.Or(s.OwnerName, ov.NodeName),
				Attached:      ov.Attached,
				Busy:          s.IsBusy,
				LastActivity:  s.UpdatedAt,
				StopReason:    s.StopReason,
				ReadOnly:      s.ReadOnly,
			}
			if s.Color != "" && s.Animal != "" {
				e.Address = swarm.FormatAddress(swarm.Identity{Color: s.Color, Animal: s.Animal}, s.ID)
			}
			out = append(out, e)
		}
	}
	slices.SortStableFunc(out, func(a, b SessionListEntry) int {
		switch {
		case a.LastActivity > b.LastActivity:
			return -1
		case a.LastActivity < b.LastActivity:
			return 1
		}
		return strings.Compare(a.SessionID, b.SessionID)
	})
	return out, nil
}
