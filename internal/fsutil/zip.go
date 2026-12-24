package fsutil

import (
	"archive/zip"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// ExtractLimits bounds zip extraction.
type ExtractLimits struct {
	MaxExpandedBytes int64
	MaxEntryBytes    int64
}

// ExtractZip extracts src into dest, rejecting traversal, absolute paths,
// Windows device names, symlink entries, encrypted entries and anything over
// the size limits. Nested archives are written as plain files - never recursed
// into.
func ExtractZip(src, dest string, lim ExtractLimits) error {
	zr, err := zip.OpenReader(src)
	if err != nil {
		return err
	}
	defer zr.Close()

	var declared, written int64
	for _, f := range zr.File {
		clean := path.Clean(strings.ReplaceAll(f.Name, "\\", "/"))
		if clean == "." {
			continue
		}
		if path.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, "../") || (len(clean) >= 2 && clean[1] == ':') {
			return fmt.Errorf("UNSAFE_ENTRY: %q", f.Name)
		}
		if hasReservedWindowsName(clean) {
			return fmt.Errorf("UNSAFE_ENTRY: reserved device name %q", f.Name)
		}
		if f.Flags&0x1 != 0 {
			return fmt.Errorf("ENCRYPTED_ENTRY: %q", f.Name)
		}
		if f.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("UNSAFE_ENTRY: symlink entry %q", f.Name)
		}
		// Declared sizes are only a cheap early reject: an archive can lie
		// about them, so the budget is enforced again on the bytes actually
		// written while extracting.
		if int64(f.UncompressedSize64) > lim.MaxEntryBytes {
			return fmt.Errorf("ENTRY_TOO_LARGE: %q (%d bytes)", f.Name, f.UncompressedSize64)
		}
		declared += int64(f.UncompressedSize64)
		if declared > lim.MaxExpandedBytes {
			return fmt.Errorf("EXPANDED_TOO_LARGE: %d bytes", declared)
		}

		target := filepath.Join(dest, filepath.FromSlash(clean))
		if f.FileInfo().IsDir() {
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		n, err := extractOne(f.Name, rc, target, lim.MaxEntryBytes, lim.MaxExpandedBytes-written)
		rc.Close()
		if err != nil {
			return err
		}
		written += n
	}
	return nil
}

// reservedWindowsNames are the DOS device names Windows resolves in any path
// segment, with or without an extension.
var reservedWindowsNames = func() map[string]bool {
	m := map[string]bool{"CON": true, "PRN": true, "AUX": true, "NUL": true}
	for _, dev := range []string{"COM", "LPT"} {
		for i := '1'; i <= '9'; i++ {
			m[dev+string(i)] = true
		}
	}
	return m
}()

// hasReservedWindowsName reports whether any segment of a slash-separated path
// names a Windows device. Windows ignores the extension and trailing dots or
// spaces, so "CON", "con.txt" and "aux/" all resolve to devices.
func hasReservedWindowsName(slashPath string) bool {
	for _, seg := range strings.Split(slashPath, "/") {
		name := seg
		if i := strings.IndexByte(name, '.'); i >= 0 {
			name = name[:i]
		}
		name = strings.TrimRight(name, " ")
		if reservedWindowsNames[strings.ToUpper(name)] {
			return true
		}
	}
	return false
}

// extractOne writes rc to target, enforcing the per-entry cap and the remaining
// expanded budget against the bytes actually written, not the declared sizes.
// It returns the bytes written, or 0 with the file removed on any excess.
func extractOne(name string, rc io.Reader, target string, maxEntry, remaining int64) (int64, error) {
	out, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return 0, err
	}
	limit := maxEntry
	if remaining < limit {
		limit = remaining
	}
	n, err := io.Copy(out, io.LimitReader(rc, limit+1))
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(target)
		return 0, err
	}
	if n > maxEntry {
		os.Remove(target)
		return 0, fmt.Errorf("ENTRY_TOO_LARGE: %q actual size exceeded %d", name, maxEntry)
	}
	if n > remaining {
		os.Remove(target)
		return 0, fmt.Errorf("EXPANDED_TOO_LARGE: %q pushed the expanded total over the budget", name)
	}
	return n, nil
}
