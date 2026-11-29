package workspace

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/google/uuid"
	"github.com/taigrr/crush/internal/agent/notify"
	"github.com/taigrr/crush/internal/agent/tools/mcp"
	"github.com/taigrr/crush/internal/checkpoint"
	"github.com/taigrr/crush/internal/client"
	"github.com/taigrr/crush/internal/config"
	"github.com/taigrr/crush/internal/fork"
	"github.com/taigrr/crush/internal/history"
	"github.com/taigrr/crush/internal/log"
	"github.com/taigrr/crush/internal/message"
	"github.com/taigrr/crush/internal/oauth"
	"github.com/taigrr/crush/internal/permission"
	"github.com/taigrr/crush/internal/proto"
	"github.com/taigrr/crush/internal/pubsub"
	"github.com/taigrr/crush/internal/question"
	"github.com/taigrr/crush/internal/schedule"
	"github.com/taigrr/crush/internal/session"
	"github.com/taigrr/crush/internal/sessionimport"
	"github.com/taigrr/crush/internal/shell"
	"github.com/taigrr/crush/internal/skills"
	"github.com/taigrr/crush/internal/worktree"
)

// ClientWorkspace implements the Workspace interface by delegating all
// operations to a remote server via the client SDK. It caches the
// proto.Workspace returned at creation time and refreshes it after
// config-mutating operations.
// worktreeCacheTTL is how long a cached worktree path remains valid.
// The cache is also invalidated on any worktree mutation.
const worktreeCacheTTL = 1 * time.Minute

type ClientWorkspace struct {
	// home is the client for the server this TUI attached to. target is
	// the client actually used for workspace operations: home itself, or
	// home routed to another cluster node (see SwitchWorkspace with a
	// node-qualified root).
	home   *client.Client
	target atomic.Pointer[client.Client]
	// nodeNames caches cluster node display names (id -> name) learned
	// from overviews.
	nodeNames sync.Map

	// state caches hot, render-path state (see state_cache.go).
	state workspaceState
	// worktreeRefresh dedupes background worktree refreshes by session.
	worktreeRefresh sync.Map

	mu              sync.RWMutex
	ws              proto.Workspace
	activeSessionID string

	// branchMu guards branches, the per-directory git branch cache
	// served by GitBranchForDir.
	branchMu sync.Mutex
	branches map[string]*gitBranchEntry

	// Subscription state for runtime workspace switching. program is the
	// bubbletea program events are forwarded to; subCancel cancels the
	// current event stream; switchRequested tells the subscribe loop the
	// stream closed because of a switch (reconnect) rather than an
	// unexpected drop.
	subMu           sync.Mutex
	program         *tea.Program
	subCancel       context.CancelFunc
	switchRequested bool
	connState       ConnectionState

	// stopped is closed by Shutdown to stop the reconnect loop from
	// sleeping through further backoff delays once the workspace is
	// being torn down.
	stopped  chan struct{}
	stopOnce sync.Once

	// reconnectNow is pulsed (non-blocking send) by SwitchWorkspace to
	// abort an in-progress backoff sleep so the loop reconnects to the
	// now-updated workspace immediately, rather than waiting out a
	// stale backoff timer (up to reconnectMaxDelay) left over from a
	// dropped connection. Buffered so a pulse sent while the loop is
	// not sleeping is not lost; drained at the top of each iteration
	// so it only affects the sleep that follows the switch.
	reconnectNow chan struct{}

	// subscribeEventsFn is normally client.SubscribeEvents; overridable
	// in tests to simulate connection drops without a real server.
	subscribeEventsFn func(ctx context.Context, id string) (<-chan any, error)

	// subscribeGlobalEventsFn is normally client.SubscribeGlobalEvents;
	// overridable in tests. It feeds the observe-only global attention
	// stream. globalSubCancel cancels the in-flight global stream on
	// shutdown.
	subscribeGlobalEventsFn func(ctx context.Context) (<-chan any, error)
	globalSubCancel         context.CancelFunc

	// reconnectDelayOverride, when non-zero, replaces reconnectBaseDelay
	// for the reconnect backoff. Used by tests to avoid multi-second
	// sleeps.
	reconnectDelayOverride time.Duration

	// backoffObserver, when non-nil, is called with each delay passed
	// to waitBackoff. Test-only hook for asserting the backoff
	// progression (e.g. that a switch resets it to the base delay).
	backoffObserver func(time.Duration)

	// worktrees caches each session's active worktree (nil meaning
	// "checked, none") so WorkingDir and the header/sidebar, which ask on
	// every render, do not make an HTTP round-trip each time. It is keyed
	// by session because render paths ask about sessions other than the
	// active one (e.g. a previewed session). Guarded by mu.
	worktrees map[string]worktreeCacheEntry
	// worktreesEnabled caches WorktreesEnabled; guarded by mu and
	// cleared with the worktree cache.
	worktreesEnabled   bool
	worktreesEnabledAt time.Time
}

// NewClientWorkspace creates a new ClientWorkspace that proxies all
// operations through the given client SDK. The ws parameter is the
// proto.Workspace snapshot returned by the server at creation time.
func NewClientWorkspace(c *client.Client, ws proto.Workspace) *ClientWorkspace {
	if ws.Config != nil {
		ws.Config.SetupAgents()
	}
	w := &ClientWorkspace{
		home:         c,
		ws:           ws,
		stopped:      make(chan struct{}),
		reconnectNow: make(chan struct{}, 1),
	}
	w.target.Store(c)
	w.subscribeEventsFn = func(ctx context.Context, id string) (<-chan any, error) {
		return w.c().SubscribeEvents(ctx, id)
	}
	// The home server already merges attention from every cluster node.
	w.subscribeGlobalEventsFn = c.SubscribeGlobalEvents
	return w
}

// refreshWorkspace re-fetches the workspace from the server, updating
// the cached snapshot. Called after config-mutating operations.
func (w *ClientWorkspace) refreshWorkspace() {
	updated, err := w.c().GetWorkspace(context.Background(), w.workspaceID())
	if err != nil {
		slog.Error("Failed to refresh workspace", "error", err)
		return
	}
	if updated.Config != nil {
		updated.Config.SetupAgents()
	}
	w.mu.Lock()
	w.ws = *updated
	w.mu.Unlock()
}

// cached returns a snapshot of the cached workspace.
func (w *ClientWorkspace) cached() proto.Workspace {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.ws
}

// workspaceID returns the cached workspace ID.
func (w *ClientWorkspace) workspaceID() string {
	return w.cached().ID
}

// -- Sessions --

func (w *ClientWorkspace) CreateSession(ctx context.Context, title string) (session.Session, error) {
	sess, err := w.c().CreateSession(ctx, w.workspaceID(), title)
	if err != nil {
		return session.Session{}, err
	}
	return protoToSession(*sess), nil
}

func (w *ClientWorkspace) GetSession(ctx context.Context, sessionID string) (session.Session, error) {
	sess, err := w.c().GetSession(ctx, w.workspaceID(), sessionID)
	if err != nil {
		return session.Session{}, err
	}
	return protoToSession(*sess), nil
}

func (w *ClientWorkspace) ListSessions(ctx context.Context) ([]session.Session, error) {
	protoSessions, err := w.c().ListSessions(ctx, w.workspaceID())
	if err != nil {
		return nil, err
	}
	sessions := make([]session.Session, len(protoSessions))
	for i, s := range protoSessions {
		sessions[i] = protoToSession(s)
	}
	return sessions, nil
}

func (w *ClientWorkspace) ListSessionImportSources(ctx context.Context) ([]sessionimport.SourceInfo, error) {
	return w.c().ListSessionImportSources(ctx)
}

func (w *ClientWorkspace) DiscoverSessionImports(ctx context.Context, source sessionimport.Source) ([]sessionimport.Candidate, error) {
	return w.c().DiscoverSessionImports(ctx, string(source))
}

func (w *ClientWorkspace) ImportSessions(ctx context.Context, paths []string, from sessionimport.Source) ([]sessionimport.Result, error) {
	return w.c().ImportSessions(ctx, w.workspaceID(), paths, string(from))
}

func (w *ClientWorkspace) SaveSession(ctx context.Context, sess session.Session) (session.Session, error) {
	saved, err := w.c().SaveSession(ctx, w.workspaceID(), sessionToProto(sess))
	if err != nil {
		return session.Session{}, err
	}
	return protoToSession(*saved), nil
}

func (w *ClientWorkspace) DeleteSession(ctx context.Context, sessionID string) error {
	return w.c().DeleteSession(ctx, w.workspaceID(), sessionID)
}

func (w *ClientWorkspace) ArchiveSession(ctx context.Context, sessionID string) error {
	return w.c().ArchiveSession(ctx, w.workspaceID(), "", sessionID)
}

// ArchiveSessionInWorkspace archives a session in an explicit workspace,
// which may be a workspace other than the one this client is attached to
// (including a detached, registry-known workspace routed by root). When
// workspaceID is empty the server resolves the workspace from root.
func (w *ClientWorkspace) ArchiveSessionInWorkspace(ctx context.Context, workspaceID, root, sessionID string) error {
	_, c, plain := w.resolveRoot(root)
	return c.ArchiveSession(ctx, workspaceID, plain, sessionID)
}

func (w *ClientWorkspace) UnarchiveSession(ctx context.Context, sessionID string) error {
	return w.c().UnarchiveSession(ctx, w.workspaceID(), "", sessionID)
}

func (w *ClientWorkspace) MarkSessionSeen(ctx context.Context, sessionID string) error {
	return w.c().MarkSessionSeen(ctx, w.workspaceID(), "", sessionID)
}

