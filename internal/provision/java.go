package provision

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"mctest/internal/fsutil"
)

// JavaRuntime is one registered JDK.
type JavaRuntime struct {
	Major       int
	Version     string
	Implementor string
	Path        string
	Managed     bool // installed by mctest under cache\java
}

// JavaMgr detects local JDKs and installs verified Adoptium runtimes.
type JavaMgr struct {
	searchPaths []string
	cacheDir    string
	apiBase     string
	Client      *http.Client
	UA          string
	DiskFree    func(dir string) (uint64, error)
}

// NewJavaMgr builds a manager over the configured JDK roots and a managed
// cache directory.
func NewJavaMgr(searchPaths []string, cacheDir string) *JavaMgr {
	return &JavaMgr{
		searchPaths: searchPaths,
		cacheDir:    cacheDir,
		apiBase:     "https://api.adoptium.net",
		Client:      &http.Client{},
		UA:          "mctest/0.1 (contact: see user_agent_contact config)",
		DiskFree:    defaultDiskFree,
	}
}

// Detect lists every JDK found under the search paths plus the managed cache.
// It never downloads anything.
func (m *JavaMgr) Detect() ([]JavaRuntime, error) {
	var out []JavaRuntime
	seen := map[string]bool{}
	roots := append([]string{}, m.searchPaths...)
	if m.cacheDir != "" {
		roots = append(roots, m.cacheDir)
	}
	for _, root := range roots {
		entries, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			dir := filepath.Join(root, e.Name())
			if seen[strings.ToLower(dir)] {
				continue
			}
			rt, ok := readJDK(dir)
			if !ok {
				continue
			}
			rt.Managed = m.cacheDir != "" && strings.HasPrefix(strings.ToLower(dir), strings.ToLower(m.cacheDir))
			seen[strings.ToLower(dir)] = true
			out = append(out, rt)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Major < out[j].Major })
	return out, nil
}

// Resolve picks the highest runtime whose major is >= minMajor.
func (m *JavaMgr) Resolve(minMajor int) (JavaRuntime, error) {
	rts, err := m.Detect()
	if err != nil {
		return JavaRuntime{}, err
	}
	best := JavaRuntime{}
	for _, r := range rts {
		if r.Major >= minMajor && r.Major > best.Major {
			best = r
		}
	}
	if best.Path == "" {
		return JavaRuntime{}, fmt.Errorf("JAVA_MISSING: no runtime with major >= %d (searched %v)", minMajor, m.searchPaths)
	}
	return best, nil
}

// readJDK parses a JDK directory's `release` file.
func readJDK(dir string) (JavaRuntime, bool) {
	if _, err := os.Stat(filepath.Join(dir, "bin", "java.exe")); err != nil {
		return JavaRuntime{}, false
	}
	release, err := os.ReadFile(filepath.Join(dir, "release"))
	if err != nil {
		return JavaRuntime{}, false
	}
	rt := JavaRuntime{Path: dir}
	for _, line := range strings.Split(string(release), "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		v = strings.Trim(v, `"`)
		switch k {
		case "JAVA_VERSION":
			rt.Version = v
		case "IMPLEMENTOR":
			rt.Implementor = v
		}
	}
	if rt.Version == "" {
		return JavaRuntime{}, false
	}
	maj, err := strconv.Atoi(strings.SplitN(rt.Version, ".", 2)[0])
	if err != nil {
		return JavaRuntime{}, false
	}
	rt.Major = maj
	return rt, true
}

type adoptiumAsset struct {
	Binary struct {
		Package struct {
			Link     string `json:"link"`
			Checksum string `json:"checksum"`
			Name     string `json:"name"`
			Size     int64  `json:"size"`
		} `json:"package"`
	} `json:"binary"`
	ReleaseName string `json:"release_name"`
}

// InstallAdoptium downloads, verifies and extracts a Temurin JDK for major
// into cache\java.
func (m *JavaMgr) InstallAdoptium(ctx context.Context, major int) (JavaRuntime, error) {
	apiURL := fmt.Sprintf("%s/v3/assets/latest/%d/hotspot?architecture=x64&image_type=jdk&os=windows&vendor=eclipse", m.apiBase, major)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return JavaRuntime{}, err
	}
	req.Header.Set("User-Agent", m.UA)
	resp, err := m.Client.Do(req)
	if err != nil {
		return JavaRuntime{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return JavaRuntime{}, fmt.Errorf("JAVA_MISSING: Adoptium API HTTP %d for major %d", resp.StatusCode, major)
	}
	var assets []adoptiumAsset
	if err := json.NewDecoder(resp.Body).Decode(&assets); err != nil {
		return JavaRuntime{}, err
	}
	if len(assets) == 0 {
		return JavaRuntime{}, fmt.Errorf("JAVA_MISSING: Adoptium returned no assets for major %d", major)
	}
	pkg := assets[0].Binary.Package

	link, err := url.Parse(pkg.Link)
	if err != nil {
		return JavaRuntime{}, err
	}

	if err := os.MkdirAll(m.cacheDir, 0o755); err != nil {
		return JavaRuntime{}, err
	}
	tmpRoot, err := os.MkdirTemp(m.cacheDir, "install-*")
	if err != nil {
		return JavaRuntime{}, err
	}
	defer os.RemoveAll(tmpRoot)

	// A GitHub-hosted asset answers 302 to its release CDN: allow exactly those
	// redirect hosts, and none for any other asset host.
	var redirectHosts []string
	if strings.EqualFold(link.Hostname(), "github.com") {
		redirectHosts = GitHubAssetHosts
	}

	downloadDir := filepath.Join(m.cacheDir, "downloads")
	archive, err := DownloadFile(ctx, DownloadOpts{
		URL:            pkg.Link,
		DestDir:        downloadDir,
		AllowedHosts:   []string{link.Hostname()},
		RedirectHosts:  redirectHosts,
		Headers:        map[string]string{"User-Agent": m.UA},
		MaxBytes:       1 << 30,
		Timeout:        10 * time.Minute,
		MaxRetries:     2,
		ExpectedSHA256: pkg.Checksum,
		ExpectedSize:   pkg.Size,
		Client:         m.Client,
		DiskFree:       m.DiskFree,
	})
	if err != nil {
		return JavaRuntime{}, err
	}

	extractDir := filepath.Join(tmpRoot, "x")
	if err := fsutil.ExtractZip(archive, extractDir, fsutil.ExtractLimits{MaxExpandedBytes: 2 << 30, MaxEntryBytes: 1 << 30}); err != nil {
		return JavaRuntime{}, err
	}
	entries, err := os.ReadDir(extractDir)
	if err != nil || len(entries) != 1 || !entries[0].IsDir() {
		return JavaRuntime{}, fmt.Errorf("unexpected JDK archive layout in %s", extractDir)
	}
	final := filepath.Join(m.cacheDir, entries[0].Name())
	if err := os.RemoveAll(final); err != nil {
		return JavaRuntime{}, fmt.Errorf("remove old JDK %s: %w", final, err)
	}
	if err := os.Rename(filepath.Join(extractDir, entries[0].Name()), final); err != nil {
		return JavaRuntime{}, err
	}
	rt, ok := readJDK(final)
	if !ok {
		return JavaRuntime{}, fmt.Errorf("extracted JDK unreadable at %s", final)
	}
	rt.Managed = true
	return rt, nil
}
