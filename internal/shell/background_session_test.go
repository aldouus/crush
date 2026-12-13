package shell

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestActiveSessionsAndNotify(t *testing.T) {
	changes := make(chan struct{}, 8)
	OnSessionJobsChanged(func() { changes <- struct{}{} })
	t.Cleanup(func() { OnSessionJobsChanged(nil) })

	m := newBackgroundShellManager()
	untracked, err := m.Start(t.Context(), t.TempDir(), nil, "sleep 5", "")
	require.NoError(t, err)
	t.Cleanup(func() { _ = m.Kill(untracked.ID) })

	sh, err := m.Start(t.Context(), t.TempDir(), nil, "sleep 5", "")
	require.NoError(t, err)
	require.Empty(t, m.ActiveSessions(), "shells without a session are ignored")

	sh.SetSessionID("s1")
	requireChange(t, changes)
	require.Equal(t, map[string]bool{"s1": true}, m.ActiveSessions())

	require.NoError(t, m.Kill(sh.ID))
	requireChange(t, changes)
	require.Empty(t, m.ActiveSessions())
}

func requireChange(t *testing.T, changes <-chan struct{}) {
	t.Helper()
	select {
	case <-changes:
	case <-time.After(5 * time.Second):
		t.Fatal("expected session jobs change notification")
	}
}
