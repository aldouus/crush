package tools

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/taigrr/crush/internal/schedule"
)

type fakeScheduleBackend struct {
	jobs []schedule.Job
}

func (f *fakeScheduleBackend) CreateLoopSchedule(_ context.Context, _ string, spec schedule.LoopSpec) (schedule.Job, error) {
	j, err := schedule.NewLoop(spec, time.Now())
	if err == nil {
		f.jobs = append(f.jobs, j)
	}
	return j, err
}

func (f *fakeScheduleBackend) CreateCronSchedule(_ context.Context, _ string, spec schedule.CronSpec) (schedule.Job, error) {
	j, err := schedule.NewCron(spec, time.Now())
	if err == nil {
		f.jobs = append(f.jobs, j)
	}
	return j, err
}

func (f *fakeScheduleBackend) ListSchedules(sessionID string) ([]schedule.Job, error) {
	var out []schedule.Job
	for _, j := range f.jobs {
		if j.SessionID == sessionID {
			out = append(out, j)
		}
	}
	return out, nil
}

func (f *fakeScheduleBackend) DeleteSchedule(id, owner string) error {
	for i, j := range f.jobs {
		if j.ID == id {
			if j.SessionID != owner {
				return schedule.ErrInvalid
			}
			f.jobs = append(f.jobs[:i], f.jobs[i+1:]...)
			return nil
		}
	}
	return schedule.ErrNotFound
}

func TestLoopAndCronTools(t *testing.T) {
	t.Parallel()
	be := &fakeScheduleBackend{}
	ctx := context.WithValue(t.Context(), SessionIDContextKey, "sess")

	resp, err := runLoop(ctx, be, "ws", LoopParams{Action: "create", Prompt: "check CI", Every: "15m", MaxRuns: 4})
	require.NoError(t, err)
	require.False(t, resp.IsError, resp.Content)
	require.Contains(t, resp.Content, "every 15m0s")

	resp, err = runLoop(ctx, be, "ws", LoopParams{Action: "create", Prompt: "x", Every: "soon"})
	require.NoError(t, err)
	require.True(t, resp.IsError)

	resp, err = runCron(ctx, be, "ws", CronParams{Action: "create", Prompt: "daily", Schedule: "0 9 * * *"})
	require.NoError(t, err)
	require.False(t, resp.IsError, resp.Content)

	resp, err = runCron(ctx, be, "ws", CronParams{Action: "create", Prompt: "bad", Schedule: "nope"})
	require.NoError(t, err)
	require.True(t, resp.IsError)

	resp, err = runLoop(ctx, be, "ws", LoopParams{Action: "list"})
	require.NoError(t, err)
	require.Contains(t, resp.Content, "check CI")
	require.Contains(t, resp.Content, "daily")

	resp, err = runLoop(ctx, be, "ws", LoopParams{Action: "cancel", ID: be.jobs[0].ID})
	require.NoError(t, err)
	require.False(t, resp.IsError, resp.Content)
	require.Len(t, be.jobs, 1)

	resp, err = runCron(ctx, be, "ws", CronParams{Action: "cancel", ID: "all"})
	require.NoError(t, err)
	require.Contains(t, resp.Content, "Cancelled 1")
	require.Empty(t, be.jobs)

	resp, err = runLoop(context.Background(), be, "ws", LoopParams{Action: "list"})
	require.NoError(t, err)
	require.True(t, resp.IsError)
}
