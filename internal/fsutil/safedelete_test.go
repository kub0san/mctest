//go:build windows

package fsutil

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

func mustMkdir(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
}

func mustWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func mklinkJunction(t *testing.T, link, target string) {
	t.Helper()
	cmd := exec.Command("cmd", "/c", "mklink", "/J", link, target)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("mklink /J: %v\n%s", err, out)
	}
}

func TestRefusesTargetEqualsRoot(t *testing.T) {
	root := t.TempDir()
	err := SafeDeleteTree(root, root)
	if err == nil || !strings.Contains(err.Error(), "PATH_ESCAPE") {
		t.Fatalf("err = %v, want PATH_ESCAPE", err)
	}
	if _, statErr := os.Stat(root); statErr != nil {
		t.Fatal("refusal must not delete the root")
	}
}

func TestSiblingPrefixRefused(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "server")
	target := filepath.Join(base, "server-old")
	mustMkdir(t, root)
	mustMkdir(t, target)
	mustWrite(t, filepath.Join(target, "keep.txt"), "x")

	if err := SafeDeleteTree(root, target); err == nil || !strings.Contains(err.Error(), "PATH_ESCAPE") {
		t.Fatalf("err = %v, want PATH_ESCAPE (component-aware, not string prefix)", err)
	}
	if _, err := os.Stat(filepath.Join(target, "keep.txt")); err != nil {
		t.Fatal("sibling prefix target must survive")
	}
}

func TestDriveMismatchRefused(t *testing.T) {
	if err := checkContained(`C:\Tools`, `D:\global-test-server`); err == nil {
		t.Fatal("drive mismatch must be refused")
	}
}

func TestUNCPaths(t *testing.T) {
	root := `\\host\share\root`
	if err := checkContained(root, `\\host\share\root\sub`); err != nil {
		t.Fatalf("inside UNC path refused: %v", err)
	}
	if err := checkContained(root, `\\host\share\root-old`); err == nil {
		t.Fatal("UNC sibling prefix must be refused")
	}
	if err := checkContained(root, `\\host\share\elsewhere`); err == nil {
		t.Fatal("UNC outside path must be refused")
	}
	if err := checkContained(root, `\\other\share\root\sub`); err == nil {
		t.Fatal("UNC different share must be refused")
	}
}

func TestParentJunctionResolved(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "real")
	mustMkdir(t, real)
	sub := filepath.Join(real, "sub")
	mustMkdir(t, sub)
	mustWrite(t, filepath.Join(sub, "f.txt"), "x")

	link := filepath.Join(base, "link")
	mklinkJunction(t, link, real)

	// root reached through a junction: canonical comparison must accept the
	// target that is really inside.
	if err := SafeDeleteTree(link, filepath.Join(link, "sub")); err != nil {
		t.Fatalf("junction-rooted delete refused: %v", err)
	}
	if _, err := os.Stat(sub); !os.IsNotExist(err) {
		t.Fatal("sub should be deleted")
	}
	if _, err := os.Stat(real); err != nil {
		t.Fatal("junction target root must survive")
	}
}

func TestNestedJunctionNotTraversed(t *testing.T) {
	base := t.TempDir()
	outer := filepath.Join(base, "outer")
	mustMkdir(t, outer)
	outside := filepath.Join(base, "outside")
	mustMkdir(t, outside)
	mustWrite(t, filepath.Join(outside, "precious.txt"), "keep me")

	mklinkJunction(t, filepath.Join(outer, "nested"), outside)

	if err := SafeDeleteTree(base, outer); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := os.Stat(outer); !os.IsNotExist(err) {
		t.Fatal("outer should be deleted")
	}
	if _, err := os.Stat(filepath.Join(outside, "precious.txt")); err != nil {
		t.Fatal("junction target must never be traversed")
	}
}

func TestJunctionSwappedBetweenCheckAndDelete(t *testing.T) {
	base := t.TempDir()
	outer := filepath.Join(base, "outer")
	victim := filepath.Join(outer, "victim")
	mustMkdir(t, victim)
	mustWrite(t, filepath.Join(victim, "f.txt"), "x")
	outside := filepath.Join(base, "outside")
	mustMkdir(t, outside)
	mustWrite(t, filepath.Join(outside, "precious.txt"), "keep me")

	// Swap the child dir for a junction right before its deletion.
	SetPreDeleteHookForTest(func(path string) {
		if path == victim {
			realVictim := victim + "-real"
			if err := os.Rename(victim, realVictim); err != nil {
				t.Errorf("rename: %v", err)
				return
			}
			mklinkJunction(t, victim, outside)
		}
	})
	defer SetPreDeleteHookForTest(nil)

	if err := SafeDeleteTree(base, outer); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := os.Stat(filepath.Join(outside, "precious.txt")); err != nil {
		t.Fatal("swapped-in junction target must survive")
	}
}

