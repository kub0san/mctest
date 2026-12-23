package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"mctest/internal/daemon/auth"
	"mctest/internal/daemon/ws"
)

// wsURLFor maps a ticket scope onto the WS route the client dials.
func (d *testDaemon) wsURLFor(scope string) string {
	path := "/api/v1/events"
	if strings.HasPrefix(scope, "console:") {
		path = "/api/v1/instances/" + url.PathEscape(strings.TrimPrefix(scope, "console:")) + "/console/stream"
	}
	return "ws" + strings.TrimPrefix(d.HTTP.URL, "http") + path
}

func (d *testDaemon) WSDialWithTicket(t *testing.T, ticket, scope string) error {
	t.Helper()
	wsURL := d.wsURLFor(scope)
	d.mu.Lock()
	d.lastWSURL = wsURL
	d.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		return err
	}
	defer c.CloseNow()
	if err := c.Write(ctx, websocket.MessageText, []byte(`{"type":"auth","ticket":"`+ticket+`"}`)); err != nil {
		return err
	}
	_, msg, err := c.Read(ctx)
	if err != nil {
		return err
	}
	if !strings.Contains(string(msg), `"ready"`) {
		return fmt.Errorf("unexpected first frame %s", msg)
	}
	return nil
}

func TestWSTicketSingleUseExpiringScoped(t *testing.T) {
	d := newAPIDaemon(t)
	tk, _ := d.PostTicket(t, "events")
	if err := d.WSDialWithTicket(t, tk, "events"); err != nil {
		t.Fatal(err)
	}
	if err := d.WSDialWithTicket(t, tk, "events"); err == nil {
		t.Fatal("ticket must be single use")
	}
	tk2, _ := d.PostTicket(t, "events")
	d.AdvanceClock(61 * time.Second)
	if err := d.WSDialWithTicket(t, tk2, "events"); err == nil {
		t.Fatal("ticket must expire after 60s")
	}
	tk3, _ := d.PostTicket(t, "events")
	if err := d.WSDialWithTicket(t, tk3, "console:other"); err == nil {
		t.Fatal("ticket scope must be enforced")
	}
	if strings.Contains(d.LastWSURL(), "token") {
		t.Fatal("credentials must never be in the URL")
	}
}

// TestRevokedCredentialEndsLiveStream: revoking a credential must terminate
// its already-open WS streams, not only block new tickets.
func TestRevokedCredentialEndsLiveStream(t *testing.T) {
	d := newAPIDaemon(t)
	agent := d.mintAgent(t, "a", false)
	sess := d.openSession(t, agent)
	rr := d.request(t, http.MethodPost, "/api/v1/ws-ticket", agent, sess, map[string]string{"scope": "events"})
	if rr.Code != http.StatusOK {
		t.Fatalf("ws-ticket: %d %s", rr.Code, rr.Body)
	}
	var tk ws.Ticket
	if err := json.Unmarshal(rr.Body.Bytes(), &tk); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, d.wsURLFor("events"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	if err := c.Write(ctx, websocket.MessageText, []byte(`{"type":"auth","ticket":"`+tk.Value+`"}`)); err != nil {
		t.Fatal(err)
	}
	if _, msg, err := c.Read(ctx); err != nil || !strings.Contains(string(msg), `"ready"`) {
		t.Fatalf("ready frame = %s, %v", msg, err)
	}

	if err := d.Auth.Revoke("agent-a"); err != nil {
		t.Fatal(err)
	}

	// The stream must end now, not when the read times out: a generous
	// deadline plus an elapsed-time bound distinguishes the two.
	readCtx, readCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer readCancel()
	start := time.Now()
	if _, _, err := c.Read(readCtx); err == nil {
		t.Fatal("a revoked credential's stream must end")
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("stream ended after %v (read timeout), not on revoke", elapsed)
	}
}

func TestOriginPolicyPerRuntime(t *testing.T) {
	cases := []struct {
		origin string
		ok     bool
	}{
		{"", true},                       // CLI/MCP: no Origin
		{"http://127.0.0.1:24817", true}, // browser fallback
		{"http://localhost:34115", true}, // Wails dev server
		{"http://127.0.0.1:9245", true},  // Vite dev server
		{"http://localhost:9245", true},  // Vite dev server
		{"http://wails.localhost", true}, // Wails production
		{"wails://wails", true},          // Wails production
		{"http://evil.com", false},
		{"null", false},
	}
	for _, tc := range cases {
		if got := auth.AllowedOrigin(tc.origin, 24817); got != tc.ok {
			t.Errorf("AllowedOrigin(%q) = %v, want %v", tc.origin, got, tc.ok)
		}
	}
}

// dialEvents opens an authenticated /events stream with an optional query.
func (d *testDaemon) dialEvents(t *testing.T, query string) *websocket.Conn {
	t.Helper()
	tk, err := d.PostTicket(t, "events")
	if err != nil {
		t.Fatal(err)
	}
	wsURL := d.wsURLFor("events") + query
	d.mu.Lock()
	d.lastWSURL = wsURL
	d.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.CloseNow() })
	if err := c.Write(ctx, websocket.MessageText, []byte(`{"type":"auth","ticket":"`+tk+`"}`)); err != nil {
		t.Fatal(err)
	}
	return c
}

