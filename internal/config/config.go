// Package config loads, validates and atomically rewrites config.toml, the
// daemon's SOLE settings source (there is no settings table in SQLite).
package config

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/BurntSushi/toml"
)

// Config mirrors the §17 settings table. Field order is the on-disk order.
// The json tags are the settings API's wire vocabulary (GET/PATCH /settings):
// they mirror the toml keys so one name identifies a setting everywhere.
type Config struct {
	DataRoot               string `toml:"data_root" json:"data_root"`
	DaemonPort             int    `toml:"daemon_port" json:"daemon_port"`
	MaxConcurrentInstances int    `toml:"max_concurrent_instances" json:"max_concurrent_instances"`
	MaxConcurrentBuilds    int    `toml:"max_concurrent_builds" json:"max_concurrent_builds"`
	PortPoolSize           int    `toml:"port_pool_size" json:"port_pool_size"` // TOTAL slots incl. slot 0 (7 ephemeral by default)
	DiskBudgetGB           int    `toml:"disk_budget_gb" json:"disk_budget_gb"`
	TempTTLHours           int    `toml:"temp_ttl_hours" json:"temp_ttl_hours"`
	IdleTimeoutMinutes     int    `toml:"idle_timeout_minutes" json:"idle_timeout_minutes"`
	DefaultHeapMB          int    `toml:"default_heap_mb" json:"default_heap_mb"`
	MinHeapMB              int    `toml:"min_heap_mb" json:"min_heap_mb"`
	RetentionMaxBaselines  int    `toml:"retention_max_baselines" json:"retention_max_baselines"`
	// RetentionMaxProjectBuilds keeps the latest N build records per project;
	// 0 disables pruning.
	RetentionMaxProjectBuilds int      `toml:"retention_max_project_builds" json:"retention_max_project_builds"`
	// AllowedPlayerIdentities is the baseline-capture identity filter. It does
	// not grant operator rights by itself: OpsIdentities does (and defaults to
	// this list when unset for compatibility).
	AllowedPlayerIdentities []string `toml:"allowed_player_identities" json:"allowed_player_identities"`
	// OpsIdentities are level-4 operators written into each new instance's
	// ops.json. An empty list (with OpsIdentities explicitly []) grants no ops.
	OpsIdentities []string `toml:"ops_identities" json:"ops_identities"`
	// WhitelistEnabled turns on white-list in server.properties and generates
	// whitelist.json from WhitelistIdentities (defaulting to the allowed
	// identities when enabled and no explicit list is given).
	WhitelistEnabled    bool     `toml:"whitelist_enabled" json:"whitelist_enabled"`
	WhitelistIdentities []string `toml:"whitelist_identities" json:"whitelist_identities"`
	ApprovedRoots       []string `toml:"approved_roots" json:"approved_roots"`
	ProjectRegistry           []string `toml:"project_registry" json:"project_registry"`
	// ProjectOverrides customizes individual project_registry entries, keyed
	// by directory: task ("clean build" for stale-output projects), jar_glob
	// and timeout_minutes override the registry defaults
	// (build / build/libs/*.jar / 10m).
	ProjectOverrides      map[string]ProjectOverride `toml:"project_overrides" json:"project_overrides"`
	FillPaperBaseURL      string                     `toml:"fill_paper_base_url" json:"fill_paper_base_url"`
	FillLeafBaseURL       string                     `toml:"fill_leaf_base_url" json:"fill_leaf_base_url"`
	UserAgentContact      string                     `toml:"user_agent_contact" json:"user_agent_contact"`
	JavaSearchPaths       []string                   `toml:"java_search_paths" json:"java_search_paths"`
	DBBackupIntervalHours int                        `toml:"db_backup_interval_hours" json:"db_backup_interval_hours"`
	DBBackupRetention     int                        `toml:"db_backup_retention" json:"db_backup_retention"`
	// EventRetention bounds the events/activity table (cursor replay window).
	EventRetention int `toml:"event_retention" json:"event_retention"`

	// SessionLeaseMinutes is an agent session's lease; activity renews it
	// (default 10).
	SessionLeaseMinutes int `toml:"session_lease_minutes" json:"session_lease_minutes"`
	// AgentCredentialTTLDays expires minted agent credentials after N days;
	// 0 means they never expire.
	AgentCredentialTTLDays int `toml:"agent_credential_ttl_days" json:"agent_credential_ttl_days"`
	// NonHeapAllowanceMB is the per-instance non-heap RAM allowance and
	// DaemonReserveMB is RAM kept for the daemon itself (§10.4).
	NonHeapAllowanceMB int `toml:"non_heap_allowance_mb" json:"non_heap_allowance_mb"`
	DaemonReserveMB    int `toml:"daemon_reserve_mb" json:"daemon_reserve_mb"`
	// RAMWarnPercent / RAMBlockPercent are the budget thresholds reported by
	// diagnostics (70 / 85).
	RAMWarnPercent  int `toml:"ram_warn_percent" json:"ram_warn_percent"`
	RAMBlockPercent int `toml:"ram_block_percent" json:"ram_block_percent"`
	// ServerStopTimeoutSeconds bounds a graceful server stop before the job
	// is terminated (default 120).
	ServerStopTimeoutSeconds int `toml:"server_stop_timeout_seconds" json:"server_stop_timeout_seconds"`

	// CleanupPlayerRecheckSeconds is the re-check interval while a destroy is
	// deferred by online players (default 30).
	CleanupPlayerRecheckSeconds int `toml:"cleanup_player_recheck_seconds" json:"cleanup_player_recheck_seconds"`
	// IdlePlayerPollSeconds is the console `list` cadence while idle is
	// evaluated (default 60).
	IdlePlayerPollSeconds int `toml:"idle_player_poll_seconds" json:"idle_player_poll_seconds"`
	// StartupTimeoutSeconds bounds STARTING until readiness decides or fails
	// (default 180).
	StartupTimeoutSeconds int `toml:"startup_timeout_seconds" json:"startup_timeout_seconds"`
	// StabilizationSeconds is how long boot/plugin evidence must stay
	// consistent after Done ( before READY (default 10).
	StabilizationSeconds int `toml:"stabilization_seconds" json:"stabilization_seconds"`

	// DaemonExe overrides where the desktop app finds mctest.exe (empty = app
	// directory, then PATH). The daemon ignores it; the zero value is the
	// default, so Default() does not set it.
	DaemonExe string `toml:"daemon_exe" json:"daemon_exe"`
}