func TestInaccessibleChildFails(t *testing.T) {
	base := t.TempDir()
	target := filepath.Join(base, "target")
	mustMkdir(t, target)
	locked := filepath.Join(target, "locked.txt")
	mustWrite(t, locked, "x")

	// Hold the file with no sharing: deletion fails with a sharing violation.
	h, err := windows.CreateFile(windows.StringToUTF16Ptr(locked), windows.GENERIC_READ, 0, nil,
		windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(h)

	err = SafeDeleteTree(base, target)
	if err == nil {
		t.Fatal("inaccessible child must produce an error, not a silent skip")
	}
}

func TestPartialFailureReportsProgress(t *testing.T) {
	base := t.TempDir()
	target := filepath.Join(base, "target")
	mustMkdir(t, target)
	mustWrite(t, filepath.Join(target, "a.txt"), "x")
	locked := filepath.Join(target, "locked.txt")
	mustWrite(t, locked, "x")

	h, err := windows.CreateFile(windows.StringToUTF16Ptr(locked), windows.GENERIC_READ, 0, nil,
		windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(h)

	err = SafeDeleteTree(base, target)
	var pe *PartialDeleteError
	if !errors.As(err, &pe) {
		t.Fatalf("err = %T %v, want *PartialDeleteError", err, err)
	}
	if len(pe.Deleted) == 0 || !strings.Contains(strings.Join(pe.Remaining, ";"), "locked.txt") {
		t.Fatalf("progress not reported: deleted=%v remaining=%v", pe.Deleted, pe.Remaining)
	}
}

// TestAncestorSwappedForJunctionDuringWalk (#74): a directory swapped for a
// junction between Lstat and ReadDir must abort the walk, never traverse it.
func TestAncestorSwappedForJunctionDuringWalk(t *testing.T) {
	base := t.TempDir()
	outer := filepath.Join(base, "outer")
	victim := filepath.Join(outer, "victim")
	mustMkdir(t, victim)
	mustWrite(t, filepath.Join(victim, "f.txt"), "x")
	outside := filepath.Join(base, "outside")
	mustMkdir(t, outside)
	mustWrite(t, filepath.Join(outside, "precious.txt"), "keep me")

	cvictim, err := canonical(victim)
	if err != nil {
		t.Fatal(err)
	}
	SetPreWalkHookForTest(func(path string) {
		if strings.EqualFold(path, cvictim) {
			realVictim := victim + "-real"
			if err := os.Rename(victim, realVictim); err != nil {
				t.Errorf("rename: %v", err)
				return
			}
			mklinkJunction(t, victim, outside)
		}
	})
	defer SetPreWalkHookForTest(nil)

	err = SafeDeleteTree(base, outer)
	if err == nil || !strings.Contains(err.Error(), "PATH_ESCAPE") {
		t.Fatalf("err = %v, want PATH_ESCAPE for ancestor swap", err)
	}
	if _, err := os.Stat(filepath.Join(outside, "precious.txt")); err != nil {
		t.Fatal("junction target must survive")
	}
}

// TestCanonicalFailsClosedOnUnresolvableComponent (#74): an existing component
// whose final path cannot be resolved (e.g. a dangling junction) must be an
// error, not a lexical fallback that could approve a crossing remainder.
func TestCanonicalFailsClosedOnUnresolvableComponent(t *testing.T) {
	base := t.TempDir()
	link := filepath.Join(base, "dangling")
	mklinkJunction(t, link, filepath.Join(base, "does-not-exist"))

	if _, err := canonical(filepath.Join(link, "child")); err == nil {
		t.Fatal("canonical must fail closed on an unresolvable existing component")
	}
}

func TestOldServerDeletionUnderTrustedParent(t *testing.T) {
	base := t.TempDir()
	tools := filepath.Join(base, "Tools")
	target := filepath.Join(tools, "global-test-server-26.3")
	mustMkdir(t, filepath.Join(target, "plugins"))
	mustWrite(t, filepath.Join(target, "plugins", "x.jar"), "jar")
	sibling := filepath.Join(tools, "global-test-server-26.3-old")
	mustMkdir(t, sibling)
	mustWrite(t, filepath.Join(sibling, "keep.txt"), "x")

	if err := SafeDeleteTree(tools, target); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatal("target should be gone")
	}
	if _, err := os.Stat(sibling); err != nil {
		t.Fatal("sibling -old prefix dir must survive")
	}
}
