package backend

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLevenshtein(t *testing.T) {
	t.Parallel()
	cases := []struct {
		a, b string
		want int
	}{
		{"", "", 0},
		{"abc", "", 3},
		{"", "abc", 3},
		{"kitten", "sitting", 3},
		{"flaw", "lawn", 2},
		{"same", "same", 0},
		{"héllo", "hello", 1},
	}
	for _, c := range cases {
		require.Equal(t, c.want, levenshtein(c.a, c.b), "%q vs %q", c.a, c.b)
	}
}

func TestClosestPaths(t *testing.T) {
	t.Parallel()
	known := []string{
		"/Users/tai/code/foss/crush",
		"/Users/tai/code/foss/crush-ws2",
		"/Users/tai/code/foss/crush",
		"/opt/unrelated/thing/entirely",
	}
	got := closestPaths("/users/tai/code/foss/crsh", known, 3)
	require.Equal(t, []string{"/Users/tai/code/foss/crush", "/Users/tai/code/foss/crush-ws2"}, got)
	require.Empty(t, closestPaths("/x", known, 3))
}

func TestRenderDirTreeTruncation(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	for i := range 13 {
		require.NoError(t, os.MkdirAll(filepath.Join(root, fmt.Sprintf("d%02d", i)), 0o755))
	}
	for i := range 12 {
		require.NoError(t, os.MkdirAll(filepath.Join(root, "d00", fmt.Sprintf("s%02d", i), "deep"), 0o755))
	}
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".hidden"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "file.txt"), nil, 0o644))

	out := renderDirTree(root, 2, 10)
	require.Contains(t, out, "  d00/\n")
	require.Contains(t, out, "    s09/\n")
	require.NotContains(t, out, "s10/")
	require.Contains(t, out, "    ... and 2 more\n")
	require.Contains(t, out, "  d09/\n")
	require.NotContains(t, out, "d10/")
	require.Contains(t, out, "  ... and 3 more\n")
	require.NotContains(t, out, ".hidden")
	require.NotContains(t, out, "file.txt")
	require.NotContains(t, out, "deep")
}

func TestCheckSpawnPath(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	proj := filepath.Join(root, "project")
	require.NoError(t, os.MkdirAll(filepath.Join(proj, "sub"), 0o755))
	require.NoError(t, checkSpawnPath(proj, nil))

	bad := filepath.Join(root, "projetc", "a", "b")
	err := checkSpawnPath(bad, []string{proj})
	require.ErrorIs(t, err, ErrSwarmPathNotDir)
	msg := err.Error()
	require.True(t, strings.HasPrefix(msg, "path does not exist: "+bad), msg)
	require.Contains(t, msg, "did you mean:\n  "+proj)
	require.Contains(t, msg, "nearest existing parent:\n"+root+"/\n  project/\n    sub/")

	file := filepath.Join(root, "f.txt")
	require.NoError(t, os.WriteFile(file, nil, 0o644))
	err = checkSpawnPath(file, nil)
	require.ErrorIs(t, err, ErrSwarmPathNotDir)
	require.Contains(t, err.Error(), "path is not a directory: "+file)
}

func TestGitHeadWarning(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	require.Empty(t, gitHeadWarning(dir))
	gitDir := filepath.Join(dir, ".git")
	require.NoError(t, os.MkdirAll(filepath.Join(gitDir, "refs", "heads"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644))
	require.Contains(t, gitHeadWarning(dir), "does not resolve")
	require.NoError(t, os.WriteFile(filepath.Join(gitDir, "packed-refs"), []byte("abc refs/heads/main\n"), 0o644))
	require.Empty(t, gitHeadWarning(dir))
}