// MarkSessionSeenInWorkspace marks a session read in an explicit workspace,
// which may differ from the attached one (including a detached workspace
// routed by root). When workspaceID is empty the server resolves the
// workspace from root.
func (w *ClientWorkspace) MarkSessionSeenInWorkspace(ctx context.Context, workspaceID, root, sessionID string) error {
	_, c, plain := w.resolveRoot(root)
	return c.MarkSessionSeen(ctx, workspaceID, plain, sessionID)
}

// SetSessionFavoriteInWorkspace pins or unpins a session in an explicit
// workspace, which may differ from the attached one (including a detached
// workspace routed by root). When workspaceID is empty the server resolves
// the workspace from root.
func (w *ClientWorkspace) SetSessionFavoriteInWorkspace(ctx context.Context, workspaceID, root, sessionID string, favorite bool) error {
	_, c, plain := w.resolveRoot(root)
	return c.SetSessionFavorite(ctx, workspaceID, plain, sessionID, favorite)
}

func (w *ClientWorkspace) ListArchivedSessions(ctx context.Context) ([]session.Session, error) {
	protoSessions, err := w.c().ListArchivedSessions(ctx, w.workspaceID(), "")
	if err != nil {
		return nil, err
	}
	sessions := make([]session.Session, len(protoSessions))
	for i, s := range protoSessions {
		sessions[i] = protoToSession(s)
	}
	return sessions, nil
}

func (w *ClientWorkspace) CreateAgentToolSessionID(messageID, toolCallID string) string {
	return fmt.Sprintf("%s$$%s", messageID, toolCallID)
}

func (w *ClientWorkspace) ParseAgentToolSessionID(sessionID string) (string, string, bool) {
	parts := strings.Split(sessionID, "$$")
	if len(parts) != 2 {
		return "", "", false
	}
	return parts[0], parts[1], true
}

// SetCurrentSession reports the session this client is currently
// viewing to the server. Empty sessionID clears the entry. Errors
// are propagated to the caller; the TUI logs and ignores them since
// the presence record is a hint, not correctness-critical state.
func (w *ClientWorkspace) SetCurrentSession(ctx context.Context, sessionID string) error {
	return w.c().SetCurrentSession(ctx, w.workspaceID(), sessionID)
}

// -- Messages --

func (w *ClientWorkspace) ListMessages(ctx context.Context, sessionID string) ([]message.Message, error) {
	msgs, err := w.c().ListMessages(ctx, w.workspaceID(), sessionID)
	if err != nil {
		return nil, err
	}
	return protoToMessages(msgs), nil
}

func (w *ClientWorkspace) ListUserMessages(ctx context.Context, sessionID string) ([]message.Message, error) {
	msgs, err := w.c().ListUserMessages(ctx, w.workspaceID(), sessionID)
	if err != nil {
		return nil, err
	}
	return protoToMessages(msgs), nil
}

func (w *ClientWorkspace) ListAllUserMessages(ctx context.Context) ([]message.Message, error) {
	msgs, err := w.c().ListAllUserMessages(ctx, w.workspaceID())
	if err != nil {
		return nil, err
	}
	return protoToMessages(msgs), nil
}

// PeekMessages returns a session's messages from the workspace rooted at
// root — attached or registry-detached, this client's own workspace or a
// foreign one — without switching this client's workspace.
func (w *ClientWorkspace) PeekMessages(ctx context.Context, root, sessionID string) ([]message.Message, error) {
	_, c, plain := w.resolveRoot(root)
	msgs, err := c.PeekMessages(ctx, plain, sessionID)
	if err != nil {
		return nil, err
	}
	return protoToMessages(msgs), nil
}

// PeekSessionInfo returns a session's metadata and history files from the
// workspace rooted at root — attached or registry-detached, this client's
// own workspace or a foreign one — without switching this client's
// workspace. Backs the session sidebar's live preview of the right
// info-sidebar.
func (w *ClientWorkspace) PeekSessionInfo(ctx context.Context, root, sessionID string) (session.Session, []history.File, error) {
	_, c, plain := w.resolveRoot(root)
	res, err := c.PeekSessionInfo(ctx, plain, sessionID)
	if err != nil {
		return session.Session{}, nil, err
	}
	return protoToSession(res.Session), protoToFiles(res.Files), nil
}

// EmbedPendingCount reports how many past messages a backfill would embed.
func (w *ClientWorkspace) EmbedPendingCount(ctx context.Context) (int, error) {
	return w.c().EmbeddingsPending(ctx, w.workspaceID())
}

// EmbedBackfill embeds past messages lacking a vector under the active
// embedding model, returning the count embedded.
func (w *ClientWorkspace) EmbedBackfill(ctx context.Context) (int, error) {
	return w.c().BackfillEmbeddings(ctx, w.workspaceID())
}

// EmbedStatus reports the embedding index state for progress display.
func (w *ClientWorkspace) EmbedStatus(ctx context.Context) (proto.EmbeddingStatus, error) {
	return w.c().EmbeddingStatus(ctx, w.workspaceID())
}

// SearchHistory runs hybrid history search over this workspace and
// returns per-session hits.
func (w *ClientWorkspace) SearchHistory(ctx context.Context, params proto.SearchHistoryParams) (proto.SearchHistoryResult, error) {
	return w.c().SearchHistory(ctx, w.workspaceID(), params)
}

// -- Agent --

func (w *ClientWorkspace) AgentRun(ctx context.Context, sessionID, prompt string, attachments ...message.Attachment) error {
	defer w.state.cache.invalidate()
	// A non-empty RunID ensures the queued message is kept for its
	// own dedicated turn by drainQueueForStep rather than being
	// folded silently into the current streaming step. The TUI
	// does not consume notify.RunComplete for completion detection
	// (it observes message events directly), so the RunComplete
	// event that fires is harmlessly ignored.
	return w.c().SendMessage(ctx, w.workspaceID(), sessionID, uuid.New().String(), prompt, attachments...)
}

// AgentRunBTW sends a "by the way" aside message that is folded into the
// current streaming step at the earliest opportunity rather than queued for
// its own dedicated turn. The empty RunID is intentional: drainQueueForStep
// folds no-RunID messages into the active step context so the model sees
// the message at the next step boundary without waiting for the turn to
// finish.
func (w *ClientWorkspace) AgentRunBTW(ctx context.Context, sessionID, prompt string) error {
	return w.c().SendMessage(ctx, w.workspaceID(), sessionID, "", "[btw] "+prompt)
}

func (w *ClientWorkspace) AgentRunShellCommand(ctx context.Context, sessionID, command string) (proto.ShellCommandResponse, error) {
	return w.c().RunShellCommand(ctx, w.workspaceID(), sessionID, command)
}

func (w *ClientWorkspace) AgentCancel(sessionID string) {
	defer w.state.cache.invalidate()
	_ = w.c().CancelAgentSession(context.Background(), w.workspaceID(), sessionID)
}

func (w *ClientWorkspace) AgentCancelAll() {
	_ = w.c().CancelAgent(context.Background(), w.workspaceID())
}

func (w *ClientWorkspace) AgentIsBusy() bool {
	info, ok := w.agentInfo()
	return ok && info.IsBusy
}

// agentInfo returns the cached agent info (see stateCache).
func (w *ClientWorkspace) agentInfo() (proto.AgentInfo, bool) {
	v, ok := w.cachedState("agent", func() (any, error) {
		info, err := w.c().GetAgentInfo(context.Background(), w.workspaceID())
		if err != nil {
			return nil, err
		}
		return *info, nil
	})
	if !ok {
		return proto.AgentInfo{}, false
	}
	return v.(proto.AgentInfo), true
}

func (w *ClientWorkspace) AgentIsSessionBusy(sessionID string) bool {
	v, ok := w.cachedState("busy:"+sessionID, func() (any, error) {
		info, err := w.c().GetAgentSessionInfo(context.Background(), w.workspaceID(), sessionID)
		if err != nil {
			return nil, err
		}
		return info.IsBusy, nil
	})
	return ok && v.(bool)
}

func (w *ClientWorkspace) AgentModel() AgentModel {
	info, ok := w.agentInfo()
	if !ok {
		return AgentModel{}
	}
	return AgentModel{
		CatwalkCfg: info.Model,
		ModelCfg:   info.ModelCfg,
	}
}

func (w *ClientWorkspace) AgentIsReady() bool {
	info, ok := w.agentInfo()
	return ok && info.IsReady
}

func (w *ClientWorkspace) AgentReadiness(ctx context.Context) (bool, error) {
	info, err := w.c().GetAgentInfo(ctx, w.workspaceID())
	if err != nil {
		return false, err
	}
	return info.IsReady, nil
}

func (w *ClientWorkspace) AgentQueuedPrompts(sessionID string) int {
	v, ok := w.cachedState("queued:"+sessionID, func() (any, error) {
		return w.c().GetAgentSessionQueuedPrompts(context.Background(), w.workspaceID(), sessionID)
	})
	if !ok {
		return 0
	}
	return v.(int)
}

func (w *ClientWorkspace) AgentQueuedPromptsList(sessionID string) []string {
	prompts, err := w.c().GetAgentSessionQueuedPromptsList(context.Background(), w.workspaceID(), sessionID)
	if err != nil {
		return nil
	}
	return prompts
}

func (w *ClientWorkspace) AgentPromoteNextQueuedToBTW(ctx context.Context, sessionID string) (bool, error) {
	return w.c().PromoteNextQueuedToBTW(ctx, w.workspaceID(), sessionID)
}

func (w *ClientWorkspace) AgentCancelToolCalls(ctx context.Context, sessionID string) (int, error) {
	return w.c().CancelToolCalls(ctx, w.workspaceID(), sessionID)
}

