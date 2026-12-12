package transfer

import (
	"bytes"
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/taigrr/crush/internal/db"
)

func TestHomeRelAndDestRoot(t *testing.T) {
	skipOnWindows(t)
	t.Parallel()
	mac, linux := "/Users/tai", "/home/tai"

	rel := HomeRel(mac, "/Users/tai/code/foss/crush")
	require.Equal(t, "code/foss/crush", rel)
	require.Equal(t, "/home/tai/code/foss/crush", DestRoot("/Users/tai/code/foss/crush", rel, linux))

	rel = HomeRel(linux, "/home/tai/code/foss/crush")
	require.Equal(t, "code/foss/crush", rel)
	require.Equal(t, "/Users/tai/code/foss/crush", DestRoot("/home/tai/code/foss/crush", rel, mac))

	require.Empty(t, HomeRel(mac, "/Users/taiX/proj"), "prefix match must respect path boundaries")
	require.Empty(t, HomeRel(mac, "/Users/tai"), "home itself is not mapped")
	require.Empty(t, HomeRel(mac, "/opt/proj"))
	require.Equal(t, "/opt/proj", DestRoot("/opt/proj", "", linux))
	require.Equal(t, "/Volumes/Store1/code/x", DestRoot("/Volumes/Store1/code/x", "", linux))
	require.Equal(t, "/x/y", DestRoot("/x/y", "../escape", linux), "escaping relative roots are ignored")
}

func TestHomeRelSymlinkedHome(t *testing.T) {
	skipOnWindows(t)
	t.Parallel()
	base := t.TempDir()
	store := filepath.Join(base, "Volumes", "Store1", "code")
	home := filepath.Join(base, "Users", "tai")
	require.NoError(t, os.MkdirAll(filepath.Join(store, "proj"), 0o755))
	require.NoError(t, os.MkdirAll(home, 0o755))
	require.NoError(t, os.Symlink(store, filepath.Join(home, "code")))
	canonRoot, err := filepath.EvalSymlinks(filepath.Join(home, "code", "proj"))
	require.NoError(t, err)

	// The canonical root alone sits outside home; the workspace's
	// spelling through the symlink maps.
	require.Empty(t, HomeRel(home, canonRoot))
	require.Equal(t, "code/proj", HomeRel(home, filepath.Join(home, "code", "proj"), canonRoot))

	// A symlinked home itself still matches a root under its target.
	linkHome := filepath.Join(base, "linkhome")
	require.NoError(t, os.Symlink(home, linkHome))
	require.NoError(t, os.MkdirAll(filepath.Join(home, "p2"), 0o755))
	realP2, err := filepath.EvalSymlinks(filepath.Join(home, "p2"))
	require.NoError(t, err)
	require.Equal(t, "p2", HomeRel(linkHome, realP2))
}

func TestHomeDirFallsBackWhenHomeMissing(t *testing.T) {
	t.Setenv("HOME", filepath.Join(t.TempDir(), "does-not-exist"))
	home := HomeDir()
	fi, err := os.Stat(home)
	require.NoError(t, err)
	require.True(t, fi.IsDir())
}

func TestRewriteRowPaths(t *testing.T) {
	skipOnWindows(t)
	t.Parallel()
	s := func(v string) Value { return Value{K: "s", V: v} }
	rows := []Row{
		{Table: "sessions", Cols: map[string]Value{"working_dir": s("/Users/tai/code/x/sub"), "title": s("/Users/tai/code/x")}},
		{Table: "files", Cols: map[string]Value{"path": s("/Users/tai/code/x/a.go")}},
		{Table: "read_files", Cols: map[string]Value{"path": s("/Users/tai/notes.md")}},
		{Table: "read_files", Cols: map[string]Value{"path": s("/Users/taiX/a")}},
		{Table: "worktrees", Cols: map[string]Value{"path": s("/opt/wt")}},
		{Table: "messages", Cols: map[string]Value{"parts": s("/Users/tai/code/x/a.go")}},
	}
	RewriteRowPaths(rows, []PathMap{{From: "/Users/tai/code/x", To: "/home/tai/code/x"}, {From: "/Users/tai", To: "/home/tai"}})
	require.Equal(t, "/home/tai/code/x/sub", rows[0].Cols["working_dir"].V)
	require.Equal(t, "/Users/tai/code/x", rows[0].Cols["title"].V)
	require.Equal(t, "/home/tai/code/x/a.go", rows[1].Cols["path"].V)
	require.Equal(t, "/home/tai/notes.md", rows[2].Cols["path"].V)
	require.Equal(t, "/Users/taiX/a", rows[3].Cols["path"].V)
	require.Equal(t, "/opt/wt", rows[4].Cols["path"].V)
	require.Equal(t, "/Users/tai/code/x/a.go", rows[5].Cols["parts"].V, "message content is untouched")
}

