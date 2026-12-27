package provision

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"mctest/internal/store"
)

type fakeDownloader struct {
	requested []string // sha256 values requested, in order
}

func (f *fakeDownloader) Download(ctx context.Context, url, sha string) (string, error) {
	f.requested = append(f.requested, sha)
	return filepath.Join("cache", sha+".jar"), nil
}

func newTestCatalog(t *testing.T) (*Catalog, *fakeDownloader) {
	t.Helper()
	s, err := store.Open(filepath.Join(t.TempDir(), "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	dl := &fakeDownloader{}
	return OpenCatalog(s.DB(), filepath.Join(t.TempDir(), "jars"), dl.Download), dl
}

func put(t *testing.T, c *Catalog, e Entry) {
	t.Helper()
	if err := c.PutEntry(context.Background(), e); err != nil {
		t.Fatalf("put %s: %v", e.Name, err)
	}
}

func names(entries []Entry) []string {
	var out []string
	for _, e := range entries {
		out = append(out, e.Name)
	}
	sort.Strings(out)
	return out
}

func TestResolveSetCompatibility(t *testing.T) {
	c, _ := newTestCatalog(t)
	ctx := context.Background()
	put(t, c, Entry{Name: "verified", Version: "1", PluginSet: "bridges", Compatibility: map[string]string{"26.4": CompatVerified}})
	put(t, c, Entry{Name: "unverified", Version: "1", PluginSet: "bridges"})
	put(t, c, Entry{Name: "incompatible", Version: "1", PluginSet: "bridges", Compatibility: map[string]string{"26.4": CompatIncompatible}})

	rs, err := c.ResolveSet(ctx, "26.4", []string{"bridges"}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := names(rs.Included); len(got) != 1 || got[0] != "verified" {
		t.Fatalf("defaults = %v, want only the VERIFIED entry", got)
	}
	excludedNames := map[string]string{}
	for _, ex := range rs.Excluded {
		excludedNames[ex.Name] = ex.Reason
	}
	if _, ok := excludedNames["unverified"]; !ok {
		t.Fatalf("excluded = %+v, want unverified named", rs.Excluded)
	}
	if _, ok := excludedNames["incompatible"]; !ok {
		t.Fatalf("excluded = %+v, want incompatible named", rs.Excluded)
	}

	rs2, err := c.ResolveSet(ctx, "26.4", nil, []string{"unverified"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(rs2.Included) != 1 || len(rs2.Warnings) == 0 {
		t.Fatalf("explicit UNVERIFIED include must be allowed WITH a warning: %+v", rs2)
	}

	if _, err := c.ResolveSet(ctx, "26.4", nil, []string{"incompatible"}, nil); err == nil || !strings.Contains(err.Error(), "INCOMPATIBLE_PLUGIN") {
		t.Fatalf("explicit INCOMPATIBLE include err = %v", err)
	}
}

func TestNamedSetsAreActuallyPassed(t *testing.T) {
	c, _ := newTestCatalog(t)
	ctx := context.Background()
	put(t, c, Entry{Name: "b1", Version: "1", PluginSet: "bridges", Compatibility: map[string]string{"26.4": CompatVerified}})
	put(t, c, Entry{Name: "u1", Version: "1", PluginSet: "utility", Compatibility: map[string]string{"26.4": CompatVerified}})
	put(t, c, Entry{Name: "bad", Version: "1", PluginSet: "utility", Compatibility: map[string]string{"26.4": CompatIncompatible}})

	rs, _ := c.ResolveSet(ctx, "26.4", []string{"bridges"}, nil, nil)
	if got := names(rs.Included); len(got) != 1 || got[0] != "b1" {
		t.Fatalf("bridges set = %v", got)
	}
	rs, _ = c.ResolveSet(ctx, "26.4", []string{"bridges"}, []string{"u1"}, nil)
	if got := names(rs.Included); len(got) != 2 {
		t.Fatalf("bridges+include u1 = %v", got)
	}
	rs, _ = c.ResolveSet(ctx, "26.4", []string{"bridges"}, nil, []string{"b1"})
	if len(rs.Included) != 0 {
		t.Fatalf("exclude b1 = %v", names(rs.Included))
	}
	if _, err := c.ResolveSet(ctx, "26.4", []string{"bridges"}, []string{"bad"}, nil); err == nil {
		t.Fatal("explicit INCOMPATIBLE via include must error")
	}
}

func TestChecksumChangeInvalidatesVerification(t *testing.T) {
	c, dl := newTestCatalog(t)
	ctx := context.Background()
	now := time.Now()
	put(t, c, Entry{Name: "p", Version: "1", SourceURL: "https://example.com/p.jar", SHA256: "aaa",
		Compatibility: map[string]string{"26.4": CompatVerified}, VerifiedAt: &now})

	// Same name/version with different content: verification is invalidated.
	put(t, c, Entry{Name: "p", Version: "1", SourceURL: "https://example.com/p.jar", SHA256: "bbb",
		Compatibility: map[string]string{"26.4": CompatVerified}, VerifiedAt: &now})
	e, err := c.Entry(ctx, "p")
	if err != nil {
		t.Fatal(err)
	}
	if e.VerifiedAt != nil {
		t.Fatal("verified_at must be cleared when the checksum changes")
	}
	if got := e.CompatibilityFor("26.4"); got != CompatUnverified {
		t.Fatalf("compatibility = %s, want UNVERIFIED after checksum change", got)
	}

	if _, err := c.Install(ctx, "p"); err != nil {
		t.Fatal(err)
	}
	if len(dl.requested) != 1 || dl.requested[0] != "bbb" {
		t.Fatalf("install requested %v, want only the new sha bbb (old content refused)", dl.requested)
	}
}

func TestDefaultVersionPromotionAndConflictRejected(t *testing.T) {
	c, _ := newTestCatalog(t)
	ctx := context.Background()
	put(t, c, Entry{Name: "dup", Version: "1.9", SHA256: "a"})
	put(t, c, Entry{Name: "dup", Version: "1.10", SHA256: "b"})
	e, err := c.Entry(ctx, "DUP")
	if err != nil {
		t.Fatal(err)
	}
	if e.Version != "1.10" || e.SHA256 != "b" {
		t.Fatalf("Entry(dup) = %+v, want newest default 1.10", e)
	}
	if err := c.ValidateSeed(ctx); err != nil {
		t.Fatalf("ValidateSeed with one default: %v", err)
	}
	// A hand-edited seed with two defaults must still be rejected.
	if _, err := c.db.Exec(`UPDATE plugin_catalog SET is_default=1 WHERE name='dup' AND version='1.9'`); err != nil {
		t.Fatal(err)
	}
	if err := c.ValidateSeed(ctx); err == nil || !strings.Contains(err.Error(), "dup") {
		t.Fatalf("ValidateSeed err = %v, want duplicate default named", err)
	}
}

// TestResolveSetIncludeExcludeCaseInsensitive (#199): the same plugin must not
// appear twice under different casings, and excludes must match any casing.
func TestResolveSetIncludeExcludeCaseInsensitive(t *testing.T) {
	c, _ := newTestCatalog(t)
	ctx := context.Background()
	put(t, c, Entry{Name: "WorldEdit", Version: "1", PluginSet: "core", Compatibility: map[string]string{"26.4": CompatVerified}})
	put(t, c, Entry{Name: "Essentials", Version: "1", PluginSet: "core", Compatibility: map[string]string{"26.4": CompatVerified}})
	rs, err := c.ResolveSet(ctx, "26.4", []string{"core"}, []string{"worldedit"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := names(rs.Included); fmt.Sprint(got) != "[Essentials WorldEdit]" {
		t.Fatalf("included = %v, want deduped [Essentials WorldEdit]", got)
	}
	rs, err = c.ResolveSet(ctx, "26.4", []string{"core"}, nil, []string{"WORLDEDIT"})
	if err != nil {
		t.Fatal(err)
	}
	if len(rs.Included) != 1 || rs.Included[0].Name != "Essentials" {
		t.Fatalf("included after exclude = %+v, want exactly Essentials", rs.Included)
	}
}

func TestDependRequiredSoftdependOptional(t *testing.T) {
	c, _ := newTestCatalog(t)
	ctx := context.Background()
	put(t, c, Entry{Name: "A", Version: "1", Depends: []string{"B"}})
	put(t, c, Entry{Name: "B", Version: "1", Depends: []string{"D"}, SoftDepends: []string{"C"}})
	put(t, c, Entry{Name: "C", Version: "1"})
	put(t, c, Entry{Name: "D", Version: "1"})

	rs, err := c.ResolveSet(ctx, "26.4", nil, []string{"A"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := names(rs.Included)
	want := []string{"A", "B", "D"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("resolve(A) = %v, want %v (depend transitive, softdepend never auto)", got, want)
	}
}

func TestMetadataErrorsAreExplicit(t *testing.T) {
	c, _ := newTestCatalog(t)
	put(t, c, Entry{Name: "", Version: "1"})
	if err := c.ValidateSeed(context.Background()); err == nil || !strings.Contains(err.Error(), "INCOMPATIBLE_PLUGIN") {
		t.Fatalf("missing name err = %v", err)
	}

	c2, _ := newTestCatalog(t)
	put(t, c2, Entry{Name: "x", Version: ""})
	if err := c2.ValidateSeed(context.Background()); err == nil || !strings.Contains(err.Error(), "INCOMPATIBLE_PLUGIN") {
		t.Fatalf("missing version err = %v", err)
	}
}