func (w *ClientWorkspace) AgentClearQueue(sessionID string) {
	_ = w.c().ClearAgentSessionQueuedPrompts(context.Background(), w.workspaceID(), sessionID)
}

func (w *ClientWorkspace) AgentSetGoal(sessionID, condition string) error {
	return w.c().SetAgentSessionGoal(context.Background(), w.workspaceID(), sessionID, condition)
}

func (w *ClientWorkspace) AgentSetWorkingDir(sessionID, dir string) error {
	return w.c().SetAgentSessionWorkingDir(context.Background(), w.workspaceID(), sessionID, dir)
}

func (w *ClientWorkspace) AgentClearGoal(sessionID string) error {
	return w.c().ClearAgentSessionGoal(context.Background(), w.workspaceID(), sessionID)
}

func (w *ClientWorkspace) AgentGoalStatus(sessionID string) (proto.GoalStatus, error) {
	return w.c().GetAgentSessionGoal(context.Background(), w.workspaceID(), sessionID)
}

func (w *ClientWorkspace) AgentSummarize(ctx context.Context, sessionID string) error {
	return w.c().AgentSummarizeSession(ctx, w.workspaceID(), sessionID)
}

func (w *ClientWorkspace) AgentGenerateTitle(ctx context.Context, sessionID string) error {
	return w.c().AgentGenerateTitle(ctx, w.workspaceID(), sessionID)
}

func (w *ClientWorkspace) UpdateAgentModel(ctx context.Context) error {
	defer w.state.cache.invalidate()
	return w.c().UpdateAgent(ctx, w.workspaceID())
}

func (w *ClientWorkspace) InitCoderAgent(ctx context.Context) error {
	defer w.state.cache.invalidate()
	return w.c().InitiateAgentProcessing(ctx, w.workspaceID())
}

func (w *ClientWorkspace) ServerVersion(ctx context.Context) (proto.VersionInfo, error) {
	vi, err := w.c().VersionInfo(ctx)
	if err != nil {
		return proto.VersionInfo{}, err
	}
	return *vi, nil
}

func (w *ClientWorkspace) GetDefaultSmallModel(providerID string) config.SelectedModel {
	model, err := w.c().GetDefaultSmallModel(context.Background(), w.workspaceID(), providerID)
	if err != nil {
		return config.SelectedModel{}
	}
	return *model
}

// -- Permissions --

func (w *ClientWorkspace) PermissionGrant(perm permission.PermissionRequest) bool {
	resolved, _ := w.c().GrantPermission(context.Background(), w.workspaceID(), proto.PermissionGrant{
		Permission: proto.PermissionRequest{
			ID:          perm.ID,
			SessionID:   perm.SessionID,
			ToolCallID:  perm.ToolCallID,
			ToolName:    perm.ToolName,
			Description: perm.Description,
			Action:      perm.Action,
			Path:        perm.Path,
			Params:      perm.Params,
		},
		Action: proto.PermissionAllow,
	})
	return resolved
}

func (w *ClientWorkspace) PermissionGrantPersistent(perm permission.PermissionRequest) bool {
	resolved, _ := w.c().GrantPermission(context.Background(), w.workspaceID(), proto.PermissionGrant{
		Permission: proto.PermissionRequest{
			ID:          perm.ID,
			SessionID:   perm.SessionID,
			ToolCallID:  perm.ToolCallID,
			ToolName:    perm.ToolName,
			Description: perm.Description,
			Action:      perm.Action,
			Path:        perm.Path,
			Params:      perm.Params,
		},
		Action: proto.PermissionAllowForSession,
	})
	return resolved
}

func (w *ClientWorkspace) PermissionDeny(perm permission.PermissionRequest) bool {
	resolved, _ := w.c().GrantPermission(context.Background(), w.workspaceID(), proto.PermissionGrant{
		Permission: proto.PermissionRequest{
			ID:          perm.ID,
			SessionID:   perm.SessionID,
			ToolCallID:  perm.ToolCallID,
			ToolName:    perm.ToolName,
			Description: perm.Description,
			Action:      perm.Action,
			Path:        perm.Path,
			Params:      perm.Params,
		},
		Action: proto.PermissionDeny,
	})
	return resolved
}

// -- Questions --

func (w *ClientWorkspace) QuestionAnswer(ans question.Answer) bool {
	resolved, _ := w.c().AnswerQuestion(context.Background(), w.workspaceID(), proto.QuestionAnswer{
		ID:         ans.ID,
		SessionID:  ans.SessionID,
		ToolCallID: ans.ToolCallID,
		Selected:   ans.Selected,
		Cancelled:  ans.Cancelled,
	})
	return resolved
}

func (w *ClientWorkspace) PermissionSkipRequests() bool {
	v, ok := w.cachedState("skip", func() (any, error) {
		return w.c().GetPermissionsSkipRequests(context.Background(), w.workspaceID())
	})
	return ok && v.(bool)
}

func (w *ClientWorkspace) PermissionSetSkipRequests(skip bool) {
	if err := w.c().SetPermissionsSkipRequests(context.Background(), w.workspaceID(), skip); err == nil {
		w.setCachedState("skip", skip)
	}
}

func (w *ClientWorkspace) PermissionSysadminMode() bool {
	v, ok := w.cachedState("sysadmin", func() (any, error) {
		return w.c().GetPermissionsSysadminMode(context.Background(), w.workspaceID())
	})
	return ok && v.(bool)
}

func (w *ClientWorkspace) PermissionSetSysadminMode(enabled bool) {
	if err := w.c().SetPermissionsSysadminMode(context.Background(), w.workspaceID(), enabled); err == nil {
		w.setCachedState("sysadmin", enabled)
	}
}

// -- FileTracker --

func (w *ClientWorkspace) FileTrackerRecordRead(ctx context.Context, sessionID, path string) {
	_ = w.c().FileTrackerRecordRead(ctx, w.workspaceID(), sessionID, path)
}

func (w *ClientWorkspace) FileTrackerLastReadTime(ctx context.Context, sessionID, path string) time.Time {
	t, err := w.c().FileTrackerLastReadTime(ctx, w.workspaceID(), sessionID, path)
	if err != nil {
		return time.Time{}
	}
	return t
}

func (w *ClientWorkspace) FileTrackerListReadFiles(ctx context.Context, sessionID string) ([]string, error) {
	return w.c().FileTrackerListReadFiles(ctx, w.workspaceID(), sessionID)
}

// -- History --

func (w *ClientWorkspace) ListSessionHistory(ctx context.Context, sessionID string) ([]history.File, error) {
	files, err := w.c().ListSessionHistoryFiles(ctx, w.workspaceID(), sessionID)
	if err != nil {
		return nil, err
	}
	return protoToFiles(files), nil
}

// -- LSP --

func (w *ClientWorkspace) LSPStart(ctx context.Context, path string) {
	_ = w.c().LSPStart(ctx, w.workspaceID(), path)
}

func (w *ClientWorkspace) LSPStopAll(ctx context.Context) {
	_ = w.c().LSPStopAll(ctx, w.workspaceID())
}

func (w *ClientWorkspace) LSPGetStates() map[string]LSPClientInfo {
	states, err := w.c().GetLSPs(context.Background(), w.workspaceID())
	if err != nil {
		return nil
	}
	result := make(map[string]LSPClientInfo, len(states))
	for k, v := range states {
		result[k] = LSPClientInfo{
			Name:            v.Name,
			State:           v.State,
			Error:           v.Error,
			DiagnosticCount: v.DiagnosticCount,
			Diagnostics:     v.Diagnostics,
			ConnectedAt:     v.ConnectedAt,
		}
	}
	return result
}

func (w *ClientWorkspace) SkillsGetStates() []*skills.SkillState {
	states, err := w.c().SkillsGetStates(context.Background(), w.workspaceID())
	if err != nil {
		return nil
	}
	result := make([]*skills.SkillState, len(states))
	for i, s := range states {
		result[i] = &skills.SkillState{
			Name:  s.Name,
			Path:  s.Path,
			State: skills.DiscoveryState(s.State),
			Err:   s.Error,
		}
	}
	return result
}

// -- Config (read-only) --

func (w *ClientWorkspace) Config() *config.Config {
	return w.cached().Config
}

func (w *ClientWorkspace) WorkingDir() string {
	// If there's an active session with an active worktree, use the worktree path.
	w.mu.RLock()
	sessionID := w.activeSessionID
	w.mu.RUnlock()

	if sessionID == "" {
		return w.EffectiveWorkingDir()
	}
	wt, err := w.GetActiveWorktree(context.Background(), sessionID)
	if err != nil || wt == nil {
		return w.EffectiveWorkingDir()
	}
	return wt.Path
}

type worktreeCacheEntry struct {
	worktree *worktree.Worktree
	at       time.Time
}

// BaseDir returns the project base directory (not worktree-aware).
func (w *ClientWorkspace) BaseDir() string {
	return w.cached().Path
}

// EffectiveWorkingDir returns the cwd the user launched Crush from. For
// user-created linked worktrees this differs from BaseDir() (the project
// root hosting .crush/). Falls back to BaseDir() when not set.
func (w *ClientWorkspace) EffectiveWorkingDir() string {
	if wd := w.cached().WorkingDir; wd != "" {
		return wd
	}
	return w.cached().Path
}

// GitBranch returns the current git branch name, or empty if not in a git repo.
// Fetches live from git using WorkingDir (which is worktree-aware).
// invalidateWorktreeCache clears the cached active worktree so the next
// WorkingDir() call fetches fresh data from the server.
func (w *ClientWorkspace) invalidateWorktreeCache() {
	w.mu.Lock()
	w.worktrees = nil
	w.worktreesEnabledAt = time.Time{}
	w.mu.Unlock()
}

