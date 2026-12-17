package provision

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Compatibility states per Minecraft version.
const (
	CompatVerified     = "VERIFIED"
	CompatUnverified   = "UNVERIFIED"
	CompatIncompatible = "INCOMPATIBLE"
)

// Entry is one catalog row.
type Entry struct {
	Name          string
	Version       string
	SourceURL     string
	SHA256        string
	PluginSet     string
	Compatibility map[string]string // mcVersion -> state
	Depends       []string
	SoftDepends   []string
	VerifiedAt    *time.Time
	Notes         string
}

// CompatibilityFor returns the state for one MC version (missing = UNVERIFIED).
func (e Entry) CompatibilityFor(mcVersion string) string {
	if s, ok := e.Compatibility[mcVersion]; ok {
		return s
	}
	return CompatUnverified
}

// Exclusion records why an entry was left out (never silently).
type Exclusion struct {
	Name   string
	Reason string
}

// ResolvedSet is the outcome of ResolveSet.
type ResolvedSet struct {
	Included []Entry
	Excluded []Exclusion
	Warnings []string
}

// DownloadFunc fetches a URL and verifies its sha256, returning the cache path.
type DownloadFunc func(ctx context.Context, url, sha256 string) (string, error)

// Catalog is the plugin catalog backed by SQLite.
type Catalog struct {
	db       *sql.DB
	cacheDir string
	download DownloadFunc
}

// OpenCatalog builds a catalog over an opened store.
func OpenCatalog(db *sql.DB, cacheDir string, download DownloadFunc) *Catalog {
	return &Catalog{db: db, cacheDir: cacheDir, download: download}
}

