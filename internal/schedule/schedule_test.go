package schedule

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

type recorder struct {
	mu    sync.Mutex
	fired []Job
	err   error
}

func (r *recorder) fire(_ context.Context, j Job) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.fired = append(r.fired, j)
	return r.err
}

func (r *recorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.fired)
}

func newTestScheduler(t *testing.T) (*Scheduler, *fakeClock, *recorder, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "schedules.json")
	clock := &fakeClock{t: time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)}
	rec := &recorder{}
	return NewScheduler(NewStore(path), rec.fire, clock.Now), clock, rec, path
}

func TestNewLoopValidation(t *testing.T) {
	t.Parallel()
	now := time.Now()
	_, err := NewLoop(LoopSpec{Prompt: "x", Every: time.Minute}, now)
	require.ErrorIs(t, err, ErrSessionNeeded)
	_, err = NewLoop(LoopSpec{SessionID: "s", Every: time.Minute}, now)
	require.ErrorIs(t, err, ErrInvalid)
	_, err = NewLoop(LoopSpec{SessionID: "s", Prompt: "x"}, now)
	require.ErrorIs(t, err, ErrInvalid)
	_, err = NewLoop(LoopSpec{SessionID: "s", Prompt: "x", Every: time.Second}, now)
	require.ErrorIs(t, err, ErrInvalid)

	j, err := NewLoop(LoopSpec{SessionID: "s", Prompt: "x", Delay: time.Minute}, now)
	require.NoError(t, err)
	require.Equal(t, 1, j.MaxRuns)
	require.Equal(t, now.Add(time.Minute), j.NextRun)
}

func TestNewCronValidation(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 1, 1, 12, 30, 0, 0, time.UTC)
	_, err := NewCron(CronSpec{SessionID: "s", Prompt: "x", Expr: "not cron"}, now)
	require.ErrorIs(t, err, ErrInvalid)
	j, err := NewCron(CronSpec{SessionID: "s", Prompt: "x", Expr: "0 * * * *"}, now)
	require.NoError(t, err)
	require.Equal(t, time.Date(2026, 1, 1, 13, 0, 0, 0, time.UTC), j.NextRun)
	j, err = NewCron(CronSpec{SessionID: "s", Prompt: "x", Expr: "@daily"}, now)
	require.NoError(t, err)
	require.Equal(t, time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC), j.NextRun)
}

func TestLoopFiresRepeatedlyUntilMaxRuns(t *testing.T) {
	t.Parallel()
	s, clock, rec, _ := newTestScheduler(t)
	j, err := NewLoop(LoopSpec{SessionID: "s", Prompt: "check", Every: 15 * time.Minute, MaxRuns: 2}, clock.Now())
	require.NoError(t, err)
	require.NoError(t, s.Add(j))

	s.Tick(t.Context())
	require.Equal(t, 0, rec.count())

	clock.Advance(15 * time.Minute)
	s.Tick(t.Context())
	require.Equal(t, 1, rec.count())
	jobs, err := s.Store().List()
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	require.Equal(t, 1, jobs[0].Runs)
	require.Equal(t, clock.Now().Add(15*time.Minute), jobs[0].NextRun)

	clock.Advance(15 * time.Minute)
	s.Tick(t.Context())
	require.Equal(t, 2, rec.count())
	jobs, err = s.Store().List()
	require.NoError(t, err)
	require.Empty(t, jobs, "loop removed after max runs")
}

func TestOneShotLoopRemovedAfterFire(t *testing.T) {
	t.Parallel()
	s, clock, rec, _ := newTestScheduler(t)
	j, err := NewLoop(LoopSpec{SessionID: "s", Prompt: "x", Delay: time.Minute}, clock.Now())
	require.NoError(t, err)
	require.NoError(t, s.Add(j))
	clock.Advance(2 * time.Minute)
	s.Tick(t.Context())
	s.Tick(t.Context())
	require.Equal(t, 1, rec.count())
	jobs, _ := s.Store().List()
	require.Empty(t, jobs)
}

func TestCancelStopsFiring(t *testing.T) {
	t.Parallel()
	s, clock, rec, _ := newTestScheduler(t)
	j, err := NewLoop(LoopSpec{SessionID: "s", Prompt: "x", Every: time.Minute}, clock.Now())
	require.NoError(t, err)
	require.NoError(t, s.Add(j))
	require.NoError(t, s.Remove(j.ID))
	require.ErrorIs(t, s.Remove(j.ID), ErrNotFound)
	clock.Advance(time.Hour)
	s.Tick(t.Context())
	require.Equal(t, 0, rec.count())
}

