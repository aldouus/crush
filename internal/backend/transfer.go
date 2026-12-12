package backend

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/taigrr/crush/internal/db"
	"github.com/taigrr/crush/internal/proto"
	"github.com/taigrr/crush/internal/registry"
	"github.com/taigrr/crush/internal/transfer"
	"github.com/taigrr/crush/internal/version"
)

// resumePrompt is queued on the destination when a session was paused
// mid-turn to move it.
const resumePrompt = "You were paused mid-task and moved to another machine in the Crush cluster (from %s to %s). The project files were carried over as they were. Continue where you left off."

// preflightTimeout bounds one preflight attempt. The destination hashes for
// at most ~20s, so anything far beyond that means it is stuck.
const preflightTimeout = 90 * time.Second

// TransferBridge is the part of [ClusterBridge] that moves sessions. It
// is a separate interface so single-node servers need not implement it.
type TransferBridge interface {
	TransferPreflight(ctx context.Context, nodeID string, req proto.TransferPreflightRequest) (proto.TransferPreflightResponse, error)
	TransferSend(ctx context.Context, nodeID string, plan transfer.Plan, resume bool, body io.Reader) (proto.TransferImportResponse, error)
}

// transferHome returns this node's home directory for mapping moved
// project roots. Tests replace it to fake a different machine.
var transferHome = transfer.HomeDir

// ErrNoCluster is returned when a cluster operation runs on a server that
// is not part of a cluster.
var ErrNoCluster = errors.New("this server is not part of a cluster")