// ProjectOverride is one project registry entry's build customization.
type ProjectOverride struct {
	Task           string `toml:"task" json:"task"`
	JarGlob        string `toml:"jar_glob" json:"jar_glob"`
	TimeoutMinutes int    `toml:"timeout_minutes" json:"timeout_minutes"`
}

// Default returns the §17 defaults.
func Default() Config {
	return Config{
		DataRoot:                  "",
		DaemonPort:                24817,
		MaxConcurrentInstances:    3,
		MaxConcurrentBuilds:       1,
		PortPoolSize:              8,
		DiskBudgetGB:              20,
		TempTTLHours:              8,
		IdleTimeoutMinutes:        30,
		DefaultHeapMB:             1024,
		MinHeapMB:                 512,
		RetentionMaxBaselines:     12,
		RetentionMaxProjectBuilds: 20,
		AllowedPlayerIdentities:   []string{"AgentView", "qcart"},
		ApprovedRoots:             []string{`C:\Projects`},
		ProjectRegistry:           []string{`C:\Projects\pvp-core`, `C:\Projects\login-core`, `C:\Projects\battlegrounds-core`},
		FillPaperBaseURL:          "https://fill.papermc.io/v3",
		FillLeafBaseURL:           "https://dl.leafmc.one/v3",
		UserAgentContact:          "",
		JavaSearchPaths:           []string{`C:\Tools\Java`},
		DBBackupIntervalHours:     6,
		DBBackupRetention:         10,
		EventRetention:            1000,

		SessionLeaseMinutes:      10,
		AgentCredentialTTLDays:   0,
		NonHeapAllowanceMB:       512,
		DaemonReserveMB:          256,
		RAMWarnPercent:           70,
		RAMBlockPercent:          85,
		ServerStopTimeoutSeconds: 120,

		CleanupPlayerRecheckSeconds: 30,
		IdlePlayerPollSeconds:       60,
		StartupTimeoutSeconds:       180,
		StabilizationSeconds:        10,
	}
}

