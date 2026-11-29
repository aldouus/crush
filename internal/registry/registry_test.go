package registry

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestStore_AddAndList(t *testing.T) {
	t.Parallel()
	s := NewWithPath(filepath.Join(t.TempDir(), "workspaces.jsonl"))

	require.NoError(t, s.Add(Entry{Root: "/proj1", DataDir: "/proj1/.crush", LastUsed: 100}))
	require.NoError(t, s.Add(Entry{Root: "/proj2", DataDir: "/proj2/.crush", LastUsed: 200}))

	entries, err := s.List()
	require.NoError(t, err)
	require.Len(t, entries, 2)
	// Most-recently-used first.
	require.Equal(t, "/proj2", entries[0].Root)
	require.Equal(t, "/proj1", entries[1].Root)
}

func TestStore_DedupLastWinsKeepsMaxLastUsed(t *testing.T) {
	t.Parallel()
	s := NewWithPath(filepath.Join(t.TempDir(), "workspaces.jsonl"))

	require.NoError(t, s.Add(Entry{Root: "/proj", DataDir: "/old/.crush", LastUsed: 300}))
	require.NoError(t, s.Add(Entry{Root: "/proj", DataDir: "/new/.crush", LastUsed: 100}))

	entries, err := s.List()
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, "/new/.crush", entries[0].DataDir, "last record wins for data dir")
	require.Equal(t, int64(300), entries[0].LastUsed, "last-used never moves backwards")
}

func TestStore_ListMissingFileIsEmpty(t *testing.T) {
	t.Parallel()
	s := NewWithPath(filepath.Join(t.TempDir(), "does-not-exist.jsonl"))

	entries, err := s.List()
	require.NoError(t, err)
	require.Empty(t, entries)
}

func TestStore_IgnoresEmptyRoot(t *testing.T) {
	t.Parallel()
	s := NewWithPath(filepath.Join(t.TempDir(), "workspaces.jsonl"))

	require.NoError(t, s.Add(Entry{Root: "", DataDir: "/x"}))

	entries, err := s.List()
	require.NoError(t, err)
	require.Empty(t, entries)
}

func TestStore_CompactDropsSuperseded(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "workspaces.jsonl")
	s := NewWithPath(path)

	require.NoError(t, s.Add(Entry{Root: "/a", DataDir: "/a1", LastUsed: 1}))
	require.NoError(t, s.Add(Entry{Root: "/a", DataDir: "/a2", LastUsed: 2}))
	require.NoError(t, s.Add(Entry{Root: "/b", DataDir: "/b1", LastUsed: 3}))
	require.NoError(t, s.Compact())

	entries, err := s.List()
	require.NoError(t, err)
	require.Len(t, entries, 2)
	require.Equal(t, "/b", entries[0].Root)
	require.Equal(t, "/a2", entries[1].DataDir)
}

func TestStore_ListCacheSeesExternalAppends(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "workspaces.jsonl")
	s := NewWithPath(path)
	require.NoError(t, s.Add(Entry{Root: "/a", DataDir: "/a/.crush", LastUsed: 1}))
	got, err := s.List()
	require.NoError(t, err)
	require.Len(t, got, 1)

	// Callers may modify the returned slice without corrupting the cache.
	got[0].Root = "/mutated"

	// Another process appends to the same file.
	other := NewWithPath(path)
	require.NoError(t, other.Add(Entry{Root: "/b", DataDir: "/b/.crush", LastUsed: 2}))
	got, err = s.List()
	require.NoError(t, err)
	require.Len(t, got, 2)
	require.Equal(t, "/b", got[0].Root)
	require.Equal(t, "/a", got[1].Root)

	require.NoError(t, s.Add(Entry{Root: "/c", DataDir: "/c/.crush", LastUsed: 3}))
	got, err = s.List()
	require.NoError(t, err)
	require.Equal(t, []string{"/c", "/b", "/a"}, []string{got[0].Root, got[1].Root, got[2].Root})
}

func TestStore_CanonicalizesSymlinkedRoots(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	realDir := filepath.Join(base, "real")
	require.NoError(t, os.MkdirAll(filepath.Join(realDir, "proj", ".crush"), 0o755))
	link := filepath.Join(base, "link")
	require.NoError(t, os.Symlink(realDir, link))
	canonRoot, err := filepath.EvalSymlinks(filepath.Join(realDir, "proj"))
	require.NoError(t, err)

	s := NewWithPath(filepath.Join(t.TempDir(), "workspaces.jsonl"))
	require.NoError(t, s.Add(Entry{Root: filepath.Join(link, "proj"), DataDir: filepath.Join(link, "proj", ".crush"), LastUsed: 1}))
	require.NoError(t, s.Add(Entry{Root: canonRoot, DataDir: filepath.Join(canonRoot, ".crush"), LastUsed: 2}))

	entries, err := s.List()
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, canonRoot, entries[0].Root)
	require.Equal(t, filepath.Join(canonRoot, ".crush"), entries[0].DataDir)
}

func TestCanonicalPath_MissingLeaf(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	link := filepath.Join(base, "link")
	require.NoError(t, os.Symlink(base, link))
	resolvedBase, err := filepath.EvalSymlinks(base)
	require.NoError(t, err)
	require.Equal(t, filepath.Join(resolvedBase, "missing", "x"), CanonicalPath(filepath.Join(link, "missing", "x")))
}
