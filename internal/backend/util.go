package backend

import (
	"fmt"
	"os"
	"path/filepath"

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
	return a == b || registry.CanonicalPath(a) == registry.CanonicalPath(b)
}
