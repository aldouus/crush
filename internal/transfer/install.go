package transfer

import (
	"context"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// Install describes a dependency install to run in a package directory
// whose node_modules was left out of the bundle.
type Install struct {
	// Dir is the package directory relative to the project root ("."
	// for the root itself).
	Dir string `json:"dir"`
	// Tool is "bun" or "npm".
	Tool string `json:"tool"`
	// Status is "started", "skipped" (tool not on PATH), "ok" or "failed".
	Status string `json:"status,omitempty"`
	// Error explains a skipped or failed install.
	Error string `json:"error,omitempty"`
}

// ExcludedPackageDirs lists directories (relative, slash-separated) that
// hold both a package.json and a node_modules directory that opts would
// leave out of the bundle.
func ExcludedPackageDirs(ctx context.Context, root string, opts TreeOptions) []string {
	if !slices.Contains(opts.Excludes, "node_modules") {
		return nil
	}
	var dirs []string
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if d != nil && d.IsDir() && p != root {
				return filepath.SkipDir
			}
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if !d.IsDir() {
			return nil
		}
		rel := "."
		if p != root {
			r, err := filepath.Rel(root, p)
			if err != nil {
				return nil
			}
			rel = filepath.ToSlash(r)
			if d.Name() == "node_modules" {
				parent := path.Dir(rel)
				if fileExists(filepath.Join(filepath.Dir(p), "package.json")) {
					dirs = append(dirs, parent)
				}
				return filepath.SkipDir
			}
			if opts.skip(rel, d) || rel == ".git" {
				return filepath.SkipDir
			}
		}
		return nil
	})
	return dirs
}

// InstallTool picks the package manager for dir: bun when a bun lockfile
// is present, npm otherwise.
func InstallTool(dir string) string {
	if fileExists(filepath.Join(dir, "bun.lock")) || fileExists(filepath.Join(dir, "bun.lockb")) {
		return "bun"
	}
	return "npm"
}

// PlanInstalls resolves the tool for each package dir under root and
// marks installs whose tool is missing from PATH as skipped. lookPath
// defaults to [exec.LookPath].
func PlanInstalls(root string, dirs []string, lookPath func(string) (string, error)) []Install {
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	out := make([]Install, 0, len(dirs))
	for _, rel := range dirs {
		clean := path.Clean(rel)
		if strings.Contains(clean, "..") || path.IsAbs(clean) || !filepath.IsLocal(filepath.FromSlash(clean)) && clean != "." {
			out = append(out, Install{Dir: rel, Status: "skipped", Error: "unsafe package path"})
			continue
		}
		rel = clean
		if !withinRoot(root, rel) {
			out = append(out, Install{Dir: rel, Status: "skipped", Error: "package path leaves the project"})
			continue
		}
		in := Install{Dir: rel, Tool: InstallTool(joinRel(root, rel)), Status: "started"}
		if _, err := lookPath(in.Tool); err != nil {
			in.Status, in.Error = "skipped", in.Tool+" not found on PATH"
		}
		out = append(out, in)
	}
	return out
}

// RunInstall runs in's tool in its directory under root.
func RunInstall(ctx context.Context, root string, in Install) ([]byte, error) {
	cmd := exec.CommandContext(ctx, in.Tool, "install")
	cmd.Dir = joinRel(root, in.Dir)
	return cmd.CombinedOutput()
}

func fileExists(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.Mode().IsRegular()
}

// withinRoot reports whether rel, with symlinks resolved, stays inside root.
func withinRoot(root, rel string) bool {
	base, err := filepath.EvalSymlinks(root)
	if err != nil {
		return false
	}
	dir, err := filepath.EvalSymlinks(joinRel(root, rel))
	if err != nil {
		return false
	}
	r, err := filepath.Rel(base, dir)
	return err == nil && (r == "." || filepath.IsLocal(r))
}
