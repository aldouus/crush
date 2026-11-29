package shell

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNonInteractiveEnv(t *testing.T) {
	t.Parallel()
	got := nonInteractiveEnv([]string{"GH_PROMPT_DISABLED=0"})
	require.NotContains(t, got, "GH_PROMPT_DISABLED=1")
	require.Contains(t, got, "GH_NO_UPDATE_NOTIFIER=1")
	require.Contains(t, got, "GH_NO_EXTENSION_UPDATE_NOTIFIER=1")
}
