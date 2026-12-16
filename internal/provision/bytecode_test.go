package provision

import (
	"archive/zip"
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// classFile builds a minimal class-file header with the given major.
func classFile(major int) []byte {
	b := []byte{0xCA, 0xFE, 0xBA, 0xBE, 0, 0, byte(major >> 8), byte(major)}
	return append(b, make([]byte, 16)...)
}

func writeJar(t *testing.T, entries ...zipEntry) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "x.jar")
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		hdr := &zip.FileHeader{Name: e.name, Method: zip.Deflate}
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
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

type zipEntry struct {
	name      string
	content   []byte
	encrypted bool
}

func TestMultiReleaseEffectiveMajor(t *testing.T) {
	manifest := func(mr bool) zipEntry {
		content := "Manifest-Version: 1.0\r\n"
		if mr {
			content += "Multi-Release: true\r\n"
		}
		return zipEntry{name: "META-INF/MANIFEST.MF", content: []byte(content)}
	}
	jar := writeJar(t,
		manifest(true),
		zipEntry{name: "com/x/Base.class", content: classFile(65)},
		zipEntry{name: "META-INF/versions/25/com/x/Base.class", content: classFile(69)},
	)
	if got, err := EffectiveMaxClassMajor(jar, 21); err != nil || got != 65 {
		t.Fatalf("Effective(21) = %d %v, want 65 (versioned override not selected)", got, err)
	}
	if got, err := EffectiveMaxClassMajor(jar, 25); err != nil || got != 69 {
		t.Fatalf("Effective(25) = %d %v, want 69", got, err)
	}
	if got, err := MaxClassMajor(jar); err != nil || got != 69 {
		t.Fatalf("MaxClassMajor = %d %v, want 69", got, err)
	}

	// Without Multi-Release: true, versioned entries are plain resources.
	jar2 := writeJar(t,
		manifest(false),
		zipEntry{name: "com/x/Base.class", content: classFile(65)},
		zipEntry{name: "META-INF/versions/25/com/x/Base.class", content: classFile(69)},
	)
	if got, err := EffectiveMaxClassMajor(jar2, 25); err != nil || got != 65 {
		t.Fatalf("non-multi-release Effective(25) = %d %v, want 65", got, err)
	}
}

func TestBytecodeEdgeCases(t *testing.T) {
	manifest := zipEntry{name: "META-INF/MANIFEST.MF", content: []byte("Manifest-Version: 1.0\r\nMulti-Release: true\r\n")}

	t.Run("no class files", func(t *testing.T) {
		jar := writeJar(t, zipEntry{name: "readme.txt", content: []byte("hi")})
		if _, err := MaxClassMajor(jar); err == nil {
			t.Fatal("no classes must be an error, not 0")
		}
	})
	t.Run("truncated jar", func(t *testing.T) {
		base := writeJar(t, zipEntry{name: "A.class", content: classFile(65)})
		b, _ := os.ReadFile(base)
		trunc := filepath.Join(t.TempDir(), "trunc.jar")
		os.WriteFile(trunc, b[:len(b)/2], 0o644)
		if _, err := MaxClassMajor(trunc); err == nil {
			t.Fatal("truncated jar must error")
		}
	})
	t.Run("bad class header", func(t *testing.T) {
		jar := writeJar(t, zipEntry{name: "A.class", content: []byte("not a class")})
		if _, err := MaxClassMajor(jar); err == nil {
			t.Fatal("bad magic must error")
		}
	})
	t.Run("encrypted entry", func(t *testing.T) {
		jar := writeJar(t, zipEntry{name: "A.class", content: classFile(65), encrypted: true})
		if _, err := MaxClassMajor(jar); err == nil {
			t.Fatal("encrypted entry must error explicitly")
		}
	})
	t.Run("oversized entry", func(t *testing.T) {
		old := maxClassEntryBytes
		maxClassEntryBytes = 10
		defer func() { maxClassEntryBytes = old }()
		jar := writeJar(t, zipEntry{name: "A.class", content: classFile(65)})
		if _, err := MaxClassMajor(jar); err == nil {
			t.Fatal("oversized class entry must error")
		}
	})
	t.Run("nested jar not scanned", func(t *testing.T) {
		inner := writeJar(t, zipEntry{name: "Deep.class", content: classFile(69)})
		innerBytes, _ := os.ReadFile(inner)
		jar := writeJar(t, manifest, zipEntry{name: "A.class", content: classFile(65)}, zipEntry{name: "inner.jar", content: innerBytes})
		if got, err := MaxClassMajor(jar); err != nil || got != 65 {
			t.Fatalf("nested jar must not be scanned: got %d %v", got, err)
		}
	})
}

func TestCompatible(t *testing.T) {
	if !Compatible(65, 21) || !Compatible(69, 25) {
		t.Fatal("Java N supports major N+44")
	}
	if Compatible(69, 21) {
		t.Fatal("Java 25 bytecode is not loadable on Java 21")
	}
}