// MoveSession hands a session, its history, and its project's on-disk
// state to another cluster node, then archives the local copy as moved.
// A session with an in-flight turn is paused first and, when
// req.Resume is set, continued on the destination.
func (b *Backend) MoveSession(ctx context.Context, req proto.MoveSessionRequest) (proto.MoveSessionResponse, error) {
	cb := b.clusterBridge()
	tb, ok := cb.(TransferBridge)
	if cb == nil || !ok {
		return proto.MoveSessionResponse{}, ErrNoCluster
	}
	if req.TargetNode == "" || req.TargetNode == cb.NodeID() {
		return proto.MoveSessionResponse{}, errors.New("choose a different node to move to")
	}
	ws, err := b.GetWorkspace(req.WorkspaceID)
	if err != nil {
		return proto.MoveSessionResponse{}, err
	}
	sess, err := ws.Sessions.Get(ctx, req.SessionID)
	if err != nil {
		return proto.MoveSessionResponse{}, fmt.Errorf("session %s: %w", req.SessionID, err)
	}
	if sess.ParentSessionID != "" {
		return proto.MoveSessionResponse{}, errors.New("only top-level sessions can be moved")
	}
	if !b.ownedHere(sess.OwnerNode) {
		// Only the owner may hand a session off; a replica moving would
		// create a second owner.
		return proto.MoveSessionResponse{}, fmt.Errorf("%w: %s; ask that node to move it", ErrSessionNotOwned, b.nodeName(sess.OwnerNode))
	}

	b.transfers.begin(proto.TransferStatus{SessionID: sess.ID, Title: sess.Title, Root: ws.resolvedPath, Stage: "preparing"})
	defer b.transfers.end(sess.ID)
	stage := func(st string) {
		b.transfers.update(sess.ID, func(s *proto.TransferStatus) { s.Stage = st })
	}

	wasBusy := ws.AgentCoordinator != nil && ws.AgentCoordinator.IsSessionBusy(sess.ID)
	if wasBusy {
		stage("pausing the running turn")
		ws.AgentCoordinator.Cancel(sess.ID)
		if err := waitIdle(ctx, ws, sess.ID, 30*time.Second); err != nil {
			return proto.MoveSessionResponse{}, err
		}
	}

	root := ws.resolvedPath
	dataDir := ws.Cfg.Config().Options.DataDirectory
	dataRel, err := filepath.Rel(root, dataDir)
	if err != nil || filepath.IsAbs(dataRel) || strings.HasPrefix(dataRel, "..") {
		return proto.MoveSessionResponse{}, fmt.Errorf("data directory %s must live inside the project root to move sessions", dataDir)
	}
	git := transfer.ReadGitState(ctx, root)

	if req.GC && ws.Checkpoints != nil {
		stage("cleaning up snapshots")
		if freed, err := ws.Checkpoints.GC(ctx); err != nil {
			slog.Warn("Snapshot cleanup before move failed", "session", sess.ID, "error", err)
		} else {
			slog.Info("Snapshot cleanup before move", "session", sess.ID, "freed", freed)
		}
	}
	home := transferHome()
	homeRel := transfer.HomeRel(home, ws.Path, root)
	preReq := proto.TransferPreflightRequest{
		Root:          root,
		RootHomeRel:   homeRel,
		SessionID:     sess.ID,
		Git:           git,
		SchemaVersion: db.LatestSchemaVersion(),
		Version:       version.Version,
		OnConflict:    req.OnConflict,
	}
	// The preflight changes nothing, so retry it across brief network
	// blips (lossy links, VPN reconnects) before giving up.
	stage("checking the destination")
	var pre proto.TransferPreflightResponse
	for attempt := range 3 {
		pctx, cancel := context.WithTimeout(ctx, preflightTimeout)
		pre, err = tb.TransferPreflight(pctx, req.TargetNode, preReq)
		cancel()
		if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			err = fmt.Errorf("the destination did not answer the preflight within %s; see what it is doing with `crush debug transfers --node %s` or `crush debug goroutines --node %s`", preflightTimeout, req.TargetNode[:min(8, len(req.TargetNode))], req.TargetNode[:min(8, len(req.TargetNode))])
			break
		}
		if err == nil || !isTransient(err) || attempt == 2 {
			break
		}
		slog.Warn("Transfer preflight failed; retrying", "target", req.TargetNode, "error", err)
		select {
		case <-ctx.Done():
			return proto.MoveSessionResponse{}, ctx.Err()
		case <-time.After(time.Duration(attempt+1) * 2 * time.Second):
		}
	}
	if err != nil {
		slog.Warn("Move refused by destination preflight", "session", sess.ID, "target", req.TargetNode, "on_conflict", req.OnConflict, "error", err)
	}
	if err != nil {
		return proto.MoveSessionResponse{}, err
	}

	manifest := transfer.Manifest{
		Version:        version.Version,
		SourceNodeID:   cb.NodeID(),
		SourceNodeName: cb.NodeName(),
		SessionID:      sess.ID,
		Title:          sess.Title,
		Root:           root,
		RootHomeRel:    homeRel,
		DataDirRel:     filepath.ToSlash(dataRel),
		Git:            git,
		WasBusy:        wasBusy,
	}
	if homeRel != "" {
		manifest.SourceHome = home
	}
	if pre.Plan != transfer.PlanDBOnly {
		manifest.InstallDirs = transfer.ExcludedPackageDirs(ctx, root, transfer.TreeOptions{DataDirRel: manifest.DataDirRel, Excludes: transfer.DefaultExcludes})
	}
	pr, pw := io.Pipe()
	go func() {
		pw.CloseWithError(transfer.Export(ctx, pw, transfer.ExportParams{
			DB:       ws.DB(),
			Manifest: manifest,
			Plan:     pre.Plan,
			Have:     pre.Have,
			OnProgress: func(p transfer.Progress) {
				b.transfers.update(sess.ID, func(s *proto.TransferStatus) {
					s.Stage, s.Files, s.TotalFiles, s.Bytes, s.TotalBytes = p.Stage, p.Files, p.TotalFiles, p.Bytes, p.TotalBytes
					s.CurrentFile = p.CurrentFile
				})
			},
		}))
	}()
	destRoot := cmp.Or(pre.Root, root)
	b.transfers.update(sess.ID, func(s *proto.TransferStatus) { s.TargetName = pre.NodeName })
	res, err := tb.TransferSend(ctx, req.TargetNode, pre.Plan, req.Resume, pr)
	_ = pr.Close()
	if err != nil {
		slog.Error("Move failed", "session", sess.ID, "to", pre.NodeName, "error", err)
		return proto.MoveSessionResponse{}, fmt.Errorf("move to %s: %w", pre.NodeName, err)
	}

	// The destination owns the session now. The local copy stays as a
	// read-only replica that replication keeps current.
	q := db.New(ws.DB())
	if err := q.SetSessionOwner(ctx, db.SetSessionOwnerParams{
		ID:        sess.ID,
		OwnerNode: sql.NullString{String: req.TargetNode, Valid: true},
	}); err != nil {
		return proto.MoveSessionResponse{}, fmt.Errorf("moved, but failed to release local ownership: %w", err)
	}
	_ = q.SetSessionMovedTo(ctx, db.SetSessionMovedToParams{
		ID:          sess.ID,
		MovedToNode: sql.NullString{String: pre.NodeName, Valid: true},
	})
	slog.Info("Session moved", "session", sess.ID, "to", pre.NodeName, "plan", pre.Plan, "root", cmp.Or(res.Root, destRoot))
	return proto.MoveSessionResponse{
		TargetNode:     req.TargetNode,
		TargetNodeName: pre.NodeName,
		Root:           cmp.Or(res.Root, destRoot),
		SessionID:      sess.ID,
		Plan:           pre.Plan,
		BackupPath:     res.BackupPath,
		Resumed:        res.Resumed,
		Installs:       res.Installs,
	}, nil
}

