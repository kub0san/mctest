package instance

import (
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
)

// TestWriteMirrorConcurrent runs many unlocked writers against one root: with a
// fixed temp name they would interleave bytes or fail a rename, leaving a
// corrupt or partial instance.json. Every write must leave a readable mirror
// and no temp file behind.
func TestWriteMirrorConcurrent(t *testing.T) {
	root := t.TempDir()
	const writers = 32
	var wg sync.WaitGroup
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			m := Mirror{
				ID:    fmt.Sprintf("inst-%02d", i),
				State: READY,
				Owner: strings.Repeat("owner", 64),
			}
			if err := WriteMirror(root, m); err != nil {
				t.Errorf("WriteMirror(%d): %v", i, err)
			}
		}(i)
	}
	wg.Wait()

	m, err := ReadMirror(root)
	if err != nil {
		t.Fatalf("mirror unreadable after concurrent writes: %v", err)
	}
	if !strings.HasPrefix(m.ID, "inst-") || m.State != READY {
		t.Fatalf("mirror = %+v, want one writer's complete record", m)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() != MirrorName {
			t.Fatalf("leftover file %q after concurrent writes", e.Name())
		}
	}
}
