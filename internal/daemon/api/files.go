package api

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"mctest/internal/daemon/auth"
	"mctest/internal/fsutil"
	"mctest/internal/instance"
)

const (
	filesLimitDefault   = 1000
	filesLimitMax       = 5000
	fileMaxBytesDefault = 256 * 1024
	fileMaxBytesCap     = 1 << 20
)

// FilesAPI serves the read-only Files tab: list and read, always inside
// instances/<id>/server.
type FilesAPI struct{ S *Server }

// FileEntry is one directory entry.
type FileEntry struct {
	Name    string `json:"name"`
	Dir     bool   `json:"dir"`
	Size    int64  `json:"size"`
	ModTime string `json:"mod_time"`
}

// FileList is GET /instances/{id}/files's body.
type FileList struct {
	Path    string      `json:"path"`
	Entries []FileEntry `json:"entries"`
}

// FileContent is GET /instances/{id}/files/content's body.
type FileContent struct {
	Path    string `json:"path"`
	Size    int64  `json:"size"`
	Content string `json:"content"`
}

// RegisterRoutes mounts the file endpoints.
func (h *FilesAPI) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/instances/{id}/files", h.list)
	mux.HandleFunc("GET /api/v1/instances/{id}/files/content", h.content)
}

// resolve authorizes the instance and maps ?path= inside its server root.
func (h *FilesAPI) resolve(r *http.Request) (instance.Instance, string, string, error) {
	inst, err := h.S.Lifecycle.Get(r.Context(), r.PathValue("id"))
	if err != nil {
		return instance.Instance{}, "", "", err
	}
	root := inst.WorkingDir(h.S.DataRoot)
	rel := r.URL.Query().Get("path")
	if rel == "" {
		rel = "."
	}
	target := filepath.Clean(filepath.Join(root, filepath.FromSlash(rel)))
	if !inside(root, target) {
		return inst, root, "", auth.Coded("PATH_ESCAPE", "path %q escapes the instance server root", rel)
	}
	// Re-check after resolving links: a junction inside the root must not
	// redirect a read outside it. Canonical resolution is reparse-aware; any
	// failure refuses the request (fail closed), never skips the check.
	realRoot, err := fsutil.CanonicalPath(root)
	if err != nil {
		return inst, root, "", auth.Coded("PATH_ESCAPE", "cannot resolve the instance server root: %v", err)
	}
	realTarget, err := fsutil.CanonicalPath(target)
	if err != nil {
		return inst, root, "", auth.Coded("PATH_ESCAPE", "cannot resolve %q: %v", rel, err)
	}
	if !strings.EqualFold(filepath.Clean(realRoot), filepath.Clean(realTarget)) {
		if err := fsutil.CheckContained(realRoot, realTarget); err != nil {
			return inst, root, "", auth.Coded("PATH_ESCAPE", "path %q resolves outside the instance server root", rel)
		}
	}
	return inst, root, target, nil
}

func inside(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	return rel == "." || (!strings.HasPrefix(rel, "..") && !filepath.IsAbs(rel))
}

// relativePath is the UI's view of a path: relative to the instance server
// root and forward-slashed, never the host's data-root layout.
func relativePath(root, target string) string {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return "."
	}
	return filepath.ToSlash(rel)
}

func (h *FilesAPI) list(w http.ResponseWriter, r *http.Request) {
	_, root, target, err := h.resolve(r)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	limit, err := queryInt(r, "limit", filesLimitDefault, filesLimitMax)
	if err != nil {
		fail(w, "INVALID_REQUEST: limit must be a positive integer")
		return
	}
	entries, err := os.ReadDir(target)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	out := FileList{Path: relativePath(root, target), Entries: []FileEntry{}}
	for _, e := range entries {
		if len(out.Entries) >= limit {
			break
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		out.Entries = append(out.Entries, FileEntry{
			Name:    e.Name(),
			Dir:     e.IsDir(),
			Size:    info.Size(),
			ModTime: info.ModTime().UTC().Format(time.RFC3339),
		})
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *FilesAPI) content(w http.ResponseWriter, r *http.Request) {
	_, root, target, err := h.resolve(r)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	maxBytes, err := queryInt(r, "max_bytes", fileMaxBytesDefault, fileMaxBytesCap)
	if err != nil {
		fail(w, "INVALID_REQUEST: max_bytes must be a positive integer")
		return
	}
	info, err := os.Stat(target)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	if info.IsDir() {
		fail(w, "INVALID_REQUEST: path is a directory")
		return
	}
	if info.Size() > int64(maxBytes) {
		writeServiceError(w, auth.Coded("TOO_LARGE", "file is %d bytes; max_bytes is %d", info.Size(), maxBytes))
		return
	}
	data, err := os.ReadFile(target)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	if len(data) > maxBytes { // grew between stat and read
		writeServiceError(w, auth.Coded("TOO_LARGE", "file exceeds max_bytes %d", maxBytes))
		return
	}
	writeJSON(w, http.StatusOK, FileContent{Path: relativePath(root, target), Size: info.Size(), Content: string(data)})
}
