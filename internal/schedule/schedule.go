// Package schedule implements scheduled session wake-ups: interval loops
// and cron jobs that deliver a prompt to a session when they fire. Jobs are
// persisted to a JSON file in the global data directory so they survive
// restarts; the [Scheduler] fires them and the backend supplies delivery.
package schedule

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/robfig/cron/v3"
)

// Kind distinguishes interval loops from cron jobs.
type Kind string

const (
	// KindLoop is a delay or fixed-interval wake-up.
	KindLoop Kind = "loop"
	// KindCron is a wake-up driven by a standard cron expression.
	KindCron Kind = "cron"
)

// MinInterval is the shortest allowed loop interval or delay.
const MinInterval = 10 * time.Second

// Common errors.
var (
	ErrNotFound      = errors.New("schedule not found")
	ErrInvalid       = errors.New("invalid schedule")
	ErrSessionNeeded = errors.New("session id is required")
)

// Job is a persisted scheduled wake-up.
type Job struct {
	ID            string `json:"id"`
	Kind          Kind   `json:"kind"`
	SessionID     string `json:"session_id"`
	WorkspaceRoot string `json:"workspace_root"`
	Prompt        string `json:"prompt"`
	Every         string `json:"every,omitempty"`
	Cron          string `json:"cron,omitempty"`
	MaxRuns       int    `json:"max_runs,omitempty"`
	Runs          int    `json:"runs"`
	Paused        bool   `json:"paused"`
	// PermissionPolicy is the turn permission policy captured when the
	// job was created, so headless deny-mode callers stay denied.
	PermissionPolicy string    `json:"permission_policy,omitempty"`
	CreatedAt        time.Time `json:"created_at"`
	NextRun          time.Time `json:"next_run"`
	LastRun          time.Time `json:"last_run,omitzero"`
}

// Describe returns a short human-readable schedule description.
func (j Job) Describe() string {
	var desc string
	switch j.Kind {
	case KindCron:
		desc = "cron " + j.Cron
	default:
		if j.Every == "" {
			desc = "once"
		} else {
			desc = "every " + j.Every
		}
	}
	if j.MaxRuns > 0 {
		desc += fmt.Sprintf(" (%d/%d runs)", j.Runs, j.MaxRuns)
	}
	return desc
}

// next computes the next fire time strictly after now. ok is false when the
// job has no further runs.
func (j Job) next(now time.Time) (time.Time, bool) {
	if j.MaxRuns > 0 && j.Runs >= j.MaxRuns {
		return time.Time{}, false
	}
	switch j.Kind {
	case KindCron:
		sched, err := ParseCron(j.Cron)
		if err != nil {
			return time.Time{}, false
		}
		return sched.Next(now), true
	default:
		if j.Every == "" {
			return time.Time{}, false
		}
		d, err := time.ParseDuration(j.Every)
		if err != nil || d <= 0 {
			return time.Time{}, false
		}
		return now.Add(d), true
	}
}

// ParseCron parses a standard five-field cron expression (descriptors such
// as @hourly and @daily are also accepted).
func ParseCron(expr string) (cron.Schedule, error) {
	sched, err := cron.ParseStandard(strings.TrimSpace(expr))
	if err != nil {
		return nil, fmt.Errorf("%w: cron %q: %v", ErrInvalid, expr, err)
	}
	return sched, nil
}

// LoopSpec describes a new loop job.
type LoopSpec struct {
	SessionID     string
	WorkspaceRoot string
	Prompt        string
	// Delay before the first wake-up. Defaults to Every when zero.
	Delay time.Duration
	// Every is the repeat interval; zero means a one-shot wake-up.
	Every time.Duration
	// MaxRuns caps the number of wake-ups; zero means unlimited.
	MaxRuns int
}

// NewLoop validates spec and builds a loop job.
func NewLoop(spec LoopSpec, now time.Time) (Job, error) {
	if err := validateCommon(spec.SessionID, spec.Prompt); err != nil {
		return Job{}, err
	}
	if spec.Delay < 0 || spec.Every < 0 || spec.MaxRuns < 0 {
		return Job{}, fmt.Errorf("%w: negative delay, interval or max runs", ErrInvalid)
	}
	if spec.Delay == 0 && spec.Every == 0 {
		return Job{}, fmt.Errorf("%w: delay or every is required", ErrInvalid)
	}
	if spec.Every > 0 && spec.Every < MinInterval {
		return Job{}, fmt.Errorf("%w: every must be at least %s", ErrInvalid, MinInterval)
	}
	if spec.Every == 0 && spec.Delay < MinInterval {
		return Job{}, fmt.Errorf("%w: delay must be at least %s", ErrInvalid, MinInterval)
	}
	first := spec.Delay
	if first == 0 {
		first = spec.Every
	}
	j := Job{
		ID:            newID(),
		Kind:          KindLoop,
		SessionID:     spec.SessionID,
		WorkspaceRoot: spec.WorkspaceRoot,
		Prompt:        strings.TrimSpace(spec.Prompt),
		MaxRuns:       spec.MaxRuns,
		CreatedAt:     now,
		NextRun:       now.Add(first),
	}
	if spec.Every > 0 {
		j.Every = spec.Every.String()
	} else {
		j.MaxRuns = 1
	}
	return j, nil
}

