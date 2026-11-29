package agent

import (
	"context"
	"errors"
	"log/slog"

	"github.com/taigrr/crush/internal/session"
)

// setStopReason persists how a session's turn is going or ended. It is
// best-effort and runs on a detached context so a canceled turn still
// records its outcome.
func (a *sessionAgent) setStopReason(ctx context.Context, sessionID string, reason session.StopReason) {
	if a.sessions == nil {
		return
	}
	if err := a.sessions.SetStopReason(context.WithoutCancel(ctx), sessionID, reason); err != nil {
		slog.Debug("Failed to set session stop reason", "session_id", sessionID, "reason", reason, "error", err)
	}
}

// turnStopReason classifies a finished turn. A canceled parent context
// means the server is shutting down underneath the turn, which is
// recorded as interrupted rather than as a user cancel.
func turnStopReason(ctx context.Context, err error) session.StopReason {
	switch {
	case ctx.Err() != nil:
		return session.StopReasonInterrupted
	case err == nil:
		return session.StopReasonCompleted
	case errors.Is(err, context.Canceled), errors.Is(err, ErrRequestCancelled):
		return session.StopReasonUserCanceled
	default:
		return session.StopReasonError
	}
}