func waitIdle(ctx context.Context, ws *Workspace, sessionID string, limit time.Duration) error {
	deadline := time.Now().Add(limit)
	for ws.AgentCoordinator.IsSessionBusy(sessionID) {
		if time.Now().After(deadline) {
			return errors.New("timed out pausing the running turn")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	return nil
}

// attachedAt returns the attached workspace hosting root, if any.
func (b *Backend) attachedAt(root string) (*Workspace, bool) {
	b.mu.Lock()
	id, ok := b.pathIndex[root]
	if !ok {
		id, ok = b.pathIndex[pathKey(root)]
	}
	b.mu.Unlock()
	if !ok {
		return nil, false
	}
	return b.workspaces.Get(id)
}

// TransferPreflight decides, without changing anything, how this node
// would receive a session rooted at req.Root.
func (b *Backend) TransferPreflight(ctx context.Context, req proto.TransferPreflightRequest) (proto.TransferPreflightResponse, error) {
	if req.SchemaVersion != db.LatestSchemaVersion() {
		return proto.TransferPreflightResponse{}, fmt.Errorf("%w (source %d, here %d)", transfer.ErrSchemaMismatch, req.SchemaVersion, db.LatestSchemaVersion())
	}
	if !filepath.IsAbs(req.Root) {
		return proto.TransferPreflightResponse{}, errors.New("root must be absolute")
	}
	// The check runs here on the destination, so a home-relative root maps
	// under this node's own home.
	root := transfer.DestRoot(req.Root, req.RootHomeRel, transferHome())
	steps := b.beginIncoming("preflight", req.SessionID, root)
	defer steps.end()
	steps.to("checking session ownership")
	if err := b.checkNotOwnedHere(ctx, root, req.SessionID); err != nil {
		return proto.TransferPreflightResponse{}, err
	}
	steps.to("checking the destination path")
	if err := transfer.CheckWritable(root); err != nil {
		return proto.TransferPreflightResponse{}, err
	}
	steps.to("inspecting destination")
	dest, err := transfer.InspectDest(ctx, root, ".crush")
	if err != nil {
		return proto.TransferPreflightResponse{}, err
	}
	plan, err := transfer.Decide(dest, req.Git, root, req.OnConflict)
	if err != nil {
		return proto.TransferPreflightResponse{}, err
	}
	if plan == transfer.PlanBackup {
		steps.to("closing the destination workspace")
		if ws, attached := b.attachedAt(root); attached && !b.closeIfUnused(ws) {
			return proto.TransferPreflightResponse{}, transfer.ErrDestinationBusy
		}
	}
	resp := proto.TransferPreflightResponse{Plan: plan, Root: root}
	if plan == transfer.PlanOverlay || plan == transfer.PlanBackup {
		steps.to("indexing existing files")
		opts := transfer.TreeOptions{DataDirRel: ".crush", Excludes: transfer.DefaultExcludes, Overlay: plan == transfer.PlanOverlay}
		opts.Ignored = transfer.GitIgnored(ctx, root)
		resp.Have = transfer.IndexTree(ctx, root, opts)
	}
	if cb := b.clusterBridge(); cb != nil {
		resp.NodeID, resp.NodeName = cb.NodeID(), cb.NodeName()
	}
	return resp, nil
}

// checkNotOwnedHere refuses a move onto a node that already has the
// session active (it would create two owners). An archived copy left by
// an earlier move away from this node is fine: it is replaced.
func (b *Backend) checkNotOwnedHere(ctx context.Context, root, sessionID string) error {
	dataDir := filepath.Join(root, ".crush")
	if ws, ok := b.attachedAt(root); ok {
		dataDir = ws.Cfg.Config().Options.DataDirectory
	}
	conn, err := db.OpenReadOnly(dataDir)
	if err != nil || conn == nil {
		return nil
	}
	defer conn.Close()
	var owner, movedTo sql.NullString
	err = conn.QueryRowContext(ctx, `SELECT owner_node, moved_to_node FROM sessions WHERE id = ?`, sessionID).Scan(&owner, &movedTo)
	if err != nil {
		return nil // Not present (or unreadable): nothing to protect.
	}
	if b.ownedHere(owner.String) && !movedTo.Valid {
		return transfer.ErrSessionOwned
	}
	return nil
}

// ImportTransfer receives a bundle streamed by another node.
func (b *Backend) ImportTransfer(ctx context.Context, r io.Reader, plan transfer.Plan, resume bool) (proto.TransferImportResponse, error) {
	steps := b.beginIncoming("import", "", "")
	defer steps.end()
	steps.to("receiving")
	params := transfer.ImportParams{Plan: plan, Home: transferHome()}
	params.Check = func(m transfer.Manifest) error {
		if m.SchemaVersion != db.LatestSchemaVersion() {
			return transfer.ErrSchemaMismatch
		}
		return b.checkNotOwnedHere(ctx, params.ResolveRoot(m), m.SessionID)
	}
	res, err := transfer.Import(ctx, r, transfer.ImportParams{
		Plan:  params.Plan,
		Home:  params.Home,
		Check: params.Check,
		OpenDB: func(ctx context.Context, dataDir string) (*sql.DB, func(), error) {
			conn, err := db.Connect(ctx, dataDir, db.WithDataDirLock(true))
			if err != nil {
				return nil, nil, err
			}
			return conn, func() { _ = db.Release(dataDir) }, nil
		},
	})
	if err != nil {
		slog.Error("Incoming transfer failed", "step", steps.step, "error", err)
		return proto.TransferImportResponse{}, err
	}
	m := res.Manifest
	root := cmp.Or(res.Root, filepath.Clean(m.Root))
	steps.to("registering " + root)
	dataDir := filepath.Join(root, filepath.FromSlash(m.DataDirRel))

	// The imported copy is the live one: clear any moved/archived marks
	// carried over from an earlier hop.
	if conn, err := db.Connect(ctx, dataDir, db.WithDataDirLock(true)); err == nil {
		_, _ = conn.ExecContext(ctx, `UPDATE sessions SET owner_node = NULL, moved_to_node = NULL WHERE id = ? OR parent_session_id = ?`, m.SessionID, m.SessionID)
		_ = db.Release(dataDir)
	}
	if b.registry != nil {
		if err := b.registry.Add(registry.Entry{Root: root, DataDir: dataDir}); err != nil {
			slog.Warn("Failed to register imported workspace", "root", root, "error", err)
		}
	}
	out := proto.TransferImportResponse{Root: root, SessionID: m.SessionID, Plan: res.Plan, BackupPath: res.BackupPath}
	if resume && m.WasBusy {
		if err := b.resumeImported(root, m); err != nil {
			slog.Warn("Failed to resume moved session", "session", m.SessionID, "error", err)
		} else {
			out.Resumed = true
		}
	}
	if res.Plan != transfer.PlanDBOnly && len(m.InstallDirs) > 0 {
		out.Installs = startInstalls(root, m.InstallDirs)
	}
	slog.Info("Session received", "session", m.SessionID, "from", m.SourceNodeName, "plan", res.Plan)
	return out, nil
}

func (b *Backend) resumeImported(root string, m transfer.Manifest) error {
	ws, _, err := b.CreateWorkspace(proto.Workspace{Path: root, ClientID: uuid.NewString()})
	if err != nil {
		return err
	}
	here := "this machine"
	if cb := b.clusterBridge(); cb != nil {
		here = cb.NodeName()
	}
	return b.SendMessage(ws.ID, proto.AgentMessage{
		SessionID: m.SessionID,
		Prompt:    fmt.Sprintf(resumePrompt, m.SourceNodeName, here),
	})
}

// closeIfUnused tears ws down when nobody is looking at it — no live
// event streams (clients that merely disconnected recently do not count)
// and no running turn — so its directory can be moved aside. It reports
// whether the workspace is gone.
func (b *Backend) closeIfUnused(ws *Workspace) bool {
	if ws.agentBusy() {
		return false
	}
	ws.clientsMu.Lock()
	for _, cs := range ws.clients {
		if cs.streams > 0 {
			ws.clientsMu.Unlock()
			return false
		}
	}
	for id, cs := range ws.clients {
		if cs.holdTimer != nil {
			cs.holdTimer.Stop()
		}
		cs.closeBridge()
		delete(ws.clients, id)
	}
	ws.clientsMu.Unlock()
	b.teardown(ws)
	_, still := b.attachedAt(ws.resolvedPath)
	return !still
}

// isTransient reports network-level failures worth retrying.
func isTransient(err error) bool {
	var ne net.Error
	if errors.As(err, &ne) {
		return true
	}
	msg := err.Error()
	for _, s := range []string{"TLS handshake timeout", "connection refused", "connection reset", "unreachable", "i/o timeout", "EOF"} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

// transferTracker records moves in flight for progress reporting.
type transferTracker struct {
	mu     sync.Mutex
	active map[string]*proto.TransferStatus
}

func (t *transferTracker) begin(s proto.TransferStatus) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.active == nil {
		t.active = map[string]*proto.TransferStatus{}
	}
	s.StartedAt = time.Now().UnixMilli()
	t.active[s.SessionID] = &s
}

func (t *transferTracker) update(sessionID string, fn func(*proto.TransferStatus)) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if s, ok := t.active[sessionID]; ok {
		fn(s)
	}
}

func (t *transferTracker) end(sessionID string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.active, sessionID)
}

