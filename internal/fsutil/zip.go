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
// symlink entries, encrypted entries and anything over the size limits.
// Nested archives are written as plain files - never recursed into.
func ExtractZip(src, dest string, lim ExtractLimits) error {
	zr, err := zip.OpenReader(src)
	if err != nil {
		return err
	}
	defer zr.Close()

	var total int64
	for _, f := range zr.File {
		clean := path.Clean(strings.ReplaceAll(f.Name, "\\", "/"))
		if clean == "." {
			continue
		}
		if path.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, "../") || (len(clean) >= 2 && clean[1] == ':') {
			return fmt.Errorf("UNSAFE_ENTRY: %q", f.Name)
		}
		if f.Flags&0x1 != 0 {
			return fmt.Errorf("ENCRYPTED_ENTRY: %q", f.Name)
		}
		if f.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("UNSAFE_ENTRY: symlink entry %q", f.Name)
		}
		if int64(f.UncompressedSize64) > lim.MaxEntryBytes {
			return fmt.Errorf("ENTRY_TOO_LARGE: %q (%d bytes)", f.Name, f.UncompressedSize64)
		}
		total += int64(f.UncompressedSize64)
		if total > lim.MaxExpandedBytes {
			return fmt.Errorf("EXPANDED_TOO_LARGE: %d bytes", total)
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
		if err := extractOne(f, target, lim.MaxEntryBytes); err != nil {
			return err
		}
	}
	return nil
}

func extractOne(f *zip.File, target string, maxEntry int64) error {
	rc, err := f.Open()
	if err != nil {
		return err
	}
	defer rc.Close()
	out, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	n, err := io.Copy(out, io.LimitReader(rc, maxEntry+1))
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(target)
		return err
	}
	if n > maxEntry {
		os.Remove(target)
		return fmt.Errorf("ENTRY_TOO_LARGE: %q actual size exceeded %d", f.Name, maxEntry)
	}
	return nil
}
