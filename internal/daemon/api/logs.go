package api

import (
	"bufio"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"

	"mctest/internal/daemon/ws"
)

const (
	logLimitDefault = 200
	logLimitMax     = 2000
)

// LogsAPI serves bounded log chunks for one instance.
type LogsAPI struct{ S *Server }

// LogChunk is GET /instances/{id}/logs's body. Cursor is the byte offset to
// pass to the next call.
type LogChunk struct {
	Lines  []string `json:"lines"`
	Cursor int64    `json:"cursor"`
}

// RegisterRoutes mounts the log endpoint.
func (h *LogsAPI) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/instances/{id}/logs", h.read)
}

// read streams latest.log from cursor in bounded lines: limit defaults to 200
// and is capped at 2000, and no line is ever held whole beyond 16 KiB.
func (h *LogsAPI) read(w http.ResponseWriter, r *http.Request) {
	inst, err := h.S.Lifecycle.Get(r.Context(), r.PathValue("id"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	cursor, err := queryInt64(r, "cursor", 0)
	if err != nil {
		fail(w, "INVALID_REQUEST: cursor must be a non-negative integer")
		return
	}
	limit, err := queryInt(r, "limit", logLimitDefault, logLimitMax)
	if err != nil {
		fail(w, "INVALID_REQUEST: limit must be a positive integer")
		return
	}

	path := filepath.Join(inst.WorkingDir(h.S.DataRoot), "logs", "latest.log")
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		writeJSON(w, http.StatusOK, LogChunk{Lines: []string{}, Cursor: cursor})
		return
	}
	if err != nil {
		writeServiceError(w, err)
		return
	}
	defer f.Close()
	// cursor 0 is the tail: start at the last limit lines instead of byte 0,
	// so a default read returns recent output and the cursor continues from it.
	start := cursor
	if start == 0 {
		start, err = tailStart(f, limit)
		if err != nil {
			writeServiceError(w, err)
			return
		}
	}
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		writeServiceError(w, err)
		return
	}
	out := LogChunk{Lines: []string{}, Cursor: start}

	br := bufio.NewReaderSize(f, 64*1024)
	for len(out.Lines) < limit {
		line, n, err := ws.ReadBoundedLine(br, ws.MaxLogLineBytes)
		if n == 0 && err != nil {
			break
		}
		out.Lines = append(out.Lines, line)
		out.Cursor += n
		if err != nil {
			break
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// tailStart returns the byte offset where the last limit lines of f begin, so
// a cursor-0 read starts at the tail. It scans backwards in fixed blocks and
// counts newlines, so neither memory nor a single long line is unbounded.
func tailStart(f *os.File, limit int) (int64, error) {
	size, err := f.Seek(0, io.SeekEnd)
	if err != nil || size == 0 {
		return 0, err
	}
	const block = 64 * 1024
	buf := make([]byte, block)
	pos := size
	need := limit
	// The final newline terminates the last line; it does not start one.
	atEnd := true
	for pos > 0 && need > 0 {
		n := int64(block)
		if pos < n {
			n = pos
		}
		pos -= n
		if _, err := f.ReadAt(buf[:n], pos); err != nil && !errors.Is(err, io.EOF) {
			return 0, err
		}
		for i := n - 1; i >= 0; i-- {
			switch {
			case buf[i] != '\n':
				atEnd = false
			case atEnd:
				atEnd = false
			default:
				need--
				if need == 0 {
					return pos + i + 1, nil
				}
			}
		}
	}
	return 0, nil
}

// queryInt reads an optional query parameter, clamping to max.
func queryInt(r *http.Request, key string, def, max int) (int, error) {
	raw := r.URL.Query().Get(key)
	if raw == "" {
		return def, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 {
		return 0, errors.New("invalid")
	}
	if n > max {
		n = max
	}
	return n, nil
}

// queryInt64 reads an optional non-negative query parameter.
func queryInt64(r *http.Request, key string, def int64) (int64, error) {
	raw := r.URL.Query().Get(key)
	if raw == "" {
		return def, nil
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n < 0 {
		return 0, errors.New("invalid")
	}
	return n, nil
}