// DataRoot resolves the data root shared by the CLI and the desktop app: an
// explicit flag value, then MCTEST_DATA_ROOT, then %LOCALAPPDATA%\mctest.
func DataRoot(flagValue string) (string, error) {
	if flagValue != "" {
		return flagValue, nil
	}
	if v := os.Getenv("MCTEST_DATA_ROOT"); v != "" {
		return v, nil
	}
	if v := os.Getenv("LOCALAPPDATA"); v != "" {
		return filepath.Join(v, "mctest"), nil
	}
	return "", fmt.Errorf("cannot determine the data root: pass --data-root or set MCTEST_DATA_ROOT")
}

// Validate rejects values the daemon cannot run with.
func (c Config) Validate() error {
	if c.DaemonPort < 1 || c.DaemonPort > 65535 {
		return fmt.Errorf("daemon_port %d out of range", c.DaemonPort)
	}
	if c.MaxConcurrentInstances < 1 {
		return fmt.Errorf("max_concurrent_instances must be >= 1")
	}
	if c.MaxConcurrentBuilds < 1 {
		// The build semaphore silently clamps a smaller value to one, which
		// hides a bad setting: reject it instead.
		return fmt.Errorf("max_concurrent_builds must be >= 1")
	}
	if c.PortPoolSize < 1 || c.PortPoolSize > 9 {
		// 25566 + size - 1 must stay below the Paper WS base 25575.
		return fmt.Errorf("port_pool_size must be 1..9 (total slots incl. slot 0), got %d", c.PortPoolSize)
	}
	if c.DiskBudgetGB < 1 {
		return fmt.Errorf("disk_budget_gb must be >= 1")
	}
	if c.MinHeapMB < 512 {
		return fmt.Errorf("min_heap_mb must be >= 512 (2 GB heaps OOM'd historically; do not go below 512)")
	}
	if c.DefaultHeapMB < c.MinHeapMB {
		return fmt.Errorf("default_heap_mb (%d) below min_heap_mb (%d)", c.DefaultHeapMB, c.MinHeapMB)
	}
	if c.DBBackupRetention < 1 {
		return fmt.Errorf("db_backup_retention must be >= 1")
	}
	if c.EventRetention < 1 {
		return fmt.Errorf("event_retention must be >= 1")
	}
	if c.RetentionMaxProjectBuilds < 0 {
		return fmt.Errorf("retention_max_project_builds must be >= 0 (0 disables pruning)")
	}
	if c.SessionLeaseMinutes < 1 {
		return fmt.Errorf("session_lease_minutes must be >= 1")
	}
	if c.AgentCredentialTTLDays < 0 {
		return fmt.Errorf("agent_credential_ttl_days must be >= 0")
	}
	if c.NonHeapAllowanceMB < 0 || c.DaemonReserveMB < 0 {
		return fmt.Errorf("non_heap_allowance_mb and daemon_reserve_mb must be >= 0")
	}
	if c.RAMWarnPercent < 0 || c.RAMWarnPercent > 100 || c.RAMBlockPercent < c.RAMWarnPercent || c.RAMBlockPercent > 100 {
		return fmt.Errorf("ram_warn_percent/ram_block_percent must satisfy 0 <= warn <= block <= 100")
	}
	if c.ServerStopTimeoutSeconds < 1 {
		return fmt.Errorf("server_stop_timeout_seconds must be >= 1")
	}
	if c.CleanupPlayerRecheckSeconds < 1 {
		return fmt.Errorf("cleanup_player_recheck_seconds must be >= 1")
	}
	if c.IdlePlayerPollSeconds < 1 {
		return fmt.Errorf("idle_player_poll_seconds must be >= 1")
	}
	if c.StartupTimeoutSeconds < 1 {
		return fmt.Errorf("startup_timeout_seconds must be >= 1")
	}
	if c.StabilizationSeconds < 0 {
		return fmt.Errorf("stabilization_seconds must be >= 0")
	}
	// Directory lists (project registry, approved roots): absolute, existing,
	// unique directories. An empty or relative entry would resolve against the
	// daemon cwd, and a missing one silently builds or reads nothing.
	checkDirs := func(dirs []string, what string) error {
		seen := map[string]bool{}
		for _, dir := range dirs {
			if dir == "" {
				return fmt.Errorf("%s contains an empty directory", what)
			}
			if !filepath.IsAbs(dir) {
				return fmt.Errorf("%s entry %q must be absolute", what, dir)
			}
			clean := filepath.Clean(dir)
			if seen[clean] {
				return fmt.Errorf("%s duplicates %q", what, clean)
			}
			seen[clean] = true
			fi, err := os.Stat(clean)
			if err != nil {
				return fmt.Errorf("%s entry %q: %w", what, clean, err)
			}
			if !fi.IsDir() {
				return fmt.Errorf("%s entry %q is not a directory", what, clean)
			}
		}
		return nil
	}
	if err := checkDirs(c.ProjectRegistry, "project_registry"); err != nil {
		return err
	}
	// A project's id is its directory base name and lookup matches it
	// case-insensitively, so two paths sharing a base name would silently
	// resolve to the first one: building or deploying the wrong project.
	seenIDs := map[string]string{}
	for _, dir := range c.ProjectRegistry {
		clean := filepath.Clean(dir)
		id := filepath.Base(clean)
		for prevID, prev := range seenIDs {
			if strings.EqualFold(prevID, id) {
				return fmt.Errorf("project_registry entries %q and %q share the project id %q", prev, clean, id)
			}
		}
		seenIDs[id] = clean
	}
	if err := checkDirs(c.ApprovedRoots, "approved_roots"); err != nil {
		return err
	}
	overrideSeen := map[string]bool{}
	for dir := range c.ProjectOverrides {
		if dir == "" || !filepath.IsAbs(dir) {
			return fmt.Errorf("project_overrides key %q must be a non-empty absolute path", dir)
		}
		clean := filepath.Clean(dir)
		if overrideSeen[clean] {
			return fmt.Errorf("project_overrides duplicates %q", clean)
		}
		overrideSeen[clean] = true
	}
	return nil
}

