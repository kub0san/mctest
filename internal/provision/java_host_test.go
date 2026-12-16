//go:build windows

package provision

import (
	"os"
	"testing"
)

// Real-host detect: this machine has Zulu 25 and Temurin 21 under C:\Tools\Java.
func TestDetectRealHostJDKs(t *testing.T) {
	const tools = `C:\Tools\Java`
	if _, err := os.Stat(tools); err != nil {
		t.Skip("C:\\Tools\\Java not present")
	}
	m := NewJavaMgr([]string{tools}, t.TempDir())
	got, err := m.Detect()
	if err != nil {
		t.Fatal(err)
	}
	majors := map[int]bool{}
	for _, r := range got {
		majors[r.Major] = true
	}
	if !majors[25] || !majors[21] {
		t.Fatalf("want Zulu 25 and Temurin 21 detected, got %+v", got)
	}
}
