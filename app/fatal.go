package main

import (
	"fmt"
	"os"
	"path/filepath"
	"time"

	"mctest/internal/config"
)

// fatalStartup reports a startup error where the user can actually see it.
// Production builds use -H windowsgui (no console), so log.Fatal would exit
// silently. The error always goes to a log file, and showFatalDialog raises a
// native dialog that does not need a running Wails application.
func fatalStartup(err error) {
	logPath := startupLogPath()
	writeStartupLog(logPath, err)
	showFatalDialog("mctest", fmt.Sprintf("mctest failed to start:\n\n%v\n\nLog: %s", err, logPath))
	os.Exit(1)
}

// startupLogPath is the daemon data root's log directory, so desktop and
// daemon errors sit together. Empty when the root cannot be resolved.
func startupLogPath() string {
	root, err := config.DataRoot("")
	if err != nil {
		return ""
	}
	dir := filepath.Join(root, "logs")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return ""
	}
	return filepath.Join(dir, "desktop.log")
}

// writeStartupLog appends one line; a log failure never hides the dialog.
func writeStartupLog(path string, err error) {
	if path == "" {
		return
	}
	f, ferr := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if ferr != nil {
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "%s mctest desktop failed to start: %v\n", time.Now().Format(time.RFC3339), err)
}
