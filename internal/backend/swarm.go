package backend

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/taigrr/crush/internal/agent/notify"
	"github.com/taigrr/crush/internal/db"
	"github.com/taigrr/crush/internal/home"
	"github.com/taigrr/crush/internal/permission"
	"github.com/taigrr/crush/internal/proto"
	"github.com/taigrr/crush/internal/pubsub"
	"github.com/taigrr/crush/internal/registry"
	"github.com/taigrr/crush/internal/session"
	"github.com/taigrr/crush/internal/sound"
	"github.com/taigrr/crush/internal/swarm"
)

// Swarm errors.
var (
	ErrSwarmAddressAmbiguous  = errors.New("swarm address matches multiple sessions")
	ErrSwarmAddressNotFound   = errors.New("swarm address does not match any session")
	ErrSwarmTargetIsSubagent  = errors.New("swarm target is a sub-agent session (not addressable)")
	ErrSwarmSelfAddressed     = errors.New("swarm target is the sender's own session")
	ErrSwarmWorkspaceNotFound = errors.New("swarm target workspace not found")
	ErrSwarmPathNotDir        = errors.New("swarm path does not exist or is not a directory")
	ErrSwarmAddressInvalid    = errors.New("invalid swarm address")
)

// SwarmLookupResult describes a resolved swarm address across all
// running workspaces. Callers hold the returned WorkspaceID/SessionID
// as an opaque pair for [Backend.SwarmSend].
type SwarmLookupResult struct {
	WorkspaceID string
	SessionID   string
	// NodeID is the cluster node that owns the session. Empty means this
	// server.
	NodeID string
	Color  string
	Animal string
	// WorkspaceRoot is the target workspace's resolved project root. It
	// lets [Backend.SwarmSend] re-bring-up the workspace if it was
	// idle-torn-down between address resolution and delivery, so a
	// cross-workspace send never spuriously fails with "workspace not
	// found" due to that race.
	WorkspaceRoot string
	// Sub is true when the session is a title/summary/task-tool
	// sub-session; callers should refuse to send.
	Sub bool
	// Warning is a non-fatal note about the target path (e.g. a git
	// repo whose HEAD does not resolve), surfaced to the caller.
	Warning string
	// Archived is true when the session is archived. Lookups prefer
	// live matches; delivery unarchives (resurrects) an archived one.
	Archived bool
}

// LookupSwarmAddress finds every session across every running
// workspace whose color/animal (and optional short-hash) matches the
// address. Raw UUID addresses match by session id. Archived sessions
// match too, but only when no live session does (here, in a detached
// workspace, or on another node); delivery then resurrects them.
//
// Per-workspace errors do not abort the search: a transient DB
// failure in one workspace never masks a resolvable match in
// another. If every workspace errors AND no matches were found, the
// first error is returned; otherwise the matches (or NotFound /
// Ambiguous) drive the result.
//
// Returns:
//   - one match: the resolved session.
//   - zero matches: ErrSwarmAddressNotFound (or the first per-workspace
//     error when every workspace errored).
//   - multiple matches: ErrSwarmAddressAmbiguous. Callers should
//     retry with the shorthash form (or a raw session id) to
//     disambiguate.
func (b *Backend) LookupSwarmAddress(ctx context.Context, addrStr string) (SwarmLookupResult, error) {
	return b.lookupSwarmAddress(ctx, addrStr, true, true)
}

