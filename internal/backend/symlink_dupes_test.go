package backend_test

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/taigrr/crush/internal/backend"
	"github.com/taigrr/crush/internal/config"
	"github.com/taigrr/crush/internal/db"
	"github.com/taigrr/crush/internal/proto"
)

// TestSymlinkedWorkspaceListedOnce reproduces a workspace reachable
// through a symlinked parent: it is attached via one spelling while the
// registry also holds the other (as older builds and replication wrote
// it). The session must be listed once and stay addressable.
func TestSymlinkedWorkspaceListedOnce(t *testing.T) {
	isolateConfigHome(t)
	t.Cleanup(db.ResetPool)
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	realProj := filepath.Join(base, "real", "proj")
	require.NoError(t, os.MkdirAll(realProj, 0o755))
	require.NoError(t, os.Symlink(filepath.Join(base, "real"), filepath.Join(base, "link")))
	linkProj := filepath.Join(base, "link", "proj")
	writeSwarmRolesProject(t, realProj)

	srvCfg, err := config.Init(realProj, "", false)
	require.NoError(t, err)
	b := backend.New(t.Context(), srvCfg, nil)
	t.Cleanup(b.Shutdown)
	regPath := filepath.Join(t.TempDir(), "workspaces.jsonl")
	b.SetRegistryPathForTest(regPath)
	ctx := t.Context()

	dataDir := filepath.Join(realProj, ".crush")
	sid := uuid.New().String()
	conn, err := db.Connect(ctx, dataDir)
	require.NoError(t, err)
	q := db.New(conn)
	_, err = q.CreateSession(ctx, db.CreateSessionParams{ID: sid, Title: "target"})
	require.NoError(t, err)
	_, err = q.SetSessionSwarmIdentity(ctx, db.SetSessionSwarmIdentityParams{
		ID:     sid,
		Color:  sql.NullString{String: "lavender", Valid: true},
		Animal: sql.NullString{String: "cricket", Valid: true},
	})
	require.NoError(t, err)
	require.NoError(t, db.Release(dataDir))

	// A raw, pre-canonicalization registry line under the symlink.
	raw := fmt.Sprintf("{\"root\":%q,\"data_dir\":%q,\"last_used\":0}\n", linkProj, filepath.Join(linkProj, ".crush"))
	require.NoError(t, os.WriteFile(regPath, []byte(raw), 0o600))

	cid := uuid.New().String()
	ws, _, err := b.CreateWorkspace(proto.Workspace{ClientID: cid, Path: linkProj})
	require.NoError(t, err)
	require.NoError(t, b.AddRegistryEntryForTest(realProj, dataDir))

	assertOne := func(phase string) {
		list, err := b.ListSessionStatuses(ctx, backend.SessionListFilter{})
		require.NoError(t, err)
		n := 0
		for _, e := range list {
			if e.SessionID == sid {
				n++
			}
		}
		require.Equal(t, 1, n, phase+": session listed once")
		for _, addr := range []string{sid, "lavender-cricket", "lavender-cricket-" + sid[len(sid)-4:]} {
			got, err := b.LookupLocalSwarmAddress(ctx, addr)
			require.NoError(t, err, phase+" "+addr)
			require.Equal(t, sid, got.SessionID, phase+" "+addr)
		}
	}
	assertOne("attached")

	require.NoError(t, b.DeleteWorkspace(ws.ID, cid))
	assertOne("detached")
}
