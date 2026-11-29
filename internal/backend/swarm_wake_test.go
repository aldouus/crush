package backend_test

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/taigrr/crush/internal/backend"
	"github.com/taigrr/crush/internal/config"
	"github.com/taigrr/crush/internal/db"
	"github.com/taigrr/crush/internal/proto"
)

// TestSwarmResolveAndWake covers multi-word animals and archived
// resurrection in an attached workspace, then delivery to a session whose
// workspace went to sleep (torn down) after a cluster lookup reported it
// by root only.
func TestSwarmResolveAndWake(t *testing.T) {
	isolateConfigHome(t)
	wd := t.TempDir()
	writeSwarmRolesProject(t, wd)
	srvCfg, err := config.Init(wd, "", false)
	require.NoError(t, err)
	b := backend.New(t.Context(), srvCfg, nil)
	t.Cleanup(b.Shutdown)
	ctx := t.Context()

	// Seed the session as existing rows store it: animal with a space.
	dataDir := filepath.Join(wd, ".crush")
	sid := uuid.New().String()
	conn, err := db.Connect(ctx, dataDir)
	require.NoError(t, err)
	q := db.New(conn)
	_, err = q.CreateSession(ctx, db.CreateSessionParams{ID: sid, Title: "target"})
	require.NoError(t, err)
	_, err = q.SetSessionSwarmIdentity(ctx, db.SetSessionSwarmIdentityParams{
		ID:     sid,
		Color:  sql.NullString{String: "lime", Valid: true},
		Animal: sql.NullString{String: "crane fly", Valid: true},
	})
	require.NoError(t, err)
	require.NoError(t, db.Release(dataDir))

	cid := uuid.New().String()
	ws, _, err := b.CreateWorkspace(proto.Workspace{ClientID: cid, Path: wd, DataDir: dataDir})
	require.NoError(t, err)
	keep, _, err := b.CreateWorkspace(proto.Workspace{ClientID: uuid.New().String(), Path: t.TempDir()})
	require.NoError(t, err)
	require.NotEqual(t, ws.ID, keep.ID)

	sess, err := ws.Sessions.Get(ctx, sid)
	require.NoError(t, err)
	require.Equal(t, "crane fly", sess.Animal)
	short := sess.ID[len(sess.ID)-4:]

	for _, addr := range []string{"lime-crane-fly-" + short, "lime crane fly " + short} {
		got, err := b.LookupSwarmAddress(ctx, addr)
		require.NoError(t, err, addr)
		require.Equal(t, sess.ID, got.SessionID, addr)
	}
	target, err := b.ResolveSwarmTarget(ctx, sess.ID)
	require.NoError(t, err)
	require.Equal(t, "lime-crane-fly-"+short, target.Address)

	require.NoError(t, ws.Sessions.Archive(ctx, sess.ID))
	got, err := b.LookupSwarmAddress(ctx, "lime-crane-fly")
	require.NoError(t, err, "archived sessions resolve by color-animal")
	require.True(t, got.Archived)

	// The workspace sleeps; a remote node's lookup reports root only.
	require.NoError(t, b.DeleteWorkspace(ws.ID, cid))
	_, err = b.GetWorkspace(ws.ID)
	require.Error(t, err, "workspace must be torn down")
	got, err = b.LookupLocalSwarmAddress(ctx, "lime-crane-fly-"+short)
	require.NoError(t, err)
	require.Empty(t, got.WorkspaceID)
	require.NotEmpty(t, got.WorkspaceRoot)
	require.True(t, got.Archived)

	res, err := b.DeliverRemoteSwarm(ctx, got, proto.SwarmMessage{Text: "wake up", Body: "wake up"}, "")
	require.NoError(t, err)
	require.NotEmpty(t, res.WorkspaceID, "delivery reattaches the sleeping workspace")
	woke, err := b.GetWorkspace(res.WorkspaceID)
	require.NoError(t, err)
	s, err := woke.Sessions.Get(ctx, sess.ID)
	require.NoError(t, err)
	require.Zero(t, s.ArchivedAt, "delivery resurrects the archived session")
}
