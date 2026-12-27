package api

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"mctest/internal/daemon/auth"
	"mctest/internal/daemon/ws"
	"mctest/internal/instance"
)

// ConsoleAPI serves command execution on one instance.
type ConsoleAPI struct {
	S *Server
	// ResponseWindow bounds how long exec waits for the server's answer in
	// latest.log, and Poll is the tail interval. Zero uses the defaults; tests
	// shorten both to keep assertions deterministic.
	ResponseWindow time.Duration
	Poll           time.Duration
}

// RegisterRoutes mounts the console endpoints.
func (h *ConsoleAPI) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/v1/instances/{id}/console", h.exec)
}

func (h *ConsoleAPI) responseWindow() time.Duration {
	if h.ResponseWindow > 0 {
		return h.ResponseWindow
	}
	return 1500 * time.Millisecond
}

func (h *ConsoleAPI) poll() time.Duration {
	if h.Poll > 0 {
		return h.Poll
	}
	return 50 * time.Millisecond
}

// ConsoleResponse is the result of one console command. output holds the lines
// the server wrote in response (excluding the command echo) within the settle
// window; cursor is the byte offset in latest.log after those lines, so callers
// that need later asynchronous output can keep reading from there.
type ConsoleResponse struct {
	Output string `json:"output"`
	Cursor int64  `json:"cursor"`
}

// exec writes one command to the running server's stdin and returns the
// response lines the server appends to latest.log. The lifecycle's Get enforces
// the admin/own-temp matrix; the command is capped at 4 KiB.
func (h *ConsoleAPI) exec(w http.ResponseWriter, r *http.Request) {
	inst, err := h.S.Lifecycle.Get(r.Context(), r.PathValue("id"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	var req struct {
		Command string `json:"command"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	if len(req.Command) > MaxConsoleCommandBytes {
		fail(w, "INVALID_REQUEST: command exceeds 4096 bytes")
		return
	}
	if strings.TrimSpace(req.Command) == "" {
		fail(w, "INVALID_REQUEST: command required")
		return
	}
	proc, ok := h.S.Lifecycle.Process(inst.ID)
	if !ok {
		writeServiceError(w, auth.Coded("INVALID_STATE", "instance is not running"))
		return
	}
	console, ok := proc.(interface{ ConsoleWrite(string) error })
	if !ok {
		writeServiceError(w, auth.Coded("INVALID_STATE", "console is not available"))
		return
	}

	path := filepath.Join(inst.WorkingDir(h.S.DataRoot), "logs", "latest.log")
	startOffset, startInfo, hasLog := consoleMark(path)

	if err := console.ConsoleWrite(req.Command); err != nil {
		writeServiceError(w, auth.Coded("INVALID_STATE", "console write failed: %v", err))
		return
	}
	_ = h.S.Lifecycle.RecordActivity(r.Context(), inst.ID)
	if h.S.Events != nil {
		p, _ := auth.PrincipalFrom(r.Context())
		_, _ = h.S.Events.Publish(ws.Event{
			Type: "activity", InstanceID: inst.ID, Owner: instance.OwnerOf(p), SessionID: p.SessionID,
			Action: "console.exec", Result: "ok", Detail: req.Command,
		})
	}

	out, cursor := "", startOffset
	if hasLog {
		out, cursor = captureConsoleResponse(r.Context(), path, startOffset, startInfo, req.Command, h.responseWindow(), h.poll())
	}
	writeJSON(w, http.StatusOK, ConsoleResponse{Output: out, Cursor: cursor})
}

// consoleMark records where in latest.log the command's response will begin.
func consoleMark(path string) (int64, os.FileInfo, bool) {
	f, err := os.Open(path)
	if err != nil {
		return 0, nil, false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return 0, nil, false
	}
	end, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return 0, nil, false
	}
	return end, info, true
}

const (
	maxConsoleOutputLines = 100
	maxConsoleOutputBytes = 32 << 10
)

// captureConsoleResponse follows latest.log from the command's mark for a
// bounded settle window. Only complete lines are consumed; a trailing partial
// line is left at the cursor for the next reader. The command echo is omitted.
// Rotation or in-place truncation resets the offset, matching the WS tailer.
func captureConsoleResponse(ctx context.Context, path string, start int64, info os.FileInfo, command string, window, poll time.Duration) (string, int64) {
	deadline := time.Now().Add(window)
	lastChange := time.Now()
	offset := start
	var lines []string
	var bytesKept int
	cmdEcho := "> " + strings.TrimSpace(command)

	for {
		before := len(lines)
		f, err := os.Open(path)
		if err == nil {
			st, statErr := f.Stat()
			switch {
			case statErr != nil:
				f.Close()
			case info != nil && !os.SameFile(info, st), st.Size() < offset:
				// Log rotated or truncated: start from the new file's beginning.
				info = st
				offset = 0
				readConsoleLines(f, &offset, &lines, &bytesKept, cmdEcho)
				f.Close()
			default:
				info = st
				if _, seekErr := f.Seek(offset, io.SeekStart); seekErr == nil {
					readConsoleLines(f, &offset, &lines, &bytesKept, cmdEcho)
				}
				f.Close()
			}
		}
		if len(lines) > before {
			lastChange = time.Now()
		}

		if len(lines) > 0 && time.Since(lastChange) >= 150*time.Millisecond {
			break
		}
		if time.Now().After(deadline) {
			break
		}
		select {
		case <-ctx.Done():
			return strings.Join(lines, "\n"), offset
		case <-time.After(poll):
		}
	}
	return strings.Join(lines, "\n"), offset
}

// readConsoleLines reads every complete line available from f starting at
// *offset, updating *offset past exactly those complete lines.
func readConsoleLines(f *os.File, offset *int64, lines *[]string, bytesKept *int, cmdEcho string) {
	br := bufio.NewReaderSize(f, 64*1024)
	for len(*lines) < maxConsoleOutputLines && *bytesKept < maxConsoleOutputBytes {
		line, total, err := ws.ReadBoundedLine(br, ws.MaxLogLineBytes)
		if errors.Is(err, io.EOF) {
			// Hold back trailing partial bytes; only complete lines are consumed.
			return
		}
		if err != nil {
			return
		}
		*offset += total
		text := strings.TrimSpace(line)
		if text == cmdEcho || strings.HasSuffix(text, " "+cmdEcho) {
			continue
		}
		if *bytesKept+len(line) > maxConsoleOutputBytes {
			line = line[:maxConsoleOutputBytes-*bytesKept] + " [truncated]"
		}
		*lines = append(*lines, line)
		*bytesKept += len(line)
	}
}