// GitBranch synchronously reads the current branch of the working
// directory. It runs git, so it is for one-shot callers (e.g. choosing a
// dialog's default), not render paths; those use GitBranchForDir.
func (w *ClientWorkspace) GitBranch() string {
	return readGitBranch(w.WorkingDir())
}

// GitBranchForDir returns the current git branch for the given directory,
// or empty when dir is blank or not inside a git repository. Display code
// uses this to show the branch of an attached session's own working
// directory, which may differ from this client's launch cwd.
//
// The header and sidebar call this on every render, so it never runs git
// on the caller's goroutine: it returns the last known branch and, when
// that is missing or older than gitBranchTTL, starts one background
// refresh per directory. A changed result is announced to the program
// with GitBranchChangedMsg so the UI repaints.
func (w *ClientWorkspace) GitBranchForDir(dir string) string {
	if dir == "" {
		return ""
	}
	w.branchMu.Lock()
	defer w.branchMu.Unlock()
	if w.branches == nil {
		w.branches = make(map[string]*gitBranchEntry)
	}
	entry, ok := w.branches[dir]
	if !ok {
		entry = &gitBranchEntry{}
		w.branches[dir] = entry
	}
	if !entry.refreshing && time.Since(entry.at) > gitBranchTTL {
		entry.refreshing = true
		go w.refreshGitBranch(dir, entry)
	}
	return entry.branch
}

// gitBranchTTL is how long a cached branch is served before a background
// refresh is started.
const gitBranchTTL = 3 * time.Second

// gitBranchTimeout bounds a single git invocation.
const gitBranchTimeout = 2 * time.Second

// GitBranchChangedMsg is sent to the program when a background refresh
// finds a different branch, so views showing it repaint.
type GitBranchChangedMsg struct{}

type gitBranchEntry struct {
	branch     string
	at         time.Time
	refreshing bool
}

func (w *ClientWorkspace) refreshGitBranch(dir string, entry *gitBranchEntry) {
	branch := readGitBranch(dir)

	w.branchMu.Lock()
	changed := entry.branch != branch
	entry.branch = branch
	entry.at = time.Now()
	entry.refreshing = false
	w.branchMu.Unlock()

	if !changed {
		return
	}
	w.subMu.Lock()
	program := w.program
	w.subMu.Unlock()
	if program != nil {
		program.Send(GitBranchChangedMsg{})
	}
}