// lookupSwarmAddress implements [Backend.LookupSwarmAddress]. When
// cluster is true and nothing matches on this node, other cluster
// nodes are consulted. When reattach is false, a match in a detached
// workspace is reported by root only (empty WorkspaceID) without booting
// it, so a remote node answering a lookup replies within the requester's
// window; delivery reattaches it.
func (b *Backend) lookupSwarmAddress(ctx context.Context, addrStr string, cluster, reattach bool) (SwarmLookupResult, error) {
	addr, ok := swarm.ParseAddress(addrStr)
	if !ok {
		return SwarmLookupResult{}, fmt.Errorf("swarm: %w %q", ErrSwarmAddressInvalid, addrStr)
	}

	// seen dedupes sessions by (workspace, session) so a workspace
	// that returns the same row twice (unlikely, but a safety net)
	// doesn't inflate the match count into a spurious Ambiguous.
	var live, archived []SwarmLookupResult
	var all []SwarmLookupResult
	addMatch := func(m SwarmLookupResult) {
		all = dedupeSwarmMatches(append(all, m))
		live, archived = live[:0], archived[:0]
		for _, m := range all {
			if m.Archived {
				archived = append(archived, m)
			} else {
				live = append(live, m)
			}
		}
	}
	var firstErr error
	for _, ws := range b.workspaces.Seq2() {
		app := ws.App
		if app == nil {
			continue
		}
		found, err := matchAddressInApp(ctx, app.Sessions, ws.ID, addr, b.ownedHere)
		if err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("swarm: workspace %s lookup: %w", ws.ID, err)
			}
			continue
		}
		for _, m := range found {
			m.WorkspaceRoot = ws.resolvedPath
			addMatch(m)
		}
	}
	// Rather than keeping every swarm-touched workspace pinned in
	// memory forever, also probe the on-disk registry: a workspace that
	// idle-teardown released is still fully intact on disk, just not
	// loaded. Detached matches carry only their root; the one chosen is
	// reattached below (or by the send path).
	for _, m := range b.peekDetachedForAddress(ctx, addr) {
		addMatch(m)
	}
	if len(live) > 0 {
		return b.finishSwarmLookup(ctx, addr, live, reattach)
	}

	// Nothing live here. Other nodes are consulted even when an
	// archived match exists locally, so a live session elsewhere wins
	// over resurrecting a dormant one.
	var silent error
	if cluster {
		remote, err := b.remoteSwarmLookup(ctx, addrStr)
		switch {
		case errors.Is(err, ErrSwarmAddressAmbiguous):
			return SwarmLookupResult{}, err
		case err != nil:
			silent = err
		}
		for _, m := range remote {
			addMatch(m)
		}
		if len(live) > 0 {
			return b.finishSwarmLookup(ctx, addr, live, reattach)
		}
	}
	if len(archived) > 0 {
		return b.finishSwarmLookup(ctx, addr, archived, reattach)
	}
	if silent != nil {
		return SwarmLookupResult{}, fmt.Errorf("%w: no match locally; %w", ErrSwarmAddressNotFound, silent)
	}
	if firstErr != nil {
		return SwarmLookupResult{}, firstErr
	}
	return SwarmLookupResult{}, ErrSwarmAddressNotFound
}

// dedupeSwarmMatches collapses matches that name the same session UUID,
// which happens when one database is reached through two workspace
// roots (a symlinked spelling, a live attach plus a detached peek, or a
// remote reply echoing a local hit). The attached match is preferred,
// then a local one, then the first seen. Order is otherwise preserved.
func dedupeSwarmMatches(matches []SwarmLookupResult) []SwarmLookupResult {
	rank := func(m SwarmLookupResult) int {
		switch {
		case m.WorkspaceID != "":
			return 2
		case m.NodeID == "":
			return 1
		}
		return 0
	}
	out := make([]SwarmLookupResult, 0, len(matches))
	idx := make(map[string]int, len(matches))
	for _, m := range matches {
		if i, ok := idx[m.SessionID]; ok && m.SessionID != "" {
			if rank(m) > rank(out[i]) {
				m.Archived = m.Archived && out[i].Archived
				out[i] = m
			}
			continue
		}
		idx[m.SessionID] = len(out)
		out = append(out, m)
	}
	return out
}

