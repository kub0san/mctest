package instance

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"mctest/internal/daemon/auth"
	"mctest/internal/fsutil"
)

// ResetConfig holds the reset's heavy seams and safety settings.
type ResetConfig struct {
	// JobPIDs lists the processes still alive in the instance's job object.
	// Nil consults the tracked process handle: empty when none is tracked.
	JobPIDs func(instanceID string) ([]uint32, error)
	// PortFree is the advisory bind test for one port. Nil means BindTest.
	PortFree func(port int) error
	// SafetySnapshot captures and verifies a snapshot of the stopped instance
	// before anything is deleted. It is mandatory: nil refuses every reset,
	// because a reset without a verified snapshot is not allowed.
	SafetySnapshot func(ctx context.Context, instanceID, kind string) error
}

// Reset performs destructive instance resets (§14) behind a complete preflight
// and a mandatory pre-reset safety snapshot.
type Reset struct {
	lc  *Lifecycle
	cfg ResetConfig
}

// NewReset builds a reset over the lifecycle and its seams.
func NewReset(lc *Lifecycle, cfg ResetConfig) *Reset { return &Reset{lc: lc, cfg: cfg} }

// jobPIDs is the fail-closed process check: any process still in the job
// refuses the reset, even if the persisted state says STOPPED. The caller
// holds lc.mu (planReset), so the tracked handle is read directly.
func (r *Reset) jobPIDs(instanceID string) ([]uint32, error) {
	if r.cfg.JobPIDs != nil {
		return r.cfg.JobPIDs(instanceID)
	}
	p, ok := r.lc.procs[instanceID]
	if !ok {
		return nil, nil
	}
	if jp, ok := p.(interface{ JobPIDs() ([]uint32, error) }); ok {
		return jp.JobPIDs()
	}
	return []uint32{p.PID()}, nil
}

// checkPorts bind-tests all three ports of the instance slot; the first
// occupied port refuses with its exact number.
func (r *Reset) checkPorts(slot Slot) error {
	if slot.Game == 0 {
		return auth.Coded("INVALID_STATE", "instance %s has no port reservation", slot.InstanceID)
	}
	free := r.cfg.PortFree
	if free == nil {
		free = BindTest
	}
	for _, pp := range []struct {
		port int
		role string
	}{{slot.Game, "game"}, {slot.DevMCP, "DeveloperMCP"}, {slot.PaperWS, "PaperWS"}} {
		if pp.port == 0 {
			continue
		}
		if err := free(pp.port); err != nil {
			return auth.Coded("PORT_UNAVAILABLE", "%s port %d is not free: %v", pp.role, pp.port, err)
		}
	}
	return nil
}

// WorldReset deletes the instance's world and dimension dirs plus logs, and
// optionally the plugin data dirs the caller confirmed. Preflight: the
// instance is STOPPED, its job holds no process, all three ports are free,
// every path is validated inside the server root, and a safety snapshot has
// been captured and verified. Any failure before that boundary deletes
// nothing; a deletion failure is reported with what was deleted and what
// remains. plugins/, config/, server.properties and ops.json are kept.
func (r *Reset) WorldReset(ctx context.Context, instanceID string, clearPluginData bool, confirmPaths []string) error {
	inst, targets, done, err := r.planReset(ctx, instanceID, clearPluginData, confirmPaths)
	if err != nil {
		return err
	}
	defer done()

	// The safety snapshot is the boundary: everything above only reads, and a
	// failure here leaves the server complete.
	if r.cfg.SafetySnapshot == nil {
		return auth.Coded("INVALID_STATE", "reset requires a safety snapshot, but none is configured")
	}
	if err := r.cfg.SafetySnapshot(ctx, instanceID, "pre-reset"); err != nil {
		return fmt.Errorf("pre-reset safety snapshot failed, nothing deleted: %w", err)
	}

	// Re-check after the snapshot: the copy takes a while, and a state change
	// from outside this daemon must abort before any deletion. The instance is
	// claimed for the whole reset, so no in-daemon start can slip in.
	cur, err := loadInstance(ctx, r.lc.db, instanceID)
	if err != nil {
		return err
	}
	if cur.State != STOPPED {
		return auth.Coded("INVALID_STATE", "instance %s became %s during reset; nothing deleted", instanceID, cur.State)
	}

	return deleteTrees(inst.ServerDir(), targets)
}

