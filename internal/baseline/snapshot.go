package baseline

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"mctest/internal/daemon/auth"
	"mctest/internal/fsutil"
	"mctest/internal/instance"
)

// Baselines captures snapshots and baselines of stopped servers and serves the
// stored manifests. Root is <data_root>/baselines.
type Baselines struct {
	DB       *sql.DB
	Root     string
	DataRoot string
	// CacheDir is the content-addressed artifact cache (jars). Restore reads
	// recorded jars from it; GC prunes it.
	CacheDir string
	// Profile is the capture policy used by CaptureStopped: allowed player
	// identities and (optionally) a usercache source.
	Profile CaptureProfile
}

// CaptureProfile is the sanitization policy for one capture.
type CaptureProfile struct {
	Owner   string
	Allowed []Identity
	// Usercache resolves allowed names to UUIDs. Nil reads
	// <serverRoot>/usercache.json.
	Usercache UsercacheReader
}

// Test hooks: production never sets them.
var (
	copyFileHook   func(src, dst string) error
	afterCopyHook  func(staging string)
	afterCacheHook func()
)

func newID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func tsNow() string { return time.Now().UTC().Format(time.RFC3339Nano) }

func parseTS(s string) time.Time {
	t, _ := time.Parse(time.RFC3339Nano, s)
	return t
}

// loadInstance reads the row capture needs. It does not authorize: the API
// authorizes through the lifecycle before calling CaptureStopped.
func (b *Baselines) loadInstance(ctx context.Context, id string) (instance.Instance, error) {
	var inst instance.Instance
	var state string
	err := b.DB.QueryRowContext(ctx, `SELECT id, state, owner, dir FROM instances WHERE id = ?`, id).
		Scan(&inst.ID, &state, &inst.Owner, &inst.Dir)
	if errors.Is(err, sql.ErrNoRows) {
		return instance.Instance{}, auth.Coded("NOT_FOUND", "instance not found")
	}
	if err != nil {
		return instance.Instance{}, err
	}
	inst.State = instance.State(state)
	return inst, nil
}

// CaptureStopped captures a sanitized snapshot (or environment baseline) of a
// STOPPED instance. The daemon never stops or restarts it: any other state is
// INVALID_STATE.
func (b *Baselines) CaptureStopped(ctx context.Context, instanceID, kind string) (Baseline, error) {
	return b.CaptureStoppedNamed(ctx, instanceID, kind, "")
}

// CaptureStoppedNamed is CaptureStopped with a caller-supplied display name
// carried into the manifest.
func (b *Baselines) CaptureStoppedNamed(ctx context.Context, instanceID, kind, name string) (Baseline, error) {
	if kind == "" {
		kind = KindSnapshot
	}
	inst, err := b.loadInstance(ctx, instanceID)
	if err != nil {
		return Baseline{}, err
	}
	if inst.State != instance.STOPPED {
		return Baseline{}, auth.Coded("INVALID_STATE",
			"instance %s is %s, capture requires STOPPED", instanceID, inst.State)
	}
	return b.capture(ctx, captureRequest{
		instanceID: inst.ID,
		owner:      inst.Owner,
		kind:       kind,
		name:       name,
		serverRoot: inst.WorkingDir(b.DataRoot),
		profile:    b.Profile,
		// The copy takes a while: a concurrent start can flip the state
		// after the check above. Re-check before anything is registered.
		verifyStillStopped: func() error {
			cur, err := b.loadInstance(ctx, instanceID)
			if err != nil {
				return err
			}
			if cur.State != instance.STOPPED {
				return auth.Coded("INVALID_STATE",
					"instance %s became %s during capture", instanceID, cur.State)
			}
			return nil
		},
	})
}

type captureRequest struct {
	instanceID string // empty for a migration capture: no instance row
	owner      string
	kind       string
	name       string
	serverRoot string
	profile    CaptureProfile
	// verifyStillStopped runs after the copy, before the capture is
	// registered. Nil for sources mctest does not supervise.
	verifyStillStopped func() error
}