// finishSwarmLookup picks the single match (or reports ambiguity) and,
// when reattach is set, boots the detached workspace that holds it.
func (b *Backend) finishSwarmLookup(ctx context.Context, addr swarm.Address, matches []SwarmLookupResult, reattach bool) (SwarmLookupResult, error) {
	if len(matches) > 1 {
		return SwarmLookupResult{}, ErrSwarmAddressAmbiguous
	}
	m := matches[0]
	if m.NodeID != "" || m.WorkspaceID != "" || !reattach {
		return m, nil
	}
	ws, _, err := b.CreateWorkspace(proto.Workspace{
		Path:     m.WorkspaceRoot,
		ClientID: uuid.New().String(),
	})
	if err != nil {
		return SwarmLookupResult{}, fmt.Errorf("swarm: failed to reattach workspace %s: %w", m.WorkspaceRoot, err)
	}
	// Re-verify against the live session service now that the
	// workspace is actually attached: the peek is a snapshot that could
	// have raced a concurrent change (delete) to the on-disk data.
	found, err := matchAddressInApp(ctx, ws.Sessions, ws.ID, addr, b.ownedHere)
	if err != nil {
		return SwarmLookupResult{}, ErrSwarmAddressNotFound
	}
	for _, f := range found {
		if f.SessionID == m.SessionID {
			f.WorkspaceRoot = ws.resolvedPath
			return f, nil
		}
	}
	return SwarmLookupResult{}, ErrSwarmAddressNotFound
}

// peekDetachedForAddress searches every registry root that is not
// currently an attached workspace for sessions matching addr, without
// booting any of them: [db.PeekSessions] (read-only, unlocked, no
// migrations, no shared connection pool) checks each root's on-disk
// sessions. Matches are reported by root with an empty WorkspaceID, so
// a registry with many stale or unrelated entries costs one cheap peek
// each rather than N full workspace boots; only the chosen match is
// ever reattached.
func (b *Backend) peekDetachedForAddress(ctx context.Context, addr swarm.Address) []SwarmLookupResult {
	if b.registry == nil {
		return nil
	}
	entries, err := b.registry.List()
	if err != nil {
		return nil
	}
	seenDataDirs := make(map[string]struct{})
	for _, ws := range b.workspaces.Seq2() {
		if ws.Cfg != nil {
			seenDataDirs[registry.CanonicalPath(ws.Cfg.Config().Options.DataDirectory)] = struct{}{}
		}
	}
	var out []SwarmLookupResult
	for _, entry := range entries {
		if entry.Root == "" || entry.DataDir == "" {
			continue
		}
		b.mu.Lock()
		_, attached := b.pathIndex[registry.CanonicalPath(entry.Root)]
		b.mu.Unlock()
		if attached {
			continue
		}
		dd := registry.CanonicalPath(entry.DataDir)
		if _, dup := seenDataDirs[dd]; dup {
			continue
		}
		seenDataDirs[dd] = struct{}{}
		peeked, err := peekDataDirForAddress(ctx, entry.DataDir, addr, b.ownedHere)
		if err != nil {
			slog.Warn("Failed to probe detached workspace for swarm address", "root", entry.Root, "error", err)
			continue
		}
		for _, s := range peeked {
			out = append(out, SwarmLookupResult{
				SessionID:     s.ID,
				Color:         s.Color,
				Animal:        s.Animal,
				WorkspaceRoot: entry.Root,
				Archived:      s.Archived,
			})
		}
	}
	return out
}

// peekDataDirForAddress returns the (non-sub-session, possibly archived)
// sessions in the detached workspace backed by dataDir that match
// addr, without booting a full workspace or touching the shared,
// refcounted connection pool [db.Connect] uses. [db.PeekSessions]
// opens its own private read-only connection, runs no migrations,
// and takes no lock — critically, unlike a plain db.Connect call, it
// cannot end up silently sharing an unlocked connection with a
// concurrent, properly-locked CreateWorkspace attach against the same
// data directory (db.Connect's pool only decides whether to acquire
// the lock on a cache *miss*; a probe that wins the race to create
// the pool entry would otherwise poison every later locked caller
// for that path). It also filters archived and parent-having (sub-)
// sessions; the id-shape check here is only a
// defensive backstop for legacy rows with no parent pointer, mirrored
// from isSubSession.
// Replicas of sessions owned by other cluster nodes never match: the
// owner answers for them, so messages go to the one writer.
func peekDataDirForAddress(ctx context.Context, dataDir string, addr swarm.Address, owned func(string) bool) ([]db.PeekedSession, error) {
	peeked, err := db.PeekSessionsWithArchived(ctx, dataDir)
	if err != nil {
		return nil, err
	}
	var matches []db.PeekedSession
	for _, s := range peeked {
		if strings.HasPrefix(s.ID, "title-") || strings.Contains(s.ID, "$$") {
			continue
		}
		if !owned(s.OwnerNode) {
			continue
		}
		if addr.SessionID != "" {
			if s.ID == addr.SessionID {
				matches = append(matches, s)
			}
			continue
		}
		if !addr.MatchesColorAnimal(s.Color, s.Animal, s.ID) {
			continue
		}
		matches = append(matches, s)
	}
	return matches, nil
}