// CronSpec describes a new cron job.
type CronSpec struct {
	SessionID     string
	WorkspaceRoot string
	Prompt        string
	Expr          string
	MaxRuns       int
}

// NewCron validates spec and builds a cron job.
func NewCron(spec CronSpec, now time.Time) (Job, error) {
	if err := validateCommon(spec.SessionID, spec.Prompt); err != nil {
		return Job{}, err
	}
	if spec.MaxRuns < 0 {
		return Job{}, fmt.Errorf("%w: negative max runs", ErrInvalid)
	}
	sched, err := ParseCron(spec.Expr)
	if err != nil {
		return Job{}, err
	}
	return Job{
		ID:            newID(),
		Kind:          KindCron,
		SessionID:     spec.SessionID,
		WorkspaceRoot: spec.WorkspaceRoot,
		Prompt:        strings.TrimSpace(spec.Prompt),
		Cron:          strings.TrimSpace(spec.Expr),
		MaxRuns:       spec.MaxRuns,
		CreatedAt:     now,
		NextRun:       sched.Next(now),
	}, nil
}

func validateCommon(sessionID, prompt string) error {
	if sessionID == "" {
		return ErrSessionNeeded
	}
	if strings.TrimSpace(prompt) == "" {
		return fmt.Errorf("%w: prompt is required", ErrInvalid)
	}
	return nil
}

func newID() string {
	return uuid.NewString()[:8]
}

// Store persists jobs as a JSON array in a single file.
type Store struct {
	path string
	mu   sync.Mutex
	jobs []Job
	// loaded is true once jobs reflects the file contents.
	loaded bool
	// active counts each session's non-paused jobs, kept in sync with
	// jobs so status lookups never touch the file.
	active map[string]int
	// onChange runs after every successful mutation.
	onChange func()
}

// OnChange registers fn to run (outside the store lock) after jobs are
// added, removed, paused, resumed, or fired.
func (s *Store) OnChange(fn func()) {
	s.mu.Lock()
	s.onChange = fn
	s.mu.Unlock()
}

// ActiveSessions returns the IDs of sessions with at least one non-paused
// job.
func (s *Store) ActiveSessions() (map[string]bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadLocked(); err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(s.active))
	for id := range s.active {
		out[id] = true
	}
	return out, nil
}

func (s *Store) reindexLocked() {
	s.active = make(map[string]int)
	for _, j := range s.jobs {
		if !j.Paused {
			s.active[j.SessionID]++
		}
	}
}

func (s *Store) changed() {
	s.mu.Lock()
	fn := s.onChange
	s.mu.Unlock()
	if fn != nil {
		fn()
	}
}

// DefaultPath returns the schedule file path inside dataDir.
func DefaultPath(dataDir string) string {
	return filepath.Join(dataDir, "schedules.json")
}

// NewStore returns a store backed by path. The file is read lazily.
func NewStore(path string) *Store {
	return &Store{path: path}
}

func (s *Store) loadLocked() error {
	if s.loaded {
		return nil
	}
	data, err := os.ReadFile(s.path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		s.jobs = nil
	case err != nil:
		return err
	default:
		var jobs []Job
		if err := json.Unmarshal(data, &jobs); err != nil {
			return fmt.Errorf("parse %s: %w", s.path, err)
		}
		s.jobs = jobs
	}
	s.reindexLocked()
	s.loaded = true
	return nil
}

