package provision

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"mctest/internal/fsutil"
)

// ResolveCustomJar validates that path is either already in the sha256 cache
// or lies under a canonical approved root, checks its bytecode is scannable,
// and copies it into cache\jars\<sha256>.jar. Agents never get an arbitrary
// filesystem path: the desktop picker copies into the cache first.
func ResolveCustomJar(path string, approvedRoots []string, cacheDir string) (string, error) {
	canon, err := fsutil.CanonicalPath(path)
	if err != nil {
		return "", fmt.Errorf("FORBIDDEN_PATH: %w", err)
	}
	if fi, err := os.Stat(canon); err != nil || fi.IsDir() {
		return "", fmt.Errorf("FORBIDDEN_PATH: %s is not a readable file", path)
	}

	if canonCache, err := fsutil.CanonicalPath(cacheDir); err == nil {
		if fsutil.CheckContained(canonCache, canon) == nil {
			return canon, nil // already a cache artifact
		}
	}

	allowed := false
	for _, root := range approvedRoots {
		canonRoot, err := fsutil.CanonicalPath(root)
		if err != nil {
			continue
		}
		if fsutil.CheckContained(canonRoot, canon) == nil {
			allowed = true
			break
		}
	}
	if !allowed {
		return "", fmt.Errorf("FORBIDDEN_PATH: %s is neither in the cache nor under an approved root", path)
	}

	// Bytecode floor before install: the jar must be a well-formed class archive.
	if _, err := MaxClassMajor(canon); err != nil {
		return "", fmt.Errorf("CUSTOM_JAR_INVALID: %w", err)
	}

	sum, err := fileSHA256(canon)
	if err != nil {
		return "", err
	}
	dest := filepath.Join(cacheDir, sum+".jar")
	if _, err := os.Stat(dest); err == nil {
		return dest, nil
	}
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		return "", err
	}
	tmp := dest + ".tmp." + fmt.Sprintf("%d-%d", os.Getpid(), time.Now().UnixNano())
	if err := copyFile(canon, tmp); err != nil {
		os.Remove(tmp)
		return "", err
	}
	if err := os.Rename(tmp, dest); err != nil {
		os.Remove(tmp)
		return "", err
	}
	return dest, nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