// SwarmSendResult is what [Backend.SwarmSend] reports back to the
// caller so the sending tool can tell the LLM whether the message
// landed in an idle session (sent) or was buffered behind an active
// turn (queued).
type SwarmSendResult struct {
	WorkspaceID string
	SessionID   string
	// Delivery is "sent" if the target session was idle when the
	// message arrived, "queued" if it was already busy running a turn.
	// Best-effort — computed from a snapshot of IsSessionBusy before
	// dispatch.
	Delivery string
}

// SwarmSend delivers a swarm message to a target session in any
// workspace. Enforces the global swarm.enabled config gate.
//
// The caller supplies a SwarmMessage part but SwarmSend re-derives
// the sender identity fields (SenderSessionID, SenderColor,
// SenderAnimal, SenderWorkspaceID) from the trusted senderSessionID
// argument. This prevents a prompt-injected tool caller from
// spoofing the displayed sender identity.
func (b *Backend) SwarmSend(ctx context.Context, senderSessionID string, target SwarmLookupResult, part proto.SwarmMessage) (SwarmSendResult, error) {
	if cb := b.clusterBridge(); cb != nil && target.NodeID != "" && target.NodeID != cb.NodeID() {
		return b.swarmSendRemote(ctx, cb, senderSessionID, target, part)
	}
	return b.swarmSendLocal(ctx, senderSessionID, target, part)
}

// swarmSendRemote stamps the trusted sender identity here, where the
// sender session lives, and hands delivery to the owning node.
func (b *Backend) swarmSendRemote(ctx context.Context, cb ClusterBridge, senderSessionID string, target SwarmLookupResult, part proto.SwarmMessage) (SwarmSendResult, error) {
	if target.Sub {
		return SwarmSendResult{}, ErrSwarmTargetIsSubagent
	}
	trusted := lookupSenderIdentity(ctx, b, senderSessionID)
	part.SenderSessionID = trusted.SessionID
	part.SenderColor = trusted.Color
	part.SenderAnimal = trusted.Animal
	part.SenderWorkspaceID = trusted.WorkspaceID
	res, err := cb.SwarmSend(ctx, target, part, swarmSendPolicy(ctx))
	if err != nil {
		return SwarmSendResult{}, err
	}
	if senderWS, ok := b.workspaces.Get(part.SenderWorkspaceID); ok {
		b.playSound(senderWS, sound.Swarm)
	}
	return res, nil
}

