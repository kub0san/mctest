package fsutil

// Path helpers shared by destructive operations and path-scoped trust checks.

// CanonicalPath makes path absolute and resolves symlinks/junctions on the
// deepest existing ancestor, re-appending the not-yet-existing remainder.
func CanonicalPath(path string) (string, error) { return canonical(path) }

// CheckContained enforces that target is strictly inside root, comparing
// canonical paths by components (case-insensitive on Windows, volume-aware).
// Both arguments must already be canonical (see CanonicalPath).
func CheckContained(root, target string) error { return checkContained(root, target) }
