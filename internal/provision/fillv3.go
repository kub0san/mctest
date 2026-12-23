// Package provision resolves and downloads Minecraft server software and
// managed Java runtimes, then verifies every artifact before use.
package provision

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

// FillV3 is one client for any Fill v3-compatible deployment (PaperMC's, or
// Leaf's self-hosted instance) - same response shape, different host.
type FillV3 struct {
	BaseURL  string
	Project  string
	UA       string
	Client   *http.Client
	CacheDir string
}

// NewFillV3 builds a provider. baseURL comes from config, never hardcoded.
func NewFillV3(baseURL, project, ua string, client *http.Client, cacheDir string) *FillV3 {
	if client == nil {
		client = &http.Client{}
	}
	return &FillV3{BaseURL: strings.TrimRight(baseURL, "/"), Project: project, UA: ua, Client: client, CacheDir: cacheDir}
}

type fillVersionList struct {
	Versions map[string][]string `json:"versions"`
}

type fillBuildJSON struct {
	ID        int    `json:"id"`
	Channel   string `json:"channel"`
	Downloads map[string]struct {
		Name      string `json:"name"`
		URL       string `json:"url"`
		Size      int64  `json:"size"`
		Checksums struct {
			SHA256 string `json:"sha256"`
		} `json:"checksums"`
	} `json:"downloads"`
}

// maxFillMetadataBytes caps a Fill metadata response; a build list is far
// smaller, so an over-limit body means a broken (or hostile) endpoint.
const maxFillMetadataBytes = 16 << 20

func (f *FillV3) get(ctx context.Context, path string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.BaseURL+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", f.UA)
	resp, err := f.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	// Status first: an error page is not metadata, so never read (or truncate)
	// its body before reporting the HTTP failure.
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("PROVISIONING_FAILED: %s %s returned HTTP %d", f.Project, path, resp.StatusCode)
	}
	// limit+1: a body at the limit is accepted, one byte over is rejected
	// instead of being silently truncated into invalid JSON.
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxFillMetadataBytes+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxFillMetadataBytes {
		return nil, fmt.Errorf("PROVISIONING_FAILED: %s %s metadata exceeds %d bytes", f.Project, path, maxFillMetadataBytes)
	}
	return body, nil
}

// ListVersions returns every known version of the project.
func (f *FillV3) ListVersions(ctx context.Context) ([]string, error) {
	body, err := f.get(ctx, "/projects/"+f.Project)
	if err != nil {
		return nil, err
	}
	var vl fillVersionList
	if err := json.Unmarshal(body, &vl); err != nil {
		return nil, err
	}
	var out []string
	for _, vs := range vl.Versions {
		out = append(out, vs...)
	}
	// The wire format groups versions in a map, whose iteration order is
	// random: sort so callers get a stable listing.
	sort.Strings(out)
	return out, nil
}

// ListBuilds returns builds newest-first; ids are returned as-is, never
// synthesised (Fill's ids have gaps).
func (f *FillV3) ListBuilds(ctx context.Context, version string) ([]Build, error) {
	body, err := f.get(ctx, fmt.Sprintf("/projects/%s/versions/%s/builds", f.Project, url.PathEscape(version)))
	if err != nil {
		return nil, err
	}
	var raw []fillBuildJSON
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, err
	}
	out := make([]Build, 0, len(raw))
	for _, b := range raw {
		d, ok := b.Downloads["server:default"]
		if !ok {
			// A build with no server download is not deployable: skipping it
			// keeps a zero Build out of SelectBuild (which would otherwise
			// "succeed" and later fail on HOST_NOT_ALLOWED/HTTPS_ONLY).
			continue
		}
		out = append(out, Build{
			ID: b.ID, Channel: b.Channel, Name: d.Name, URL: d.URL,
			SHA256: d.Checksums.SHA256, Size: d.Size,
		})
	}
	return out, nil
}

// VersionMinimum returns the server's minimum Java major from Fill v3
// version metadata (java.version.minimum). It fails closed when the version
// is unknown or the field is missing.
func (f *FillV3) VersionMinimum(ctx context.Context, version string) (int, error) {
	body, err := f.get(ctx, fmt.Sprintf("/projects/%s/versions/%s", f.Project, url.PathEscape(version)))
	if err != nil {
		return 0, err
	}
	var detail struct {
		Version struct {
			Java struct {
				Version struct {
					Minimum int `json:"minimum"`
				} `json:"version"`
			} `json:"java"`
		} `json:"version"`
	}
	if err := json.Unmarshal(body, &detail); err != nil {
		return 0, err
	}
	if detail.Version.Java.Version.Minimum <= 0 {
		return 0, fmt.Errorf("PROVISIONING_FAILED: %s %s has no java.version.minimum", f.Project, version)
	}
	return detail.Version.Java.Version.Minimum, nil
}

// SelectBuild resolves the channel policy against a version's real build list.
func (f *FillV3) SelectBuild(ctx context.Context, version, want string) (Build, string, error) {
	builds, err := f.ListBuilds(ctx, version)
	if err != nil {
		return Build{}, "", err
	}
	return SelectBuild(builds, want)
}

// Download fetches and verifies one build into the sha256 cache.
func (f *FillV3) Download(ctx context.Context, b Build) (string, error) {
	u, err := url.Parse(b.URL)
	if err != nil {
		return "", err
	}
	return DownloadFile(ctx, DownloadOpts{
		URL:            b.URL,
		DestDir:        f.CacheDir,
		AllowedHosts:   []string{u.Hostname()},
		Headers:        map[string]string{"User-Agent": f.UA},
		MaxBytes:       512 << 20,
		Timeout:        5 * time.Minute,
		HeaderTimeout:  30 * time.Second,
		MaxRetries:     3,
		ExpectedSHA256: b.SHA256,
		ExpectedSize:   b.Size,
		Client:         f.Client,
	})
}