// swarmSendLocal delivers to a session hosted by this node.
func (b *Backend) swarmSendLocal(ctx context.Context, senderSessionID string, target SwarmLookupResult, part proto.SwarmMessage) (SwarmSendResult, error) {
	if target.SessionID == "" || (target.WorkspaceID == "" && target.WorkspaceRoot == "") {
		return SwarmSendResult{}, ErrSwarmAddressNotFound
	}
	if target.Sub {
		return SwarmSendResult{}, ErrSwarmTargetIsSubagent
	}
	if senderSessionID != "" && target.SessionID == senderSessionID {
		return SwarmSendResult{}, ErrSwarmSelfAddressed
	}
	ws, ok := b.workspaces.Get(target.WorkspaceID)
	if !ok {
		// The target workspace was idle-torn-down between address
		// resolution and now. If we know its root, bring it back up
		// (attaching the detached-but-intact workspace) so a
		// cross-workspace send doesn't spuriously fail on this race.
		if target.WorkspaceRoot != "" {
			reattached, _, err := b.CreateWorkspace(proto.Workspace{
				Path:     target.WorkspaceRoot,
				ClientID: uuid.New().String(),
			})
			if err == nil && reattached != nil {
				ws, target.WorkspaceID = reattached, reattached.ID
				ok = true
			}
		}
		if !ok {
			return SwarmSendResult{}, ErrSwarmWorkspaceNotFound
		}
	}
	// Locate the sender session so we can stamp the outgoing part
	// with a trusted identity rather than the caller-supplied values.
	// Not fatal if the sender's session lives in a different
	// workspace than we can reach — fall back to the caller's fields
	// but log so this is auditable.
	trustedSender := lookupSenderIdentity(ctx, b, senderSessionID)
	if trustedSender.SessionID != "" {
		part.SenderSessionID = trustedSender.SessionID
		part.SenderColor = trustedSender.Color
		part.SenderAnimal = trustedSender.Animal
		part.SenderWorkspaceID = trustedSender.WorkspaceID
	}

	// Confirm the target session still exists in that workspace,
	// and cache its title for the outgoing notification below. An
	// archived target is resurrected (unarchived) so a swarm message
	// can revive a dormant conversation.
	targetSess, err := resurrectTargetSession(ctx, ws.Sessions, target.SessionID)
	if err != nil {
		return SwarmSendResult{}, err
	}

	delivery := "sent"
	if ws.AgentCoordinator != nil && ws.AgentCoordinator.IsSessionBusy(target.SessionID) {
		delivery = "queued"
	}

	msg := proto.AgentMessage{
		SessionID: target.SessionID,
		Prompt:    part.Text,
		// SwarmParts, when non-empty, replaces the default
		// TextContent user message with structured swarm parts.
		SwarmParts:       []proto.SwarmMessage{part},
		PermissionPolicy: swarmSendPolicy(ctx),
	}
	if err := b.SendMessage(target.WorkspaceID, msg); err != nil {
		return SwarmSendResult{}, err
	}
	publishSwarmReceived(ws, target.SessionID, targetSess.Title, part)

	// Swarm squelch on the sender's workspace: a swarm message fired via
	// a tool call. Best-effort; defers to a Swarm hook when configured.
	if senderWS, ok := b.workspaces.Get(part.SenderWorkspaceID); ok {
		b.playSound(senderWS, sound.Swarm)
	}
	// Queued bump on the target when the message landed behind an active
	// turn rather than starting immediately.
	if delivery == "queued" {
		b.playSound(ws, sound.Queued)
	}

	return SwarmSendResult{
		WorkspaceID: target.WorkspaceID,
		SessionID:   target.SessionID,
		Delivery:    delivery,
	}, nil
}

// resurrectTargetSession fetches a swarm target by id, unarchiving it
// first if it was archived so a swarm message can revive a dormant
// conversation. sql.ErrNoRows maps to ErrSwarmAddressNotFound; genuine
// DB failures are distinguished (so the tool doesn't report a real
// error as NotFound). Returns the live (unarchived) session.
func resurrectTargetSession(ctx context.Context, sessions session.Service, sessionID string) (session.Session, error) {
	s, err := sessions.Get(ctx, sessionID)
	switch {
	case err == nil:
		if s.ArchivedAt != 0 {
			if err := sessions.Unarchive(ctx, sessionID); err != nil {
				return session.Session{}, fmt.Errorf("swarm: unarchive target: %w", err)
			}
			s.ArchivedAt = 0
		}
		return s, nil
	case errors.Is(err, sql.ErrNoRows):
		return session.Session{}, ErrSwarmAddressNotFound
	default:
		return session.Session{}, fmt.Errorf("swarm: target lookup: %w", err)
	}
}

// publishSwarmReceived emits a best-effort incoming-swarm notification
// on the target workspace's broker so unfocused clients can surface a
// "message from <sender>" toast without loading the session. The label
// uses the shorthash-qualified sender form so ambiguous color-animal
// pairs still identify the sender uniquely. No-op if the workspace has
// no notifier.
func publishSwarmReceived(ws *Workspace, targetSessionID, targetTitle string, part proto.SwarmMessage) {
	notifier := ws.AgentNotifications()
	if notifier == nil {
		return
	}
	senderAddr := swarm.FormatAddress(
		swarm.Identity{Color: part.SenderColor, Animal: part.SenderAnimal},
		part.SenderSessionID,
	)
	notifier.Publish(pubsub.CreatedEvent, notify.Notification{
		SessionID:    targetSessionID,
		SessionTitle: targetTitle,
		Type:         notify.TypeSwarmReceived,
		Message:      "message from " + senderAddr + ": " + part.Body,
	})
}