func readFrame(t *testing.T, c *websocket.Conn) map[string]any {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, msg, err := c.Read(ctx)
	if err != nil {
		t.Fatalf("read frame: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(msg, &m); err != nil {
		t.Fatalf("frame %q: %v", msg, err)
	}
	return m
}

func TestEventsCursorReplayAndResync(t *testing.T) {
	d := newAPIDaemon(t)
	d.Events.Retention = 10

	var seqs []int64
	for i := 0; i < 5; i++ {
		seq, err := d.Events.Publish(ws.Event{Type: "state"})
		if err != nil {
			t.Fatal(err)
		}
		seqs = append(seqs, seq)
	}

	c := d.dialEvents(t, "?cursor=2")
	for i := 0; i < 3; i++ {
		m := readFrame(t, c)
		if m["type"] != "state" {
			t.Fatalf("replay frame %d = %v, want a state event", i, m)
		}
		if got := int64(m["seq"].(float64)); got != seqs[2+i] {
			t.Fatalf("replay seq = %d, want %d", got, seqs[2+i])
		}
	}
	if m := readFrame(t, c); m["type"] != "ready" {
		t.Fatalf("after replay: %v, want ready", m)
	}
	// Live events continue after ready.
	if _, err := d.Events.Publish(ws.Event{Type: "state", Detail: "live"}); err != nil {
		t.Fatal(err)
	}
	if m := readFrame(t, c); m["type"] != "state" || m["detail"] != "live" {
		t.Fatalf("live frame = %v", m)
	}
	c.CloseNow()

	// Push the cursor out of the retention window: one resync frame, then live.
	for i := 0; i < 10; i++ {
		if _, err := d.Events.Publish(ws.Event{Type: "state"}); err != nil {
			t.Fatal(err)
		}
	}
	c2 := d.dialEvents(t, "?cursor=2")
	if m := readFrame(t, c2); m["type"] != "resync" {
		t.Fatalf("stale cursor frame = %v, want resync", m)
	}
	if m := readFrame(t, c2); m["type"] != "ready" {
		t.Fatalf("after resync: %v, want ready", m)
	}
}

func TestSlowConsumerDroppedNotBuffered(t *testing.T) {
	d := newAPIDaemon(t)
	d.Events.Buffer = 2
	sub := d.Events.Subscribe("")
	defer d.Events.Unsubscribe(sub)

	for i := 0; i < 50; i++ {
		if _, err := d.Events.Publish(ws.Event{Type: "state", Detail: strings.Repeat("x", 1024)}); err != nil {
			t.Fatal(err)
		}
	}

	// The buffer is bounded: the daemon kept at most Buffer events.
	if got := len(sub.C); got != 2 {
		t.Fatalf("buffered events = %d, want the bounded buffer of 2", got)
	}
	drained := 0
	for range sub.C {
		drained++
	}
	if drained != 2 {
		t.Fatalf("drained = %d, want 2", drained)
	}
	if !errors.Is(sub.Err(), ws.ErrResyncRequired) {
		t.Fatalf("subscription error = %v, want resync required", sub.Err())
	}
	if reason := ws.CloseReason(sub.Err()); reason != "resync_required" {
		t.Fatalf("close reason = %q, want resync_required", reason)
	}
}

// TestWSStreamCap: the connection cap refuses a second stream before the
// upgrade and releases the slot when the first one ends.
func TestWSStreamCap(t *testing.T) {
	d := newAPIDaemon(t)
	d.S.Streams = ws.NewStreamLimit(1)

	c := d.dialEvents(t, "")
	if m := readFrame(t, c); m["type"] != "ready" {
		t.Fatalf("first stream frame = %v, want ready", m)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, _, err := websocket.Dial(ctx, d.wsURLFor("events"), nil); err == nil {
		t.Fatal("a second stream must be refused while the cap is reached")
	}

	c.CloseNow()
	// The handler releases the slot after the stream ends: retry briefly.
	deadline := time.Now().Add(2 * time.Second)
	for {
		c2, _, err := websocket.Dial(ctx, d.wsURLFor("events"), nil)
		if err == nil {
			c2.CloseNow()
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the stream slot was never released: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestRequestLimits(t *testing.T) {
	d := newAPIDaemon(t)
	id := d.createInstance(t, d.Admin, "")

	// HTTP body over 1 MiB -> 413. The body is valid JSON so the decoder
	// actually reaches the cap instead of failing on syntax first.
	big := []byte(`{"DataRoot":"` + strings.Repeat("a", 2<<20) + `"}`)
	req := httptest.NewRequest(http.MethodPatch, d.HTTP.URL+"/api/v1/settings", bytes.NewReader(big))
	req.Header.Set("Authorization", "Bearer "+d.Admin)
	rr := httptest.NewRecorder()
	d.S.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body: %d, want 413", rr.Code)
	}

	// Console command over 4 KiB -> 400.
	rr = d.request(t, http.MethodPost, "/api/v1/instances/"+id+"/console", d.Admin, "",
		map[string]string{"command": strings.Repeat("x", 5000)})
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("oversized console command: %d, want 400", rr.Code)
	}

	// WS frame over 512 KiB -> connection closed.
	c := d.dialEvents(t, "")
	if m := readFrame(t, c); m["type"] != "ready" {
		t.Fatalf("first frame = %v", m)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	oversized := bytes.Repeat([]byte("x"), ws.MaxFrameBytes+1024)
	_ = c.Write(ctx, websocket.MessageText, oversized)
	if _, _, err := c.Read(ctx); err == nil {
		t.Fatal("oversized WS frame must close the connection")
	}

	// Log reads are bounded: default 200, max 2000.
	logPath := filepath.Join(d.DataRoot, "instances", id, "server", "logs", "latest.log")
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		t.Fatal(err)
	}
	var sb strings.Builder
	for i := 0; i < 3000; i++ {
		fmt.Fprintf(&sb, "line %d\n", i)
	}
	if err := os.WriteFile(logPath, []byte(sb.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	var chunk LogChunk
	rr = d.request(t, http.MethodGet, "/api/v1/instances/"+id+"/logs", d.Admin, "", nil)
	if err := json.Unmarshal(rr.Body.Bytes(), &chunk); err != nil {
		t.Fatal(err)
	}
	if len(chunk.Lines) != 200 {
		t.Fatalf("default log lines = %d, want 200", len(chunk.Lines))
	}
	// Cursor 0 is the tail: the newest lines, not the oldest.
	if chunk.Lines[0] != "line 2800" || chunk.Lines[199] != "line 2999" {
		t.Fatalf("default log = %q .. %q, want the last 200 lines", chunk.Lines[0], chunk.Lines[199])
	}
	// The returned cursor continues at EOF, not from byte 0.
	rr = d.request(t, http.MethodGet, "/api/v1/instances/"+id+"/logs?cursor="+strconv.FormatInt(chunk.Cursor, 10), d.Admin, "", nil)
	if err := json.Unmarshal(rr.Body.Bytes(), &chunk); err != nil {
		t.Fatal(err)
	}
	if len(chunk.Lines) != 0 {
		t.Fatalf("continuation after tail = %d lines, want 0", len(chunk.Lines))
	}
	rr = d.request(t, http.MethodGet, "/api/v1/instances/"+id+"/logs?limit=5000", d.Admin, "", nil)
	if err := json.Unmarshal(rr.Body.Bytes(), &chunk); err != nil {
		t.Fatal(err)
	}
	if len(chunk.Lines) != 2000 {
		t.Fatalf("capped log lines = %d, want 2000", len(chunk.Lines))
	}
	if chunk.Lines[0] != "line 1000" || chunk.Lines[1999] != "line 2999" {
		t.Fatalf("capped log = %q .. %q, want the last 2000 lines", chunk.Lines[0], chunk.Lines[1999])
	}
}

func TestOversizedLogLineBounded(t *testing.T) {
	d := newAPIDaemon(t)
	id := d.createInstance(t, d.Admin, "")
	logPath := filepath.Join(d.DataRoot, "instances", id, "server", "logs", "latest.log")
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		t.Fatal(err)
	}
	// One 10 MB line: the reader must stream it in bounded chunks.
	if err := os.WriteFile(logPath, []byte(strings.Repeat("A", 10<<20)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rr := d.request(t, http.MethodGet, "/api/v1/instances/"+id+"/logs?limit=200", d.Admin, "", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("logs: %d %s", rr.Code, rr.Body)
	}
	if rr.Body.Len() >= 1<<20 {
		t.Fatalf("response is %d bytes, want < 1 MiB", rr.Body.Len())
	}
	if !strings.Contains(rr.Body.String(), "truncated") {
		t.Fatal("oversized line must carry a truncation marker")
	}
}

func TestConsoleStreamTicketScopedToInstance(t *testing.T) {
	d := newAPIDaemon(t)
	agent := d.mintAgent(t, "a", false)
	sess := d.openSession(t, agent)
	id := d.createInstance(t, agent, sess)
	logDir := filepath.Join(d.DataRoot, "instances", id, "server", "logs")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(logDir, "latest.log"), []byte("hello console\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	rr := d.request(t, http.MethodPost, "/api/v1/ws-ticket", agent, sess, map[string]string{"scope": "console:" + id})
	if rr.Code != http.StatusOK {
		t.Fatalf("console ticket: %d %s", rr.Code, rr.Body)
	}
	var tk ws.Ticket
	if err := json.Unmarshal(rr.Body.Bytes(), &tk); err != nil {
		t.Fatal(err)
	}
	if err := d.WSDialWithTicket(t, tk.Value, "console:"+id); err != nil {
		t.Fatalf("console stream with a scoped ticket: %v", err)
	}
}

// TestConsoleStreamFollowsRotation: after latest.log is rotated the stream
// must reopen the new file instead of tailing the dead handle forever.
func TestConsoleStreamFollowsRotation(t *testing.T) {
	d := newAPIDaemon(t)
	id := d.createInstance(t, d.Admin, "")
	logPath := filepath.Join(d.DataRoot, "instances", id, "server", "logs", "latest.log")
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(logPath, []byte("before\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	rr := d.request(t, http.MethodPost, "/api/v1/ws-ticket", d.Admin, "", map[string]string{"scope": "console:" + id})
	if rr.Code != http.StatusOK {
		t.Fatalf("console ticket: %d %s", rr.Code, rr.Body)
	}
	var tk ws.Ticket
	if err := json.Unmarshal(rr.Body.Bytes(), &tk); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, d.wsURLFor("console:"+id), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	if err := c.Write(ctx, websocket.MessageText, []byte(`{"type":"auth","ticket":"`+tk.Value+`"}`)); err != nil {
		t.Fatal(err)
	}
	if _, msg, err := c.Read(ctx); err != nil || !strings.Contains(string(msg), `"ready"`) {
		t.Fatalf("ready frame = %s, %v", msg, err)
	}

	if err := os.Rename(logPath, logPath+".1"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(logPath, []byte("after rotation\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for {
		_, msg, err := c.Read(ctx)
		if err != nil {
			t.Fatalf("no line after rotation: %v", err)
		}
		if strings.Contains(string(msg), "after rotation") {
			break
		}
	}
}
