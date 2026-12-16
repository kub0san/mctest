//go:build windows

// Package fsutil holds filesystem helpers with Windows-safe semantics.
package fsutil

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// PartialDeleteError reports what was deleted and what remains.
type PartialDeleteError struct {
	Deleted   []string
	Remaining []string
	Err       error
}

func (e *PartialDeleteError) Error() string {
	return fmt.Sprintf("PATH_DELETE_PARTIAL: deleted %d, remaining %v: %v", len(e.Deleted), e.Remaining, e.Err)
}

func (e *PartialDeleteError) Unwrap() error { return e.Err }

// preDeleteHook runs immediately before each entry is removed (tests only).
var preDeleteHook func(path string)

// SetPreDeleteHookForTest installs a hook called right before deleting an
// entry; production code never sets it.
func SetPreDeleteHookForTest(f func(path string)) { preDeleteHook = f }

// SafeDeleteTree deletes target, which must be strictly inside root.
// Paths are compared by canonical components (case-insensitive on Windows,
// volume-aware), reparse points are unlinked but never traversed, and every
// entry is revalidated immediately before deletion.
func SafeDeleteTree(root, target string) error {
	cr, err := canonical(root)
	if err != nil {
		return fmt.Errorf("PATH_ESCAPE: cannot resolve root %q: %w", root, err)
	}
	ct, err := canonical(target)
	if err != nil {
		return fmt.Errorf("PATH_ESCAPE: cannot resolve target %q: %w", target, err)
	}
	if err := checkContained(cr, ct); err != nil {
		return err
	}
	if _, err := os.Lstat(ct); os.IsNotExist(err) {
		return nil
	}
	d := &deleter{}
	d.entry(ct)
	if len(d.remaining) > 0 {
		return &PartialDeleteError{Deleted: d.deleted, Remaining: d.remaining, Err: d.firstErr}
	}
	return nil
}

// checkContained is the pure path rule: target strictly inside root,
// component-aware (so root "…\server" does not contain "…\server-old") and
// volume-aware. Both paths must already be canonical.
func checkContained(root, target string) error {
	if !strings.EqualFold(filepath.VolumeName(root), filepath.VolumeName(target)) {
		return fmt.Errorf("PATH_ESCAPE: %q and %q are on different volumes", root, target)
	}
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return fmt.Errorf("PATH_ESCAPE: %q is not under %q: %w", target, root, err)
	}
	if rel == "." {
		return fmt.Errorf("PATH_ESCAPE: refusing to delete the root itself (%q)", root)
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("PATH_ESCAPE: %q is outside %q", target, root)
	}
	return nil
}

// canonical makes path absolute and resolves symlinks/junctions on the
// deepest existing ancestor, re-appending the not-yet-existing remainder.
func canonical(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	abs = filepath.Clean(abs)
	p := abs
	var rest []string
	for {
		if _, err := os.Lstat(p); err == nil {
			// EvalSymlinks can still fail on Windows for paths through
			// junctions, so only accept a successful resolution; otherwise
			// keep walking up to a resolvable ancestor.
			if real, err := filepath.EvalSymlinks(p); err == nil {
				return filepath.Join(append([]string{real}, rest...)...), nil
			}
		}
		parent := filepath.Dir(p)
		if parent == p {
			return "", os.ErrNotExist
		}
		rest = append([]string{filepath.Base(p)}, rest...)
		p = parent
	}
}

type deleter struct {
	deleted   []string
	remaining []string
	firstErr  error
}

func (d *deleter) fail(path string, err error) {
	d.remaining = append(d.remaining, path)
	if d.firstErr == nil {
		d.firstErr = err
	}
}

// entry deletes one filesystem entry without ever following reparse points.
func (d *deleter) entry(path string) {
	fi, err := os.Lstat(path) // Lstat: never follows
	if err != nil {
		if os.IsNotExist(err) {
			return
		}
		d.fail(path, err)
		return
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		// Junction/symlink: unlink the entry itself, never its target.
		d.remove(path)
		return
	}
	if fi.IsDir() {
		entries, err := os.ReadDir(path)
		if err != nil {
			d.fail(path, err)
			return
		}
		for _, e := range entries {
			d.entry(filepath.Join(path, e.Name()))
		}
	}
	d.remove(path)
}

// remove revalidates the entry immediately before deleting it: a directory
// swapped for a junction after the walk must be unlinked, not followed.
func (d *deleter) remove(path string) {
	if preDeleteHook != nil {
		preDeleteHook(path)
	}
	if fi, err := os.Lstat(path); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		if err := os.Remove(path); err != nil { // unlink the link itself
			d.fail(path, err)
			return
		}
		d.deleted = append(d.deleted, path)
		return
	}
	if err := os.Remove(path); err != nil {
		d.fail(path, err)
		return
	}
	d.deleted = append(d.deleted, path)
}

var _ = errors.Is
