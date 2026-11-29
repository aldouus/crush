package backend

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"time"

	"github.com/google/uuid"
	"github.com/taigrr/crush/internal/config"
	"github.com/taigrr/crush/internal/proto"
	"github.com/taigrr/crush/internal/schedule"
)

// schedules returns the backend's scheduler, creating it on first use. The
// backing file lives in the global data directory next to the workspace
// registry so jobs are shared by every workspace and survive restarts.
func (b *Backend) schedules() *schedule.Scheduler {
	b.schedOnce.Do(func() {
		if b.scheduler != nil {
			return
		}
		path := schedule.DefaultPath(filepath.Dir(config.GlobalConfigData()))
		b.scheduler = b.newScheduler(path)
	})
	return b.scheduler
}

func (b *Backend) newScheduler(path string) *schedule.Scheduler {
	store := schedule.NewStore(path)
	store.OnChange(b.publishSchedulesChanged)
	return schedule.NewScheduler(store, b.fireSchedule, nil)
}

// publishSchedulesChanged refreshes session lists here and on other
// cluster nodes after a schedule change, since it may flip a session's
// Scheduled status.
func (b *Backend) publishSchedulesChanged() {
	if b == nil || b.attention == nil {
		return
	}
	b.PublishOverviewsChanged()
	b.forwardAttention(proto.AttentionEvent{Kind: proto.AttentionOverviews})
}

// SetSchedulePathForTest points the scheduler at path so tests never touch
// the real user schedule file. Must be called before any schedule use.
func (b *Backend) SetSchedulePathForTest(path string) {
	b.scheduler = b.newScheduler(path)
}

// StartScheduler starts firing persisted scheduled wake-ups. Jobs missed
// while the server was down fire once on the first tick.
func (b *Backend) StartScheduler() {
	b.schedules().Start(b.ctx)
}

// ErrScheduleNotOwned is returned when a session tries to cancel a schedule
// it did not create.
var ErrScheduleNotOwned = errors.New("schedule belongs to another session")

// workspaceRoot returns the project root of a running workspace.
func (b *Backend) workspaceRoot(workspaceID string) (string, error) {
	ws, ok := b.workspaces.Get(workspaceID)
	if !ok {
		return "", ErrWorkspaceNotFound
	}
	if ws.resolvedPath != "" {
		return ws.resolvedPath, nil
	}
	return ws.Path, nil
}

// CreateLoopSchedule schedules a delay or interval wake-up for a session.
func (b *Backend) CreateLoopSchedule(ctx context.Context, workspaceID string, spec schedule.LoopSpec) (schedule.Job, error) {
	root, err := b.workspaceRoot(workspaceID)
	if err != nil {
		return schedule.Job{}, err
	}
	spec.WorkspaceRoot = root
	j, err := schedule.NewLoop(spec, time.Now())
	if err != nil {
		return schedule.Job{}, err
	}
	j.PermissionPolicy = string(swarmSendPolicy(ctx))
	return j, b.schedules().Add(j)
}

// CreateCronSchedule schedules a cron-driven wake-up for a session.
func (b *Backend) CreateCronSchedule(ctx context.Context, workspaceID string, spec schedule.CronSpec) (schedule.Job, error) {
	root, err := b.workspaceRoot(workspaceID)
	if err != nil {
		return schedule.Job{}, err
	}
	spec.WorkspaceRoot = root
	j, err := schedule.NewCron(spec, time.Now())
	if err != nil {
		return schedule.Job{}, err
	}
	j.PermissionPolicy = string(swarmSendPolicy(ctx))
	return j, b.schedules().Add(j)
}

// ListSchedules returns all scheduled wake-ups, or only those of sessionID
// when it is non-empty.
func (b *Backend) ListSchedules(sessionID string) ([]schedule.Job, error) {
	jobs, err := b.schedules().Store().List()
	if err != nil {
		return nil, err
	}
	out := make([]schedule.Job, 0, len(jobs))
	for _, j := range jobs {
		if sessionID == "" || j.SessionID == sessionID {
			out = append(out, j)
		}
	}
	return out, nil
}

// DeleteSchedule removes a scheduled wake-up. When ownerSessionID is
// non-empty the job must belong to that session.
func (b *Backend) DeleteSchedule(id, ownerSessionID string) error {
	if ownerSessionID != "" {
		if err := b.checkScheduleOwner(id, ownerSessionID); err != nil {
			return err
		}
	}
	return b.schedules().Remove(id)
}

// SetSchedulePaused pauses or resumes a scheduled wake-up.
func (b *Backend) SetSchedulePaused(id string, paused bool) error {
	return b.schedules().SetPaused(id, paused)
}

func (b *Backend) checkScheduleOwner(id, sessionID string) error {
	jobs, err := b.schedules().Store().List()
	if err != nil {
		return err
	}
	for _, j := range jobs {
		if j.ID == id {
			if j.SessionID != sessionID {
				return ErrScheduleNotOwned
			}
			return nil
		}
	}
	return schedule.ErrNotFound
}

// fireSchedule delivers a wake-up to the job's session, bringing its
// workspace up first if it is not running. Delivery goes through
// SendMessage, so a busy session queues the wake-up behind its turn.
func (b *Backend) fireSchedule(ctx context.Context, j schedule.Job) error {
	if j.WorkspaceRoot == "" {
		return schedule.ErrGone
	}
	ws, _, err := b.CreateWorkspace(proto.Workspace{
		Path:     j.WorkspaceRoot,
		ClientID: uuid.New().String(),
	})
	if err != nil {
		return fmt.Errorf("open workspace %s: %w", j.WorkspaceRoot, err)
	}
	if _, err := resurrectTargetSession(ctx, ws.Sessions, j.SessionID); err != nil {
		if errors.Is(err, ErrSwarmAddressNotFound) {
			return schedule.ErrGone
		}
		return err
	}
	slog.Info("Scheduled wake-up firing", "id", j.ID, "session_id", j.SessionID, "kind", j.Kind)
	return b.SendMessage(ws.ID, proto.AgentMessage{
		SessionID:        j.SessionID,
		Prompt:           schedule.WakePrompt(j),
		PermissionPolicy: proto.PermissionPolicy(j.PermissionPolicy),
	})
}
