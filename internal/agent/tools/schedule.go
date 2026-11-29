package tools

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/taigrr/fantasy"

	"github.com/taigrr/crush/internal/schedule"
)

// Tool identifiers exposed to the model.
const (
	LoopToolName = "loop"
	CronToolName = "cron"
)

//go:embed loop.md
var loopToolDescription string

//go:embed cron.md
var cronToolDescription string

// ScheduleBackend is what the loop and cron tools need from the backend.
type ScheduleBackend interface {
	CreateLoopSchedule(ctx context.Context, workspaceID string, spec schedule.LoopSpec) (schedule.Job, error)
	CreateCronSchedule(ctx context.Context, workspaceID string, spec schedule.CronSpec) (schedule.Job, error)
	ListSchedules(sessionID string) ([]schedule.Job, error)
	DeleteSchedule(id, ownerSessionID string) error
}

// LoopParams is the JSON schema for the loop tool.
type LoopParams struct {
	Action  string `json:"action" description:"'create', 'list', or 'cancel'"`
	Prompt  string `json:"prompt,omitempty" description:"With action='create': the message delivered to this session when it wakes up. Write it as instructions to your future self."`
	Delay   string `json:"delay,omitempty" description:"With action='create': Go duration before the first wake-up (e.g. '90s', '10m'). Defaults to 'every'. Alone (without 'every') schedules a single wake-up."`
	Every   string `json:"every,omitempty" description:"With action='create': Go duration repeat interval (e.g. '15m', '1h'). Omit for a one-shot wake-up."`
	MaxRuns int    `json:"max_runs,omitempty" description:"With action='create': stop after this many wake-ups. 0 means until cancelled."`
	ID      string `json:"id,omitempty" description:"With action='cancel': the schedule id to cancel, or 'all' to cancel every loop and cron job of this session."`
}

// CronParams is the JSON schema for the cron tool.
type CronParams struct {
	Action   string `json:"action" description:"'create', 'list', or 'cancel'"`
	Prompt   string `json:"prompt,omitempty" description:"With action='create': the message delivered to this session when the job fires. Write it as instructions to your future self."`
	Schedule string `json:"schedule,omitempty" description:"With action='create': standard 5-field cron expression in server local time (minute hour day-of-month month day-of-week), e.g. '0 9 * * 1-5', or a descriptor like '@hourly', '@daily'."`
	MaxRuns  int    `json:"max_runs,omitempty" description:"With action='create': stop after this many runs. 0 means until cancelled."`
	ID       string `json:"id,omitempty" description:"With action='cancel': the schedule id to cancel, or 'all' to cancel every loop and cron job of this session."`
}

// NewLoopTool builds the loop tool.
func NewLoopTool(be ScheduleBackend, workspaceID string) fantasy.AgentTool {
	return fantasy.NewParallelAgentTool(
		LoopToolName,
		loopToolDescription,
		func(ctx context.Context, params LoopParams, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			return runLoop(ctx, be, workspaceID, params)
		},
	)
}

// NewCronTool builds the cron tool.
func NewCronTool(be ScheduleBackend, workspaceID string) fantasy.AgentTool {
	return fantasy.NewParallelAgentTool(
		CronToolName,
		cronToolDescription,
		func(ctx context.Context, params CronParams, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			return runCron(ctx, be, workspaceID, params)
		},
	)
}

func runLoop(ctx context.Context, be ScheduleBackend, workspaceID string, p LoopParams) (fantasy.ToolResponse, error) {
	sessionID := GetSessionFromContext(ctx)
	if sessionID == "" {
		return fantasy.NewTextErrorResponse("loop: no session in context"), nil
	}
	switch strings.ToLower(strings.TrimSpace(p.Action)) {
	case "create":
		delay, err := parseOptionalDuration("delay", p.Delay)
		if err != nil {
			return fantasy.NewTextErrorResponse("loop: " + err.Error()), nil
		}
		every, err := parseOptionalDuration("every", p.Every)
		if err != nil {
			return fantasy.NewTextErrorResponse("loop: " + err.Error()), nil
		}
		j, err := be.CreateLoopSchedule(ctx, workspaceID, schedule.LoopSpec{
			SessionID: sessionID,
			Prompt:    p.Prompt,
			Delay:     delay,
			Every:     every,
			MaxRuns:   p.MaxRuns,
		})
		if err != nil {
			return fantasy.NewTextErrorResponse("loop: " + err.Error()), nil
		}
		return fantasy.NewTextResponse(createdText(j)), nil
	case "list":
		return listSchedules(be, sessionID, "loop")
	case "cancel":
		return cancelSchedule(be, sessionID, p.ID, "loop")
	default:
		return fantasy.NewTextErrorResponse("loop: action must be 'create', 'list', or 'cancel'"), nil
	}
}

