package baseline

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"mctest/internal/daemon/auth"
	"mctest/internal/fsutil"
)

// UsercacheEntry is one usercache.json record: a player name and its UUID.
type UsercacheEntry struct {
	Name string `json:"name"`
	UUID string `json:"uuid"`
}

// UsercacheReader is the injected source of name->UUID entries. Tests provide
// fakes; FileUsercache reads the server's usercache.json.
type UsercacheReader interface {
	Entries() ([]UsercacheEntry, error)
}

// FileUsercache reads <root>/usercache.json. A missing file is an empty cache
// (allowed identities then fail closed as unresolvable); malformed JSON is an
// error, never silently ignored.
type FileUsercache struct{ Root string }

// Entries implements UsercacheReader.
func (f FileUsercache) Entries() ([]UsercacheEntry, error) {
	path := filepath.Join(f.Root, "usercache.json")
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var entries []UsercacheEntry
	if err := json.Unmarshal(b, &entries); err != nil {
		return nil, auth.Coded("CORRUPT_USERCACHE", "usercache.json is not valid JSON: %v", err)
	}
	return entries, nil
}

// SanitizeReport is what sanitization actually did to the staged copy. It is
// evidence, not a claim: unsanitized plugin data is always listed.
type SanitizeReport struct {
	Sanitized             bool       `json:"sanitized"`
	PartiallySanitized    bool       `json:"partially_sanitized"`
	AllowedIdentities     []Identity `json:"allowed_identities"`
	SanitizedCategories   []string   `json:"sanitized_categories"`
	UnsanitizedCategories []string   `json:"unsanitized_categories"`
	RemovedPlayerFiles    int        `json:"removed_player_files"`
	DuplicateUUIDs        int        `json:"duplicate_uuids"`
	ChangedUUIDs          int        `json:"changed_uuids"`
}

// vanillaPlayerDirs are the world subdirectories that hold player data.
var vanillaPlayerDirs = []string{"playerdata", "stats", "advancements"}

// normUUID compares UUIDs case-insensitively and without dashes.
func normUUID(s string) string {
	return strings.ToLower(strings.ReplaceAll(s, "-", ""))
}

