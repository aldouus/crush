package backend

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const (
	pathSuggestMax      = 3
	pathTreeDepth       = 2
	pathTreeMaxPerLevel = 10
)

// badPathError reports a spawn path that does not exist or is not a
// directory, with hints for picking a valid one. It wraps
// [ErrSwarmPathNotDir] so callers can still match on it.
type badPathError struct {
	msg string
}

func (e *badPathError) Error() string { return e.msg }
func (e *badPathError) Unwrap() error { return ErrSwarmPathNotDir }

// checkSpawnPath returns nil if path is an existing directory, otherwise
// a [badPathError] listing the closest known workspace roots and a
// directory tree of the deepest existing ancestor.
func checkSpawnPath(path string, known []string) error {
	info, err := os.Stat(path)
	if err == nil && info.IsDir() {
		return nil
	}
	var sb strings.Builder
	if err == nil {
		fmt.Fprintf(&sb, "path is not a directory: %s", path)
	} else {
		fmt.Fprintf(&sb, "path does not exist: %s", path)
	}
	if sugg := closestPaths(path, known, pathSuggestMax); len(sugg) > 0 {
		sb.WriteString("\ndid you mean:")
		for _, s := range sugg {
			sb.WriteString("\n  " + s)
		}
	}
	if anc := deepestExistingDir(path); anc != "" {
		sb.WriteString("\nnearest existing parent:\n")
		sb.WriteString(renderDirTree(anc, pathTreeDepth, pathTreeMaxPerLevel))
	}
	return &badPathError{msg: strings.TrimRight(sb.String(), "\n")}
}

// levenshtein returns the edit distance between a and b, by rune.
func levenshtein(a, b string) int {
	ar, br := []rune(a), []rune(b)
	prev := make([]int, len(br)+1)
	cur := make([]int, len(br)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ar); i++ {
		cur[0] = i
		for j := 1; j <= len(br); j++ {
			cost := 1
			if ar[i-1] == br[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev, cur = cur, prev
	}
	return prev[len(br)]
}

// closestPaths returns up to n candidates nearest to target by
// Levenshtein distance, ignoring any farther than half the target's
// length (min 3) so unrelated paths are not suggested.
func closestPaths(target string, candidates []string, n int) []string {
	threshold := max(len([]rune(target))/2, 3)
	type scored struct {
		path string
		dist int
	}
	seen := map[string]bool{}
	var hits []scored
	for _, c := range candidates {
		if c == "" || seen[c] {
			continue
		}
		seen[c] = true
		if d := levenshtein(strings.ToLower(target), strings.ToLower(c)); d <= threshold {
			hits = append(hits, scored{c, d})
		}
	}
	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].dist != hits[j].dist {
			return hits[i].dist < hits[j].dist
		}
		return hits[i].path < hits[j].path
	})
	out := make([]string, 0, n)
	for i := 0; i < len(hits) && i < n; i++ {
		out = append(out, hits[i].path)
	}
	return out
}

// deepestExistingDir walks up from path to the first ancestor that is
// an existing directory. Returns "" if none is found.
func deepestExistingDir(path string) string {
	p := filepath.Clean(path)
	for {
		parent := filepath.Dir(p)
		if parent == p {
			if info, err := os.Stat(p); err == nil && info.IsDir() {
				return p
			}
			return ""
		}
		p = parent
		if info, err := os.Stat(p); err == nil && info.IsDir() {
			return p
		}
	}
}

// renderDirTree renders a directory-only tree of root to depth levels,
// skipping hidden directories and truncating each level to maxPerLevel
// entries followed by "... and N more".
func renderDirTree(root string, depth, maxPerLevel int) string {
	var sb strings.Builder
	sb.WriteString(root + "/\n")
	writeDirLevel(&sb, root, 1, depth, maxPerLevel)
	return sb.String()
}

func writeDirLevel(sb *strings.Builder, dir string, level, depth, maxPerLevel int) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	var dirs []string
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		dirs = append(dirs, e.Name())
	}
	indent := strings.Repeat("  ", level)
	for i, name := range dirs {
		if i == maxPerLevel {
			fmt.Fprintf(sb, "%s... and %d more\n", indent, len(dirs)-maxPerLevel)
			break
		}
		fmt.Fprintf(sb, "%s%s/\n", indent, name)
		if level < depth {
			writeDirLevel(sb, filepath.Join(dir, name), level+1, depth, maxPerLevel)
		}
	}
}

// gitHeadWarning returns a non-empty warning when dir is a git repo
// whose HEAD does not resolve to a commit (e.g. a fresh repo or a
// dangling ref). Non-repos and worktree/.git-file layouts return "".
func gitHeadWarning(dir string) string {
	gitDir := filepath.Join(dir, ".git")
	info, err := os.Stat(gitDir)
	if err != nil || !info.IsDir() {
		return ""
	}
	head, err := os.ReadFile(filepath.Join(gitDir, "HEAD"))
	if err != nil {
		return fmt.Sprintf("warning: %s is a git repo but HEAD is unreadable", dir)
	}
	ref, ok := strings.CutPrefix(strings.TrimSpace(string(head)), "ref: ")
	if !ok {
		return ""
	}
	if _, err := os.Stat(filepath.Join(gitDir, filepath.FromSlash(ref))); err == nil {
		return ""
	}
	if packed, err := os.ReadFile(filepath.Join(gitDir, "packed-refs")); err == nil {
		for line := range strings.SplitSeq(string(packed), "\n") {
			if strings.HasSuffix(strings.TrimSpace(line), " "+ref) {
				return ""
			}
		}
	}
	return fmt.Sprintf("warning: %s is a git repo but HEAD (%s) does not resolve to a commit", dir, ref)
}

// knownWorkspaceRoots lists workspace roots from the registry plus any
// currently running workspaces.
func (b *Backend) knownWorkspaceRoots() []string {
	var roots []string
	if b.registry != nil {
		if entries, err := b.registry.List(); err == nil {
			for _, e := range entries {
				roots = append(roots, e.Root)
			}
		}
	}
	for _, ws := range b.workspaces.Seq2() {
		roots = append(roots, ws.resolvedPath)
	}
	return roots
}
