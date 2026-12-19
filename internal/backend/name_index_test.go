package backend

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/taigrr/crush/internal/db"
	"github.com/taigrr/crush/internal/registry"
	"github.com/taigrr/crush/internal/swarm"
)

func addDetachedSession(t *testing.T, dataDir, id string) {
	t.Helper()
	conn, err := db.Connect(t.Context(), dataDir)
	require.NoError(t, err)
	_, err = db.New(conn).CreateSession(t.Context(), db.CreateSessionParams{ID: id, Title: id})
	require.NoError(t, err)
	require.NoError(t, db.Release(dataDir))
	db.ResetPool()
}

func lookupByID(t *testing.T, b *Backend, id string) []SwarmLookupResult {
	t.Helper()
	addr, ok := swarm.ParseAddress(id)
	require.True(t, ok)
	return b.lookupNameIndex(t.Context(), addr)
}

// TestNameIndexSeesNewDetachedSession verifies a session written to an
// already indexed detached database by another process is found on the
// next lookup, not only after the background refresh.
func TestNameIndexSeesNewDetachedSession(t *testing.T) {
	t.Cleanup(db.ResetPool)
	first, second := uuid.NewString(), uuid.NewString()
	dataDir := newDetachedWorkspaceDB(t, first)
	b := newTestBackendWithRegistry(t)
	require.NoError(t, b.registry.Add(registry.Entry{Root: "/proj/detached", DataDir: dataDir}))

	require.Len(t, lookupByID(t, b, first), 1)
	require.Empty(t, lookupByID(t, b, second))

	addDetachedSession(t, dataDir, second)
	got := lookupByID(t, b, second)
	require.Len(t, got, 1)
	require.Equal(t, "/proj/detached", got[0].WorkspaceRoot)
}

// TestNameIndexDirtyLifecycle verifies a teardown mark forces a re-read
// that then clears it.
func TestNameIndexDirtyLifecycle(t *testing.T) {
	t.Cleanup(db.ResetPool)
	dataDir := newDetachedWorkspaceDB(t, uuid.NewString())
	b := newTestBackendWithRegistry(t)
	isDirty := func() bool {
		b.names.mu.RLock()
		defer b.names.mu.RUnlock()
		_, dirty := b.names.dirty[pathKey(dataDir)]
		return dirty
	}

	b.markNameDirDirty(dataDir)
	require.True(t, isDirty())
	b.refreshNameDir(t.Context(), "/proj/detached", dataDir, false)
	require.True(t, isDirty(), "an unchanged background pass must not clear a mark")
	b.refreshNameDir(t.Context(), "/proj/detached", dataDir, true)
	require.False(t, isDirty())
}
