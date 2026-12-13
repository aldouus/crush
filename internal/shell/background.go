package shell

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/taigrr/crush/internal/csync"
)

const (
	// MaxBackgroundJobs is the maximum number of concurrent background jobs allowed
	MaxBackgroundJobs = 50
	// CompletedJobRetentionMinutes is how long to keep completed jobs before auto-cleanup (8 hours)
	CompletedJobRetentionMinutes = 8 * 60
	// KillGracePeriod is how long to wait for a graceful shutdown before abandoning.
	// We cannot forcefully kill processes spawned by mvdan.cc/sh since we don't have
	// direct access to their PIDs, but we avoid blocking the caller forever.
	KillGracePeriod = 5 * time.Second
)

// syncBuffer is a thread-safe wrapper around bytes.Buffer.
type syncBuffer struct {
	buf bytes.Buffer
	mu  sync.RWMutex
}

func (sb *syncBuffer) Write(p []byte) (n int, err error) {
	sb.mu.Lock()
	defer sb.mu.Unlock()
	return sb.buf.Write(p)
}

func (sb *syncBuffer) WriteString(s string) (n int, err error) {
	sb.mu.Lock()
	defer sb.mu.Unlock()
	return sb.buf.WriteString(s)
}

func (sb *syncBuffer) String() string {
	sb.mu.RLock()
	defer sb.mu.RUnlock()
	return sb.buf.String()
}

// BackgroundShell represents a shell running in the background.
type BackgroundShell struct {
	ID          string
	Command     string
	Description string
	Shell       *Shell
	WorkingDir  string
	ctx         context.Context
	cancel      context.CancelFunc
	stdout      *syncBuffer
	stderr      *syncBuffer
	done        chan struct{}
	exitErr     error
	completedAt atomic.Int64 // Unix timestamp when job completed (0 if still running)
	killed      atomic.Bool
	sessionID   atomic.Pointer[string]
}

// SetSessionID records the session that owns this shell once it has been
// moved to the background, so the session can report it is backgrounded.
func (bs *BackgroundShell) SetSessionID(id string) {
	bs.sessionID.Store(&id)
	if id != "" {
		notifySessionJobsChanged()
	}
}

// sessionJobsChanged is called whenever the set of sessions owning a
// running background shell may have changed.
var sessionJobsChanged atomic.Pointer[func()]

// OnSessionJobsChanged registers fn to be called whenever a session-owned
// background shell starts, finishes, or is killed. It replaces any
// previously registered callback; nil clears it.
func OnSessionJobsChanged(fn func()) {
	if fn == nil {
		sessionJobsChanged.Store(nil)
		return
	}
	sessionJobsChanged.Store(&fn)
}

func notifySessionJobsChanged() {
	if fn := sessionJobsChanged.Load(); fn != nil {
		(*fn)()
	}
}

// SessionID returns the owning session recorded by SetSessionID, or "".
func (bs *BackgroundShell) SessionID() string {
	if p := bs.sessionID.Load(); p != nil {
		return *p
	}
	return ""
}

// BackgroundShellManager manages background shell instances.
type BackgroundShellManager struct {
	shells *csync.Map[string, *BackgroundShell]
}

var idCounter atomic.Uint64

// newBackgroundShellManager creates a new BackgroundShellManager instance.
func newBackgroundShellManager() *BackgroundShellManager {
	return &BackgroundShellManager{
		shells: csync.NewMap[string, *BackgroundShell](),
	}
}

// GetBackgroundShellManager returns the singleton background shell manager.
var GetBackgroundShellManager = sync.OnceValue(newBackgroundShellManager)

// Start creates and starts a new background shell with the given command.
func (m *BackgroundShellManager) Start(ctx context.Context, workingDir string, blockFuncs []BlockFunc, command string, description string) (*BackgroundShell, error) {
	// Check job limit
	if m.shells.Len() >= MaxBackgroundJobs {
		return nil, fmt.Errorf("maximum number of background jobs (%d) reached. Please terminate or wait for some jobs to complete", MaxBackgroundJobs)
	}

	id := fmt.Sprintf("%03X", idCounter.Add(1))

	shell := NewShell(&Options{
		WorkingDir: workingDir,
		BlockFuncs: blockFuncs,
	})

	shellCtx, cancel := context.WithCancel(ctx)

	bgShell := &BackgroundShell{
		ID:          id,
		Command:     command,
		Description: description,
		WorkingDir:  workingDir,
		Shell:       shell,
		ctx:         shellCtx,
		cancel:      cancel,
		stdout:      &syncBuffer{},
		stderr:      &syncBuffer{},
		done:        make(chan struct{}),
	}

	m.shells.Set(id, bgShell)

	go func() {
		defer func() {
			if bgShell.SessionID() != "" {
				notifySessionJobsChanged()
			}
		}()
		defer close(bgShell.done)

		err := shell.ExecStream(shellCtx, command, bgShell.stdout, bgShell.stderr)

		bgShell.exitErr = err
		bgShell.killed.Store(err != nil && shellCtx.Err() != nil)
		bgShell.completedAt.Store(time.Now().Unix())
	}()

	return bgShell, nil
}

