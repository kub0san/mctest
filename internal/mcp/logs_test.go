package mcp

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestLogToolsTailAndSearch: the log tools read from the end (tail) and search
// pages forward from a cursor instead of rescanning the oldest lines.
func TestLogToolsTailAndSearch(t *testing.T) {
	d := newTestDaemon(t)
	p := startProxy(t, d, d.mintAgent(t, "logs", false), nil)
	id, _ := createAs(t, p)

	logPath := filepath.Join(d.dir, "instances", id, "server", "logs", "latest.log")
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for i := 0; i < 50; i++ {
		fmt.Fprintf(&b, "old %03d\n", i)
	}
	for i := 0; i < 450; i++ {
		fmt.Fprintf(&b, "match %03d\n", i)
	}
	if err := os.WriteFile(logPath, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	// Tail (cursor 0) is the newest chunk, not the oldest lines.
	tail := callStruct(t, p, "mctest_logs_tail", map[string]any{"instance_id": id})
	lines, _ := tail["lines"].([]any)
	if len(lines) != 200 {
		t.Fatalf("tail = %d lines, want 200", len(lines))
	}
	if lines[0] != "match 250" || lines[199] != "match 449" {
		t.Fatalf("tail = %v..%v, want match 250..match 449 (the last 200 lines)", lines[0], lines[199])
	}

	// Search pages forward to fill the requested limit across daemon pages.
	page := callStruct(t, p, "mctest_logs_search", map[string]any{"instance_id": id, "query": "match", "limit": 250})
	found, _ := page["lines"].([]any)
	if len(found) != 250 {
		t.Fatalf("search = %d lines, want 250", len(found))
	}
	if found[0] != "match 000" || found[249] != "match 249" {
		t.Fatalf("search = %v..%v, want match 000..match 249", found[0], found[249])
	}
	var cursor int64
	switch v := page["cursor"].(type) {
	case int64:
		cursor = v
	case float64:
		cursor = int64(v)
	case json.Number:
		cursor, _ = v.Int64()
	}
	if cursor == 0 {
		t.Fatal("search returned cursor 0; the next page would rescan from the start")
	}

	// The returned cursor continues where the page stopped.
	next := callStruct(t, p, "mctest_logs_search", map[string]any{
		"instance_id": id, "query": "match", "limit": 10, "cursor": cursor,
	})
	more, _ := next["lines"].([]any)
	if len(more) != 10 || more[0] != "match 250" {
		t.Fatalf("search after cursor = %d lines starting %v, want match 250", len(more), more[0])
	}
}