func TestPauseAndResume(t *testing.T) {
	t.Parallel()
	s, clock, rec, _ := newTestScheduler(t)
	j, err := NewLoop(LoopSpec{SessionID: "s", Prompt: "x", Every: time.Minute}, clock.Now())
	require.NoError(t, err)
	require.NoError(t, s.Add(j))
	require.NoError(t, s.SetPaused(j.ID, true))
	clock.Advance(time.Hour)
	s.Tick(t.Context())
	require.Equal(t, 0, rec.count())

	require.NoError(t, s.SetPaused(j.ID, false))
	s.Tick(t.Context())
	require.Equal(t, 0, rec.count(), "resume reschedules from now instead of firing")
	clock.Advance(time.Minute)
	s.Tick(t.Context())
	require.Equal(t, 1, rec.count())
}

func TestPersistenceAndMissedRunsFireOnce(t *testing.T) {
	t.Parallel()
	s, clock, _, path := newTestScheduler(t)
	j, err := NewCron(CronSpec{SessionID: "s", WorkspaceRoot: "/w", Prompt: "hourly", Expr: "@hourly"}, clock.Now())
	require.NoError(t, err)
	require.NoError(t, s.Add(j))

	// Simulate a restart many hours later with a fresh store.
	clock.Advance(10 * time.Hour)
	rec := &recorder{}
	s2 := NewScheduler(NewStore(path), rec.fire, clock.Now)
	jobs, err := s2.Store().List()
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	require.Equal(t, "/w", jobs[0].WorkspaceRoot)

	s2.Tick(t.Context())
	s2.Tick(t.Context())
	require.Equal(t, 1, rec.count(), "missed runs collapse into a single wake-up")
	jobs, _ = s2.Store().List()
	require.True(t, jobs[0].NextRun.After(clock.Now()))
}

func TestFireGoneRemovesJob(t *testing.T) {
	t.Parallel()
	s, clock, rec, _ := newTestScheduler(t)
	rec.err = ErrGone
	j, err := NewLoop(LoopSpec{SessionID: "s", Prompt: "x", Every: time.Minute}, clock.Now())
	require.NoError(t, err)
	require.NoError(t, s.Add(j))
	clock.Advance(time.Minute)
	s.Tick(t.Context())
	jobs, _ := s.Store().List()
	require.Empty(t, jobs)
}

func TestWakePromptMarked(t *testing.T) {
	t.Parallel()
	j := Job{ID: "abc", Kind: KindLoop, Every: "15m0s", MaxRuns: 3, Prompt: "check CI"}
	p := WakePrompt(j)
	require.Contains(t, p, "[scheduled wake-up]")
	require.Contains(t, p, "run 1 of 3")
	require.Contains(t, p, "check CI")
}

func TestActiveSessionsIndex(t *testing.T) {
	t.Parallel()
	s, clock, _, path := newTestScheduler(t)
	var changes int
	var mu sync.Mutex
	s.Store().OnChange(func() { mu.Lock(); changes++; mu.Unlock() })
	changed := func() int { mu.Lock(); defer mu.Unlock(); return changes }

	active, err := s.Store().ActiveSessions()
	require.NoError(t, err)
	require.Empty(t, active)

	a, err := NewLoop(LoopSpec{SessionID: "a", Prompt: "x", Every: time.Minute}, clock.Now())
	require.NoError(t, err)
	b, err := NewCron(CronSpec{SessionID: "b", Prompt: "x", Expr: "@daily"}, clock.Now())
	require.NoError(t, err)
	require.NoError(t, s.Add(a))
	require.NoError(t, s.Add(b))
	require.Equal(t, 2, changed())

	active, err = s.Store().ActiveSessions()
	require.NoError(t, err)
	require.Equal(t, map[string]bool{"a": true, "b": true}, active)

	require.NoError(t, s.SetPaused(b.ID, true))
	require.Equal(t, 3, changed())
	active, _ = s.Store().ActiveSessions()
	require.Equal(t, map[string]bool{"a": true}, active, "paused job is not scheduled")

	require.NoError(t, s.SetPaused(b.ID, false))
	active, _ = s.Store().ActiveSessions()
	require.True(t, active["b"])

	clock.Advance(time.Minute)
	s.Tick(t.Context())
	require.Equal(t, 5, changed(), "firing a job reports a change")

	require.NoError(t, s.Remove(a.ID))
	active, _ = s.Store().ActiveSessions()
	require.Equal(t, map[string]bool{"b": true}, active)

	reloaded, err := NewStore(path).ActiveSessions()
	require.NoError(t, err)
	require.Equal(t, map[string]bool{"b": true}, reloaded, "index rebuilt on load")
}
