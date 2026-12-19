package api

import (
	"context"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"mctest/internal/daemon/auth"
	"mctest/internal/instance"
	"mctest/internal/provision"
)

// ProviderSource is one software provider's version/build listing.
// *provision.FillV3 satisfies it.
type ProviderSource interface {
	ListVersions(ctx context.Context) ([]string, error)
	ListBuilds(ctx context.Context, version string) ([]provision.Build, error)
}

// ProvisioningAPI groups the create-flow endpoints: the provider/version/build
// listing the wizard reads, and the per-instance plugin/player inspection.
// It registers only what is wired.
type ProvisioningAPI struct {
	Plugins *instance.PluginSource
	Players *instance.PlayerSource
	// Providers maps a software id ("paper", "leaf") to its Fill deployment.
	Providers map[string]ProviderSource
	// VersionsTTL / BuildsTTL bound the in-memory cache (defaults 60s / 30s).
	VersionsTTL time.Duration
	BuildsTTL   time.Duration

	mu       sync.Mutex
	versions map[string]cachedVersions
	builds   map[string]cachedBuilds
}

type cachedVersions struct {
	at       time.Time
	versions []string
}

type cachedBuilds struct {
	at     time.Time
	builds []provisioningBuild
}

// provisioningBuild is the wire shape of one build: id, channel, checksum and
// size, newest-first in the order Fill returns them.
type provisioningBuild struct {
	ID      int    `json:"id"`
	Channel string `json:"channel"`
	SHA256  string `json:"sha256"`
	Size    int64  `json:"size"`
}

// RegisterRoutes mounts the provisioning endpoints.
func (h *ProvisioningAPI) RegisterRoutes(mux *http.ServeMux) {
	if h.Plugins != nil {
		(&PluginsAPI{Plugins: h.Plugins}).RegisterRoutes(mux)
	}
	if h.Players != nil {
		(&PlayersAPI{Players: h.Players}).RegisterRoutes(mux)
	}
	if len(h.Providers) > 0 {
		mux.HandleFunc("GET /api/v1/provisioning/providers", h.providers)
		mux.HandleFunc("GET /api/v1/provisioning/{provider}/versions", h.listVersions)
		mux.HandleFunc("GET /api/v1/provisioning/{provider}/versions/{version}/builds", h.listBuilds)
	}
}

func (h *ProvisioningAPI) versionsTTL() time.Duration {
	if h.VersionsTTL > 0 {
		return h.VersionsTTL
	}
	return 60 * time.Second
}

func (h *ProvisioningAPI) buildsTTL() time.Duration {
	if h.BuildsTTL > 0 {
		return h.BuildsTTL
	}
	return 30 * time.Second
}