// Load reads config.toml, merging over defaults. A missing file yields the
// defaults (the daemon writes it on first run). Unknown keys are rejected.
func Load(path string) (Config, error) {
	c := Default()
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return c, nil
	}
	if err != nil {
		return Config{}, err
	}
	md, err := toml.Decode(string(data), &c)
	if err != nil {
		return Config{}, fmt.Errorf("config %s: %w", path, err)
	}
	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		keys := make([]string, len(undecoded))
		for i, k := range undecoded {
			keys[i] = k.String()
		}
		return Config{}, fmt.Errorf("config %s: unknown keys: %s", path, strings.Join(keys, ", "))
	}
	if err := c.Validate(); err != nil {
		return Config{}, fmt.Errorf("config %s: %w", path, err)
	}
	return c, nil
}

// Save validates, then writes atomically: temp file in the same directory,
// fsync, rename.
func Save(path string, c Config) error {
	if err := c.Validate(); err != nil {
		return err
	}
	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(c); err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".config-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() { tmp.Close(); os.Remove(tmpName) }
	if _, err := tmp.Write(buf.Bytes()); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	return os.Rename(tmpName, path)
}

// Patch read-modify-writes config.toml under an exclusive file lock, so
// concurrent writers never lose an update and readers never see a torn file.
func Patch(path string, mutate func(*Config) error) error {
	unlock, err := lockFile(path + ".lock")
	if err != nil {
		return err
	}
	defer unlock()

	c, err := Load(path)
	if err != nil {
		return err
	}
	if err := mutate(&c); err != nil {
		return err
	}
	return Save(path, c)
}