// senderIdentity is the trusted view of the sender's session that
// [SwarmSend] stamps onto outgoing parts. Zero value means "unknown".
type senderIdentity struct {
	WorkspaceID string
	SessionID   string
	Color       string
	Animal      string
}

// lookupSenderIdentity walks the workspace map searching for the
// session that owns senderSessionID, returning its persisted
// color/animal. Empty result means the sender wasn't found — the
// caller falls back to the tool-supplied fields but should treat
// them as untrusted.
func lookupSenderIdentity(ctx context.Context, b *Backend, senderSessionID string) senderIdentity {
	if senderSessionID == "" {
		return senderIdentity{}
	}
	for _, ws := range b.workspaces.Seq2() {
		if ws.App == nil {
			continue
		}
		s, err := ws.Sessions.Get(ctx, senderSessionID)
		if err != nil {
			continue
		}
		return senderIdentity{
			WorkspaceID: ws.ID,
			SessionID:   s.ID,
			Color:       s.Color,
			Animal:      s.Animal,
		}
	}
	return senderIdentity{}
}

// CreateSwarmSession spins up a new session in an existing workspace
// so the caller can send an initial-prompt swarm message to it.
// Fails if the workspace does not exist or swarm is disabled. On
// failure to assign identity, the freshly-created session is
// archived so callers who retry don't accumulate ghost sessions.
func (b *Backend) CreateSwarmSession(ctx context.Context, workspaceID, title, modelRef string) (session.Session, error) {
	ws, ok := b.workspaces.Get(workspaceID)
	if !ok {
		return session.Session{}, ErrSwarmWorkspaceNotFound
	}
	// Validate the model reference against the TARGET workspace's config
	// (that is where it will be resolved on every turn) before creating
	// anything, so a bad reference never leaves an orphan session. An
	// empty ref means the worker runs the workspace's large model, the
	// historical default.
	modelRef = strings.TrimSpace(modelRef)
	if modelRef != "" {
		if ws.Cfg == nil {
			return session.Session{}, fmt.Errorf("%w: workspace has no config", ErrInvalidSessionModel)
		}
		if _, err := ws.Cfg.Config().ResolveModelRef(modelRef); err != nil {
			return session.Session{}, fmt.Errorf("%w: %v", ErrInvalidSessionModel, err)
		}
	}
	sess, err := ws.Sessions.CreateWithModelRef(ctx, title, modelRef)
	if err != nil {
		return session.Session{}, err
	}
	// EnsureSwarmIdentity is idempotent and covers the case where the
	// pubsub subscriber hasn't consumed the create event yet.
	filled, err := ws.EnsureSwarmIdentity(ctx, sess)
	if err != nil {
		if archiveErr := ws.Sessions.Archive(context.Background(), sess.ID); archiveErr != nil {
			slog.Warn("Failed to archive orphaned swarm session after identity failure",
				"session_id", sess.ID, "error", archiveErr)
		}
		return session.Session{}, err
	}
	return filled, nil
}