// providers lists the configured provider ids, sorted.
func (h *ProvisioningAPI) providers(w http.ResponseWriter, r *http.Request) {
	ids := make([]string, 0, len(h.Providers))
	for id := range h.Providers {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	writeJSON(w, http.StatusOK, ids)
}

// provider resolves the path provider or PROV_NOT_FOUND.
func (h *ProvisioningAPI) provider(r *http.Request) (string, ProviderSource, error) {
	id := r.PathValue("provider")
	src, ok := h.Providers[id]
	if !ok {
		return id, nil, auth.Coded("PROV_NOT_FOUND", "unknown provider %q", id)
	}
	return id, src, nil
}

// listVersions returns Fill version ids, newest first (sorted for a stable
// order across Fill's version groups).
func (h *ProvisioningAPI) listVersions(w http.ResponseWriter, r *http.Request) {
	id, src, err := h.provider(r)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	h.mu.Lock()
	if c, ok := h.versions[id]; ok && time.Since(c.at) < h.versionsTTL() {
		out := append([]string(nil), c.versions...)
		h.mu.Unlock()
		writeJSON(w, http.StatusOK, out)
		return
	}
	h.mu.Unlock()

	versions, err := src.ListVersions(r.Context())
	if err != nil {
		provisioningError(w, err)
		return
	}
	// Natural order: 1.21.10 > 1.21.9 (lexicographic sort puts them backwards).
	sort.Slice(versions, func(i, j int) bool { return versionGreater(versions[i], versions[j]) })

	h.mu.Lock()
	if h.versions == nil {
		h.versions = map[string]cachedVersions{}
	}
	h.versions[id] = cachedVersions{at: time.Now(), versions: append([]string(nil), versions...)}
	h.mu.Unlock()
	writeJSON(w, http.StatusOK, versions)
}

// versionGreater reports whether a is a newer version than b. Core versions
// compare numeric dot segments (1.21.10 > 1.21.9); a prerelease (after "-")
// sorts below its release and numeric prerelease identifiers compare
// numerically (26.4-rc-2 < 26.4-rc-10).
func versionGreater(a, b string) bool {
	ac, ap, _ := strings.Cut(a, "-")
	bc, bp, _ := strings.Cut(b, "-")
	if c := compareVersionCores(ac, bc); c != 0 {
		return c > 0
	}
	if ap == "" && bp == "" {
		return false
	}
	if ap == "" {
		return true // release newer than prerelease
	}
	if bp == "" {
		return false
	}
	return comparePrerelease(ap, bp) > 0
}

func compareVersionCores(a, b string) int {
	at := strings.Split(a, ".")
	bt := strings.Split(b, ".")
	for i := 0; i < len(at) && i < len(bt); i++ {
		if c := compareVersionToken(at[i], bt[i]); c != 0 {
			return c
		}
	}
	return len(at) - len(bt)
}

func compareVersionToken(a, b string) int {
	ai, aerr := strconv.Atoi(a)
	bi, berr := strconv.Atoi(b)
	if aerr == nil && berr == nil {
		switch {
		case ai < bi:
			return -1
		case ai > bi:
			return 1
		}
		return 0
	}
	return strings.Compare(a, b)
}

func comparePrerelease(a, b string) int {
	at := strings.FieldsFunc(a, func(r rune) bool { return r == '.' || r == '-' })
	bt := strings.FieldsFunc(b, func(r rune) bool { return r == '.' || r == '-' })
	for i := 0; i < len(at) && i < len(bt); i++ {
		if c := compareVersionToken(at[i], bt[i]); c != 0 {
			return c
		}
	}
	return len(at) - len(bt)
}

// listBuilds returns a version's builds in Fill's order (newest first).
func (h *ProvisioningAPI) listBuilds(w http.ResponseWriter, r *http.Request) {
	id, src, err := h.provider(r)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	version := r.PathValue("version")
	key := id + "/" + version

	h.mu.Lock()
	if c, ok := h.builds[key]; ok && time.Since(c.at) < h.buildsTTL() {
		out := append([]provisioningBuild(nil), c.builds...)
		h.mu.Unlock()
		writeJSON(w, http.StatusOK, out)
		return
	}
	h.mu.Unlock()

	builds, err := src.ListBuilds(r.Context(), version)
	if err != nil {
		provisioningError(w, err)
		return
	}
	out := make([]provisioningBuild, 0, len(builds))
	for _, b := range builds {
		out = append(out, provisioningBuild{ID: b.ID, Channel: b.Channel, SHA256: b.SHA256, Size: b.Size})
	}

	h.mu.Lock()
	if h.builds == nil {
		h.builds = map[string]cachedBuilds{}
	}
	h.builds[key] = cachedBuilds{at: time.Now(), builds: append([]provisioningBuild(nil), out...)}
	h.mu.Unlock()
	writeJSON(w, http.StatusOK, out)
}

// provisioningError maps a provider error to a clean coded body. Fill reports
// its failures as plain "PROVISIONING_FAILED: ..." errors, so the prefix is
// normalized rather than doubled.
func provisioningError(w http.ResponseWriter, err error) {
	if auth.CodeOf(err) == "" {
		msg := strings.TrimPrefix(err.Error(), "PROVISIONING_FAILED: ")
		err = auth.Coded("PROVISIONING_FAILED", "%s", msg)
	}
	writeServiceError(w, err)
}
