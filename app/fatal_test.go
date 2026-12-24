package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A fatal startup error must leave a durable record: the windowsgui build has
// no console, so the dialog and this log are the only evidence.
func TestWriteStartupLog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "desktop.log")
	writeStartupLog(path, errors.New("config.toml: bad port"))
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "config.toml: bad port") {
		t.Fatalf("log = %q, want the startup error", b)
	}
}

// The log lives under the resolved data root, next to the daemon's logs.
func TestStartupLogPathUsesDataRoot(t *testing.T) {
	root := t.TempDir()
	t.Setenv("MCTEST_DATA_ROOT", root)
	if got, want := startupLogPath(), filepath.Join(root, "logs", "desktop.log"); got != want {
		t.Errorf("startupLogPath = %q, want %q", got, want)
	}
}
