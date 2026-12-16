//go:build probe

package fillv3

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// ua must be non-generic with contact info or Fill rejects the request.
const ua = "mctest-p0-probe/0.1 (contact: kubo@localhost)"

// Build is the subset of a Fill v3 build entry this probe needs.
type Build struct {
	ID      int
	Channel string
	Name    string
	URL     string
	SHA256  string
	Size    int64
}

type fillDownload struct {
	Name      string `json:"name"`
	URL       string `json:"url"`
	Size      int64  `json:"size"`
	Checksums struct {
		SHA256 string `json:"sha256"`
	} `json:"checksums"`
}

type fillBuild struct {
	ID        int                     `json:"id"`
	Channel   string                  `json:"channel"`
	Downloads map[string]fillDownload `json:"downloads"`
}

func get(t *testing.T, url string) []byte {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("User-Agent", ua)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s -> %d: %s", url, resp.StatusCode, body)
	}
	return body
}

func builds(t *testing.T, base, project, version string) []fillBuild {
	t.Helper()
	var out []fillBuild
	if err := json.Unmarshal(get(t, fmt.Sprintf("%s/projects/%s/versions/%s/builds", base, project, version)), &out); err != nil {
		t.Fatal(err)
	}
	if len(out) == 0 {
		t.Fatalf("no builds for %s %s", project, version)
	}
	return out
}

func toBuild(fb fillBuild) Build {
	d := fb.Downloads["server:default"]
	return Build{ID: fb.ID, Channel: fb.Channel, Name: d.Name, URL: d.URL, SHA256: d.Checksums.SHA256, Size: d.Size}
}

// latestStable returns the newest STABLE-channel build; fails if none exists.
func latestStable(t *testing.T, base, project, version, _ string) Build {
	t.Helper()
	for _, fb := range builds(t, base, project, version) { // newest first
		if fb.Channel == "STABLE" {
			b := toBuild(fb)
			if b.URL == "" || b.SHA256 == "" || b.Size == 0 {
				t.Fatalf("incomplete download metadata: %+v", b)
			}
			return b
		}
	}
	t.Fatalf("no STABLE build for %s %s", project, version)
	return Build{}
}

// downloadAndVerify fetches the jar, verifies sha256 AND size, and stores it
// under a sha256-addressed cache name. Returns the cached path.
func downloadAndVerify(t *testing.T, b Build, _ string) string {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, b.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("User-Agent", ua)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("download %s -> %d", b.URL, resp.StatusCode)
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if int64(len(data)) != b.Size {
		t.Fatalf("size mismatch for %s: got %d want %d", b.Name, len(data), b.Size)
	}
	sum := sha256.Sum256(data)
	if got := hex.EncodeToString(sum[:]); got != b.SHA256 {
		t.Fatalf("sha256 mismatch for %s: got %s want %s", b.Name, got, b.SHA256)
	}
	dst := filepath.Join(t.TempDir(), b.SHA256+".jar")
	if err := os.WriteFile(dst, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return dst
}

// probeLatestChannel records what /builds/latest returns (channel filtering
// is NOT guaranteed there - the point is to observe it).
func probeLatestChannel(t *testing.T, base, project string) string {
	t.Helper()
	v := latestVersion(t, base, project)
	var fb fillBuild
	if err := json.Unmarshal(get(t, fmt.Sprintf("%s/projects/%s/versions/%s/builds/latest", base, project, v)), &fb); err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%s %s build %d channel %s", project, v, fb.ID, fb.Channel)
}

func latestVersion(t *testing.T, base, project string) string {
	t.Helper()
	var body struct {
		Versions map[string][]string `json:"versions"`
	}
	if err := json.Unmarshal(get(t, base+"/projects/"+project), &body); err != nil {
		t.Fatal(err)
	}
	var all []string
	for _, vs := range body.Versions {
		for _, v := range vs {
			if !strings.Contains(v, "-") { // skip rc/pre snapshots
				all = append(all, v)
			}
		}
	}
	if len(all) == 0 {
		t.Fatalf("no versions for %s", project)
	}
	sort.Slice(all, func(i, j int) bool { return versionLess(all[i], all[j]) })
	return all[len(all)-1]
}

func versionLess(a, b string) bool {
	as, bs := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(as) && i < len(bs); i++ {
		ai, aerr := strconv.Atoi(as[i])
		bi, berr := strconv.Atoi(bs[i])
		if aerr != nil || berr != nil {
			return as[i] < bs[i]
		}
		if ai != bi {
			return ai < bi
		}
	}
	return len(as) < len(bs)
}

func buildIDs(t *testing.T, base, project, version string) []int {
	t.Helper()
	var ids []int
	for _, fb := range builds(t, base, project, version) {
		ids = append(ids, fb.ID)
	}
	return ids
}