// Transfers lists moves currently running from this node.
func (b *Backend) Transfers() []proto.TransferStatus {
	b.transfers.mu.Lock()
	defer b.transfers.mu.Unlock()
	out := make([]proto.TransferStatus, 0, len(b.transfers.active))
	for _, s := range b.transfers.active {
		out = append(out, *s)
	}
	slices.SortFunc(out, func(a, c proto.TransferStatus) int { return cmp.Compare(a.StartedAt, c.StartedAt) })
	return out
}

// IncomingTransfers lists preflights and imports this node is serving.
func (b *Backend) IncomingTransfers() []proto.TransferStatus {
	b.incoming.mu.Lock()
	defer b.incoming.mu.Unlock()
	out := make([]proto.TransferStatus, 0, len(b.incoming.active))
	for _, s := range b.incoming.active {
		out = append(out, *s)
	}
	return out
}

// incomingSteps records the current step of an incoming preflight or
// import and logs how long each step took.
type incomingSteps struct {
	b       *Backend
	key     string
	session string
	step    string
	start   time.Time
}

func (b *Backend) beginIncoming(kind, sessionID, root string) *incomingSteps {
	key := kind + ":" + sessionID + ":" + uuid.NewString()[:8]
	b.incoming.begin(proto.TransferStatus{SessionID: key, Title: kind, Root: root, Stage: "starting"})
	return &incomingSteps{b: b, key: key, session: sessionID, start: time.Now()}
}

