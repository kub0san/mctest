package ws

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/coder/websocket"

	"mctest/internal/daemon/auth"
	"mctest/internal/instance"
)

// MaxLogLineBytes caps one streamed log line: a 10 MB line is read in bounded
// chunks and never allocated whole.
const MaxLogLineBytes = 16 * 1024

// ReadBoundedLine reads one line from br keeping at most max bytes. total is
// the real line length, err is nil for a complete line and io.EOF for a
// trailing partial line (the caller decides whether to wait for more bytes).
func ReadBoundedLine(br *bufio.Reader, max int) (line string, total int64, err error) {
	var kept []byte
	for {
		chunk, e := br.ReadSlice('\n')
		total += int64(len(chunk))
		if room := max - len(kept); room > 0 {
			if len(chunk) > room {
				kept = append(kept, chunk[:room]...)
			} else {
				kept = append(kept, chunk...)
			}
		}
		if e == bufio.ErrBufferFull {
			continue
		}
		s := strings.TrimRight(string(kept), "\r\n")
		if total > int64(max) {
			s += fmt.Sprintf(" [truncated %d bytes]", total-int64(max))
		}
		return s, total, e
	}
}

// InstanceService is the slice of the lifecycle the WS console needs; Get
// enforces the principal's ownership rules.
type InstanceService interface {
	Get(ctx context.Context, id string) (instance.Instance, error)
}

// ConsoleHandler serves WS /instances/{id}/console/stream: ticket auth scoped
// to the instance, ownership check, then a bounded live tail of latest.log.
// Reading the log is how console output reaches clients; commands go through
// POST /instances/{id}/console.
type ConsoleHandler struct {
	Tickets   *TicketIssuer
	Instances InstanceService
	DataRoot  string
	Poll      time.Duration // 0 = 250ms
}

func (h *ConsoleHandler) poll() time.Duration {
	if h.Poll > 0 {
		return h.Poll
	}
	return 250 * time.Millisecond
}

// Serve upgrades, authenticates, authorizes and tails the instance log.
func (h *ConsoleHandler) Serve(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	conn, err := AcceptTicket(w, r, h.Tickets, "console:"+id)
	if err != nil {
		return
	}
	defer conn.CloseNow()
	ctx := conn.Ctx

	inst, err := h.Instances.Get(auth.WithPrincipal(ctx, conn.Principal), id)
	if err != nil {
		conn.Close(websocket.StatusPolicyViolation, "forbidden")
		return
	}

	path := filepath.Join(inst.WorkingDir(h.DataRoot), "logs", "latest.log")
	f, err := openLog(path)
	if err != nil {
		WriteJSON(ctx, conn.Conn, map[string]string{"type": "ready"})
		conn.Close(websocket.StatusNormalClosure, "no console output yet")
		return
	}
	defer func() { f.Close() }()
	info, _ := f.Stat()

	cursor, ok := ParseCursor(r.URL.Query().Get("cursor"))
	if r.URL.Query().Get("cursor") == "" || !ok {
		if end, err := f.Seek(0, io.SeekEnd); err == nil {
			cursor = end
		}
	}
	if _, err := f.Seek(cursor, io.SeekStart); err != nil {
		conn.Close(websocket.StatusInternalError, "cannot read log")
		return
	}
	offset := cursor
	br := bufio.NewReaderSize(f, 64*1024)
	if WriteJSON(ctx, conn.Conn, map[string]string{"type": "ready"}) != nil {
		return
	}

	var pending []byte
	truncated := false
	for {
		line, total, err := ReadBoundedLine(br, MaxLogLineBytes)
		offset += total
		switch {
		case err == nil:
			text := string(pending) + line
			if truncated {
				text += " [truncated]"
			}
			pending, truncated = nil, false
			if len(text) > MaxLogLineBytes {
				text = text[:MaxLogLineBytes] + " [truncated]"
			}
			if WriteJSON(ctx, conn.Conn, map[string]string{"type": "line", "line": text}) != nil {
				return
			}
		case errors.Is(err, io.EOF):
			if total > 0 {
				pending = append(pending, line...)
				if len(pending) > MaxLogLineBytes {
					pending = pending[:MaxLogLineBytes]
					truncated = true
				}
			}
			// Follow rotation: latest.log is replaced (identity change) or
			// truncated in place. Reopen from 0 instead of tailing a dead handle.
			if st, statErr := os.Stat(path); statErr == nil &&
				((info != nil && !os.SameFile(info, st)) || st.Size() < offset) {
				if nf, openErr := openLog(path); openErr == nil {
					f.Close()
					f = nf
					info = st
					br = bufio.NewReaderSize(f, 64*1024)
					offset = 0
					pending, truncated = nil, false
					continue
				}
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(h.poll()):
			}
		default:
			return
		}
	}
}
