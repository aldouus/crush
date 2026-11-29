package session

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/taigrr/crush/internal/db"
)

func TestStopReasonPersistsAndInterruptedAtStartup(t *testing.T) {
	dataDir := t.TempDir()
	t.Cleanup(func() {
		require.NoError(t, db.Release(dataDir))
		db.ResetPool()
	})

	conn, err := db.Connect(t.Context(), dataDir)
	require.NoError(t, err)
	sessions := NewService(db.New(conn), conn)

	running, err := sessions.Create(t.Context(), "running")
	require.NoError(t, err)
	require.Equal(t, StopReasonNone, running.StopReason)
	done, err := sessions.Create(t.Context(), "done")
	require.NoError(t, err)

	require.NoError(t, sessions.SetStopReason(t.Context(), running.ID, StopReasonRunning))
	require.NoError(t, sessions.SetStopReason(t.Context(), done.ID, StopReasonCompleted))

	ids, err := sessions.MarkInterrupted(t.Context())
	require.NoError(t, err)
	require.Equal(t, []string{running.ID}, ids)

	got, err := sessions.Get(t.Context(), running.ID)
	require.NoError(t, err)
	require.Equal(t, StopReasonInterrupted, got.StopReason)
	got, err = sessions.Get(t.Context(), done.ID)
	require.NoError(t, err)
	require.Equal(t, StopReasonCompleted, got.StopReason)

	ids, err = sessions.MarkInterrupted(t.Context())
	require.NoError(t, err)
	require.Empty(t, ids)
}
