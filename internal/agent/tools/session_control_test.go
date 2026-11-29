package tools

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type fakeSessionControl struct {
	status     SessionStatus
	canceled   []string
	listReason string
	listBusy   bool
	entries    []SessionListEntry
}

func (f *fakeSessionControl) SessionStatus(_ context.Context, _ string) (SessionStatus, error) {
	return f.status, nil
}

func (f *fakeSessionControl) CancelSession(_ context.Context, addr string) (SessionStatus, error) {
	f.canceled = append(f.canceled, addr)
	st := f.status
	st.Canceled = true
	st.Busy = false
	return st, nil
}

func (f *fakeSessionControl) ListSessions(_ context.Context, reason string, busy bool) ([]SessionListEntry, error) {
	f.listReason, f.listBusy = reason, busy
	return f.entries, nil
}

func sessionToolText(t *testing.T, ctx context.Context, be SessionControlBackend, p SessionParams, now time.Time) (string, bool) {
	t.Helper()
	resp, err := runSessionTool(ctx, be, nil, p, now)
	require.NoError(t, err)
	return resp.Content, resp.IsError
}

func TestSessionToolStatus(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_800_000_000, 0)
	be := &fakeSessionControl{status: SessionStatus{
		SessionID:     "abcd-1234",
		Address:       "aliceblue-tiger",
		Title:         "worker",
		NodeName:      "mini1",
		WorkspaceRoot: "/code/proj",
		Busy:          true,
		RunningTools:  []SessionRunningTool{{Name: "bash", StartedAt: now.Add(-90 * time.Second)}},
		LastActivity:  now.Add(-10 * time.Second),
		StopReason:    "running",
	}}
	out, isErr := sessionToolText(t, t.Context(), be, SessionParams{Action: "status", Address: "aliceblue-tiger"}, now)
	require.False(t, isErr, out)
	require.Contains(t, out, "node: mini1")
	require.Contains(t, out, "state: busy")
	require.Contains(t, out, "current tool: bash (running 1m30s)")
	require.Contains(t, out, "stop reason: running")
	require.Contains(t, out, "10s ago")

	be.status.PendingPermissions = 1
	out, _ = sessionToolText(t, t.Context(), be, SessionParams{Action: "status", Address: "x"}, now)
	require.Contains(t, out, "state: blocked")
	require.Contains(t, out, "pending permission requests: 1")
}

func TestSessionToolCancel(t *testing.T) {
	t.Parallel()
	be := &fakeSessionControl{status: SessionStatus{SessionID: "other", StopReason: "user_canceled"}}
	out, isErr := sessionToolText(t, t.Context(), be, SessionParams{Action: "cancel", Address: "other"}, time.Now())
	require.False(t, isErr, out)
	require.Contains(t, out, "Canceled the running turn.")
	require.Equal(t, []string{"other"}, be.canceled)

	self := context.WithValue(t.Context(), SessionIDContextKey, "me")
	out, isErr = sessionToolText(t, self, be, SessionParams{Action: "cancel", Address: "me"}, time.Now())
	require.True(t, isErr)
	require.Contains(t, out, "your own session")
	require.Len(t, be.canceled, 1)
}

func TestSessionToolList(t *testing.T) {
	t.Parallel()
	now := time.Now()
	be := &fakeSessionControl{entries: []SessionListEntry{
		{SessionID: "1", Address: "red-fox", StopReason: "interrupted", NodeName: "mini1", Attached: false, WorkspaceRoot: "/a", LastActivity: now.Add(-time.Hour)},
		{SessionID: "2", Address: "blue-owl", StopReason: "interrupted", Attached: true, Busy: false, WorkspaceRoot: "/b"},
	}}
	out, isErr := sessionToolText(t, t.Context(), be, SessionParams{Action: "list", StopReason: "Interrupted", Limit: 1}, now)
	require.False(t, isErr, out)
	require.Equal(t, "interrupted", be.listReason)
	require.Contains(t, out, "2 matching session(s), showing 1")
	require.Contains(t, out, "red-fox [asleep, stop=interrupted] node=mini1")
	require.NotContains(t, out, "blue-owl")

	_, isErr = sessionToolText(t, t.Context(), be, SessionParams{Action: "list", StopReason: "bogus"}, now)
	require.True(t, isErr)
	_, isErr = sessionToolText(t, t.Context(), be, SessionParams{Action: "status"}, now)
	require.True(t, isErr)
	_, isErr = sessionToolText(t, t.Context(), be, SessionParams{Action: "nope"}, now)
	require.True(t, isErr)
}