func exportDBOnly(t *testing.T, m Manifest, filePath string) *bytes.Buffer {
	t.Helper()
	srcData := t.TempDir()
	conn := openDB(t, srcData)
	now := time.Now().UnixMilli()
	_, err := conn.Exec(`INSERT INTO sessions (id, title, message_count, prompt_tokens, completion_tokens, cost, updated_at, created_at, working_dir) VALUES ('s1','Root',0,0,0,0,?,?,?)`, now, now, m.Root)
	require.NoError(t, err)
	_, err = conn.Exec(`INSERT INTO files (id, session_id, path, content, version, created_at, updated_at) VALUES ('f1','s1',?,'x',0,?,?)`, filePath, now, now)
	require.NoError(t, err)
	m.SessionID = "s1"
	m.DataDirRel = ".crush"
	var buf bytes.Buffer
	require.NoError(t, Export(t.Context(), &buf, ExportParams{DB: conn, Plan: PlanDBOnly, Manifest: m}))
	return &buf
}

func importAt(t *testing.T, buf *bytes.Buffer, home string) (ImportResult, string, string) {
	t.Helper()
	var wd, fp string
	res, err := Import(context.Background(), buf, ImportParams{
		Plan: PlanDBOnly,
		Home: home,
		OpenDB: func(ctx context.Context, dataDir string) (*sql.DB, func(), error) {
			c, err := db.Connect(ctx, dataDir)
			return c, func() {}, err
		},
	})
	require.NoError(t, err)
	dataDir := filepath.Join(res.Root, ".crush")
	t.Cleanup(func() { _ = db.Release(dataDir) })
	ro, err := db.OpenReadOnly(dataDir)
	require.NoError(t, err)
	defer ro.Close()
	require.NoError(t, ro.QueryRow(`SELECT working_dir FROM sessions WHERE id='s1'`).Scan(&wd))
	require.NoError(t, ro.QueryRow(`SELECT path FROM files WHERE id='f1'`).Scan(&fp))
	return res, wd, fp
}

func TestImportMapsHomeRelativeRoot(t *testing.T) {
	skipOnWindows(t)
	t.Cleanup(db.ResetPool)
	srcHome := "/Users/nobody-src"
	dstHome := t.TempDir()
	buf := exportDBOnly(t, Manifest{Root: srcHome + "/code/proj", RootHomeRel: "code/proj", SourceHome: srcHome}, srcHome+"/.config/x.json")
	res, wd, fp := importAt(t, buf, dstHome)
	require.Equal(t, filepath.Join(dstHome, "code", "proj"), res.Root)
	require.Equal(t, res.Root, wd)
	require.Equal(t, filepath.Join(dstHome, ".config", "x.json"), fp)
}

func TestImportLegacyManifestKeepsRoot(t *testing.T) {
	t.Cleanup(db.ResetPool)
	root := filepath.Join(t.TempDir(), "proj")
	buf := exportDBOnly(t, Manifest{Root: root}, root+"/a.go")
	res, wd, fp := importAt(t, buf, t.TempDir())
	require.Equal(t, root, res.Root, "without root_home_rel the absolute path is kept")
	require.Equal(t, root, wd)
	require.Equal(t, root+"/a.go", fp)
}

// skipOnWindows skips tests built on POSIX home layouts (/Users, /home).
func skipOnWindows(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX home paths")
	}
}