// CreateSwarmSessionAtPath ensures a workspace is running for the
// given directory path — reusing the already-running workspace when
// one exists, otherwise bringing a new one up (creating it on disk or
// attaching a previously detached one) — and then creates a swarm
// session in it. This lets a session spawn a session in a workspace
// that is not currently attached/running.
//
// A synthetic client UUID is minted to satisfy CreateWorkspace's
// creation-hold contract; the hold is released by the grace timer
// since no SSE stream will ever attach on its behalf.
//
// Returns the resolved workspace id alongside the identity-filled
// session. The swarm-enabled gate is enforced via CreateSwarmSession.
func (b *Backend) CreateSwarmSessionAtPath(ctx context.Context, path, title, modelRef string) (string, session.Session, error) {
	if strings.TrimSpace(path) == "" {
		return "", session.Session{}, ErrPathRequired
	}

	// Refuse to bring up a workspace for a directory that does not
	// exist. Without this, a typo'd nested path inside a git repo would
	// be created as an empty directory, resolve to its own distinct
	// workspace, and orphan the session when that workspace is torn
	// down.
	if err := checkSpawnPath(home.Expand(path), b.knownWorkspaceRoots()); err != nil {
		return "", session.Session{}, err
	}
	if w := gitHeadWarning(home.Expand(path)); w != "" {
		slog.Warn("Spawning session in repo with unresolved HEAD", "path", path, "warning", w)
	}

	// Fast path: a workspace is already running for this path.
	key, err := resolveWorkspaceKey(path)
	if err != nil {
		return "", session.Session{}, fmt.Errorf("swarm: failed to resolve workspace path: %w", err)
	}
	b.mu.Lock()
	existingID, ok := b.pathIndex[key]
	b.mu.Unlock()
	if ok {
		if _, found := b.workspaces.Get(existingID); found {
			sess, err := b.CreateSwarmSession(ctx, existingID, title, modelRef)
			if err != nil {
				return "", session.Session{}, err
			}
			return existingID, sess, nil
		}
	}

	// Bring a workspace up for this path. CreateWorkspace is
	// first-wins by resolved path, so a concurrent caller that just
	// created the same workspace is deduplicated to the same id.
	ws, _, err := b.CreateWorkspace(proto.Workspace{
		Path:     path,
		ClientID: uuid.New().String(),
	})
	if err != nil {
		return "", session.Session{}, fmt.Errorf("swarm: failed to bring up workspace: %w", err)
	}
	sess, err := b.CreateSwarmSession(ctx, ws.ID, title, modelRef)
	if err != nil {
		return "", session.Session{}, err
	}
	return ws.ID, sess, nil
}

// RenameWorkspaceSession updates the title of a session in the target
// workspace, which may differ from the caller's. It is used by the
// cross-workspace rename_session tool via [tools.SwarmBackend]. If the
// target workspace was idle-torn-down between address resolution and
// now, it is brought back up from target.WorkspaceRoot (mirroring
// [Backend.SwarmSend]) so a cross-workspace rename does not spuriously
// fail on that race.
func (b *Backend) RenameWorkspaceSession(ctx context.Context, target SwarmLookupResult, title string) error {
	if target.SessionID == "" || target.WorkspaceID == "" {
		return ErrSwarmAddressNotFound
	}
	if target.Sub {
		return ErrSwarmTargetIsSubagent
	}
	ws, ok := b.workspaces.Get(target.WorkspaceID)
	if !ok {
		if target.WorkspaceRoot != "" {
			reattached, _, err := b.CreateWorkspace(proto.Workspace{
				Path:     target.WorkspaceRoot,
				ClientID: uuid.New().String(),
			})
			if err == nil && reattached != nil {
				ws, ok = reattached, true
			}
		}
		if !ok {
			return ErrSwarmWorkspaceNotFound
		}
	}
	return ws.Sessions.Rename(ctx, target.SessionID, title)
}

// ArchiveWorkspaceSession archives a session in the given workspace.
// Used by [tools.SwarmBackend] callers to clean up ghost sessions
// created by [CreateSwarmSession] when the follow-up Send fails; the
// caller cannot use [Backend.ArchiveSession] directly because that
// would require importing backend from agent/tools.
func (b *Backend) ArchiveWorkspaceSession(ctx context.Context, workspaceID, sessionID string) error {
	ws, ok := b.workspaces.Get(workspaceID)
	if !ok {
		return ErrSwarmWorkspaceNotFound
	}
	return ws.Sessions.Archive(ctx, sessionID)
}

