//go:build windows

package auth

import (
	"os"
	"path/filepath"
	"testing"
)

// TestSetOwnerOnlyWindows: on Windows perm bits are a no-op, so SetOwnerOnly
// must replace the DACL with an owner-only ACE without locking the owner out.
func TestSetOwnerOnlyWindows(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cred.token")
	if err := os.WriteFile(path, []byte("secret-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := SetOwnerOnly(path); err != nil {
		t.Fatalf("SetOwnerOnly: %v", err)
	}
	// The owner must still be able to read and rewrite the file.
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("owner read after SetOwnerOnly: %v", err)
	}
	if string(got) != "secret-token\n" {
		t.Fatalf("file content changed: %q", got)
	}
	if err := os.WriteFile(path, []byte("rotated-token\n"), 0o600); err != nil {
		t.Fatalf("owner write after SetOwnerOnly: %v", err)
	}
	// Idempotent: applying again must not error.
	if err := SetOwnerOnly(path); err != nil {
		t.Fatalf("second SetOwnerOnly: %v", err)
	}
}