// capture is the one pipeline both entry points share: stage a copy, verify
// every copied file against its source, sanitize the staged copy, describe the
// result, move it into place atomically, then register the row. A failure at
// any point leaves neither a row nor a final directory.
func (b *Baselines) capture(ctx context.Context, req captureRequest) (bl Baseline, err error) {
	if b.DB == nil || b.Root == "" {
		return Baseline{}, errors.New("baselines are not configured")
	}
	if req.kind == "" {
		req.kind = KindSnapshot
	}
	serverRoot, err := fsutil.CanonicalPath(req.serverRoot)
	if err != nil {
		return Baseline{}, err
	}
	if fi, err := os.Stat(serverRoot); err != nil {
		return Baseline{}, err
	} else if !fi.IsDir() {
		return Baseline{}, fmt.Errorf("%s is not a directory", serverRoot)
	}
	if err := os.MkdirAll(b.Root, 0o755); err != nil {
		return Baseline{}, err
	}
	jars, err := recordJars(serverRoot)
	if err != nil {
		return Baseline{}, err
	}

	id, err := newID()
	if err != nil {
		return Baseline{}, err
	}
	staging := filepath.Join(b.Root, ".staging", id)
	if err := os.MkdirAll(staging, 0o755); err != nil {
		return Baseline{}, err
	}
	committed := false
	moved := false
	final := filepath.Join(b.Root, id)
	defer func() {
		if committed {
			return
		}
		target := staging
		if moved {
			target = final
		}
		delErr := fsutil.SafeDeleteTree(b.Root, target)
		// A failed capture releases its staging refs; the baseline refs
		// rolled back with their transaction. Surface cleanup failures so a
		// busy DB never silently pins artifacts (#54).
		_, refErr := b.DB.Exec(`DELETE FROM artifact_refs WHERE ref_type = 'staging' AND ref_id = ?`, id)
		if err == nil {
			if delErr != nil {
				err = delErr
			} else if refErr != nil {
				err = refErr
			}
		}
	}()

	// Refs exist before the jars are cached or the tree is copied: a GC
	// running during a long capture must not delete an artifact the capture
	// is already using or about to depend on.
	refs := &ArtifactRefs{DB: b.DB}
	stagingTx, err := b.DB.BeginTx(ctx, nil)
	if err != nil {
		return Baseline{}, err
	}
	for _, j := range jars {
		if err := refs.Add(stagingTx, j.SHA256, "staging", id); err != nil {
			stagingTx.Rollback()
			return Baseline{}, err
		}
	}
	if err := stagingTx.Commit(); err != nil {
		return Baseline{}, err
	}

	if b.CacheDir != "" {
		if err := cacheArtifactJars(b.CacheDir, serverRoot, jars); err != nil {
			return Baseline{}, err
		}
		if afterCacheHook != nil {
			afterCacheHook()
		}
	}

	worlds, err := resolveWorldDirs(serverRoot)
	if err != nil {
		return Baseline{}, err
	}
	// A world with a session lock is in use: refuse instead of silently
	// skipping the lock during the copy.
	for _, dir := range worlds {
		if _, err := os.Stat(filepath.Join(dir, "session.lock")); err == nil {
			return Baseline{}, auth.Coded("INVALID_STATE", "world appears to be in use (session.lock)")
		}
	}
	plugins, err := pluginDataDirs(serverRoot)
	if err != nil {
		return Baseline{}, err
	}
	worldRels := relAll(serverRoot, worlds)
	pluginRels := relAll(serverRoot, plugins)

	c := &captureWriter{ctx: ctx, serverRoot: serverRoot, staging: staging}
	// Capture the FULL server root so a restore never silently destroys
	// files capture used to skip (eula.txt, whitelist.json, banned-players.json,
	// top-level plugin files, logs, ...). session.lock is skipped by copyTree;
	// server.jar and plugin jars are content-addressed in Jars and skipped here.
	if err := c.copyTree(""); err != nil {
		return Baseline{}, err
	}

	if afterCopyHook != nil {
		afterCopyHook(staging)
	}
	if req.verifyStillStopped != nil {
		if err := req.verifyStillStopped(); err != nil {
			return Baseline{}, err
		}
	}

	// Sanitize the STAGED copy. The usercache is input, not snapshot data, so
	// it is read from the source root when the profile does not inject one.
	uc := req.profile.Usercache
	if uc == nil {
		uc = FileUsercache{Root: serverRoot}
	}
	stagedWorlds := joinAll(staging, worldRels)
	stagedPlugins := joinAll(staging, pluginRels)
	rep, err := SanitizeServer(staging, stagedWorlds, stagedPlugins, req.profile.Allowed, uc)
	if err != nil {
		return Baseline{}, err
	}

	files, err := hashTree(staging)
	if err != nil {
		return Baseline{}, err
	}
	m := Manifest{
		ID:                    id,
		Kind:                  req.kind,
		CreatedAt:             time.Now().UTC(),
		Owner:                 req.owner,
		InstanceID:            req.instanceID,
		Name:                  req.name,
		Files:                 files,
		Jars:                  jars,
		ConfigSnapshot:        configSubset(files),
		WorldDirs:             worldRels,
		PluginDataDirs:        pluginRels,
		WorldRef:              worldRef(id, files, worldRels),
		Sanitized:             rep.Sanitized,
		PartiallySanitized:    rep.PartiallySanitized,
		AllowedIdentities:     rep.AllowedIdentities,
		SanitizedCategories:   rep.SanitizedCategories,
		UnsanitizedCategories: rep.UnsanitizedCategories,
	}
	mb, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return Baseline{}, err
	}
	if err := os.WriteFile(filepath.Join(staging, "manifest.json"), mb, 0o644); err != nil {
		return Baseline{}, err
	}

	// Flush directory entries before the atomic hand-over and row commit (#56).
	if err := syncTree(staging); err != nil {
		return Baseline{}, err
	}
	// Atomic hand-over: rename the finished staging dir, then register.
	if _, err := os.Stat(final); err == nil {
		return Baseline{}, fmt.Errorf("baseline %s already exists", id)
	}
	if err := os.Rename(staging, final); err != nil {
		return Baseline{}, err
	}
	moved = true

	tx, err := b.DB.BeginTx(ctx, nil)
	if err != nil {
		return Baseline{}, err
	}
	defer tx.Rollback()
	var instID any
	if req.instanceID != "" {
		instID = req.instanceID
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO baselines(id, kind, state, instance_id, owner, dir, manifest_json, created_at)
		VALUES (?,?,?,?,?,?,?,?)`,
		id, req.kind, BaselineReady, instID, req.owner, final, string(mb), m.CreatedAt.Format(time.RFC3339Nano)); err != nil {
		return Baseline{}, err
	}
	// The staging refs become baseline refs atomically: a reader never sees
	// the artifacts unclaimed.
	if _, err := tx.ExecContext(ctx, `DELETE FROM artifact_refs WHERE ref_type = 'staging' AND ref_id = ?`, id); err != nil {
		return Baseline{}, err
	}
	for _, j := range jars {
		if err := refs.Add(tx, j.SHA256, "baseline", id); err != nil {
			return Baseline{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return Baseline{}, err
	}
	committed = true
	return Baseline{
		ID: id, Kind: req.kind, State: BaselineReady, InstanceID: req.instanceID,
		Owner: req.owner, Dir: final, Manifest: m, CreatedAt: m.CreatedAt,
	}, nil
}

// Get returns one baseline by id.
func (b *Baselines) Get(ctx context.Context, id string) (Baseline, error) {
	var bl Baseline
	var mj, created string
	err := b.DB.QueryRowContext(ctx, `SELECT id, kind, state, COALESCE(instance_id,''), owner, dir, manifest_json, created_at
		FROM baselines WHERE id = ?`, id).
		Scan(&bl.ID, &bl.Kind, &bl.State, &bl.InstanceID, &bl.Owner, &bl.Dir, &mj, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return Baseline{}, auth.Coded("NOT_FOUND", "baseline not found")
	}
	if err != nil {
		return Baseline{}, err
	}
	if err := json.Unmarshal([]byte(mj), &bl.Manifest); err != nil {
		return Baseline{}, err
	}
	bl.CreatedAt = parseTS(created)
	return bl, nil
}

// List returns baselines, newest first. owner "" lists every owner (admin);
// otherwise only that owner's rows (agent scoping).
func (b *Baselines) List(ctx context.Context, owner string) ([]Baseline, error) {
	return b.list(ctx, owner, "")
}

// ListByInstance is List filtered to one instance's baselines. The owner rule
// is unchanged: an agent only ever sees its own rows.
func (b *Baselines) ListByInstance(ctx context.Context, owner, instanceID string) ([]Baseline, error) {
	return b.list(ctx, owner, instanceID)
}

// list returns summary rows: the columns every caller of List uses. It never
// loads manifest_json (that is Get's job), so listing a dozen baselines of a
// big server does not deserialize tens of MB of JSON on the single connection.
func (b *Baselines) list(ctx context.Context, owner, instanceID string) ([]Baseline, error) {
	query := `SELECT id, kind, state, COALESCE(instance_id,''), owner, dir, created_at FROM baselines`
	var where []string
	var args []any
	if owner != "" {
		where = append(where, `owner = ?`)
		args = append(args, owner)
	}
	if instanceID != "" {
		where = append(where, `instance_id = ?`)
		args = append(args, instanceID)
	}
	if len(where) > 0 {
		query += ` WHERE ` + strings.Join(where, ` AND `)
	}
	query += ` ORDER BY created_at DESC, id DESC`
	rows, err := b.DB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Baseline{}
	for rows.Next() {
		var bl Baseline
		var created string
		if err := rows.Scan(&bl.ID, &bl.Kind, &bl.State, &bl.InstanceID, &bl.Owner, &bl.Dir, &created); err != nil {
			return nil, err
		}
		bl.CreatedAt = parseTS(created)
		out = append(out, bl)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// DiscardStaging removes staging dirs left by a killed capture or restore and
// the staging refs that pinned their artifacts. Run at daemon startup: an
// interrupted capture/restore is discarded, never half-registered (#54).
func (b *Baselines) DiscardStaging() error {
	staging := filepath.Join(b.Root, ".staging")
	entries, err := os.ReadDir(staging)
	if errors.Is(err, os.ErrNotExist) {
		return b.RecoverOrphanRefs()
	}
	if err != nil {
		return err
	}
	for _, e := range entries {
		name := e.Name()
		if err := fsutil.SafeDeleteTree(b.Root, filepath.Join(staging, name)); err != nil {
			return err
		}
		refID := strings.TrimPrefix(name, "restore-")
		if _, err := b.DB.Exec(`DELETE FROM artifact_refs WHERE ref_type = 'staging' AND ref_id = ?`, refID); err != nil {
			return err
		}
	}
	return b.RecoverOrphanRefs()
}

// RecoverOrphanRefs releases temporary artifact claims left behind by a crash
// (#54). Startup runs before any capture or restore can be active, so every
// staging/restore ref is orphaned.
func (b *Baselines) RecoverOrphanRefs() error {
	_, err := b.DB.Exec(`DELETE FROM artifact_refs WHERE ref_type IN ('staging', 'restore')`)
	return err
}

// RecoverOrphanDirs removes unregistered final baseline directories left by a
// kill between the staging rename and the row transaction (#54). Every READY
// or DELETING baseline row has its own dir; anything else under Root is orphan
// garbage.
func (b *Baselines) RecoverOrphanDirs() error {
	entries, err := os.ReadDir(b.Root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	known := map[string]bool{}
	rows, err := b.DB.Query(`SELECT dir FROM baselines`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var dir string
		if err := rows.Scan(&dir); err != nil {
			rows.Close()
			return err
		}
		known[filepath.Clean(dir)] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, e := range entries {
		if !e.IsDir() || e.Name() == ".staging" {
			continue
		}
		dir := filepath.Join(b.Root, e.Name())
		if known[filepath.Clean(dir)] {
			continue
		}
		if err := fsutil.SafeDeleteTree(b.Root, dir); err != nil {
			return err
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// Staging copy

type captureWriter struct {
	ctx        context.Context
	serverRoot string
	staging    string
}

func (c *captureWriter) rel(path string) (string, error) {
	rel, err := filepath.Rel(c.serverRoot, path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", auth.Coded("PATH_ESCAPE", "%s is outside %s", path, c.serverRoot)
	}
	return rel, nil
}

// copyTree copies rel's regular files, never following links and skipping the
// server's runtime session lock.
func (c *captureWriter) copyTree(rel string) error {
	src := filepath.Join(c.serverRoot, rel)
	if _, err := os.Stat(src); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		// The copy of a big server takes minutes: honor the caller's
		// cancellation between entries.
		if err := c.ctx.Err(); err != nil {
			return err
		}
		// A link or reparse point (symlink, Windows junction, special file) is
		// never traversed nor copied, and a restore swaps the whole tree: it
		// would destroy content that was never captured. Fail closed instead.
		if d.Type()&(fs.ModeSymlink|fs.ModeIrregular) != 0 {
			return auth.Coded("INVALID_REQUEST", "capture refused: %s is a link or reparse point; its content cannot be captured", path)
		}
		if d.IsDir() {
			return nil
		}
		if d.Name() == "session.lock" {
			return nil
		}
		return c.copyOne(path)
	})
}

func (c *captureWriter) copyTreeIfExists(rel string) error {
	if _, err := os.Stat(filepath.Join(c.serverRoot, rel)); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return c.copyTree(rel)
}

func (c *captureWriter) copyFileIfExists(rel string) error {
	if _, err := os.Stat(filepath.Join(c.serverRoot, rel)); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return c.copyOne(filepath.Join(c.serverRoot, rel))
}

func (c *captureWriter) copyOne(src string) error {
	rel, err := c.rel(src)
	if err != nil {
		return err
	}
	// server.jar and plugin jars are content-addressed (recorded in Jars,
	// restored from the cache): never copied as regular files.
	relSlash := filepath.ToSlash(rel)
	if relSlash == "server.jar" || (strings.HasPrefix(relSlash, "plugins/") && strings.HasSuffix(relSlash, ".jar")) {
		return nil
	}
	dst := filepath.Join(c.staging, rel)
	if copyFileHook != nil {
		if err := copyFileHook(src, dst); err != nil {
			return err
		}
	}
	if _, err := copyAndVerify(src, dst); err != nil {
		return err
	}
	return nil
}

// copyAndVerify copies src to dst and re-reads dst to prove the bytes match.
func copyAndVerify(src, dst string) (FileRecord, error) {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return FileRecord{}, err
	}
	in, err := os.Open(src)
	if err != nil {
		return FileRecord{}, err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return FileRecord{}, err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(out, h), in)
	if err != nil {
		out.Close()
		return FileRecord{}, err
	}
	// Fsync the file before it is named in a READY baseline: without it, a
	// power loss can register a manifest pointing at truncated data (#56).
	if err := out.Sync(); err != nil {
		out.Close()
		return FileRecord{}, err
	}
	if err := out.Close(); err != nil {
		return FileRecord{}, err
	}
	want := hex.EncodeToString(h.Sum(nil))
	got, err := hashFile(dst)
	if err != nil {
		return FileRecord{}, err
	}
	if got != want {
		return FileRecord{}, fmt.Errorf("capture hash mismatch: %s copied as %s, source is %s", src, got, want)
	}
	return FileRecord{Size: n, SHA256: want}, nil
}

// syncTree flushes every directory entry under root before a rename/commit so
// a power loss cannot leave a READY baseline pointing at half-registered data
// (#56). Windows has no flushable directory handles; file Sync in
// copyAndVerify covers file contents there.
func syncTree(root string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			return nil
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		syncErr := f.Sync()
		closeErr := f.Close()
		if syncErr != nil {
			return syncErr
		}
		return closeErr
	})
}

func hashFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// hashTree describes every regular file under root, sorted by path.
func hashTree(root string) ([]FileRecord, error) {
	var out []FileRecord
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if filepath.ToSlash(rel) == "manifest.json" {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		sum, err := hashFile(path)
		if err != nil {
			return err
		}
		out = append(out, FileRecord{Path: filepath.ToSlash(rel), Size: fi.Size(), SHA256: sum})
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

// recordJars hashes the jars that are recorded instead of copied: server.jar
// and the plugin jars directly under plugins/.
func recordJars(serverRoot string) ([]FileRecord, error) {
	var rels []string
	if _, err := os.Stat(filepath.Join(serverRoot, "server.jar")); err == nil {
		rels = append(rels, "server.jar")
	}
	entries, err := os.ReadDir(filepath.Join(serverRoot, "plugins"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(strings.ToLower(e.Name()), ".jar") {
			continue
		}
		rels = append(rels, filepath.ToSlash(filepath.Join("plugins", e.Name())))
	}
	out := make([]FileRecord, 0, len(rels))
	for _, rel := range rels {
		path := filepath.Join(serverRoot, filepath.FromSlash(rel))
		fi, err := os.Stat(path)
		if err != nil {
			return nil, err
		}
		sum, err := hashFile(path)
		if err != nil {
			return nil, err
		}
		out = append(out, FileRecord{Path: rel, Size: fi.Size(), SHA256: sum})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

// ---------------------------------------------------------------------------
// cacheArtifactJars copies the recorded jars into the content-addressed cache
// as bare <sha256> entries (restore resolves them there); existing entries are
// re-hashed before reuse so a corrupt cache cannot pass restore.
func cacheArtifactJars(cacheDir, serverRoot string, jars []FileRecord) error {
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		return err
	}
	for _, j := range jars {
		src := filepath.Join(serverRoot, filepath.FromSlash(j.Path))
		dst := filepath.Join(cacheDir, j.SHA256)
		if sum, err := hashFile(dst); err == nil && sum == j.SHA256 {
			continue
		}
		tmp := dst + ".tmp-" + fmt.Sprintf("%d-%d", os.Getpid(), time.Now().UnixNano())
		in, err := os.Open(src)
		if err != nil {
			return err
		}
		out, err := os.Create(tmp)
		if err != nil {
			in.Close()
			return err
		}
		if _, err := io.Copy(out, in); err != nil {
			in.Close()
			out.Close()
			os.Remove(tmp)
			return err
		}
		if err := in.Close(); err != nil {
			out.Close()
			os.Remove(tmp)
			return err
		}
		if err := out.Close(); err != nil {
			os.Remove(tmp)
			return err
		}
		if sum, err := hashFile(tmp); err != nil || sum != j.SHA256 {
			os.Remove(tmp)
			if err != nil {
				return err
			}
			return fmt.Errorf("copied jar %s hash mismatch", j.Path)
		}
		if err := os.Rename(tmp, dst); err != nil {
			os.Remove(tmp)
			return err
		}
	}
	return nil
}

// Server layout resolution

// readProperties parses key=value lines; malformed lines are ignored.
func readProperties(path string) (map[string]string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	props := map[string]string{}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "!") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		props[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}
	return props, nil
}

// resolveWorldDirs resolves the world + dimension dirs from level-name. Only
// directories that exist inside serverRoot are included.
func resolveWorldDirs(serverRoot string) ([]string, error) {
	level := "world"
	props, err := readProperties(filepath.Join(serverRoot, "server.properties"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		// Never silently capture level-name=world when server.properties is
		// unreadable: the next restore could wipe the real world (#61).
		return nil, err
	}
	if v := props["level-name"]; v != "" {
		level = v
	}
	if level == "." || level == ".." || strings.ContainsAny(level, `/\:`) {
		return nil, auth.Coded("PATH_ESCAPE", "level-name %q is not a directory name", level)
	}
	var out []string
	for _, name := range []string{level, level + "_nether", level + "_the_end"} {
		dir := filepath.Join(serverRoot, name)
		if fi, err := os.Stat(dir); err == nil && fi.IsDir() {
			out = append(out, dir)
		}
	}
	return out, nil
}

// pluginDataDirs are the data directories under plugins/ (jars stay at the top
// level and are recorded, not copied).
func pluginDataDirs(serverRoot string) ([]string, error) {
	dir := filepath.Join(serverRoot, "plugins")
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() && e.Type()&fs.ModeSymlink == 0 {
			out = append(out, filepath.Join(dir, e.Name()))
		}
	}
	return out, nil
}

func relAll(root string, paths []string) []string {
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		if rel, err := filepath.Rel(root, p); err == nil {
			out = append(out, filepath.ToSlash(rel))
		}
	}
	return out
}

func joinAll(root string, rels []string) []string {
	out := make([]string, 0, len(rels))
	for _, rel := range rels {
		out = append(out, filepath.Join(root, filepath.FromSlash(rel)))
	}
	return out
}

// configSubset is the config snapshot: server.properties, ops.json and the
// config/ tree.
func configSubset(files []FileRecord) []FileRecord {
	var out []FileRecord
	for _, f := range files {
		if f.Path == "server.properties" || f.Path == "ops.json" || strings.HasPrefix(f.Path, "config/") {
			out = append(out, f)
		}
	}
	return out
}

// worldRef digests the included world files into the snapshot's world ref.
func worldRef(id string, files []FileRecord, worldDirs []string) *WorldRef {
	if len(worldDirs) == 0 {
		return nil
	}
	h := sha256.New()
	var size int64
	for _, f := range files {
		under := false
		for _, w := range worldDirs {
			if f.Path == w || strings.HasPrefix(f.Path, w+"/") {
				under = true
				break
			}
		}
		if !under {
			continue
		}
		fmt.Fprintf(h, "%s:%s\n", f.Path, f.SHA256)
		size += f.Size
	}
	return &WorldRef{SnapshotID: id, Size: size, SHA256: hex.EncodeToString(h.Sum(nil))}
}
