package baseline

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"mctest/internal/daemon/auth"
	"mctest/internal/fsutil"
)

// UsercacheEntry is one usercache.json record: a player name, its UUID and
// (when present) the vanilla expiresOn timestamp. Vanilla can keep several
// records for one name; expiresOn is how the current one is identified (#58).
type UsercacheEntry struct {
	Name      string `json:"name"`
	UUID      string `json:"uuid"`
	ExpiresOn string `json:"expiresOn,omitempty"`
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

// parseExpiresOn parses a vanilla usercache expiresOn timestamp. An empty
// value means the entry carries no expiry (common in fixtures and hand-edited
// caches); a non-empty unparseable value fails closed.
func parseExpiresOn(s string) (time.Time, bool, error) {
	if strings.TrimSpace(s) == "" {
		return time.Time{}, false, nil
	}
	for _, layout := range []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05 -0700 MST",
		"2006-01-02 15:04:05 -0700",
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, true, nil
		}
	}
	return time.Time{}, false, fmt.Errorf("unparseable expiresOn %q", s)
}

// resolveAllowed maps requested identities to their current UUIDs. It fails
// closed: any requested name that the usercache cannot unambiguously resolve
// aborts before anything is deleted. With multiple entries for a name, the
// newest expiresOn wins (not array order, #58); ties with different UUIDs,
// expired entries and malformed UUIDs all abort.
func resolveAllowed(allowed []Identity, uc UsercacheReader) ([]Identity, int, int, error) {
	if len(allowed) == 0 {
		return nil, 0, 0, nil
	}
	entries, err := uc.Entries()
	if err != nil {
		return nil, 0, 0, err
	}
	byName := map[string][]UsercacheEntry{}
	for _, e := range entries {
		key := strings.ToLower(e.Name)
		byName[key] = append(byName[key], e)
	}
	resolved := make([]Identity, 0, len(allowed))
	changed := 0
	seen := map[string]int{}
	dup := 0
	now := time.Now().UTC()
	for _, id := range allowed {
		es := byName[strings.ToLower(id.Name)]
		if len(es) == 0 {
			return nil, 0, 0, auth.Coded("UNRESOLVABLE_IDENTITY",
				"identity %q is not in usercache.json; refusing to capture", id.Name)
		}
		// An untrusted cache entry with an empty or malformed uuid must
		// abort, never resolve to keep[""] and delete real player data.
		var best UsercacheEntry
		var bestExp time.Time
		hasBest := false
		ambiguous := false
		for _, e := range es {
			if !validUUID(e.UUID) {
				return nil, 0, 0, auth.Coded("UNRESOLVABLE_IDENTITY",
					"identity %q has an empty or malformed UUID in usercache.json; refusing to capture", id.Name)
			}
			exp, hasExp, err := parseExpiresOn(e.ExpiresOn)
			if err != nil {
				return nil, 0, 0, auth.Coded("UNRESOLVABLE_IDENTITY",
					"identity %q has %v in usercache.json; refusing to capture", id.Name, err)
			}
			// An expired entry is never the current identity: ignoring it
			// makes the newest live entry win, and an all-expired name
			// fails closed below (#58).
			if hasExp && !exp.After(now) {
				continue
			}
			if !hasBest || exp.After(bestExp) {
				best, bestExp, hasBest = e, exp, true
				ambiguous = false
			} else if exp.Equal(bestExp) && normUUID(e.UUID) != normUUID(best.UUID) {
				ambiguous = true
			}
		}
		if !hasBest {
			return nil, 0, 0, auth.Coded("UNRESOLVABLE_IDENTITY",
				"identity %q has an expired usercache entry; refusing to capture", id.Name)
		}
		if ambiguous {
			return nil, 0, 0, auth.Coded("UNRESOLVABLE_IDENTITY",
				"identity %q has conflicting usercache entries with the same expiresOn; refusing to capture", id.Name)
		}
		if len(es) > 1 {
			changed++
		}
		cur := best.UUID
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
	rep := SanitizeReport{}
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
				if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
					continue
				} else if err != nil {
					return rep, err
				}
				// Walk nested directories too: player data kept in a
				// subdirectory of playerdata/stats/advancements is still
				// player data and must be removed (#59).
				err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
					if err != nil {
						return err
					}
					if d.IsDir() || d.Type()&fs.ModeSymlink != 0 {
						return nil
					}
					uuid := playerFileUUID(d.Name())
					if !validUUID(uuid) || keep[uuid] {
						return nil
					}
					if err := os.Remove(path); err != nil {
						return err
					}
					rep.RemovedPlayerFiles++
					return nil
				})
				if err != nil {
					return rep, err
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

	// Zero-other-player-files rule (#59): a UUID-named player file anywhere
	// else in the tree (level.dat-adjacent world files, plugin layouts, ...)
	// cannot be safely removed generically, so it is reported as unsanitized
	// and the baseline is never labeled fully sanitized.
	if len(allowed) > 0 {
		other := otherPlayerFileAreas(root, worldDirs, keep)
		rep.UnsanitizedCategories = append(rep.UnsanitizedCategories, other...)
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
	rep.UnsanitizedCategories = uniqueStrings(rep.UnsanitizedCategories)
	rep.PartiallySanitized = len(rep.UnsanitizedCategories) > 0
	rep.Sanitized = len(allowed) > 0 && !rep.PartiallySanitized
	return rep, nil
}

// otherPlayerFileAreas reports first path components holding UUID-named files
// outside the vanilla player directories, as "other-player-files:<component>".
func otherPlayerFileAreas(root string, worldDirs []string, keep map[string]bool) []string {
	vanilla := map[string]bool{}
	for _, w := range worldDirs {
		rel, err := filepath.Rel(root, w)
		if err != nil {
			continue
		}
		for _, cat := range vanillaPlayerDirs {
			vanilla[filepath.ToSlash(filepath.Join(rel, cat))] = true
		}
	}
	areas := map[string]bool{}
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return nil
		}
		slash := filepath.ToSlash(rel)
		parts := strings.Split(slash, "/")
		if len(parts) > 2 && vanilla[strings.Join(parts[:2], "/")] {
			return nil
		}
		uuid := playerFileUUID(d.Name())
		if !validUUID(uuid) || keep[uuid] {
			return nil
		}
		areas["other-player-files:"+parts[0]] = true
		return nil
	})
	out := make([]string, 0, len(areas))
	for a := range areas {
		out = append(out, a)
	}
	sort.Strings(out)
	return out
}

func uniqueStrings(in []string) []string {
	out := make([]string, 0, len(in))
	for i, s := range in {
		if i == 0 || s != in[i-1] {
			out = append(out, s)
		}
	}
	return out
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
