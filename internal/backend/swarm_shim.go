package backend

import (
	"context"
	"log/slog"
	"time"

	"github.com/taigrr/crush/internal/agent/tools"
	"github.com/taigrr/crush/internal/message"
	"github.com/taigrr/crush/internal/permission"
	"github.com/taigrr/crush/internal/proto"
	"github.com/taigrr/crush/internal/schedule"
	"github.com/taigrr/crush/internal/session"
)

// swarmShim adapts [Backend] to the tools.SwarmBackend interface the
// swarm tool consumes. It exists solely to break the circular
// dependency: the tool lives in internal/agent/tools, the backend
// lives in internal/backend, and neither can import the other
// directly.
type swarmShim struct {
	b *Backend
}

func (s *swarmShim) LookupAddress(ctx context.Context, addr string) (tools.SwarmLookupResult, error) {
	r, err := s.b.LookupSwarmAddress(ctx, addr)
	if err != nil {
		return tools.SwarmLookupResult{}, err
	}
	return tools.SwarmLookupResult{
		WorkspaceID:   r.WorkspaceID,
		SessionID:     r.SessionID,
		Color:         r.Color,
		Animal:        r.Animal,
		WorkspaceRoot: r.WorkspaceRoot,
		Sub:           r.Sub,
		NodeID:        r.NodeID,
		Warning:       r.Warning,
	}, nil
}

func (s *swarmShim) Send(ctx context.Context, senderSessionID string, target tools.SwarmLookupResult, part message.SwarmMessage) (string, error) {
	res, err := s.b.SwarmSend(ctx, senderSessionID, SwarmLookupResult{
		WorkspaceID:   target.WorkspaceID,
		SessionID:     target.SessionID,
		Color:         target.Color,
		Animal:        target.Animal,
		WorkspaceRoot: target.WorkspaceRoot,
		Sub:           target.Sub,
		NodeID:        target.NodeID,
	}, proto.SwarmMessage{
		Text:              part.Text,
		Body:              part.Body,
		SenderSessionID:   part.SenderSessionID,
		SenderColor:       part.SenderColor,
		SenderAnimal:      part.SenderAnimal,
		SenderWorkspaceID: part.SenderWorkspaceID,
		BTW:               part.BTW,
	})
	if err != nil {
		return "", err
	}
	return res.Delivery, nil
}

// NotifySession implements tools.JobNotifier: it queues a plain user
// turn on the given session in its own workspace. SendMessage already
// folds the message behind any in-flight run, so a completion notice
// never interrupts the turn that launched the job.
func (s *swarmShim) NotifySession(ctx context.Context, workspaceID, sessionID, text string) error {
	return s.b.SendMessage(workspaceID, proto.AgentMessage{
		SessionID:        sessionID,
		Prompt:           text,
		PermissionPolicy: proto.PermissionPolicy(permission.PolicyFromContext(ctx)),
	})
}

func (s *swarmShim) CreateSessionInWorkspace(ctx context.Context, senderWorkspaceID, workspaceID, title, modelRef string) (session.Session, error) {
	sess, err := s.b.CreateSwarmSession(ctx, workspaceID, title, modelRef)
	if err != nil {
		return sess, err
	}
	s.inheritYolo(ctx, senderWorkspaceID, workspaceID)
	return sess, nil
}

// inheritYolo turns yolo on in a freshly spawned-into workspace when the
// creator's workspace has it on. Failures are logged, not returned: the
// session already exists and the spawn itself succeeded.
func (s *swarmShim) inheritYolo(ctx context.Context, senderWorkspaceID, targetWorkspaceID string) {
	if err := s.b.InheritYolo(ctx, senderWorkspaceID, targetWorkspaceID); err != nil {
		slog.Warn("Failed to inherit yolo on spawned workspace", "workspace_id", targetWorkspaceID, "error", err)
	}
}

func (s *swarmShim) ArchiveSessionInWorkspace(ctx context.Context, workspaceID, sessionID string) error {
	return s.b.ArchiveWorkspaceSession(ctx, workspaceID, sessionID)
}

func (s *swarmShim) ResolveWorkspaceByPath(ctx context.Context, path string) (string, bool, error) {
	return s.b.ResolveWorkspaceByPath(ctx, path)
}

func (s *swarmShim) RenameSession(ctx context.Context, target tools.SwarmLookupResult, title string) error {
	return s.b.RenameWorkspaceSession(ctx, SwarmLookupResult{
		WorkspaceID:   target.WorkspaceID,
		SessionID:     target.SessionID,
		Color:         target.Color,
		Animal:        target.Animal,
		WorkspaceRoot: target.WorkspaceRoot,
		Sub:           target.Sub,
	}, title)
}