func readGitBranch(dir string) string {
	ctx, cancel := context.WithTimeout(context.Background(), gitBranchTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "branch", "--show-current")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func (w *ClientWorkspace) Resolver() config.VariableResolver {
	return config.IdentityResolver()
}

// SetActiveSessionID sets the current session ID for worktree-aware working directory.
func (w *ClientWorkspace) SetActiveSessionID(sessionID string) {
	w.mu.Lock()
	w.activeSessionID = sessionID
	w.worktrees = nil
	w.worktreesEnabledAt = time.Time{}
	w.mu.Unlock()
}

// ActiveSessionID returns the current session ID.
func (w *ClientWorkspace) ActiveSessionID() string {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.activeSessionID
}

// -- Config mutations --

func (w *ClientWorkspace) UpdatePreferredModel(scope config.Scope, modelType config.SelectedModelType, model config.SelectedModel) error {
	err := w.c().UpdatePreferredModel(context.Background(), w.workspaceID(), scope, modelType, model)
	if err == nil {
		w.refreshWorkspace()
	}
	return err
}

func (w *ClientWorkspace) SetCompactMode(scope config.Scope, enabled bool) error {
	err := w.c().SetCompactMode(context.Background(), w.workspaceID(), scope, enabled)
	if err == nil {
		w.refreshWorkspace()
	}
	return err
}

func (w *ClientWorkspace) SetProviderAPIKey(scope config.Scope, providerID string, apiKey any) error {
	err := w.c().SetProviderAPIKey(context.Background(), w.workspaceID(), scope, providerID, apiKey)
	if err == nil {
		w.refreshWorkspace()
	}
	return err
}

func (w *ClientWorkspace) SetConfigField(scope config.Scope, key string, value any) error {
	err := w.c().SetConfigField(context.Background(), w.workspaceID(), scope, key, value)
	if err == nil {
		w.refreshWorkspace()
	}
	return err
}

func (w *ClientWorkspace) RemoveConfigField(scope config.Scope, key string) error {
	err := w.c().RemoveConfigField(context.Background(), w.workspaceID(), scope, key)
	if err == nil {
		w.refreshWorkspace()
	}
	return err
}

func (w *ClientWorkspace) ImportCopilot() (*oauth.Token, bool) {
	token, ok, err := w.c().ImportCopilot(context.Background(), w.workspaceID())
	if err != nil {
		return nil, false
	}
	if ok {
		w.refreshWorkspace()
	}
	return token, ok
}

func (w *ClientWorkspace) RefreshOAuthToken(ctx context.Context, scope config.Scope, providerID string) error {
	err := w.c().RefreshOAuthToken(ctx, w.workspaceID(), scope, providerID)
	if err == nil {
		w.refreshWorkspace()
	}
	return err
}

// -- Project lifecycle --

func (w *ClientWorkspace) ProjectNeedsInitialization() (bool, error) {
	return w.c().ProjectNeedsInitialization(context.Background(), w.workspaceID())
}

func (w *ClientWorkspace) MarkProjectInitialized() error {
	return w.c().MarkProjectInitialized(context.Background(), w.workspaceID())
}

func (w *ClientWorkspace) InitializePrompt() (string, error) {
	return w.c().GetInitializePrompt(context.Background(), w.workspaceID())
}

// -- MCP operations --

func (w *ClientWorkspace) MCPGetStates() map[string]mcp.ClientInfo {
	states, err := w.c().MCPGetStates(context.Background(), w.workspaceID())
	if err != nil {
		return nil
	}
	result := make(map[string]mcp.ClientInfo, len(states))
	for k, v := range states {
		result[k] = mcp.ClientInfo{
			Name:  v.Name,
			State: mcp.State(v.State),
			Error: v.Error,
			Counts: mcp.Counts{
				Tools:     v.ToolCount,
				Prompts:   v.PromptCount,
				Resources: v.ResourceCount,
			},
			ConnectedAt: v.ConnectedAt,
		}
	}
	return result
}

func (w *ClientWorkspace) MCPRefreshPrompts(ctx context.Context, name string) {
	_ = w.c().MCPRefreshPrompts(ctx, w.workspaceID(), name)
}

func (w *ClientWorkspace) MCPRefreshResources(ctx context.Context, name string) {
	_ = w.c().MCPRefreshResources(ctx, w.workspaceID(), name)
}

func (w *ClientWorkspace) RefreshMCPTools(ctx context.Context, name string) {
	_ = w.c().RefreshMCPTools(ctx, w.workspaceID(), name)
}

func (w *ClientWorkspace) MCPAuthenticate(ctx context.Context, name string) error {
	return w.c().MCPAuthenticate(ctx, w.workspaceID(), name)
}

func (w *ClientWorkspace) MCPPendingAuth() []mcp.PendingAuthServer {
	pending, err := w.c().MCPPendingAuth(context.Background(), w.workspaceID())
	if err != nil {
		return nil
	}
	result := make([]mcp.PendingAuthServer, 0, len(pending))
	for _, p := range pending {
		result = append(result, mcp.PendingAuthServer{Name: p.Name, URL: p.URL})
	}
	return result
}

func (w *ClientWorkspace) MCPAuthURL(name string) string {
	url, err := w.c().MCPAuthURL(context.Background(), w.workspaceID(), name)
	if err != nil {
		return ""
	}
	return url
}

func (w *ClientWorkspace) ReadMCPResource(ctx context.Context, name, uri string) ([]MCPResourceContents, error) {
	contents, err := w.c().ReadMCPResource(ctx, w.workspaceID(), name, uri)
	if err != nil {
		return nil, err
	}
	result := make([]MCPResourceContents, len(contents))
	for i, c := range contents {
		result[i] = MCPResourceContents{
			URI:      c.URI,
			MIMEType: c.MIMEType,
			Text:     c.Text,
			Blob:     c.Blob,
		}
	}
	return result, nil
}

func (w *ClientWorkspace) GetMCPPrompt(clientID, promptID string, args map[string]string) (string, error) {
	return w.c().GetMCPPrompt(context.Background(), w.workspaceID(), clientID, promptID, args)
}

func (w *ClientWorkspace) EnableDockerMCP(ctx context.Context) error {
	return w.c().EnableDockerMCP(ctx, w.workspaceID())
}

func (w *ClientWorkspace) DisableDockerMCP() error {
	return w.c().DisableDockerMCP(context.Background(), w.workspaceID())
}

func (w *ClientWorkspace) ReloadConfig(ctx context.Context) error {
	return w.c().ReloadConfig(ctx, w.workspaceID())
}

// -- Snapshots --

func (w *ClientWorkspace) SnapshotsEnabled() bool {
	v, ok := w.cachedState("snapshots", func() (any, error) {
		return w.c().SnapshotsEnabled(context.Background(), w.workspaceID())
	})
	return ok && v.(bool)
}

func (w *ClientWorkspace) ListSnapshots(ctx context.Context, sessionID string) ([]*checkpoint.Snapshot, error) {
	return w.c().ListSnapshots(ctx, w.workspaceID(), sessionID)
}

func (w *ClientWorkspace) GetSnapshot(ctx context.Context, snapshotID string) (*checkpoint.Snapshot, error) {
	return w.c().GetSnapshot(ctx, w.workspaceID(), snapshotID)
}

func (w *ClientWorkspace) GetSnapshotByMessage(ctx context.Context, messageID string) (*checkpoint.Snapshot, error) {
	return w.c().GetSnapshotByMessage(ctx, w.workspaceID(), messageID)
}

func (w *ClientWorkspace) RestoreSnapshot(ctx context.Context, snapshotID string) error {
	return w.c().RestoreSnapshot(ctx, w.workspaceID(), snapshotID)
}

func (w *ClientWorkspace) DiffFromCurrentSnapshot(ctx context.Context, snapshotID string) (string, error) {
	return w.c().DiffFromCurrentSnapshot(ctx, w.workspaceID(), snapshotID)
}

// -- Worktrees --

// WorktreesEnabled reports whether the workspace has worktrees enabled.
// The header and sidebar ask on every render, so the answer is cached for
// worktreeCacheTTL; it only changes with configuration.
func (w *ClientWorkspace) WorktreesEnabled() bool {
	w.mu.RLock()
	enabled, at := w.worktreesEnabled, w.worktreesEnabledAt
	w.mu.RUnlock()
	if !at.IsZero() && time.Since(at) < worktreeCacheTTL {
		return enabled
	}
	enabled, err := w.c().WorktreesEnabled(context.Background(), w.workspaceID())
	if err != nil {
		return false
	}
	w.mu.Lock()
	w.worktreesEnabled, w.worktreesEnabledAt = enabled, time.Now()
	w.mu.Unlock()
	return enabled
}

func (w *ClientWorkspace) ListWorktrees(ctx context.Context, sessionID string) ([]*worktree.Worktree, error) {
	return w.c().ListWorktrees(ctx, w.workspaceID(), sessionID)
}

func (w *ClientWorkspace) ListAllWorktrees(ctx context.Context) ([]*worktree.Worktree, error) {
	return w.c().ListAllWorktrees(ctx, w.workspaceID())
}

func (w *ClientWorkspace) GetWorktree(ctx context.Context, worktreeID string) (*worktree.Worktree, error) {
	return w.c().GetWorktree(ctx, w.workspaceID(), worktreeID)
}

// GetActiveWorktree returns sessionID's active worktree, or nil when it has
// none. Results (including "none") are cached per session for
// worktreeCacheTTL; worktree mutations through this client invalidate the
// cache. Errors are not cached, so a transient failure is retried.
func (w *ClientWorkspace) GetActiveWorktree(ctx context.Context, sessionID string) (*worktree.Worktree, error) {
	w.mu.RLock()
	entry, ok := w.worktrees[sessionID]
	w.mu.RUnlock()
	if ok && time.Since(entry.at) < worktreeCacheTTL {
		return entry.worktree, nil
	}
	if ok {
		// Stale: render paths ask on every frame, so serve the last value
		// and refresh in the background rather than blocking a frame on
		// the network.
		w.refreshWorktreeAsync(sessionID)
		return entry.worktree, nil
	}

	wt, err := w.c().GetActiveWorktree(ctx, w.workspaceID(), sessionID)
	if err != nil {
		return nil, err
	}

	w.mu.Lock()
	if w.worktrees == nil {
		w.worktrees = make(map[string]worktreeCacheEntry)
	}
	w.worktrees[sessionID] = worktreeCacheEntry{worktree: wt, at: time.Now()}
	w.mu.Unlock()
	return wt, nil
}

func (w *ClientWorkspace) CreateWorktree(ctx context.Context, sessionID, name, fromSnapshotID string) (*worktree.Worktree, error) {
	wt, err := w.c().CreateWorktree(ctx, w.workspaceID(), sessionID, name, fromSnapshotID)
	if err == nil {
		w.invalidateWorktreeCache()
	}
	return wt, err
}

func (w *ClientWorkspace) SwitchWorktree(ctx context.Context, sessionID, worktreeID string) error {
	err := w.c().SwitchWorktree(ctx, w.workspaceID(), sessionID, worktreeID)
	if err == nil {
		w.invalidateWorktreeCache()
	}
	return err
}

func (w *ClientWorkspace) DeleteWorktree(ctx context.Context, worktreeID string) error {
	err := w.c().DeleteWorktree(ctx, w.workspaceID(), worktreeID)
	if err == nil {
		w.invalidateWorktreeCache()
	}
	return err
}

func (w *ClientWorkspace) MergeWorktree(ctx context.Context, worktreeID, targetBranch string, rebase bool) error {
	return w.c().MergeWorktree(ctx, w.workspaceID(), worktreeID, targetBranch, rebase)
}

func (w *ClientWorkspace) ListGitBranches(ctx context.Context) ([]string, error) {
	return w.c().ListGitBranches(ctx, w.workspaceID())
}

// -- Forks --

func (w *ClientWorkspace) ForkConversation(ctx context.Context, params fork.ForkParams) (*fork.ForkResult, error) {
	return w.c().ForkConversation(ctx, w.workspaceID(), params)
}

// -- Garbage Collection --

func (w *ClientWorkspace) SnapshotGC(ctx context.Context) (int64, error) {
	return w.c().SnapshotGC(ctx, w.workspaceID())
}

func (w *ClientWorkspace) SnapshotStats(ctx context.Context) (*checkpoint.Stats, error) {
	return w.c().SnapshotStats(ctx, w.workspaceID())
}

// -- Lifecycle --

// reconnectBaseDelay and reconnectMaxDelay bound the exponential
// backoff used when the event stream drops unexpectedly (as opposed
// to a deliberate SwitchWorkspace-triggered reconnect, which happens
// immediately).
const (
	reconnectBaseDelay = 500 * time.Millisecond
	reconnectMaxDelay  = 15 * time.Second
)

// nextBackoff doubles the delay, capped at reconnectMaxDelay.
func nextBackoff(d time.Duration) time.Duration {
	d *= 2
	if d > reconnectMaxDelay {
		return reconnectMaxDelay
	}
	return d
}

// initialBackoff returns the starting backoff delay, honoring
// reconnectDelayOverride when set (tests).
func (w *ClientWorkspace) initialBackoff() time.Duration {
	if w.reconnectDelayOverride > 0 {
		return w.reconnectDelayOverride
	}
	return reconnectBaseDelay
}

func (w *ClientWorkspace) Subscribe(program *tea.Program) {
	defer log.RecoverPanic("ClientWorkspace.Subscribe", func() {
		slog.Info("TUI subscription panic: attempting graceful shutdown")
		program.Quit()
	})

	w.subMu.Lock()
	w.program = program
	w.subMu.Unlock()

	// Observe the server's global, cross-workspace attention stream in
	// parallel with the focused workspace's event stream. This is how a
	// background workspace's permission/question prompt (and busy/idle)
	// reaches this client even when it is not the attached workspace —
	// without it, a prompt from a workspace the user switched away from
	// would reach no stream on this client and block forever.
	go w.globalSubscribeLoop(program.Send)

	w.subscribeLoop(program.Send)
}

// globalSubscribeLoop consumes the server's observe-only global
// attention stream and forwards each attention event to the TUI. It
// reconnects with a fixed delay on drop (the stream is not tied to a
// workspace, so there is no switch/backoff interplay); it exits when the
// workspace is shut down. Errors are logged and retried — a missing
// global stream degrades gracefully to the previous per-workspace-only
// behavior rather than crashing the client.
func (w *ClientWorkspace) globalSubscribeLoop(send func(tea.Msg)) {
	for {
		select {
		case <-w.stopped:
			return
		default:
		}

		ctx, cancel := context.WithCancel(context.Background())
		w.subMu.Lock()
		w.globalSubCancel = cancel
		w.subMu.Unlock()

		evc, err := w.subscribeGlobalEventsFn(ctx)
		if err != nil {
			cancel()
			select {
			case <-w.stopped:
				return
			case <-time.After(w.initialBackoff()):
				continue
			}
		}
		for ev := range evc {
			if ae, ok := ev.(pubsub.Event[proto.AttentionEvent]); ok && send != nil {
				send(ae)
			}
		}
		cancel()

		select {
		case <-w.stopped:
			return
		case <-time.After(w.initialBackoff()):
		}
	}
}

// subscribeLoop is the reconnect loop, split out from Subscribe so
// tests can drive it with a plain send func instead of a real
// *tea.Program.
//
// Each iteration subscribes to the current workspace and consumes
// events until the stream closes. A close caused by a workspace
// switch (SwitchWorkspace cancels the stream and sets
// switchRequested) reconnects to the now-current workspace
// immediately; a close for any other reason (dropped connection,
// server restart, or the initial connect failing because the
// server/agent isn't up yet) retries with exponential backoff and
// reports ConnectionStateReconnecting (if it was ever connected
// before) or keeps reporting ConnectionStateConnecting (if not) until
// it succeeds. The loop only returns once the workspace is shut down.
func (w *ClientWorkspace) subscribeLoop(send func(tea.Msg)) {
	everConnected := false
	backoff := w.initialBackoff()
	for {
		ctx, cancel := context.WithCancel(context.Background())
		w.subMu.Lock()
		select {
		case <-w.stopped:
			// stopSubscribeLoop may have already fired and cancelled a
			// stale (or nil) subCancel before we got here; checking
			// stopped in the same critical section we store subCancel
			// in guarantees we never open a connection nothing will
			// ever be able to cancel.
			w.subMu.Unlock()
			cancel()
			return
		default:
		}
		w.subCancel = cancel
		w.switchRequested = false
		w.subMu.Unlock()

		// Drain any pending switch pulse so it only ever aborts the
		// backoff sleep that follows the switch, not a later one.
		select {
		case <-w.reconnectNow:
		default:
		}

		wsID := w.workspaceID()
		evc, err := w.subscribeEventsFn(ctx, wsID)
		if err != nil && errors.Is(err, client.ErrNotFound) {
			// The server no longer has this workspace (it restarted, or
			// tore it down while we were away). Retrying the same ID
			// would 404 forever; open it again and reconnect to that.
			rerr := w.reattach(ctx)
			if rerr == nil {
				cancel()
				slog.Info("Re-created workspace missing on server", "path", w.cached().Path, "old_id", wsID, "new_id", w.workspaceID())
				backoff = w.initialBackoff()
				continue
			}
			err = fmt.Errorf("workspace %s is gone from the server and re-creating it failed: %w", wsID, rerr)
		}
		if err != nil {
			cancel()
			slog.Error("Failed to subscribe to events", "error", err)
			action, changed := w.prepReconnect(w.stateAfterDrop(everConnected))
			switch action {
			case reconnectStop:
				return
			case reconnectSwitch:
				// A switch landed during the connect attempt: reconnect
				// to the new workspace with a fresh backoff, not the
				// grown delay from this failed connect.
				backoff = w.initialBackoff()
				continue
			}
			if changed && send != nil {
				send(pubsub.Event[ConnectionEvent]{
					Type:    pubsub.UpdatedEvent,
					Payload: ConnectionEvent{State: w.stateAfterDrop(everConnected), Err: err},
				})
			}
			switch w.waitBackoff(backoff) {
			case backoffStopped:
				return
			case backoffSwitched:
				// A switch aborted the sleep: reconnect immediately to
				// the new workspace with a fresh backoff, not the grown
				// delay carried over from this failed connect.
				backoff = w.initialBackoff()
			default:
				backoff = nextBackoff(backoff)
			}
			continue
		}

		w.setConnState(send, ConnectionStateConnected, nil)
		everConnected = true
		backoff = w.initialBackoff()

		// Send synthetic state-changed events to trigger UI refresh now
		// that subscription is established. This ensures the UI gets fresh
		// MCP/LSP states even if the actual state-change events were
		// published before this subscription connected.
		send(pubsub.Event[mcp.Event]{
			Type:    pubsub.UpdatedEvent,
			Payload: mcp.Event{Type: mcp.EventStateChanged},
		})
		send(pubsub.Event[LSPEvent]{
			Type:    pubsub.UpdatedEvent,
			Payload: LSPEvent{Type: LSPEventStateChanged},
		})

		w.consumeEvents(evc, send)
		cancel()

		// The stream ended. Decide, atomically, whether this was a
		// deliberate stop (return), a workspace switch (reconnect now),
		// or a genuine drop (report Reconnecting and back off). Holding
		// subMu across the stop/switch check and the connState update
		// closes the window where Shutdown/SwitchWorkspace could
		// otherwise race a spurious "Reconnecting" flash.
		action, changed := w.prepReconnect(ConnectionStateReconnecting)
		switch action {
		case reconnectStop:
			return
		case reconnectSwitch:
			// A switch caused the stream to end: reconnect to the new
			// workspace with a fresh backoff. (backoff is already the
			// base delay here after a successful connect, but reset for
			// symmetry with the connect-error site so the invariant
			// holds on every path.)
			backoff = w.initialBackoff()
			continue
		}
		if changed && send != nil {
			send(pubsub.Event[ConnectionEvent]{
				Type:    pubsub.UpdatedEvent,
				Payload: ConnectionEvent{State: ConnectionStateReconnecting},
			})
		}
		switch w.waitBackoff(backoff) {
		case backoffStopped:
			return
		case backoffSwitched:
			// A switch aborted the sleep: reconnect immediately to the
			// new workspace with a fresh backoff, not the grown delay
			// carried over from this drop.
			backoff = w.initialBackoff()
		default:
			backoff = nextBackoff(backoff)
		}
	}
}

// reconnectAction is the decision prepReconnect returns for how the
// subscribe loop should proceed after a failed/dropped stream.
type reconnectAction int

const (
	// reconnectBackoff: report the reconnect state (if changed) and
	// wait out the backoff before retrying.
	reconnectBackoff reconnectAction = iota
	// reconnectStop: a deliberate shutdown is in progress; exit.
	reconnectStop
	// reconnectSwitch: a workspace switch was requested; reconnect
	// immediately without reporting Reconnecting or backing off.
	reconnectSwitch
)

// prepReconnect decides, under subMu, how the loop should proceed
// after a stream failure/drop and — for the backoff case — updates the
// cached connState to the given state, reporting whether it changed so
// the caller can push an event. Doing the stop/switch check and the
// connState mutation in one critical section prevents a deliberate
// stop or switch from racing a spurious "Reconnecting" flash.
func (w *ClientWorkspace) prepReconnect(state ConnectionState) (action reconnectAction, changed bool) {
	w.subMu.Lock()
	defer w.subMu.Unlock()
	select {
	case <-w.stopped:
		return reconnectStop, false
	default:
	}
	if w.switchRequested {
		return reconnectSwitch, false
	}
	changed = w.connState != state
	w.connState = state
	return reconnectBackoff, changed
}

// stateAfterDrop returns the ConnectionState to report when a
// connection attempt fails, depending on whether the client had ever
// successfully connected before.
func (w *ClientWorkspace) stateAfterDrop(everConnected bool) ConnectionState {
	if everConnected {
		return ConnectionStateReconnecting
	}
	return ConnectionStateConnecting
}

// setConnState updates the cached connection state and, if a send
// func is attached, pushes a ConnectionEvent so the UI can react
// immediately rather than waiting for the next poll.
func (w *ClientWorkspace) setConnState(send func(tea.Msg), state ConnectionState, err error) {
	w.subMu.Lock()
	changed := w.connState != state
	w.connState = state
	w.subMu.Unlock()

	if !changed || send == nil {
		return
	}
	send(pubsub.Event[ConnectionEvent]{
		Type:    pubsub.UpdatedEvent,
		Payload: ConnectionEvent{State: state, Err: err},
	})
}

// ConnectionState reports the current state of the event-stream
// connection to the server.
func (w *ClientWorkspace) ConnectionState() ConnectionState {
	w.subMu.Lock()
	defer w.subMu.Unlock()
	return w.connState
}

// backoffResult reports why waitBackoff returned.
type backoffResult int

const (
	// backoffElapsed: the full delay elapsed; retry with a further
	// advanced backoff.
	backoffElapsed backoffResult = iota
	// backoffSwitched: a reconnect was requested (e.g. a workspace
	// switch) and short-circuited the sleep; the caller should treat
	// this as a fresh reconnect and reset the backoff to the base
	// delay rather than advancing it.
	backoffSwitched
	// backoffStopped: the workspace was shut down during the sleep;
	// the caller should exit.
	backoffStopped
)

// waitBackoff sleeps for d, reporting why it woke: backoffElapsed when
// the delay elapses, backoffSwitched when a reconnect was requested
// via reconnectNow (e.g. a workspace switch) and short-circuited the
// sleep, or backoffStopped — without sleeping the full duration — if
// the workspace is shut down in the meantime. Distinguishing a switch
// wake from a timer wake lets the caller restart the backoff from the
// base delay for a switch (a fresh reconnect) instead of carrying over
// the grown delay from the previous drop.
func (w *ClientWorkspace) waitBackoff(d time.Duration) backoffResult {
	if w.backoffObserver != nil {
		w.backoffObserver(d)
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return backoffElapsed
	case <-w.reconnectNow:
		return backoffSwitched
	case <-w.stopped:
		return backoffStopped
	}
}

// SwitchWorkspace re-targets this client at the workspace rooted at path,
// attaching it on the server if it is not already (dedup is first-wins by
// resolved path). It updates the cached workspace snapshot and reconnects
// the event subscription to the new workspace so live events flow from it.
// The previously attached workspace is left running on the server (its
// runs continue); only this client's view moves.
func (w *ClientWorkspace) SwitchWorkspace(ctx context.Context, path string) error {
	nodeID, _, plain := w.resolveRoot(path)
	if nodeID != w.NodeID() {
		return w.switchNode(ctx, nodeID, plain)
	}
	path = plain
	created, err := w.c().CreateWorkspace(ctx, proto.Workspace{Path: path})
	if err != nil {
		return fmt.Errorf("failed to attach workspace %q: %w", path, err)
	}
	if created.Config != nil {
		created.Config.SetupAgents()
	}

	w.mu.Lock()
	sameWorkspace := w.ws.ID == created.ID
	w.ws = *created
	w.activeSessionID = ""
	w.worktrees = nil
	w.worktreesEnabledAt = time.Time{}
	w.mu.Unlock()

	if sameWorkspace {
		// Already viewing this workspace; nothing to reconnect.
		return nil
	}

	// Signal the subscribe loop to reconnect to the new workspace.
	w.requestSwitch()
	return nil
}

// reattach re-creates the cached workspace on the server, keeping the
// active session, and adopts the new workspace ID.
func (w *ClientWorkspace) reattach(ctx context.Context) error {
	cur := w.cached()
	if cur.Path == "" {
		return errors.New("no workspace path to re-create")
	}
	created, err := w.c().CreateWorkspace(ctx, proto.Workspace{
		Path:     cur.Path,
		DataDir:  cur.DataDir,
		YOLO:     cur.YOLO,
		Debug:    cur.Debug,
		Isolated: cur.Isolated,
		Version:  cur.Version,
		Env:      shell.WithoutProgramResumeToken(os.Environ()),
	})
	if err != nil {
		return err
	}
	if created.Config != nil {
		created.Config.SetupAgents()
	}
	w.mu.Lock()
	w.ws = *created
	w.worktrees = nil
	w.worktreesEnabledAt = time.Time{}
	w.mu.Unlock()
	w.state.cache.invalidate()
	return nil
}

// requestSwitch tells the subscribe loop that the current stream is
// closing because of a deliberate workspace switch (not a drop), and
// nudges it to reconnect immediately. It marks switchRequested,
// cancels the live stream so consumeEvents returns, and pulses
// reconnectNow so that if the loop is instead sleeping out a backoff
// (from an earlier dropped connection) that sleep aborts at once
// rather than waiting out a stale timer (up to reconnectMaxDelay).
func (w *ClientWorkspace) requestSwitch() {
	w.subMu.Lock()
	w.switchRequested = true
	cancel := w.subCancel
	w.subMu.Unlock()
	if cancel != nil {
		cancel()
	}
	select {
	case w.reconnectNow <- struct{}{}:
	default:
	}
}

// ListWorkspaceOverviews returns all known workspaces (attached and
// registry-known) with their sessions for the cross-workspace picker.
func (w *ClientWorkspace) ListWorkspaceOverviews(ctx context.Context) ([]proto.WorkspaceOverview, error) {
	return w.ListWorkspaceOverviewsLimit(ctx, 0)
}

// ListWorkspaceOverviewsLimit is [ClientWorkspace.ListWorkspaceOverviews]
// keeping at most limit sessions per workspace (0 = all).
func (w *ClientWorkspace) ListWorkspaceOverviewsLimit(ctx context.Context, limit int) ([]proto.WorkspaceOverview, error) {
	ovs, err := w.home.ListWorkspaceOverviewsLimit(ctx, limit)
	if err != nil {
		return nil, err
	}
	// Node-level failure markers carry no workspace; the picker lists
	// workspaces, so drop them here.
	ovs = slices.DeleteFunc(ovs, func(ov proto.WorkspaceOverview) bool {
		return ov.Unavailable && ov.Root == ""
	})
	return w.qualifyOverviews(ovs), nil
}

// ListWorkspaceSessionsPage implements [Workspace]. root is an overview
// root as returned by ListWorkspaceOverviewsLimit (possibly qualified).
func (w *ClientWorkspace) ListWorkspaceSessionsPage(ctx context.Context, root, cursor string, limit int) (proto.WorkspaceOverview, error) {
	_, c, plain := w.resolveRoot(root)
	if c == nil {
		return proto.WorkspaceOverview{}, fmt.Errorf("no client for workspace %q", root)
	}
	ov, err := c.ListWorkspaceSessionsPage(ctx, plain, cursor, limit)
	if err != nil {
		return proto.WorkspaceOverview{}, err
	}
	ov.Root = root
	return ov, nil
}

// consumeEvents drives the workspace event loop. It is split out from
// Subscribe so tests can drive it without a real *tea.Program.
// ConfigChanged events trigger a workspace refresh; all other events
// are translated into domain types and forwarded to send.
func (w *ClientWorkspace) consumeEvents(evc <-chan any, send func(tea.Msg)) {
	for ev := range evc {
		// Anything that happened may change agent/session state; serve
		// the cached values until a background refresh lands.
		w.state.cache.invalidate()
		if _, ok := ev.(pubsub.Event[proto.ConfigChanged]); ok {
			w.refreshWorkspace()
			continue
		}
		translated := translateEvent(ev)
		if translated != nil && send != nil {
			send(translated)
		}
	}
}

func (w *ClientWorkspace) Shutdown() {
	w.stopSubscribeLoop()
	_ = w.c().DeleteWorkspace(context.Background(), w.workspaceID())
}

// stopSubscribeLoop signals the reconnect loop to stop: it closes the
// stopped channel (so any pending backoff sleep returns immediately)
// and cancels the current event-stream context (so a blocked
// consumeEvents read unblocks too).
func (w *ClientWorkspace) stopSubscribeLoop() {
	w.subMu.Lock()
	w.stopOnce.Do(func() { close(w.stopped) })
	cancel := w.subCancel
	globalCancel := w.globalSubCancel
	w.subMu.Unlock()
	if cancel != nil {
		cancel()
	}
	if globalCancel != nil {
		globalCancel()
	}
}

// translateEvent converts proto-typed SSE events into the domain types
// that the TUI's Update() method expects.
func translateEvent(ev any) tea.Msg {
	switch e := ev.(type) {
	case pubsub.Event[proto.LSPEvent]:
		return pubsub.Event[LSPEvent]{
			Type: e.Type,
			Payload: LSPEvent{
				Type:            LSPEventType(e.Payload.Type),
				Name:            e.Payload.Name,
				State:           e.Payload.State,
				Error:           e.Payload.Error,
				DiagnosticCount: e.Payload.DiagnosticCount,
				Diagnostics:     e.Payload.Diagnostics,
			},
		}
	case pubsub.Event[proto.MCPEvent]:
		return pubsub.Event[mcp.Event]{
			Type: e.Type,
			Payload: mcp.Event{
				Type:  protoToMCPEventType(e.Payload.Type),
				Name:  e.Payload.Name,
				State: mcp.State(e.Payload.State),
				Error: e.Payload.Error,
				Counts: mcp.Counts{
					Tools:     e.Payload.ToolCount,
					Prompts:   e.Payload.PromptCount,
					Resources: e.Payload.ResourceCount,
				},
			},
		}
	case pubsub.Event[proto.SkillEvent]:
		return pubsub.Event[skills.Event]{
			Type:    e.Type,
			Payload: protoToSkillEvent(e.Payload),
		}
	case pubsub.Event[proto.PermissionRequest]:
		return pubsub.Event[permission.PermissionRequest]{
			Type: e.Type,
			Payload: permission.PermissionRequest{
				ID:          e.Payload.ID,
				SessionID:   e.Payload.SessionID,
				ToolCallID:  e.Payload.ToolCallID,
				ToolName:    e.Payload.ToolName,
				Description: e.Payload.Description,
				Action:      e.Payload.Action,
				Path:        e.Payload.Path,
				Params:      e.Payload.Params,
			},
		}
	case pubsub.Event[proto.PermissionNotification]:
		return pubsub.Event[permission.PermissionNotification]{
			Type: e.Type,
			Payload: permission.PermissionNotification{
				SessionID:  e.Payload.SessionID,
				ToolCallID: e.Payload.ToolCallID,
				Granted:    e.Payload.Granted,
				Denied:     e.Payload.Denied,
			},
		}
	case pubsub.Event[proto.QuestionRequest]:
		return pubsub.Event[question.Request]{
			Type: e.Type,
			Payload: question.Request{
				ID:         e.Payload.ID,
				SessionID:  e.Payload.SessionID,
				ToolCallID: e.Payload.ToolCallID,
				Kind:       question.Kind(e.Payload.Kind),
				Prompt:     e.Payload.Prompt,
				Options:    e.Payload.Options,
			},
		}
	case pubsub.Event[proto.QuestionNotification]:
		return pubsub.Event[question.Notification]{
			Type: e.Type,
			Payload: question.Notification{
				SessionID:  e.Payload.SessionID,
				ToolCallID: e.Payload.ToolCallID,
				Answered:   e.Payload.Answered,
				Cancelled:  e.Payload.Cancelled,
			},
		}
	case pubsub.Event[proto.Message]:
		return pubsub.Event[message.Message]{
			Type:    e.Type,
			Payload: protoToMessage(e.Payload),
		}
	case pubsub.Event[proto.Session]:
		return pubsub.Event[session.Session]{
			Type:    e.Type,
			Payload: protoToSession(e.Payload),
		}
	case pubsub.Event[proto.File]:
		return pubsub.Event[history.File]{
			Type:    e.Type,
			Payload: protoToFile(e.Payload),
		}
	case pubsub.Event[proto.AgentEvent]:
		n := notify.Notification{
			SessionID:    e.Payload.SessionID,
			SessionTitle: e.Payload.SessionTitle,
			RunID:        e.Payload.RunID,
			Type:         notify.Type(e.Payload.Type),
		}
		if e.Payload.Error != nil {
			n.Message = e.Payload.Error.Error()
		}
		return pubsub.Event[notify.Notification]{
			Type:    e.Type,
			Payload: n,
		}
	case pubsub.Event[proto.RunComplete]:
		// Translate the wire-level proto.RunComplete back into the
		// agent's domain notify.RunComplete. Without this case the
		// default branch below warns on every run completion in the
		// server-mode TUI, even though the TUI itself doesn't act
		// on RunComplete — converting silently keeps the workspace
		// event bridge symmetric with the server-side wrapEvent.
		return pubsub.Event[notify.RunComplete]{
			Type: e.Type,
			Payload: notify.RunComplete{
				SessionID: e.Payload.SessionID,
				RunID:     e.Payload.RunID,
				MessageID: e.Payload.MessageID,
				Text:      e.Payload.Text,
				Error:     e.Payload.Error,
				Cancelled: e.Payload.Cancelled,
			},
		}
	case pubsub.Event[proto.ForkProgress]:
		return pubsub.Event[fork.ForkProgress]{
			Type: e.Type,
			Payload: fork.ForkProgress{
				SourceSessionID: e.Payload.SourceSessionID,
				Stage:           e.Payload.Stage,
				Detail:          e.Payload.Detail,
				Percent:         e.Payload.Percent,
				Done:            e.Payload.Done,
			},
		}
	default:
		slog.Warn("Unknown event type in translateEvent", "type", fmt.Sprintf("%T", ev))
		return nil
	}
}

func protoToMCPEventType(t proto.MCPEventType) mcp.EventType {
	switch t {
	case proto.MCPEventStateChanged:
		return mcp.EventStateChanged
	case proto.MCPEventToolsListChanged:
		return mcp.EventToolsListChanged
	case proto.MCPEventPromptsListChanged:
		return mcp.EventPromptsListChanged
	case proto.MCPEventResourcesListChanged:
		return mcp.EventResourcesListChanged
	default:
		return mcp.EventStateChanged
	}
}

// protoToSession converts a wire-level proto.Session into the domain
// session.Session. Fields that exist only on the wire (computed-on-read
// signals like IsBusy, and any future presence counters) are
// intentionally dropped here: session.Session models persisted state,
// not transient runtime signals. UI features that need those signals
// should either extend session.Session or read them from the proto
// payload directly before this conversion runs.
func protoToSession(s proto.Session) session.Session {
	return session.Session{
		ID:               s.ID,
		ParentSessionID:  s.ParentSessionID,
		Title:            s.Title,
		SummaryMessageID: s.SummaryMessageID,
		MessageCount:     s.MessageCount,
		PromptTokens:     s.PromptTokens,
		CompletionTokens: s.CompletionTokens,
		Cost:             s.Cost,
		CreatedAt:        s.CreatedAt,
		UpdatedAt:        s.UpdatedAt,
		ArchivedAt:       s.ArchivedAt,
		Color:            s.Color,
		Animal:           s.Animal,
		ModelRef:         s.ModelRef,
	}
}

func protoToFile(f proto.File) history.File {
	return history.File{
		ID:        f.ID,
		SessionID: f.SessionID,
		Path:      f.Path,
		Content:   f.Content,
		Version:   f.Version,
		CreatedAt: f.CreatedAt,
		UpdatedAt: f.UpdatedAt,
	}
}

func protoToMessage(m proto.Message) message.Message {
	msg := message.Message{
		ID:        m.ID,
		SessionID: m.SessionID,
		Role:      message.MessageRole(m.Role),
		Model:     m.Model,
		Provider:  m.Provider,
		CreatedAt: m.CreatedAt,
		UpdatedAt: m.UpdatedAt,
	}

	for _, p := range m.Parts {
		switch v := p.(type) {
		case proto.TextContent:
			msg.Parts = append(msg.Parts, message.TextContent{Text: v.Text})
		case proto.SwarmMessage:
			msg.Parts = append(msg.Parts, message.SwarmMessage{
				Text:              v.Text,
				Body:              v.Body,
				SenderSessionID:   v.SenderSessionID,
				SenderColor:       v.SenderColor,
				SenderAnimal:      v.SenderAnimal,
				SenderWorkspaceID: v.SenderWorkspaceID,
				BTW:               v.BTW,
			})
		case proto.ReasoningContent:
			msg.Parts = append(msg.Parts, message.ReasoningContent{
				Thinking:   v.Thinking,
				Signature:  v.Signature,
				StartedAt:  v.StartedAt,
				FinishedAt: v.FinishedAt,
			})
		case proto.ToolCall:
			msg.Parts = append(msg.Parts, message.ToolCall{
				ID:       v.ID,
				Name:     v.Name,
				Input:    v.Input,
				Finished: v.Finished,
			})
		case proto.ToolResult:
			msg.Parts = append(msg.Parts, message.ToolResult{
				ToolCallID: v.ToolCallID,
				Name:       v.Name,
				Content:    v.Content,
				Data:       v.Data,
				MIMEType:   v.MIMEType,
				Metadata:   v.Metadata,
				IsError:    v.IsError,
			})
		case proto.Finish:
			msg.Parts = append(msg.Parts, message.Finish{
				Reason:  message.FinishReason(v.Reason),
				Time:    v.Time,
				Message: v.Message,
				Details: v.Details,
			})
		case proto.ImageURLContent:
			msg.Parts = append(msg.Parts, message.ImageURLContent{URL: v.URL, Detail: v.Detail})
		case proto.BinaryContent:
			msg.Parts = append(msg.Parts, message.BinaryContent{Path: v.Path, MIMEType: v.MIMEType, Data: v.Data})
		}
	}

	return msg
}

func protoToMessages(msgs []proto.Message) []message.Message {
	out := make([]message.Message, len(msgs))
	for i, m := range msgs {
		out[i] = protoToMessage(m)
	}
	return out
}

func protoToFiles(files []proto.File) []history.File {
	out := make([]history.File, len(files))
	for i, f := range files {
		out[i] = protoToFile(f)
	}
	return out
}

func sessionToProto(s session.Session) proto.Session {
	return proto.Session{
		ID:               s.ID,
		ParentSessionID:  s.ParentSessionID,
		Title:            s.Title,
		SummaryMessageID: s.SummaryMessageID,
		MessageCount:     s.MessageCount,
		PromptTokens:     s.PromptTokens,
		CompletionTokens: s.CompletionTokens,
		Cost:             s.Cost,
		CreatedAt:        s.CreatedAt,
		UpdatedAt:        s.UpdatedAt,
		ArchivedAt:       s.ArchivedAt,
		Color:            s.Color,
		Animal:           s.Animal,
		ModelRef:         s.ModelRef,
	}
}

func protoToSkillEvent(e proto.SkillEvent) skills.Event {
	states := make([]*skills.SkillState, len(e.States))
	for i, s := range e.States {
		states[i] = &skills.SkillState{
			Name:  s.Name,
			Path:  s.Path,
			State: skills.DiscoveryState(s.State),
			Err:   s.Error,
		}
	}
	return skills.Event{States: states}
}

func (w *ClientWorkspace) ListSkills(ctx context.Context) ([]skills.CatalogEntry, error) {
	entries, err := w.c().ListSkills(ctx, w.workspaceID())
	if err != nil {
		return nil, err
	}
	result := make([]skills.CatalogEntry, len(entries))
	for i, entry := range entries {
		result[i] = skills.CatalogEntry{
			ID:          entry.ID,
			Name:        entry.Name,
			Description: entry.Description,
			Label:       entry.Label,
			Source:      skills.SourceType(entry.Source),
		}
	}
	return result, nil
}

func (w *ClientWorkspace) ReadSkill(ctx context.Context, skillID string) ([]byte, skills.SkillReadResult, error) {
	resp, err := w.c().ReadSkill(ctx, w.workspaceID(), skillID)
	if err != nil {
		return nil, skills.SkillReadResult{}, err
	}
	return resp.Content, skills.SkillReadResult{
		Name:        resp.Result.Name,
		Description: resp.Result.Description,
		Source:      skills.SourceType(resp.Result.Source),
		Builtin:     resp.Result.Builtin,
	}, nil
}

func (w *ClientWorkspace) ListMilestones(ctx context.Context, sessionID string) ([]Milestone, error) {
	milestones, err := w.c().ListMilestones(ctx, w.workspaceID(), sessionID)
	if err != nil {
		return nil, err
	}
	result := make([]Milestone, len(milestones))
	for i, m := range milestones {
		result[i] = Milestone{
			ID:           m.ID,
			SessionID:    m.SessionID,
			TurnNumber:   m.TurnNumber,
			ShortSummary: m.ShortSummary,
			FullSummary:  m.FullSummary,
			CreatedAt:    m.CreatedAt,
		}
	}
	return result, nil
}

// ClusterApprove admits a pending cluster join request recorded on
// nodeID ("" = home).
func (w *ClientWorkspace) ClusterApprove(ctx context.Context, nodeID, ref string) error {
	_, err := w.clientForNode(nodeID).ClusterApprove(ctx, ref)
	return err
}

// ClusterDeny rejects a pending cluster join request recorded on nodeID.
func (w *ClientWorkspace) ClusterDeny(ctx context.Context, nodeID, ref string) error {
	_, err := w.clientForNode(nodeID).ClusterDeny(ctx, ref)
	return err
}

// c returns the client for the node this workspace currently targets.
func (w *ClientWorkspace) c() *client.Client {
	return w.target.Load()
}

// refreshWorktreeAsync re-fetches a session's active worktree once in the
// background, pinging the TUI if it changed.
func (w *ClientWorkspace) refreshWorktreeAsync(sessionID string) {
	if _, loading := w.worktreeRefresh.LoadOrStore(sessionID, true); loading {
		return
	}
	go func() {
		defer w.worktreeRefresh.Delete(sessionID)
		wt, err := w.c().GetActiveWorktree(context.Background(), w.workspaceID(), sessionID)
		if err != nil {
			return
		}
		w.mu.Lock()
		prev := w.worktrees[sessionID].worktree
		if w.worktrees == nil {
			w.worktrees = make(map[string]worktreeCacheEntry)
		}
		w.worktrees[sessionID] = worktreeCacheEntry{worktree: wt, at: time.Now()}
		w.mu.Unlock()
		if (prev == nil) != (wt == nil) || (prev != nil && wt != nil && prev.Path != wt.Path) {
			w.subMu.Lock()
			p := w.program
			w.subMu.Unlock()
			if p != nil {
				p.Send(StateRefreshedMsg{})
			}
		}
	}()
}

// ListSchedules returns every scheduled wake-up on the server.
func (w *ClientWorkspace) ListSchedules(ctx context.Context) ([]schedule.Job, error) {
	return w.c().ListSchedules(ctx)
}

// DeleteSchedule removes a scheduled wake-up.
func (w *ClientWorkspace) DeleteSchedule(ctx context.Context, id string) error {
	return w.c().DeleteSchedule(ctx, id)
}

// SetSchedulePaused pauses or resumes a scheduled wake-up.
func (w *ClientWorkspace) SetSchedulePaused(ctx context.Context, id string, paused bool) error {
	return w.c().SetSchedulePaused(ctx, id, paused)
}
