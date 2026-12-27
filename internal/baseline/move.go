package baseline

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// moveDir renames src to dst, falling back to a copy when the two paths are
// on different volumes (#60: instance dirs may live outside the baselines
// volume, so os.Rename returns EXDEV/ERROR_NOT_SAME_DEVICE). The copy is
// written to a sibling temporary directory and renamed into place, so a
// failure leaves dst absent and src untouched; src is only removed after the
// copy is durably in place.
func moveDir(src, dst string) error {
	err := os.Rename(src, dst)
	if err == nil || !isCrossDevice(err) {
		return err
	}
	if _, statErr := os.Lstat(dst); statErr == nil {
		return fs.ErrExist
	}
	tmp := dst + ".copying"
	if err := os.RemoveAll(tmp); err != nil {
		return err
	}
	if err := copyTreeForMove(src, tmp); err != nil {
		_ = os.RemoveAll(tmp)
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.RemoveAll(tmp)
		return err
	}
	return os.RemoveAll(src)
}

// copyTreeForMove copies a directory tree, preserving file modes and creating
// parent directories. Symlinks are refused: a baseline or instance tree has
// no business carrying them across a volume boundary.
func copyTreeForMove(src, dst string) error {
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		out := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(out, 0o755)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			return errors.New("refusing to move symlink " + path)
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		w, err := os.OpenFile(out, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, info.Mode().Perm())
		if err != nil {
			f.Close()
			return err
		}
		_, copErr := io.Copy(w, f)
		closeW := w.Close()
		f.Close()
		if copErr != nil {
			return copErr
		}
		return closeW
	})
}
