package transfer

import (
	"os"
	"os/user"
	"path/filepath"
	"strings"

	"github.com/taigrr/crush/internal/registry"
)

// HomeDir returns this process's home directory. A HOME that does not
// exist (for example a stale value copied from another machine into a
// daemon environment) falls back to the account's home from the user
// database.
func HomeDir() string {
	home, err := os.UserHomeDir()
	if err == nil && home != "" {
		if fi, err := os.Stat(home); err == nil && fi.IsDir() {
			return home
		}
	}
	if u, err := user.Current(); err == nil && u.HomeDir != "" {
		if fi, err := os.Stat(u.HomeDir); err == nil && fi.IsDir() {
			return u.HomeDir
		}
	}
	return home
}

// relUnder returns p relative to base when p is base or lies inside it.
func relUnder(p, base string) (string, bool) {
	if p == "" || base == "" || !filepath.IsAbs(p) || !filepath.IsAbs(base) {
		return "", false
	}
	rel, err := filepath.Rel(filepath.Clean(base), filepath.Clean(p))
	if err != nil || filepath.IsAbs(rel) || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	return rel, true
}

// HomeRel returns root relative to home, slash-separated, when root lies
// under home. Each candidate spelling of root is compared with home both
// as given and in canonical (symlink-resolved) form, so a project reached
// through a symlinked directory inside home still maps. It returns ""
// when root is outside home or is home itself.
func HomeRel(home string, roots ...string) string {
	if home == "" {
		return ""
	}
	homes := []string{filepath.Clean(home), registry.CanonicalPath(home)}
	for _, r := range roots {
		if r == "" {
			continue
		}
		for _, cand := range []string{filepath.Clean(r), registry.CanonicalPath(r)} {
			for _, h := range homes {
				if rel, ok := relUnder(cand, h); ok && rel != "." {
					return filepath.ToSlash(rel)
				}
			}
		}
	}
	return ""
}

// DestRoot is where this node places a project sent from root: under
// home at relHome when the source sent a home-relative root, otherwise
// the same absolute path.
func DestRoot(root, relHome, home string) string {
	if relHome != "" && home != "" {
		rel := filepath.FromSlash(relHome)
		if !filepath.IsAbs(rel) && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return filepath.Join(home, filepath.Clean(rel))
		}
	}
	return filepath.Clean(root)
}

// pathCols are the row columns holding absolute filesystem paths.
var pathCols = map[string][]string{
	"sessions":   {"working_dir"},
	"files":      {"path"},
	"read_files": {"path"},
	"worktrees":  {"path"},
}

// PathMap is one prefix rewrite applied to stored paths.
type PathMap struct{ From, To string }

// rewritePath maps p through the first matching prefix, respecting path
// boundaries.
func rewritePath(p string, maps []PathMap) (string, bool) {
	for _, m := range maps {
		if m.From == "" || m.From == m.To {
			continue
		}
		if rel, ok := relUnder(p, m.From); ok {
			if rel == "." {
				return m.To, true
			}
			return filepath.Join(m.To, rel), true
		}
	}
	return p, false
}

// RewriteRowPaths rewrites the absolute path columns of rows through
// maps. Message content is left untouched.
func RewriteRowPaths(rows []Row, maps []PathMap) {
	if len(maps) == 0 {
		return
	}
	for i := range rows {
		for _, c := range pathCols[rows[i].Table] {
			v, ok := rows[i].Cols[c]
			if !ok || v.K != "s" {
				continue
			}
			s, ok := v.V.(string)
			if !ok {
				continue
			}
			if np, changed := rewritePath(s, maps); changed {
				rows[i].Cols[c] = Value{K: "s", V: np}
			}
		}
	}
}
