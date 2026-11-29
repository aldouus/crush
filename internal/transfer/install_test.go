package transfer

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func writeFiles(t *testing.T, root string, files ...string) {
	t.Helper()
	for _, f := range files {
		p := filepath.Join(root, filepath.FromSlash(f))
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte("x"), 0o644))
	}
}

func TestTreeExcludesNestedNodeModules(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeFiles(t, root,
		"package.json", "node_modules/a/index.js",
		"web/package.json", "web/node_modules/b/index.js",
		"web/src/node_modules/c.js", "web/src/app.js",
	)
	var shipped []string
	require.NoError(t, walkTree(t.Context(), root, TreeOptions{Excludes: DefaultExcludes}, func(rel string, info os.FileInfo) error {
		if info.Mode().IsRegular() {
			shipped = append(shipped, rel)
		}
		return nil
	}))
	require.ElementsMatch(t, []string{"package.json", "web/package.json", "web/src/app.js"}, shipped)
}

func TestExcludedPackageDirs(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeFiles(t, root,
		"package.json", "node_modules/a/package.json", "node_modules/a/node_modules/x/package.json",
		"apps/web/package.json", "apps/web/node_modules/b.js",
		"apps/api/package.json",
		"lib/node_modules/orphan.js",
		".git/package.json", ".git/node_modules/z.js",
	)
	dirs := ExcludedPackageDirs(t.Context(), root, TreeOptions{DataDirRel: ".crush", Excludes: DefaultExcludes})
	require.ElementsMatch(t, []string{".", "apps/web"}, dirs)

	require.Empty(t, ExcludedPackageDirs(t.Context(), root, TreeOptions{}))
}

func TestPlanInstallsToolChoice(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeFiles(t, root,
		"package.json", "bun.lock",
		"a/package.json", "a/bun.lockb",
		"b/package.json", "b/package-lock.json",
		"b/c/package.json",
	)
	all := func(string) (string, error) { return "/bin/x", nil }
	got := PlanInstalls(root, []string{".", "a", "b", "b/c"}, all)
	require.Equal(t, []Install{
		{Dir: ".", Tool: "bun", Status: "started"},
		{Dir: "a", Tool: "bun", Status: "started"},
		{Dir: "b", Tool: "npm", Status: "started"},
		{Dir: "b/c", Tool: "npm", Status: "started"},
	}, got)

	noBun := func(name string) (string, error) {
		if name == "bun" {
			return "", errors.New("missing")
		}
		return "/bin/npm", nil
	}
	for _, bad := range []string{"../x", "/etc", "a/../../x"} {
		got = PlanInstalls(root, []string{bad}, all)
		require.Equal(t, "skipped", got[0].Status, bad)
		require.Empty(t, got[0].Tool, bad)
	}

	got = PlanInstalls(root, []string{".", "b"}, noBun)
	require.Equal(t, "skipped", got[0].Status)
	require.Contains(t, got[0].Error, "bun not found on PATH")
	require.Equal(t, "started", got[1].Status)
}

func TestInspectDestIgnoresNodeModules(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeFiles(t, root, "node_modules/a/index.js", "web/node_modules/b.js")
	require.NoError(t, os.MkdirAll(filepath.Join(root, "src"), 0o755))
	st, err := InspectDest(t.Context(), root)
	require.NoError(t, err)
	require.True(t, st.Exists)
	require.True(t, st.Empty)
	plan, err := Decide(st, nil, root, "")
	require.NoError(t, err)
	require.Equal(t, PlanFresh, plan)

	writeFiles(t, root, "web/app.js")
	st, err = InspectDest(t.Context(), root)
	require.NoError(t, err)
	require.False(t, st.Empty)
}
