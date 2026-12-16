//go:build probe

package fillv3

import (
	"strings"
	"testing"
)

func TestFillV3Proof(t *testing.T) {
	paper := latestStable(t, "https://fill.papermc.io/v3", "paper", "26.3", ua)
	t.Logf("paper: build %d sha %s", paper.ID, paper.SHA256)
	got := downloadAndVerify(t, paper, ua) // asserts sha256 AND size
	if !strings.HasSuffix(got, paper.SHA256+".jar") {
		t.Fatalf("cache name %s does not end with sha256", got)
	}
	leaf := latestStable(t, "https://dl.leafmc.one/v3", "leaf", "1.21.11", ua)
	t.Logf("leaf: build %d sha %s", leaf.ID, leaf.SHA256)
	downloadAndVerify(t, leaf, ua)
	// channel probe: record, never assert equality
	t.Logf("latest?channel=STABLE -> %s", probeLatestChannel(t, "https://fill.papermc.io/v3", "paper"))
	// version gaps: ids returned as-is, never synthesised
	t.Logf("paper 26.3 builds: %v", buildIDs(t, "https://fill.papermc.io/v3", "paper", "26.3"))
}
