package provision

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"mctest/internal/fsutil"
)

func TestCustomJarOnlyFromApprovedRoots(t *testing.T) {
	approved := t.TempDir()
	cache := filepath.Join(t.TempDir(), "jars")
	jar := writeJar(t, zipEntry{name: "A.class", content: classFile(65)})

	inRoot := filepath.Join(approved, "server.jar")
	data, _ := os.ReadFile(jar)
	os.WriteFile(inRoot, data, 0o644)

	outside := filepath.Join(t.TempDir(), "evil.jar")
	os.WriteFile(outside, data, 0o644)

	if _, err := ResolveCustomJar(outside, []string{approved}, cache); err == nil || !strings.Contains(err.Error(), "FORBIDDEN_PATH") {
		t.Fatalf("outside path err = %v, want FORBIDDEN_PATH", err)
	}

	got, err := ResolveCustomJar(inRoot, []string{approved}, cache)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(got, cache) {
		t.Fatalf("resolved %q, want a path inside the cache %q", got, cache)
	}
	if _, err := os.Stat(got); err != nil {
		t.Fatalf("cache copy missing: %v", err)
	}

	// An existing cache path is accepted as-is.
	again, err := ResolveCustomJar(got, nil, cache)
	if err != nil {
		t.Fatal(err)
	}
	canonGot, _ := fsutil.CanonicalPath(got)
	canonAgain, _ := fsutil.CanonicalPath(again)
	if !strings.EqualFold(canonAgain, canonGot) {
		t.Fatalf("cache path: %q %v, want %q", again, err, got)
	}
}

func TestCustomJarRejectsReparseEscape(t *testing.T) {
	approved := t.TempDir()
	outside := t.TempDir()
	jar := writeJar(t, zipEntry{name: "A.class", content: classFile(65)})
	data, _ := os.ReadFile(jar)
	os.WriteFile(filepath.Join(outside, "evil.jar"), data, 0o644)

	link := filepath.Join(approved, "esc")
	cmd := exec.Command("cmd", "/c", "mklink", "/J", link, outside)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("mklink /J: %v\n%s", err, out)
	}

	if _, err := ResolveCustomJar(filepath.Join(link, "evil.jar"), []string{approved}, filepath.Join(t.TempDir(), "jars")); err == nil || !strings.Contains(err.Error(), "FORBIDDEN_PATH") {
		t.Fatalf("junction escape err = %v, want FORBIDDEN_PATH", err)
	}
}