func marshalMap(m map[string]string) string {
	if len(m) == 0 {
		return "{}"
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString("{")
	for i, k := range keys {
		if i > 0 {
			b.WriteString(",")
		}
		kv, _ := json.Marshal(k)
		vv, _ := json.Marshal(m[k])
		b.Write(kv)
		b.WriteString(":")
		b.Write(vv)
	}
	b.WriteString("}")
	return b.String()
}

func marshalList(l []string) string {
	if len(l) == 0 {
		return "[]"
	}
	b, _ := json.Marshal(l)
	return string(b)
}

// PutEntry inserts or updates one entry. When the sha256 changes for the same
// name+version, prior verification is invalidated (verified_at cleared,
// compatibility reset): old content is never trusted again.
func (c *Catalog) PutEntry(ctx context.Context, e Entry) error {
	var oldSHA string
	var oldVerified sql.NullString
	err := c.db.QueryRowContext(ctx, `SELECT sha256, verified_at FROM plugin_catalog WHERE name=? AND version=?`, e.Name, e.Version).
		Scan(&oldSHA, &oldVerified)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	compat := e.Compatibility
	var verified any
	if e.VerifiedAt != nil {
		verified = e.VerifiedAt.UTC().Format(time.RFC3339Nano)
	}
	if oldSHA != "" && e.SHA256 != "" && e.SHA256 != oldSHA {
		compat = nil
		verified = nil
	}
	_, err = c.db.ExecContext(ctx, `INSERT INTO plugin_catalog(name, version, source_url, sha256, plugin_set, compatibility, depends, softdepends, verified_at, notes)
		VALUES (?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(name, version) DO UPDATE SET source_url=excluded.source_url, sha256=excluded.sha256,
		plugin_set=excluded.plugin_set, compatibility=excluded.compatibility, depends=excluded.depends,
		softdepends=excluded.softdepends, verified_at=excluded.verified_at, notes=excluded.notes`,
		e.Name, e.Version, e.SourceURL, e.SHA256, e.PluginSet, marshalMap(compat),
		marshalList(e.Depends), marshalList(e.SoftDepends), verified, e.Notes)
	return err
}

func scanEntry(row interface{ Scan(...any) error }) (Entry, error) {
	var e Entry
	var compat, depends, soft string
	var verified sql.NullString
	if err := row.Scan(&e.Name, &e.Version, &e.SourceURL, &e.SHA256, &e.PluginSet, &compat, &depends, &soft, &verified, &e.Notes); err != nil {
		return Entry{}, err
	}
	if err := json.Unmarshal([]byte(compat), &e.Compatibility); err != nil {
		e.Compatibility = nil
	}
	json.Unmarshal([]byte(depends), &e.Depends)
	json.Unmarshal([]byte(soft), &e.SoftDepends)
	if verified.Valid {
		if ts, err := time.Parse(time.RFC3339Nano, verified.String); err == nil {
			e.VerifiedAt = &ts
		}
	}
	return e, nil
}

const entryCols = `name, version, source_url, sha256, plugin_set, compatibility, depends, softdepends, verified_at, notes`

// Entry returns the default catalog row for name. The match is
// case-insensitive: jar filenames fold to lowercase (worldedit) while catalog
// names keep upstream casing (WorldEdit, DeveloperMCP).
func (c *Catalog) Entry(ctx context.Context, name string) (Entry, error) {
	row := c.db.QueryRowContext(ctx, `SELECT `+entryCols+` FROM plugin_catalog WHERE name=? COLLATE NOCASE AND is_default=1 ORDER BY version LIMIT 1`, name)
	e, err := scanEntry(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Entry{}, fmt.Errorf("INCOMPATIBLE_PLUGIN: %s is not in the catalog", name)
	}
	return e, err
}

// ResolveSet resolves named sets plus explicit includes/excludes for one MC
// version: VERIFIED entries are included, UNVERIFIED only when explicitly
// included (with a warning), INCOMPATIBLE only errors. Required `depend`
// entries are pulled in transitively; `softdepend` never is.
func (c *Catalog) ResolveSet(ctx context.Context, mcVersion string, setIDs, include, exclude []string) (ResolvedSet, error) {
	rs := ResolvedSet{}
	selected := map[string]Entry{}

	if len(setIDs) > 0 {
		args := make([]any, len(setIDs))
		for i, s := range setIDs {
			args[i] = s
		}
		rows, err := c.db.QueryContext(ctx, `SELECT `+entryCols+` FROM plugin_catalog WHERE plugin_set IN (`+
			placeholders(len(setIDs))+`) AND is_default=1`, args...)
		if err != nil {
			return rs, err
		}
		for rows.Next() {
			e, err := scanEntry(rows)
			if err != nil {
				rows.Close()
				return rs, err
			}
			selected[e.Name] = e
		}
		rows.Close()
	}
	for _, name := range include {
		e, err := c.Entry(ctx, name)
		if err != nil {
			return rs, err
		}
		selected[name] = e
	}
	for _, name := range exclude {
		delete(selected, name)
	}

	explicit := map[string]bool{}
	for _, n := range include {
		explicit[n] = true
	}
	for name, e := range selected {
		state := e.CompatibilityFor(mcVersion)
		switch state {
		case CompatIncompatible:
			if explicit[name] {
				return rs, fmt.Errorf("INCOMPATIBLE_PLUGIN: %s %s does not support %s", e.Name, e.Version, mcVersion)
			}
			rs.Excluded = append(rs.Excluded, Exclusion{name, "INCOMPATIBLE with " + mcVersion})
			delete(selected, name)
		case CompatUnverified:
			if explicit[name] {
				rs.Warnings = append(rs.Warnings, fmt.Sprintf("%s is UNVERIFIED on %s - explicitly included", name, mcVersion))
			} else {
				rs.Excluded = append(rs.Excluded, Exclusion{name, "UNVERIFIED on " + mcVersion})
				delete(selected, name)
			}
		}
	}

	// Required dependencies, transitively.
	queue := make([]string, 0, len(selected))
	for n := range selected {
		queue = append(queue, n)
	}
	for len(queue) > 0 {
		n := queue[0]
		queue = queue[1:]
		for _, dep := range selected[n].Depends {
			if _, ok := selected[dep]; ok {
				continue
			}
			e, err := c.Entry(ctx, dep)
			if err != nil {
				return rs, fmt.Errorf("INCOMPATIBLE_PLUGIN: %s requires missing dependency %s", n, dep)
			}
			state := e.CompatibilityFor(mcVersion)
			if state == CompatIncompatible {
				return rs, fmt.Errorf("INCOMPATIBLE_PLUGIN: required dependency %s does not support %s", dep, mcVersion)
			}
			if state == CompatUnverified {
				rs.Warnings = append(rs.Warnings, fmt.Sprintf("required dependency %s is UNVERIFIED on %s", dep, mcVersion))
			}
			selected[dep] = e
			queue = append(queue, dep)
		}
	}

	for _, e := range selected {
		rs.Included = append(rs.Included, e)
	}
	sort.Slice(rs.Included, func(i, j int) bool { return rs.Included[i].Name < rs.Included[j].Name })
	sort.Slice(rs.Excluded, func(i, j int) bool { return rs.Excluded[i].Name < rs.Excluded[j].Name })
	return rs, nil
}

// ValidateSeed rejects malformed or conflicting catalog rows.
func (c *Catalog) ValidateSeed(ctx context.Context) error {
	rows, err := c.db.QueryContext(ctx, `SELECT `+entryCols+` FROM plugin_catalog ORDER BY name, version`)
	if err != nil {
		return err
	}
	defer rows.Close()
	seen := map[string][]string{}
	for rows.Next() {
		e, err := scanEntry(rows)
		if err != nil {
			return err
		}
		if e.Name == "" || e.Version == "" {
			return fmt.Errorf("INCOMPATIBLE_PLUGIN: catalog entry %q %q is missing a name or version", e.Name, e.Version)
		}
		seen[e.Name] = append(seen[e.Name], e.Version)
	}
	for name, versions := range seen {
		if len(versions) > 1 {
			return fmt.Errorf("INCOMPATIBLE_PLUGIN: duplicate default entries for %s: %v", name, versions)
		}
	}
	return nil
}

// Install verifies-on-first-use and returns the cached artifact path for the
// default entry of name.
func (c *Catalog) Install(ctx context.Context, name string) (string, error) {
	e, err := c.Entry(ctx, name)
	if err != nil {
		return "", err
	}
	if e.SHA256 == "" || e.SourceURL == "" {
		return "", fmt.Errorf("INCOMPATIBLE_PLUGIN: %s has no verified source/sha256 yet (VERIFY-IN-P2)", name)
	}
	return c.download(ctx, e.SourceURL, e.SHA256)
}

func placeholders(n int) string {
	if n == 0 {
		return ""
	}
	return strings.Repeat("?,", n-1) + "?"
}
