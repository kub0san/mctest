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
	"sync"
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
	// Rename is the directory swap primitive; nil means os.Rename. Tests
	// inject a failure to prove the old runtime survives.
	Rename func(oldpath, newpath string) error
}

// installMu serializes installs that share a managed cache directory, so two
// concurrent installs of the same major cannot swap the same directory. It is
// in-process on purpose: the daemon is the only writer of its cache, and a
// mutex cannot go stale after a crash the way a lock file can.
var installMu sync.Mutex

func (m *JavaMgr) rename(oldpath, newpath string) error {
	if m.Rename != nil {
		return m.Rename(oldpath, newpath)
	}
	return os.Rename(oldpath, newpath)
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

// Resolve picks the lowest runtime whose major is >= minMajor: the closest
// runtime that satisfies the floor, so a server validated on Java 21 is not
// silently moved to Java 25 just because a newer JDK is installed. Within one
// major the copy mctest manages wins.
//
// shortcut: no per-instance Java pin - the choice is recomputed from what is
// installed; persist one when an instance must run an exact JDK.
func (m *JavaMgr) Resolve(minMajor int) (JavaRuntime, error) {
	rts, err := m.Detect()
	if err != nil {
		return JavaRuntime{}, err
	}
	best := JavaRuntime{}
	for _, r := range rts {
		if r.Major < minMajor {
			continue
		}
		if best.Path == "" || r.Major < best.Major || (r.Major == best.Major && r.Managed && !best.Managed) {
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
	if err := os.MkdirAll(m.cacheDir, 0o755); err != nil {
		return JavaRuntime{}, err
	}
	installMu.Lock()
	defer installMu.Unlock()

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
	staged := filepath.Join(extractDir, entries[0].Name())
	// Validate before touching the installed runtime: a bad archive must
	// never cost the working JDK.
	rt, ok := readJDK(staged)
	if !ok {
		return JavaRuntime{}, fmt.Errorf("extracted JDK unreadable at %s", staged)
	}

	// Swap: the old runtime aside, the staged one in, the old one deleted only
	// after the swap committed. A failed rename restores the old runtime.
	aside := final + ".old-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	hadFinal := false
	if _, err := os.Lstat(final); err == nil {
		if err := m.rename(final, aside); err != nil {
			return JavaRuntime{}, fmt.Errorf("move old JDK %s aside: %w", final, err)
		}
		hadFinal = true
	} else if !os.IsNotExist(err) {
		return JavaRuntime{}, err
	}
	if err := m.rename(staged, final); err != nil {
		if hadFinal {
			if rerr := m.rename(aside, final); rerr != nil {
				return JavaRuntime{}, fmt.Errorf("install new JDK %s: %v (restoring the old JDK failed: %v; it is at %s)", final, err, rerr, aside)
			}
		}
		return JavaRuntime{}, err
	}
	if hadFinal {
		// Best effort: the new runtime is already in place.
		_ = os.RemoveAll(aside)
	}
	rt.Path = final
	rt.Managed = true
	return rt, nil
}