// matchAddressInApp returns the (live and archived) sessions in a single
// workspace's session service that match addr, tagged with
// workspaceID. It is the one place the session-id and color/animal
// lookup rules live, shared by the live-workspace loop in
// LookupSwarmAddress and the post-attach re-verification in
// reattachForAddress so the two can never drift.
//
// A raw-session-id address yields at most one result (flagged Sub if
// it is a sub-session, so callers can report it). sql.ErrNoRows on
// that path means the session lives in another workspace, not a
// failure, so it returns (nil, nil). A color/animal address yields
// every non-sub session that matches (sub-sessions are skipped so a
// legacy collision can't disambiguate).
func matchAddressInApp(ctx context.Context, sessions session.Service, workspaceID string, addr swarm.Address, owned func(string) bool) ([]SwarmLookupResult, error) {
	if addr.SessionID != "" {
		s, err := sessions.Get(ctx, addr.SessionID)
		switch {
		case err == nil && !owned(s.OwnerNode):
			return nil, nil // A replica: its owner answers.
		case err == nil:
			// An archived session is still a valid target: the send
			// path unarchives (resurrects) it.
			return []SwarmLookupResult{{
				WorkspaceID: workspaceID,
				SessionID:   s.ID,
				Color:       s.Color,
				Animal:      s.Animal,
				Sub:         isSubSession(s),
				Archived:    s.ArchivedAt != 0,
			}}, nil
		case errors.Is(err, sql.ErrNoRows):
			return nil, nil
		default:
			return nil, err
		}
	}
	// Archived sessions are candidates too (callers prefer live ones),
	// so a dormant session can be resurrected by its color-animal.
	list, err := sessions.ListArchived(ctx)
	if err != nil {
		return nil, err
	}
	for _, animal := range swarm.AnimalVariants(addr.Animal) {
		found, err := sessions.FindByColorAnimal(ctx, addr.Color, animal)
		if err != nil {
			return nil, err
		}
		for _, s := range found {
			if !slices.ContainsFunc(list, func(l session.Session) bool { return l.ID == s.ID }) {
				list = append(list, s)
			}
		}
	}
	var out []SwarmLookupResult
	for _, s := range list {
		if isSubSession(s) {
			continue
		}
		if !owned(s.OwnerNode) {
			continue
		}
		if !addr.MatchesColorAnimal(s.Color, s.Animal, s.ID) {
			continue
		}
		out = append(out, SwarmLookupResult{
			WorkspaceID: workspaceID,
			SessionID:   s.ID,
			Color:       s.Color,
			Animal:      s.Animal,
			Archived:    s.ArchivedAt != 0,
		})
	}
	return out, nil
}

// isSubSession recognizes the internal sub-agent session id formats
// so LookupSwarmAddress can flag them. Callers use this to refuse to
// route user-visible swarm traffic to title/summary/task children.
// A non-empty ParentSessionID is the primary signal; the id-shape
// checks below are defensive for any legacy row where the parent
// pointer was never persisted.
func isSubSession(s session.Session) bool {
	if s.ParentSessionID != "" {
		return true
	}
	if strings.HasPrefix(s.ID, "title-") {
		return true
	}
	// Agent-tool sessions use the "$$"-delimited compound id.
	if strings.Contains(s.ID, "$$") {
		return true
	}
	return false
}

// ResolveSwarmTarget resolves a swarm address (color-animal[-hash] or a
// session UUID) across every running or registered workspace into the
// workspace and session that own it. Sub-agent sessions are rejected
// with [ErrSwarmTargetIsSubagent].
func (b *Backend) ResolveSwarmTarget(ctx context.Context, address string) (proto.SwarmTarget, error) {
	res, err := b.LookupSwarmAddress(ctx, address)
	if err != nil {
		return proto.SwarmTarget{}, err
	}
	if res.Sub {
		return proto.SwarmTarget{}, ErrSwarmTargetIsSubagent
	}
	return proto.SwarmTarget{
		WorkspaceID: res.WorkspaceID,
		SessionID:   res.SessionID,
		Address:     swarm.FormatAddress(swarm.Identity{Color: res.Color, Animal: res.Animal}, res.SessionID),
		Path:        res.WorkspaceRoot,
	}, nil
}

// swarmSendPolicy is the permission policy a swarm send carries to its
// target turn. Only deny travels: a deny run must not escape its policy
// by handing work to another session, but a yolo (or delegated) run must
// never grant auto-approval, or override the target's own prompting, in
// a session that may belong to someone else.
func swarmSendPolicy(ctx context.Context) proto.PermissionPolicy {
	if permission.PolicyFromContext(ctx) == permission.SessionPolicyDeny {
		return proto.PermissionPolicyDeny
	}
	return ""
}