func (s *incomingSteps) to(step string) {
	s.finishStep()
	s.step = step
	s.b.incoming.update(s.key, func(st *proto.TransferStatus) { st.Stage = step })
}

func (s *incomingSteps) finishStep() {
	if s.step != "" {
		slog.Info("Incoming transfer step done", "session", s.session, "step", s.step, "took", time.Since(s.start).Round(time.Millisecond))
	}
	s.start = time.Now()
}

func (s *incomingSteps) end() {
	s.finishStep()
	s.b.incoming.end(s.key)
}

// installTimeout bounds one background dependency install.
const installTimeout = 30 * time.Minute

// startInstalls reinstalls dependencies for package dirs whose
// node_modules was not shipped. Installs run in the background; their
// outcome is logged and never fails the move.
func startInstalls(root string, dirs []string) []transfer.Install {
	plan := transfer.PlanInstalls(root, dirs, nil)
	for _, in := range plan {
		if in.Status != "started" {
			slog.Warn("Skipping dependency install after move", "root", root, "dir", in.Dir, "tool", in.Tool, "reason", in.Error)
			continue
		}
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), installTimeout)
			defer cancel()
			out, err := transfer.RunInstall(ctx, root, in)
			if err != nil {
				slog.Warn("Dependency install after move failed", "root", root, "dir", in.Dir, "tool", in.Tool, "error", err, "output", tail(out, 2000))
				return
			}
			slog.Info("Dependency install after move finished", "root", root, "dir", in.Dir, "tool", in.Tool)
		}()
	}
	return plan
}

func tail(b []byte, n int) string {
	if len(b) > n {
		b = b[len(b)-n:]
	}
	return string(b)
}
