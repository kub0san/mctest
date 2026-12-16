//go:build !windows

package fsutil

import "path/filepath"

// resolveExisting is the portable fallback for canonical path resolution.
func resolveExisting(path string) (string, error) { return filepath.EvalSymlinks(path) }
