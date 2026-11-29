package agent

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/taigrr/catwalk/pkg/catwalk"
	"github.com/taigrr/crush/internal/session"
	"github.com/taigrr/fantasy"
)

func TestTurnStopReason(t *testing.T) {
	t.Parallel()
	live := t.Context()
	dead, cancel := context.WithCancel(context.Background())
	cancel()

	require.Equal(t, session.StopReasonCompleted, turnStopReason(live, nil))
	require.Equal(t, session.StopReasonUserCanceled, turnStopReason(live, fmt.Errorf("x: %w", context.Canceled)))
	require.Equal(t, session.StopReasonUserCanceled, turnStopReason(live, ErrRequestCancelled))
	require.Equal(t, session.StopReasonError, turnStopReason(live, errors.New("boom")))
	require.Equal(t, session.StopReasonInterrupted, turnStopReason(dead, context.Canceled))
}

func TestToolCancelRegistryTracksRunningTools(t *testing.T) {
	t.Parallel()
	var reg toolCancelRegistry
	require.Empty(t, reg.runningTools("s"))

	doneA := reg.track("s", fantasy.ToolCall{ID: "a", Name: "bash"})
	time.Sleep(time.Millisecond)
	doneB := reg.track("s", fantasy.ToolCall{ID: "b", Name: "view"})
	got := reg.runningTools("s")
	require.Len(t, got, 2)
	require.Equal(t, "bash", got[0].Name)
	require.Equal(t, "a", got[0].ToolCallID)
	require.Equal(t, "view", got[1].Name)

	doneA()
	got = reg.runningTools("s")
	require.Len(t, got, 1)
	require.Equal(t, "view", got[0].Name)
	doneB()
	require.Empty(t, reg.runningTools("s"))
	require.Empty(t, reg.running)
}

func newStopReasonAgent(t *testing.T, env fakeEnv, large fantasy.LanguageModel) *sessionAgent {
	t.Helper()
	cfg := catwalk.Model{ContextWindow: 200000, DefaultMaxTokens: 10000}
	return NewSessionAgent(SessionAgentOptions{
		LargeModel: Model{Model: large, CatwalkCfg: cfg},
		SmallModel: Model{Model: &finishStreamModel{text: "title"}, CatwalkCfg: cfg},
		IsYolo:     true,
		Sessions:   env.sessions,
		Messages:   env.messages,
	}).(*sessionAgent)
}

func TestRunRecordsStopReason(t *testing.T) {
	t.Parallel()

	t.Run("completed", func(t *testing.T) {
		t.Parallel()
		env := testEnv(t)
		sa := newStopReasonAgent(t, env, &finishStreamModel{text: "done"})
		sess, err := env.sessions.Create(t.Context(), "s")
		require.NoError(t, err)
		_, err = sa.Run(t.Context(), SessionAgentCall{SessionID: sess.ID, Prompt: "hi"})
		require.NoError(t, err)
		got, err := env.sessions.Get(t.Context(), sess.ID)
		require.NoError(t, err)
		require.Equal(t, session.StopReasonCompleted, got.StopReason)
	})

	t.Run("running then user canceled", func(t *testing.T) {
		t.Parallel()
		env := testEnv(t)
		large := &cancelableGatedStreamModel{entered: make(chan struct{})}
		sa := newStopReasonAgent(t, env, large)
		sess, err := env.sessions.Create(t.Context(), "s")
		require.NoError(t, err)
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _ = sa.Run(t.Context(), SessionAgentCall{SessionID: sess.ID, Prompt: "hi"})
		}()
		select {
		case <-large.entered:
		case <-time.After(5 * time.Second):
			t.Fatal("run never entered Stream")
		}
		got, err := env.sessions.Get(t.Context(), sess.ID)
		require.NoError(t, err)
		require.Equal(t, session.StopReasonRunning, got.StopReason)

		sa.Cancel(sess.ID)
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("run never returned")
		}
		got, err = env.sessions.Get(t.Context(), sess.ID)
		require.NoError(t, err)
		require.Equal(t, session.StopReasonUserCanceled, got.StopReason)
	})
}