// Get retrieves a background shell by ID.
func (m *BackgroundShellManager) Get(id string) (*BackgroundShell, bool) {
	return m.shells.Get(id)
}

// Remove removes a background shell from the manager without terminating it.
// This is useful when a shell has already completed and you just want to clean up tracking.
func (m *BackgroundShellManager) Remove(id string) error {
	shell, ok := m.shells.Take(id)
	if !ok {
		return fmt.Errorf("background shell not found: %s", id)
	}
	if shell.SessionID() != "" && !shell.IsDone() {
		notifySessionJobsChanged()
	}
	return nil
}

// Kill terminates a background shell by ID. It first requests graceful
// shutdown via context cancellation, then waits up to KillGracePeriod for
// the shell to exit. If the shell doesn't exit within the grace period,
// the goroutine is abandoned (we can't forcefully kill processes spawned
// by mvdan.cc/sh since we don't have direct PID access).
func (m *BackgroundShellManager) Kill(id string) error {
	shell, ok := m.shells.Take(id)
	if !ok {
		return fmt.Errorf("background shell not found: %s", id)
	}

	// Request graceful shutdown.
	shell.cancel()

	// Wait with timeout.
	select {
	case <-shell.done:
		// Clean exit.
		return nil
	case <-time.After(KillGracePeriod):
		if shell.SessionID() != "" {
			notifySessionJobsChanged()
		}
		slog.Warn(
			"Background shell did not exit within grace period; abandoning",
			"id", id,
			"command", shell.Command,
			"grace_period", KillGracePeriod,
		)
		return nil
	}
}

// BackgroundShellInfo contains information about a background shell.
type BackgroundShellInfo struct {
	ID          string
	Command     string
	Description string
}

// List returns all background shell IDs.
func (m *BackgroundShellManager) List() []string {
	ids := make([]string, 0, m.shells.Len())
	for id := range m.shells.Seq2() {
		ids = append(ids, id)
	}
	return ids
}

// ActiveSessions returns the IDs of sessions that own at least one
// background shell that is still running.
func (m *BackgroundShellManager) ActiveSessions() map[string]bool {
	active := make(map[string]bool)
	for sh := range m.shells.Seq() {
		if id := sh.SessionID(); id != "" && !sh.IsDone() {
			active[id] = true
		}
	}
	return active
}

// Cleanup removes completed jobs that have been finished for more than the retention period
func (m *BackgroundShellManager) Cleanup() int {
	now := time.Now().Unix()
	retentionSeconds := int64(CompletedJobRetentionMinutes * 60)

	var toRemove []string
	for shell := range m.shells.Seq() {
		completedAt := shell.completedAt.Load()
		if completedAt > 0 && now-completedAt > retentionSeconds {
			toRemove = append(toRemove, shell.ID)
		}
	}

	for _, id := range toRemove {
		m.Remove(id)
	}

	return len(toRemove)
}

// KillAll terminates all background shells. The provided context bounds how
// long the function waits for each shell to exit.
func (m *BackgroundShellManager) KillAll(ctx context.Context) {
	shells := slices.Collect(m.shells.Seq())
	m.shells.Reset(map[string]*BackgroundShell{})

	var wg sync.WaitGroup
	for _, shell := range shells {
		wg.Go(func() {
			shell.cancel()
			select {
			case <-shell.done:
			case <-ctx.Done():
			}
		})
	}
	wg.Wait()
}

// GetOutput returns the current output of a background shell.
func (bs *BackgroundShell) GetOutput() (stdout string, stderr string, done bool, err error) {
	select {
	case <-bs.done:
		return bs.stdout.String(), bs.stderr.String(), true, bs.exitErr
	default:
		return bs.stdout.String(), bs.stderr.String(), false, nil
	}
}

// IsDone checks if the background shell has finished execution.
func (bs *BackgroundShell) IsDone() bool {
	select {
	case <-bs.done:
		return true
	default:
		return false
	}
}

// Killed reports whether the shell exited with an error after its context was
// cancelled (via Kill or KillAll; callers start jobs with a background
// context). Unlike checking the exit error, this is reliable on Windows, where
// a killed process reports a plain non-zero exit status rather than a context
// cancellation.
func (bs *BackgroundShell) Killed() bool {
	return bs.killed.Load()
}

// Wait blocks until the background shell completes.
func (bs *BackgroundShell) Wait() {
	<-bs.done
}

func (bs *BackgroundShell) WaitContext(ctx context.Context) bool {
	select {
	case <-bs.done:
		return true
	case <-ctx.Done():
		return false
	}
}