func runCron(ctx context.Context, be ScheduleBackend, workspaceID string, p CronParams) (fantasy.ToolResponse, error) {
	sessionID := GetSessionFromContext(ctx)
	if sessionID == "" {
		return fantasy.NewTextErrorResponse("cron: no session in context"), nil
	}
	switch strings.ToLower(strings.TrimSpace(p.Action)) {
	case "create":
		j, err := be.CreateCronSchedule(ctx, workspaceID, schedule.CronSpec{
			SessionID: sessionID,
			Prompt:    p.Prompt,
			Expr:      p.Schedule,
			MaxRuns:   p.MaxRuns,
		})
		if err != nil {
			return fantasy.NewTextErrorResponse("cron: " + err.Error()), nil
		}
		return fantasy.NewTextResponse(createdText(j)), nil
	case "list":
		return listSchedules(be, sessionID, "cron")
	case "cancel":
		return cancelSchedule(be, sessionID, p.ID, "cron")
	default:
		return fantasy.NewTextErrorResponse("cron: action must be 'create', 'list', or 'cancel'"), nil
	}
}

func parseOptionalDuration(name, v string) (time.Duration, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, fmt.Errorf("invalid %s %q: use a Go duration like '15m' or '1h'", name, v)
	}
	return d, nil
}

func createdText(j schedule.Job) string {
	return fmt.Sprintf("Scheduled %s %s: %s, next wake-up %s. End your turn now; you will be woken with your prompt. Cancel with action='cancel', id=%q.",
		j.Kind, j.ID, j.Describe(), j.NextRun.Local().Format(time.RFC3339), j.ID)
}

func listSchedules(be ScheduleBackend, sessionID, tool string) (fantasy.ToolResponse, error) {
	jobs, err := be.ListSchedules(sessionID)
	if err != nil {
		return fantasy.NewTextErrorResponse(tool + ": " + err.Error()), nil
	}
	if len(jobs) == 0 {
		return fantasy.NewTextResponse("No scheduled wake-ups for this session."), nil
	}
	var b strings.Builder
	for _, j := range jobs {
		state := "next " + j.NextRun.Local().Format(time.RFC3339)
		if j.Paused {
			state = "paused"
		}
		fmt.Fprintf(&b, "- %s [%s] %s, %s: %s\n", j.ID, j.Kind, j.Describe(), state, firstLine(j.Prompt, 80))
	}
	return fantasy.NewTextResponse(b.String()), nil
}

func cancelSchedule(be ScheduleBackend, sessionID, id, tool string) (fantasy.ToolResponse, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return fantasy.NewTextErrorResponse(tool + ": id is required for cancel (use 'all' to cancel everything)"), nil
	}
	if id == "all" {
		jobs, err := be.ListSchedules(sessionID)
		if err != nil {
			return fantasy.NewTextErrorResponse(tool + ": " + err.Error()), nil
		}
		for _, j := range jobs {
			if err := be.DeleteSchedule(j.ID, sessionID); err != nil && !errors.Is(err, schedule.ErrNotFound) {
				return fantasy.NewTextErrorResponse(tool + ": " + err.Error()), nil
			}
		}
		return fantasy.NewTextResponse(fmt.Sprintf("Cancelled %d scheduled wake-up(s).", len(jobs))), nil
	}
	if err := be.DeleteSchedule(id, sessionID); err != nil {
		return fantasy.NewTextErrorResponse(fmt.Sprintf("%s: cancel %s: %s", tool, id, err)), nil
	}
	return fantasy.NewTextResponse("Cancelled " + id + "."), nil
}