// planReset runs the preflight under the lifecycle lock, then claims the
// instance for the long snapshot/delete phase. The returned done releases the
// claim and must be called when the reset ends. The daemon-wide lock is not
// held during that phase, so operations on other instances keep moving (#167).
func (r *Reset) planReset(ctx context.Context, instanceID string, clearPluginData bool, confirmPaths []string) (Instance, []string, func(), error) {
	l := r.lc
	l.mu.Lock()
	defer l.mu.Unlock()

	inst, _, err := l.authorizeInstance(ctx, instanceID)
	if err != nil {
		return Instance{}, nil, nil, err
	}
	if inst.State != STOPPED {
		return Instance{}, nil, nil, auth.Coded("INVALID_STATE", "instance %s is %s, reset requires STOPPED", instanceID, inst.State)
	}
	if l.resetting[inst.ID] {
		return Instance{}, nil, nil, auth.Coded("INVALID_STATE", "instance %s is already being reset", instanceID)
	}
	pids, err := r.jobPIDs(instanceID)
	if err != nil {
		return Instance{}, nil, nil, err
	}
	if len(pids) > 0 {
		return Instance{}, nil, nil, auth.Coded("SERVER_RUNNING", "instance %s still holds processes %v; stop the server first", instanceID, pids)
	}
	if err := r.checkPorts(inst.Slot); err != nil {
		return Instance{}, nil, nil, err
	}
	serverDir := inst.ServerDir()
	if fi, err := os.Stat(serverDir); err != nil {
		return Instance{}, nil, nil, err
	} else if !fi.IsDir() {
		return Instance{}, nil, nil, auth.Coded("INVALID_STATE", "%s is not a directory", serverDir)
	}

	worlds, err := r.PlanWorldDirs(serverDir, "")
	if err != nil {
		return Instance{}, nil, nil, err
	}

	var pluginDirs []string
	if clearPluginData {
		pluginDirs, err = pluginDataDirs(serverDir)
		if err != nil {
			return Instance{}, nil, nil, err
		}
		if err := matchConfirmedPluginDirs(pluginDirs, confirmPaths); err != nil {
			return Instance{}, nil, nil, err
		}
	}

	targets := append([]string{}, worlds...)
	targets = append(targets, pluginDirs...)
	targets = append(targets, filepath.Join(serverDir, "logs"))
	// EVERY target, not only the worlds, is containment-checked before the
	// snapshot: a logs or plugin-data junction escaping the server root must
	// refuse the reset while nothing has been deleted yet.
	targets, err = containTargets(serverDir, targets)
	if err != nil {
		return Instance{}, nil, nil, err
	}

	// Claim before releasing the lock: the snapshot and deletion below run
	// outside mu, and Start/Restart/Destroy must not touch this instance.
	l.resetting[inst.ID] = true
	done := func() {
		l.mu.Lock()
		delete(l.resetting, inst.ID)
		l.mu.Unlock()
	}
	return inst, targets, done, nil
}

// PlanWorldDirs resolves every world directory a world-reset must delete.
// Discovery rules (§14, §17):
//   - level: the levelName argument, else `level-name` from server.properties,
//     else "world"; its dimension dirs <level>, <level>_nether and
//     <level>_the_end are candidates.
//   - bukkit.yml: every world name under the top-level `worlds:` key.
//   - the world container: bukkit.yml `settings.world-container` is the base
//     world names resolve against (default: the server root). The container
//     directory itself is also a candidate when it is a distinct directory
//     inside the server root; a container equal to the server root is not a
//     deletion target.
//
// There is no `world*` glob: only these named candidates are considered.
// Every candidate (existing or not) is canonicalized and must be strictly
// inside serverDir; one escaping candidate aborts the whole plan so a reset
// can never delete a partial set. Only existing directories are returned.
func (r *Reset) PlanWorldDirs(serverDir, levelName string) ([]string, error) {
	root, err := fsutil.CanonicalPath(serverDir)
	if err != nil {
		return nil, fmt.Errorf("PATH_ESCAPE: cannot resolve server root %q: %w", serverDir, err)
	}
	if levelName == "" {
		props, err := serverProperties(filepath.Join(serverDir, "server.properties"))
		if err != nil {
			return nil, err
		}
		levelName = props["level-name"]
	}
	if levelName == "" {
		levelName = "world"
	}
	bukkitWorlds, container, err := readBukkitWorlds(filepath.Join(serverDir, "bukkit.yml"))
	if err != nil {
		return nil, err
	}

	base := root
	if container != "" {
		if filepath.IsAbs(container) {
			base = filepath.Clean(container)
		} else {
			base = filepath.Join(root, container)
		}
	}

	names := []string{levelName, levelName + "_nether", levelName + "_the_end"}
	names = append(names, bukkitWorlds...)

	seen := map[string]bool{}
	var out []string
	add := func(candidate string) error {
		canon, err := fsutil.CanonicalPath(candidate)
		if err != nil {
			return fmt.Errorf("PATH_ESCAPE: cannot resolve %q: %w", candidate, err)
		}
		if err := fsutil.CheckContained(root, canon); err != nil {
			// One escaping candidate aborts the whole plan.
			return auth.Coded("PATH_ESCAPE", "%v", err)
		}
		key := strings.ToLower(canon)
		if seen[key] {
			return nil
		}
		seen[key] = true
		if fi, err := os.Stat(canon); err == nil && fi.IsDir() {
			out = append(out, canon)
		}
		return nil
	}
	for _, name := range names {
		if err := add(filepath.Join(base, name)); err != nil {
			return nil, err
		}
	}
	if container != "" {
		canon, err := fsutil.CanonicalPath(base)
		if err != nil {
			return nil, fmt.Errorf("PATH_ESCAPE: cannot resolve %q: %w", base, err)
		}
		if !strings.EqualFold(canon, root) {
			if err := add(base); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

// serverProperties parses key=value lines; malformed lines are ignored and a
// missing file is an empty map.
func serverProperties(path string) (map[string]string, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]string{}, nil
	}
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

// readBukkitWorlds extracts the world names under the top-level `worlds:` key
// and `settings.world-container` from bukkit.yml with a minimal indentation
// parser (the project has no YAML dependency and needs only these two).
func readBukkitWorlds(path string) (worlds []string, container string, err error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	section := ""
	worldsIndent := -1
	for _, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimRight(raw, " \r")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		indent := len(line) - len(strings.TrimLeft(line, " "))
		key, val, ok := strings.Cut(trimmed, ":")
		if !ok {
			continue
		}
		key = strings.Trim(strings.TrimSpace(key), `"'`)
		val = strings.TrimSpace(val)
		if i := strings.Index(val, " #"); i >= 0 {
			val = strings.TrimSpace(val[:i])
		}
		val = strings.Trim(val, `"'`)
		if indent == 0 {
			section = key
			worldsIndent = -1
			continue
		}
		switch section {
		case "worlds":
			if worldsIndent == -1 {
				worldsIndent = indent
			}
			if indent == worldsIndent {
				worlds = append(worlds, key)
			}
		case "settings":
			if key == "world-container" {
				container = val
			}
		}
	}
	return worlds, container, nil
}

// pluginDataDirs are the per-plugin data directories under plugins/. Jars and
// links at the top level are not plugin data.
func pluginDataDirs(serverDir string) ([]string, error) {
	dir := filepath.Join(serverDir, "plugins")
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() && e.Type()&os.ModeSymlink == 0 {
			out = append(out, filepath.Join(dir, e.Name()))
		}
	}
	return out, nil
}