func (s *Store) saveLocked() error {
	s.reindexLocked()
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(s.jobs, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

// List returns a copy of all jobs sorted by next run.
func (s *Store) List() ([]Job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadLocked(); err != nil {
		return nil, err
	}
	out := slices.Clone(s.jobs)
	slices.SortFunc(out, func(a, b Job) int { return a.NextRun.Compare(b.NextRun) })
	return out, nil
}

// Add persists a new job.
func (s *Store) Add(j Job) error {
	err := s.add(j)
	if err == nil {
		s.changed()
	}
	return err
}

func (s *Store) add(j Job) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadLocked(); err != nil {
		return err
	}
	s.jobs = append(s.jobs, j)
	return s.saveLocked()
}

// Remove deletes a job by id.
func (s *Store) Remove(id string) error {
	return s.Update(id, func(*Job) bool { return false })
}

// Update mutates the job with id via fn. When fn returns false the job is
// deleted instead.
func (s *Store) Update(id string, fn func(*Job) bool) error {
	err := s.update(id, fn)
	if err == nil {
		s.changed()
	}
	return err
}

func (s *Store) update(id string, fn func(*Job) bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadLocked(); err != nil {
		return err
	}
	idx := slices.IndexFunc(s.jobs, func(j Job) bool { return j.ID == id })
	if idx < 0 {
		return ErrNotFound
	}
	if fn(&s.jobs[idx]) {
		return s.saveLocked()
	}
	s.jobs = slices.Delete(s.jobs, idx, idx+1)
	return s.saveLocked()
}

// FireFunc delivers a wake-up for a job. Returning [ErrGone] removes the
// job (for example when its session no longer exists).
type FireFunc func(ctx context.Context, j Job) error

// ErrGone signals that a job's target no longer exists.
var ErrGone = errors.New("schedule target gone")

// Scheduler fires due jobs from a [Store].
type Scheduler struct {
	store *Store
	fire  FireFunc
	now   func() time.Time
	kick  chan struct{}

	startOnce sync.Once
}

// NewScheduler creates a scheduler. now defaults to time.Now.
func NewScheduler(store *Store, fire FireFunc, now func() time.Time) *Scheduler {
	if now == nil {
		now = time.Now
	}
	return &Scheduler{store: store, fire: fire, now: now, kick: make(chan struct{}, 1)}
}

// Store returns the backing store.
func (s *Scheduler) Store() *Store { return s.store }

// Kick wakes the scheduler loop to re-evaluate timers, e.g. after a job was
// added.
func (s *Scheduler) Kick() {
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

// Start runs the scheduler loop until ctx is done. Jobs that came due while
// the process was down fire once (not once per missed slot) on the first
// tick. Calling Start more than once is a no-op.
func (s *Scheduler) Start(ctx context.Context) {
	s.startOnce.Do(func() {
		go s.run(ctx)
	})
}

// maxSleep bounds how long the loop sleeps so wall-clock jumps (suspend,
// clock changes) are noticed promptly.
const maxSleep = 30 * time.Second

func (s *Scheduler) run(ctx context.Context) {
	for {
		wait := s.Tick(ctx)
		timer := time.NewTimer(min(max(wait, 0), maxSleep))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-s.kick:
			timer.Stop()
		case <-timer.C:
		}
	}
}

// Tick fires every due, unpaused job once, advances or removes it, and
// returns the duration until the next pending run.
func (s *Scheduler) Tick(ctx context.Context) time.Duration {
	jobs, err := s.store.List()
	if err != nil {
		slog.Error("Failed to load schedules", "error", err)
		return maxSleep
	}
	now := s.now()
	wait := maxSleep
	for _, j := range jobs {
		if j.Paused {
			continue
		}
		if j.NextRun.After(now) {
			wait = min(wait, j.NextRun.Sub(now))
			continue
		}
		s.fireOne(ctx, j, now)
		if updated, ok := s.lookup(j.ID); ok && !updated.Paused {
			wait = min(wait, updated.NextRun.Sub(now))
		}
	}
	return wait
}

func (s *Scheduler) lookup(id string) (Job, bool) {
	jobs, err := s.store.List()
	if err != nil {
		return Job{}, false
	}
	idx := slices.IndexFunc(jobs, func(j Job) bool { return j.ID == id })
	if idx < 0 {
		return Job{}, false
	}
	return jobs[idx], true
}

func (s *Scheduler) fireOne(ctx context.Context, j Job, now time.Time) {
	fireErr := s.fire(ctx, j)
	if fireErr != nil {
		slog.Warn("Scheduled wake-up failed", "id", j.ID, "session_id", j.SessionID, "error", fireErr)
	}
	err := s.store.Update(j.ID, func(cur *Job) bool {
		if errors.Is(fireErr, ErrGone) {
			return false
		}
		cur.Runs++
		cur.LastRun = now
		next, ok := cur.next(now)
		if !ok {
			return false
		}
		cur.NextRun = next
		return true
	})
	if err != nil && !errors.Is(err, ErrNotFound) {
		slog.Error("Failed to update schedule", "id", j.ID, "error", err)
	}
}

// SetPaused pauses or resumes a job. Resuming a job whose next run is in the
// past reschedules it from now so it does not fire immediately in a burst.
func (s *Scheduler) SetPaused(id string, paused bool) error {
	now := s.now()
	err := s.store.Update(id, func(j *Job) bool {
		j.Paused = paused
		if !paused && !j.NextRun.After(now) {
			if next, ok := j.next(now); ok {
				j.NextRun = next
			}
		}
		return true
	})
	if err == nil {
		s.Kick()
	}
	return err
}

// Add stores a job and wakes the loop.
func (s *Scheduler) Add(j Job) error {
	if err := s.store.Add(j); err != nil {
		return err
	}
	s.Kick()
	return nil
}

// Remove deletes a job and wakes the loop.
func (s *Scheduler) Remove(id string) error {
	if err := s.store.Remove(id); err != nil {
		return err
	}
	s.Kick()
	return nil
}

// WakePrompt builds the user turn delivered when j fires, clearly marked as
// a scheduled wake-up so the model knows it was not typed by the user.
func WakePrompt(j Job) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[scheduled wake-up] %s %s (%s, run %d", j.Kind, j.ID, j.Describe(), j.Runs+1)
	if j.MaxRuns > 0 {
		fmt.Fprintf(&b, " of %d", j.MaxRuns)
	}
	b.WriteString(")\n")
	b.WriteString(j.Prompt)
	return b.String()
}