// validUUID reports whether s is a 32-hex-digit UUID (dashes and case
// tolerated). Usercache entries are untrusted input: an empty or malformed
// uuid must never resolve an identity.
func validUUID(s string) bool {
	n := normUUID(s)
	if len(n) != 32 {
		return false
	}
	for i := 0; i < len(n); i++ {
		if c := n[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// playerFileUUID extracts the UUID from a vanilla player file name, tolerating
// the ".dat_old" style backups.
func playerFileUUID(name string) string {
	base := name
	if i := strings.IndexByte(base, '.'); i >= 0 {
		base = base[:i]
	}
	base = strings.TrimSuffix(base, "_old")
	return normUUID(base)
}

// resolveAllowed maps requested identities to their current UUIDs. It fails
// closed: any requested name that the usercache cannot resolve aborts before
// anything is deleted. Duplicate UUIDs and names whose UUID changed are
// resolved to the current (last) entry and counted for the report.
func resolveAllowed(allowed []Identity, uc UsercacheReader) ([]Identity, int, int, error) {
	if len(allowed) == 0 {
		return nil, 0, 0, nil
	}
	entries, err := uc.Entries()
	if err != nil {
		return nil, 0, 0, err
	}
	byName := map[string][]string{}
	for _, e := range entries {
		byName[strings.ToLower(e.Name)] = append(byName[strings.ToLower(e.Name)], e.UUID)
	}
	resolved := make([]Identity, 0, len(allowed))
	changed := 0
	seen := map[string]int{}
	dup := 0
	for _, id := range allowed {
		uuids := byName[strings.ToLower(id.Name)]
		if len(uuids) == 0 {
			return nil, 0, 0, auth.Coded("UNRESOLVABLE_IDENTITY",
				"identity %q is not in usercache.json; refusing to capture", id.Name)
		}
		cur := uuids[len(uuids)-1]
		// A usercache entry is untrusted: an empty or malformed uuid must
		// abort, never resolve to keep[""] and delete the real player data.
		if !validUUID(cur) {
			return nil, 0, 0, auth.Coded("UNRESOLVABLE_IDENTITY",
				"identity %q has an empty or malformed UUID in usercache.json; refusing to capture", id.Name)
		}
		if len(uuids) > 1 {
			changed++
		}
		seen[normUUID(cur)]++
		if seen[normUUID(cur)] == 2 {
			dup++
		}
		resolved = append(resolved, Identity{Name: id.Name, UUID: cur})
	}
	return resolved, changed, dup, nil
}

// SanitizeServer removes player data the allowed identities do not own from
// the staged server tree, and reports which plugin data areas remain. It
// operates on serverRoot (the staged copy in a capture), never the live tree.
// worldDirs and pluginDataDirs are explicit include roots.
func SanitizeServer(serverRoot string, worldDirs, pluginDataDirs []string, allowed []Identity, usercache UsercacheReader) (SanitizeReport, error) {
	rep := SanitizeReport{Sanitized: len(allowed) > 0}
	resolved, changed, dup, err := resolveAllowed(allowed, usercache)
	if err != nil {
		return rep, err
	}
	rep.AllowedIdentities = resolved
	rep.ChangedUUIDs = changed
	rep.DuplicateUUIDs = dup

	root, err := fsutil.CanonicalPath(serverRoot)
	if err != nil {
		return rep, err
	}

	keep := map[string]bool{}
	for _, id := range resolved {
		keep[normUUID(id.UUID)] = true
	}

	sanitized := map[string]bool{}
	if len(allowed) > 0 {
		for _, world := range worldDirs {
			if err := checkInside(root, world); err != nil {
				return rep, err
			}
			for _, cat := range vanillaPlayerDirs {
				dir := filepath.Join(world, cat)
				entries, err := os.ReadDir(dir)
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				if err != nil {
					return rep, err
				}
				for _, e := range entries {
					if e.IsDir() {
						continue
					}
					if keep[playerFileUUID(e.Name())] {
						continue
					}
					if err := os.Remove(filepath.Join(dir, e.Name())); err != nil {
						return rep, err
					}
					rep.RemovedPlayerFiles++
				}
				sanitized[cat] = true
			}
		}
	}
	for _, cat := range vanillaPlayerDirs {
		if sanitized[cat] {
			rep.SanitizedCategories = append(rep.SanitizedCategories, cat)
		}
	}

	// Plugin data cannot be sanitized generically: every non-empty area is
	// listed so the baseline is honestly PARTIALLY_SANITIZED.
	for _, pd := range pluginDataDirs {
		if err := checkInside(root, pd); err != nil {
			return rep, err
		}
		if _, err := os.Stat(pd); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return rep, err
		}
		plugin := filepath.Base(filepath.Clean(pd))
		areas := pluginDataAreas(pd)
		for _, area := range areas {
			rep.UnsanitizedCategories = append(rep.UnsanitizedCategories, plugin+":"+area)
		}
	}
	sort.Strings(rep.UnsanitizedCategories)
	rep.PartiallySanitized = len(rep.UnsanitizedCategories) > 0
	return rep, nil
}

// checkInside refuses include roots that escape the server root.
func checkInside(root, target string) error {
	t, err := fsutil.CanonicalPath(target)
	if err != nil {
		return err
	}
	if err := fsutil.CheckContained(root, t); err != nil {
		return err
	}
	return nil
}

// pluginDataAreas lists the directories under one plugin dir that hold files,
// grouped by their first path component. Files directly in the plugin dir are
// reported as ".".
func pluginDataAreas(pluginDir string) []string {
	areas := map[string]bool{}
	_ = filepath.WalkDir(pluginDir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(pluginDir, path)
		if err != nil {
			return nil
		}
		first := strings.SplitN(filepath.ToSlash(rel), "/", 2)[0]
		if !strings.Contains(filepath.ToSlash(rel), "/") {
			first = "."
		}
		areas[first] = true
		return nil
	})
	out := make([]string, 0, len(areas))
	for a := range areas {
		out = append(out, a)
	}
	sort.Strings(out)
	return out
}
