package fsutil

import (
	"archive/zip"
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeZip builds a zip from entries in order.
func writeZip(t *testing.T, path string, entries ...zipEntry) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	zw := zip.NewWriter(f)
	for _, e := range entries {
		hdr := &zip.FileHeader{Name: e.name, Method: zip.Deflate}
		if e.mode != 0 {
			hdr.SetMode(e.mode)
		}
		if e.encrypted {
			hdr.Flags |= 0x1
		}
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(e.content); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
}

type zipEntry struct {
	name      string
	content   []byte
	mode      os.FileMode
	encrypted bool
}

func TestExtractZipRejectsUnsafeEntries(t *testing.T) {
	lim := ExtractLimits{MaxExpandedBytes: 1 << 20, MaxEntryBytes: 1024}
	cases := []struct {
		name    string
		entries []zipEntry
		limits  ExtractLimits
		wantErr string
	}{
		{"dotdot", []zipEntry{{name: "../escape.txt", content: []byte("x")}}, lim, "UNSAFE_ENTRY"},
		{"absolute", []zipEntry{{name: `C:\evil.txt`, content: []byte("x")}}, lim, "UNSAFE_ENTRY"},
		{"symlink", []zipEntry{{name: "link.txt", content: []byte("C:\\target"), mode: os.ModeSymlink | 0o777}}, lim, "UNSAFE_ENTRY"},
		{"encrypted", []zipEntry{{name: "secret.txt", content: []byte("x"), encrypted: true}}, lim, "ENCRYPTED_ENTRY"},
		{"entry too big", []zipEntry{{name: "big.bin", content: make([]byte, 2048)}}, lim, "ENTRY_TOO_LARGE"},
		{"expanded too big", []zipEntry{{name: "a.bin", content: make([]byte, 900)}, {name: "b.bin", content: make([]byte, 900)}},
			ExtractLimits{MaxExpandedBytes: 1500, MaxEntryBytes: 1024}, "EXPANDED_TOO_LARGE"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			src := filepath.Join(dir, "in.zip")
			writeZip(t, src, c.entries...)
			dest := filepath.Join(dir, "out")
			err := ExtractZip(src, dest, c.limits)
			if err == nil || !strings.Contains(err.Error(), c.wantErr) {
				t.Fatalf("err = %v, want %s", err, c.wantErr)
			}
			if _, statErr := os.Stat(filepath.Join(filepath.Dir(dest), "escape.txt")); statErr == nil {
				t.Fatal("traversal entry escaped the destination")
			}
		})
	}
}

// TestExtractOneEnforcesActualBytes: the budget is enforced on the bytes the
// reader actually yields, so a stream that expands past the declared size is
// still stopped and leaves nothing on disk. A full archive cannot exercise
// this: archive/zip itself rejects reads past the declared size.
func TestExtractOneEnforcesActualBytes(t *testing.T) {
	dir := t.TempDir()
	read := func(n int) io.Reader { return bytes.NewReader(make([]byte, n)) }

	t.Run("per-entry cap", func(t *testing.T) {
		target := filepath.Join(dir, "entry.bin")
		n, err := extractOne("entry.bin", read(2048), target, 1024, 1<<20)
		if n != 0 || err == nil || !strings.Contains(err.Error(), "ENTRY_TOO_LARGE") {
			t.Fatalf("n=%d err=%v, want ENTRY_TOO_LARGE", n, err)
		}
		if _, statErr := os.Stat(target); !os.IsNotExist(statErr) {
			t.Fatalf("oversized entry left on disk: %v", statErr)
		}
	})

	t.Run("running expanded budget", func(t *testing.T) {
		target := filepath.Join(dir, "expanded.bin")
		n, err := extractOne("expanded.bin", read(900), target, 1024, 500)
		if n != 0 || err == nil || !strings.Contains(err.Error(), "EXPANDED_TOO_LARGE") {
			t.Fatalf("n=%d err=%v, want EXPANDED_TOO_LARGE", n, err)
		}
		if _, statErr := os.Stat(target); !os.IsNotExist(statErr) {
			t.Fatalf("over-budget entry left on disk: %v", statErr)
		}
	})

	t.Run("within budget", func(t *testing.T) {
		target := filepath.Join(dir, "ok.bin")
		n, err := extractOne("ok.bin", read(300), target, 1024, 500)
		if err != nil || n != 300 {
			t.Fatalf("n=%d err=%v, want 300 bytes written", n, err)
		}
	})
}

// TestExtractZipRejectsReservedDeviceNames: a segment that Windows resolves to
// a device is refused, however it is cased or extended, so an archive can never
// write to a device.
func TestExtractZipRejectsReservedDeviceNames(t *testing.T) {
	lim := ExtractLimits{MaxExpandedBytes: 1 << 20, MaxEntryBytes: 1 << 20}
	for _, name := range []string{"CON", "con.txt", "aux/config.yml", "world/LPT1/level.dat", "NUL ", "com9.log"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			src := filepath.Join(dir, "in.zip")
			writeZip(t, src, zipEntry{name: name, content: []byte("x")})
			err := ExtractZip(src, filepath.Join(dir, "out"), lim)
			if err == nil || !strings.Contains(err.Error(), "UNSAFE_ENTRY") {
				t.Fatalf("err = %v, want UNSAFE_ENTRY", err)
			}
		})
	}

	// Look-alikes that are not devices still extract.
	dir := t.TempDir()
	src := filepath.Join(dir, "in.zip")
	writeZip(t, src, zipEntry{name: "console/COM10.txt", content: []byte("ok")})
	if err := ExtractZip(src, filepath.Join(dir, "out"), lim); err != nil {
		t.Fatalf("non-device name rejected: %v", err)
	}
}

func TestExtractZipNestedJarIsPlainFile(t *testing.T) {
	dir := t.TempDir()
	inner := filepath.Join(dir, "inner.zip")
	writeZip(t, inner, zipEntry{name: "marker.txt", content: []byte("inside")})
	innerBytes, err := os.ReadFile(inner)
	if err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(dir, "in.zip")
	writeZip(t, src, zipEntry{name: "nested/inner.jar", content: innerBytes})

	dest := filepath.Join(dir, "out")
	if err := ExtractZip(src, dest, ExtractLimits{MaxExpandedBytes: 1 << 20, MaxEntryBytes: 1 << 20}); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dest, "nested", "inner.jar"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(innerBytes) {
		t.Fatal("nested jar must be extracted byte-identical")
	}
	if _, err := os.Stat(filepath.Join(dest, "marker.txt")); err == nil {
		t.Fatal("nested jar must never be recursed into")
	}
}
