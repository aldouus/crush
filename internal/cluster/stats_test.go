package cluster

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestExistingDir(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	require.Equal(t, dir, existingDir(dir))
	require.Equal(t, dir, existingDir(filepath.Join(dir, "missing", "deeper")))
	require.Empty(t, existingDir(""))
}

func TestCollectStatsMissingDiskPath(t *testing.T) {
	t.Parallel()
	s := CollectStats(t.Context(), filepath.Join(t.TempDir(), "gone", "home"))
	require.NotZero(t, s.DiskTotal, "falls back to the nearest existing ancestor")
}
