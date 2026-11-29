package backend

import (
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/taigrr/crush/internal/db"
	"github.com/taigrr/crush/internal/registry"
)

type peekSession struct {
	id, color, animal string
	archived          bool
}

// newDetachedSwarmDB builds a detached workspace database whose sessions
// carry the given swarm identities, stored exactly as written (multi-word
// animals keep their spaces, as existing rows do).
func newDetachedSwarmDB(t *testing.T, sessions ...peekSession) string {
	t.Helper()
	ctx := t.Context()
	dataDir := t.TempDir()
	conn, err := db.Connect(ctx, dataDir)
	require.NoError(t, err)
	q := db.New(conn)
	for _, s := range sessions {
		_, err = q.CreateSession(ctx, db.CreateSessionParams{ID: s.id, Title: s.id})
		require.NoError(t, err)
		_, err = q.SetSessionSwarmIdentity(ctx, db.SetSessionSwarmIdentityParams{
			ID:     s.id,
			Color:  sql.NullString{String: s.color, Valid: true},
			Animal: sql.NullString{String: s.animal, Valid: true},
		})
		require.NoError(t, err)
		if s.archived {
			require.NoError(t, q.ArchiveSession(ctx, s.id))
		}
	}
	require.NoError(t, db.Release(dataDir))
	db.ResetPool()
	return dataDir
}

func TestSwarmLookupDetachedAddressForms(t *testing.T) {
	t.Cleanup(db.ResetPool)
	dataDir := newDetachedSwarmDB(t,
		peekSession{id: "s-crane-091d", color: "lime", animal: "crane fly"},
		peekSession{id: "s-fox-aaaa", color: "red", animal: "fox", archived: true},
		peekSession{id: "s-owl-aaa1", color: "blue", animal: "owl", archived: true},
		peekSession{id: "s-owl-bbb2", color: "blue", animal: "owl"},
		peekSession{id: "s-cat-1111", color: "tan", animal: "cat", archived: true},
		peekSession{id: "s-cat-2222", color: "tan", animal: "cat", archived: true},
	)
	b := newTestBackendWithRegistry(t)
	require.NoError(t, b.registry.Add(registry.Entry{Root: "/proj/sleeping", DataDir: dataDir}))
	ctx := t.Context()

	for _, addr := range []string{"lime-crane-fly", "lime crane fly", "lime-crane-fly-091d", "LIME-Crane fly-091D"} {
		res, err := b.LookupLocalSwarmAddress(ctx, addr)
		require.NoError(t, err, addr)
		require.Equal(t, "s-crane-091d", res.SessionID, addr)
		require.Equal(t, "/proj/sleeping", res.WorkspaceRoot, addr)
		require.Empty(t, res.WorkspaceID, "lookups never boot detached workspaces")
	}

	res, err := b.LookupLocalSwarmAddress(ctx, "red-fox")
	require.NoError(t, err, "archived sessions resolve by color-animal")
	require.True(t, res.Archived)
	require.Equal(t, "s-fox-aaaa", res.SessionID)

	res, err = b.LookupLocalSwarmAddress(ctx, "blue-owl")
	require.NoError(t, err, "a live match wins over an archived one")
	require.Equal(t, "s-owl-bbb2", res.SessionID)
	require.False(t, res.Archived)

	res, err = b.LookupLocalSwarmAddress(ctx, "blue-owl-aaa1")
	require.NoError(t, err, "the shorthash still selects the archived one")
	require.Equal(t, "s-owl-aaa1", res.SessionID)

	_, err = b.LookupLocalSwarmAddress(ctx, "tan-cat")
	require.ErrorIs(t, err, ErrSwarmAddressAmbiguous)

	res, err = b.LookupLocalSwarmAddress(ctx, "s-fox-aaaa")
	require.Error(t, err, "short ids are not raw session ids")
	require.Empty(t, res.SessionID)
}

func TestSwarmLookupClusterPreferenceAndSilence(t *testing.T) {
	t.Cleanup(db.ResetPool)
	dataDir := newDetachedSwarmDB(t, peekSession{id: "s-fox-aaaa", color: "red", animal: "fox", archived: true})
	b := newTestBackendWithRegistry(t)
	require.NoError(t, b.registry.Add(registry.Entry{Root: "/proj/sleeping", DataDir: dataDir}))
	fb := &fakeBridge{}
	b.SetClusterBridge(fb)
	ctx := t.Context()

	// A live session on another node wins over a local archived one.
	fb.lookup = []SwarmLookupResult{{NodeID: "mini", WorkspaceRoot: "/remote", SessionID: "remote-fox"}}
	res, err := b.LookupSwarmAddress(ctx, "red-fox")
	require.NoError(t, err)
	require.Equal(t, "mini", res.NodeID)

	// Only archived matches anywhere: ambiguous across nodes.
	fb.lookup = []SwarmLookupResult{{NodeID: "mini", WorkspaceRoot: "/remote", SessionID: "remote-fox", Archived: true}}
	_, err = b.LookupSwarmAddress(ctx, "red-fox")
	require.ErrorIs(t, err, ErrSwarmAddressAmbiguous)

	// Nothing matched and a node stayed silent: the error names it.
	fb.lookup = nil
	fb.lookupErr = &SwarmNodesSilentError{Nodes: []string{"mini1"}, Window: 1500 * time.Millisecond}
	_, err = b.LookupSwarmAddress(ctx, "green-yak")
	require.ErrorIs(t, err, ErrSwarmAddressNotFound)
	require.ErrorContains(t, err, "no match locally; node mini1 did not answer within 1.5s")
}