func (s *swarmShim) CreateSessionInWorkspaceAtPath(ctx context.Context, senderWorkspaceID, path, title, modelRef string) (string, session.Session, error) {
	wsID, sess, err := s.b.CreateSwarmSessionAtPath(ctx, path, title, modelRef)
	if err != nil {
		return wsID, sess, err
	}
	s.inheritYolo(ctx, senderWorkspaceID, wsID)
	return wsID, sess, nil
}

// SearchAllWorkspaces fans a history query out over every known
// workspace (attached and registry-detached) and returns the merged,
// per-session result mapped into the tool-facing type so the tools
// package needn't import backend/proto.
func (s *swarmShim) SearchAllWorkspaces(ctx context.Context, requestingWorkspaceID, query, scope string, semantic *bool, includeArchived bool, limit int) (tools.CrossWorkspaceResult, error) {
	res, err := s.b.searchAllWorkspaces(ctx, requestingWorkspaceID, proto.SearchHistoryParams{
		Query:           query,
		Scope:           scope,
		Semantic:        semantic,
		Limit:           limit,
		AllWorkspaces:   true,
		ExcludeArchived: !includeArchived,
	})
	if err != nil {
		return tools.CrossWorkspaceResult{}, err
	}
	hits := make([]tools.CrossWorkspaceHit, 0, len(res.Hits))
	for _, h := range res.Hits {
		hits = append(hits, toolCrossHit(h))
	}
	return tools.CrossWorkspaceResult{
		Hits:         hits,
		Total:        res.Total,
		SemanticUsed: res.SemanticUsed,
	}, nil
}

func toolCrossHit(h proto.SessionHit) tools.CrossWorkspaceHit {
	return tools.CrossWorkspaceHit{
		SessionID:     h.SessionID,
		SessionTitle:  h.SessionTitle,
		WorkspaceRoot: h.WorkspaceRoot,
		Match:         h.Match,
		Snippet:       h.Snippet,
		MessageID:     h.MessageID,
		Role:          h.Role,
		CreatedAt:     h.CreatedAt,
	}
}

// SearchClusterHistory implements tools.ClusterHistorySearcher.
func (s *swarmShim) SearchClusterHistory(ctx context.Context, requestingWorkspaceID string, q tools.ClusterHistoryQuery) (tools.ClusterHistoryResult, error) {
	res, err := s.b.SearchClusterHistory(ctx, requestingWorkspaceID, ClusterHistoryParams{
		Query:           q.Query,
		Scope:           q.Scope,
		Semantic:        q.Semantic,
		IncludeArchived: q.IncludeArchived,
		AllWorkspaces:   q.AllWorkspaces,
		Nodes:           q.Nodes,
		Limit:           q.Limit,
		Offset:          q.Offset,
	})
	out := tools.ClusterHistoryResult{
		Total:        res.Total,
		Offset:       res.Offset,
		SemanticUsed: res.SemanticUsed,
		Hits:         make([]tools.ClusterHistoryHit, 0, len(res.Hits)),
		Nodes:        make([]tools.NodeSearchStatus, 0, len(res.Nodes)),
	}
	for _, h := range res.Hits {
		out.Hits = append(out.Hits, tools.ClusterHistoryHit{CrossWorkspaceHit: toolCrossHit(h.SessionHit), NodeID: h.NodeID, NodeName: h.NodeName})
	}
	for _, n := range res.Nodes {
		out.Nodes = append(out.Nodes, tools.NodeSearchStatus{NodeID: n.NodeID, Name: n.Name, Status: n.Status, Error: n.Error, Total: n.Total})
	}
	return out, err
}

// ClusterActive implements tools.ClusterBackend.
func (s *swarmShim) ClusterActive() bool {
	return s.b.ClusterActive()
}

// ClusterNodes implements tools.ClusterBackend.
func (s *swarmShim) ClusterNodes(ctx context.Context) ([]tools.ClusterNode, error) {
	nodes, err := s.b.ClusterNodes(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]tools.ClusterNode, 0, len(nodes))
	for _, n := range nodes {
		cn := tools.ClusterNode{
			NodeID:    n.Member.NodeID,
			Name:      n.Member.Name,
			Version:   n.Member.Version,
			Self:      n.Self,
			Online:    n.Online,
			RTTMillis: n.RTTMillis,
		}
		if st := n.Stats; st != nil {
			cn.Platform = st.Platform
			cn.Hostname = st.Hostname
			cn.CPUPercent = st.CPUPercent
			cn.CPUCores = st.CPUCores
			cn.MemPercent = st.MemPercent
			cn.Sessions = st.Sessions
			cn.FreeScore = st.FreeScore()
			cn.HasStats = true
			for _, j := range st.Jobs {
				cn.Jobs = append(cn.Jobs, tools.ClusterJob{
					SessionID:     j.SessionID,
					Title:         j.Title,
					WorkspaceRoot: j.WorkspaceRoot,
					Color:         j.Color,
					Animal:        j.Animal,
					Blocked:       j.Blocked,
				})
			}
		}
		out = append(out, cn)
	}
	return out, nil
}

