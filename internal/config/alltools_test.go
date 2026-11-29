package config

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAllToolNamesIncludesPeerTools(t *testing.T) {
	t.Parallel()
	names := allToolNames()
	for _, want := range []string{"swarm", "session", "loop", "cron", "cluster", "search_history"} {
		require.Contains(t, names, want)
	}
}
