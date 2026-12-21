package backend

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/taigrr/crush/internal/db"
	"github.com/taigrr/crush/internal/proto"
	"github.com/taigrr/crush/internal/pubsub"
	"github.com/taigrr/crush/internal/registry"
	"github.com/taigrr/crush/internal/schedule"
	"github.com/taigrr/crush/internal/shell"
)

func addTestJob(t *testing.T, b *Backend, sessionID, root string) schedule.Job {
	t.Helper()
	j, err := schedule.NewLoop(schedule.LoopSpec{SessionID: sessionID, WorkspaceRoot: root, Prompt: "x", Every: time.Hour}, time.Now())
	require.NoError(t, err)
	require.NoError(t, b.schedules().Add(j))
	return j
}

func TestMarkScheduled(t *testing.T) {
	t.Parallel()
	b, _ := newTestBackend(t)
	addTestJob(t, b, "s1", "/p")
	paused := addTestJob(t, b, "s2", "/p")
	require.NoError(t, b.SetSchedulePaused(paused.ID, true))

	shared := []proto.SessionOverview{{ID: "s1"}, {ID: "s2"}, {ID: "s3"}}
	ovs := []proto.WorkspaceOverview{{Root: "/p", Sessions: shared}}
	b.markScheduled(ovs)
	require.True(t, ovs[0].Sessions[0].Scheduled)
	require.False(t, ovs[0].Sessions[1].Scheduled, "paused job is not scheduled")
	require.False(t, ovs[0].Sessions[2].Scheduled)
	require.False(t, shared[0].Scheduled, "shared cache slice must not be mutated")
}

func TestListOverviewsScheduledDetached(t *testing.T) {
	t.Cleanup(db.ResetPool)
	ctx := t.Context()
	dataDir := t.TempDir()
	conn, err := db.Connect(ctx, dataDir)
	require.NoError(t, err)
	_, err = db.New(conn).CreateSession(ctx, db.CreateSessionParams{ID: "s1", Title: "Nightly"})
	require.NoError(t, err)
	require.NoError(t, db.Release(dataDir))
	db.ResetPool()

	b, _ := newTestBackend(t)
	b.registry = registry.NewWithPath(filepath.Join(t.TempDir(), "workspaces.jsonl"))
	require.NoError(t, b.registry.Add(registry.Entry{Root: "/proj/peeked", DataDir: dataDir}))

	ovs, err := b.ListWorkspaceOverviews(ctx)
	require.NoError(t, err)
	require.False(t, ovs[0].Sessions[0].Scheduled)

	j := addTestJob(t, b, "s1", "/proj/peeked")
	ovs, err = b.ListWorkspaceOverviews(ctx)
	require.NoError(t, err)
	require.True(t, ovs[0].Sessions[0].Scheduled)

	jobs, sched, _, _ := b.NodeJobs(ctx)
	require.Empty(t, jobs)
	require.Len(t, sched, 1)
	require.Equal(t, "Nightly", sched[0].Title)
	require.Equal(t, "s1", sched[0].SessionID)

	require.NoError(t, b.SetSchedulePaused(j.ID, true))
	ovs, err = b.ListWorkspaceOverviews(ctx)
	require.NoError(t, err)
	require.False(t, ovs[0].Sessions[0].Scheduled)
	_, sched, _, _ = b.NodeJobs(ctx)
	require.Empty(t, sched)
}

func TestScheduleChangePublishesOverviews(t *testing.T) {
	t.Parallel()
	b, _ := newTestBackend(t)
	b.attention = pubsub.NewBroker[proto.AttentionEvent]()
	b.SetSchedulePathForTest(filepath.Join(t.TempDir(), "schedules.json"))
	ch := b.AttentionEvents(t.Context())
	j := addTestJob(t, b, "s1", "/p")
	require.NoError(t, b.SetSchedulePaused(j.ID, true))
	require.NoError(t, b.DeleteSchedule(j.ID, ""))
	for range 3 {
		select {
		case ev := <-ch:
			require.Equal(t, proto.AttentionOverviews, ev.Payload.Kind)
		case <-time.After(2 * time.Second):
			t.Fatal("no overview event")
		}
	}
}

func TestMarkBackgrounded(t *testing.T) {
	sh, err := shell.GetBackgroundShellManager().Start(t.Context(), t.TempDir(), nil, "sleep 5", "")
	require.NoError(t, err)
	t.Cleanup(func() { _ = shell.GetBackgroundShellManager().Kill(sh.ID) })
	sh.SetSessionID("bg-s1")

	shared := []proto.SessionOverview{{ID: "bg-s1"}, {ID: "bg-s2"}}
	ovs := []proto.WorkspaceOverview{{Root: "/p", Sessions: shared}}
	markBackgrounded(ovs)
	require.True(t, ovs[0].Sessions[0].Backgrounded)
	require.False(t, ovs[0].Sessions[1].Backgrounded)
	require.False(t, shared[0].Backgrounded, "shared cache slice must not be mutated")

	busy := []proto.WorkspaceOverview{{Root: "/p", Sessions: []proto.SessionOverview{{ID: "bg-s1", IsBusy: true}}}}
	markBackgrounded(busy)
	require.False(t, busy[0].Sessions[0].Backgrounded, "busy sessions are not backgrounded")
}