// CreateSessionOnNode implements tools.ClusterBackend.
func (s *swarmShim) CreateSessionOnNode(ctx context.Context, senderWorkspaceID, node, path, title, modelRef string) (tools.SwarmLookupResult, error) {
	r, err := s.b.CreateSwarmSessionOnNode(ctx, senderWorkspaceID, node, path, title, modelRef)
	if err != nil {
		return tools.SwarmLookupResult{}, err
	}
	return tools.SwarmLookupResult{
		WorkspaceID:   r.WorkspaceID,
		SessionID:     r.SessionID,
		Color:         r.Color,
		Animal:        r.Animal,
		WorkspaceRoot: r.WorkspaceRoot,
		NodeID:        r.NodeID,
		Warning:       r.Warning,
	}, nil
}

func (s *swarmShim) CreateLoopSchedule(ctx context.Context, workspaceID string, spec schedule.LoopSpec) (schedule.Job, error) {
	return s.b.CreateLoopSchedule(ctx, workspaceID, spec)
}

func (s *swarmShim) CreateCronSchedule(ctx context.Context, workspaceID string, spec schedule.CronSpec) (schedule.Job, error) {
	return s.b.CreateCronSchedule(ctx, workspaceID, spec)
}

func (s *swarmShim) ListSchedules(sessionID string) ([]schedule.Job, error) {
	return s.b.ListSchedules(sessionID)
}

func (s *swarmShim) DeleteSchedule(id, ownerSessionID string) error {
	return s.b.DeleteSchedule(id, ownerSessionID)
}

// SessionStatus implements tools.SessionControlBackend.
func (s *swarmShim) SessionStatus(ctx context.Context, addr string) (tools.SessionStatus, error) {
	info, err := s.b.SessionStatusByAddress(ctx, addr)
	return toToolSessionStatus(info), err
}

// CancelSession implements tools.SessionControlBackend.
func (s *swarmShim) CancelSession(ctx context.Context, addr string) (tools.SessionStatus, error) {
	info, err := s.b.CancelSessionByAddress(ctx, addr)
	return toToolSessionStatus(info), err
}

// ListSessions implements tools.SessionControlBackend.
func (s *swarmShim) ListSessions(ctx context.Context, stopReason string, busyOnly bool) ([]tools.SessionListEntry, error) {
	entries, err := s.b.ListSessionStatuses(ctx, SessionListFilter{StopReason: stopReason, BusyOnly: busyOnly})
	if err != nil {
		return nil, err
	}
	out := make([]tools.SessionListEntry, 0, len(entries))
	for _, e := range entries {
		out = append(out, tools.SessionListEntry{
			SessionID:     e.SessionID,
			Address:       e.Address,
			Title:         e.Title,
			WorkspaceRoot: e.WorkspaceRoot,
			NodeName:      e.NodeName,
			Attached:      e.Attached,
			Busy:          e.Busy,
			LastActivity:  unixTime(e.LastActivity),
			StopReason:    e.StopReason,
			ReadOnly:      e.ReadOnly,
		})
	}
	return out, nil
}

func toToolSessionStatus(info SessionStatusInfo) tools.SessionStatus {
	st := tools.SessionStatus{
		SessionID:     info.SessionID,
		Address:       info.Address,
		Title:         info.Title,
		WorkspaceID:   info.WorkspaceID,
		WorkspaceRoot: info.WorkspaceRoot,
		NodeID:        info.NodeID,
		NodeName:      info.NodeName,
		Busy:          info.Busy,
		QueuedPrompts: info.QueuedPrompts,
		LastActivity:  unixTime(info.LastActivity),
		Archived:      info.Archived,
		StopReason:    info.StopReason,
		Canceled:      info.Canceled,
	}
	for _, t := range info.RunningTools {
		st.RunningTools = append(st.RunningTools, tools.SessionRunningTool{Name: t.Name, StartedAt: time.UnixMilli(t.StartedAt)})
	}
	if p := info.Pending; p != nil {
		st.PendingPermissions = len(p.Permissions)
		st.PendingQuestions = len(p.Questions)
	}
	return st
}

// unixTime converts a unix-seconds timestamp, treating 0 as unset.
func unixTime(sec int64) time.Time {
	if sec == 0 {
		return time.Time{}
	}
	return time.Unix(sec, 0)
}