// matchConfirmedPluginDirs requires the confirmation to name exactly the
// computed dirs (order-insensitive); a mismatch refuses and lists both sets.
func matchConfirmedPluginDirs(computed, confirmed []string) error {
	computedC, err := canonicalPaths(computed)
	if err != nil {
		return err
	}
	confirmedC, err := canonicalPaths(confirmed)
	if err != nil {
		return err
	}
	if samePathSet(computedC, confirmedC) {
		return nil
	}
	return auth.Coded("INVALID_REQUEST",
		"clear_plugin_data confirmation does not match: plugin data dirs are %v, confirmed %v",
		computedC, confirmedC)
}

func canonicalPaths(paths []string) ([]string, error) {
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		c, err := fsutil.CanonicalPath(p)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	sort.Strings(out)
	return out, nil
}

// samePathSet compares two path lists as an order-insensitive multiset,
// case-insensitively like the rest of the path handling (Windows semantics).
func samePathSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	la := make([]string, len(a))
	lb := make([]string, len(b))
	for i := range a {
		la[i] = strings.ToLower(a[i])
	}
	for i := range b {
		lb[i] = strings.ToLower(b[i])
	}
	sort.Strings(la)
	sort.Strings(lb)
	return slices.Equal(la, lb)
}

// containTargets canonicalizes every deletion target and requires it to be
// strictly inside serverDir. It applies the same rule SafeDeleteTree enforces
// to ALL targets before the snapshot, so a refusal can never leave a partial
// delete behind. Duplicates (e.g. a world also listed in bukkit.yml) collapse.
func containTargets(serverDir string, targets []string) ([]string, error) {
	root, err := fsutil.CanonicalPath(serverDir)
	if err != nil {
		return nil, fmt.Errorf("PATH_ESCAPE: cannot resolve server root %q: %w", serverDir, err)
	}
	out := make([]string, 0, len(targets))
	seen := map[string]bool{}
	for _, target := range targets {
		canon, err := fsutil.CanonicalPath(target)
		if err != nil {
			return nil, fmt.Errorf("PATH_ESCAPE: cannot resolve %q: %w", target, err)
		}
		if err := fsutil.CheckContained(root, canon); err != nil {
			return nil, auth.Coded("PATH_ESCAPE", "%v", err)
		}
		key := strings.ToLower(canon)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, canon)
	}
	return out, nil
}

// deleteTrees deletes every target through SafeDeleteTree and aggregates the
// outcome: a partial failure reports exactly what was deleted and what remains,
// never a silent success.
func deleteTrees(root string, targets []string) error {
	var deleted, remaining []string
	var firstErr error
	for _, target := range targets {
		err := fsutil.SafeDeleteTree(root, target)
		if err == nil {
			deleted = append(deleted, target)
			continue
		}
		var pe *fsutil.PartialDeleteError
		if errors.As(err, &pe) {
			deleted = append(deleted, pe.Deleted...)
			remaining = append(remaining, pe.Remaining...)
		} else {
			remaining = append(remaining, target)
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	if firstErr != nil {
		return &fsutil.PartialDeleteError{Deleted: deleted, Remaining: remaining, Err: firstErr}
	}
	return nil
}
