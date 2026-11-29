package backend

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/taigrr/crush/internal/registry"
)

func createDotCrushDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("failed to create data directory: %q %w", dir, err)
	}

	gitIgnorePath := filepath.Join(dir, ".gitignore")
	if _, err := os.Stat(gitIgnorePath); os.IsNotExist(err) {
		if err := os.WriteFile(gitIgnorePath, []byte("*\n"), 0o644); err != nil {
			return fmt.Errorf("failed to create .gitignore file: %q %w", gitIgnorePath, err)
		}
	}

	return nil
}

// sameRoot reports whether two workspace roots name the same directory,
// comparing their canonical (symlink-resolved) forms when they differ.
func sameRoot(a, b string) bool {
	return a == b || pathKey(a) == pathKey(b)
}

// pathKey is the comparison key for a workspace root or data dir: the
// canonical path, cleaned with native separators (so "/x/" and "/x"
// match on every OS) and case-folded on Windows.
func pathKey(p string) string {
	k := filepath.Clean(filepath.FromSlash(registry.CanonicalPath(p)))
	if runtime.GOOS == "windows" {
		k = strings.ToLower(k)
	}
	return k
}
