package backend

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDetachedStopReasonTreatsRunningAsInterrupted(t *testing.T) {
	t.Parallel()
	require.Equal(t, "interrupted", detachedStopReason("running"))
	require.Equal(t, "completed", detachedStopReason("completed"))
	require.Empty(t, detachedStopReason(""))
}
