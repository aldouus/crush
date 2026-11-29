package backend

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/taigrr/crush/internal/schedule"
)

func TestBackendScheduleLifecycle(t *testing.T) {
	t.Parallel()
	b, _ := newTestBackend(t)
	path := filepath.Join(t.TempDir(), "schedules.json")
	b.SetSchedulePathForTest(path)
	ws, _ := insertTestWorkspace(t, b, "/proj/a")

	loop, err := b.CreateLoopSchedule(t.Context(), ws.ID, schedule.LoopSpec{
		SessionID: "s1", Prompt: "check", Every: 15 * time.Minute, MaxRuns: 3,
	})
	require.NoError(t, err)
	require.Equal(t, "/proj/a", loop.WorkspaceRoot)

	cron, err := b.CreateCronSchedule(t.Context(), ws.ID, schedule.CronSpec{
		SessionID: "s2", Prompt: "daily", Expr: "@daily",
	})
	require.NoError(t, err)

	_, err = b.CreateLoopSchedule(t.Context(), "missing", schedule.LoopSpec{SessionID: "s1", Prompt: "x", Every: time.Minute})
	require.ErrorIs(t, err, ErrWorkspaceNotFound)

	all, err := b.ListSchedules("")
	require.NoError(t, err)
	require.Len(t, all, 2)
	mine, err := b.ListSchedules("s1")
	require.NoError(t, err)
	require.Len(t, mine, 1)

	// Persisted: a fresh store sees both jobs.
	reloaded, err := schedule.NewStore(path).List()
	require.NoError(t, err)
	require.Len(t, reloaded, 2)

	require.ErrorIs(t, b.DeleteSchedule(cron.ID, "s1"), ErrScheduleNotOwned)
	require.NoError(t, b.SetSchedulePaused(cron.ID, true))
	require.NoError(t, b.DeleteSchedule(cron.ID, "s2"))
	require.NoError(t, b.DeleteSchedule(loop.ID, ""))
	all, err = b.ListSchedules("")
	require.NoError(t, err)
	require.Empty(t, all)
}

func TestFireScheduleWithoutRootIsGone(t *testing.T) {
	t.Parallel()
	b, _ := newTestBackend(t)
	err := b.fireSchedule(t.Context(), schedule.Job{ID: "x", SessionID: "s"})
	require.ErrorIs(t, err, schedule.ErrGone)
}
