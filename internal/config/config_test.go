package config

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestConfigDefaults(t *testing.T) {
	c := Default()
	if c.DaemonPort != 24817 {
		t.Errorf("DaemonPort = %d, want 24817", c.DaemonPort)
	}
	if c.MaxConcurrentInstances != 3 {
		t.Errorf("MaxConcurrentInstances = %d, want 3", c.MaxConcurrentInstances)
	}
	if c.DiskBudgetGB != 20 {
		t.Errorf("DiskBudgetGB = %d, want 20", c.DiskBudgetGB)
	}
	if c.DefaultHeapMB != 1024 || c.MinHeapMB != 512 {
		t.Errorf("heap defaults = %d/%d, want 1024/512", c.DefaultHeapMB, c.MinHeapMB)
	}
	if c.DBBackupRetention != 10 {
		t.Errorf("DBBackupRetention = %d, want 10", c.DBBackupRetention)
	}
	if c.EventRetention != 1000 {
		t.Errorf("EventRetention = %d, want 1000", c.EventRetention)
	}
	if c.RetentionMaxProjectBuilds != 20 {
		t.Errorf("RetentionMaxProjectBuilds = %d, want 20", c.RetentionMaxProjectBuilds)
	}
	if c.PortPoolSize != 8 {
		t.Errorf("PortPoolSize = %d, want 8 total slots (slot 0 + 7 ephemeral)", c.PortPoolSize)
	}
	if c.TempTTLHours != 8 || c.IdleTimeoutMinutes != 30 {
		t.Errorf("TTL/idle defaults = %d h/%d min, want 8 h/30 min", c.TempTTLHours, c.IdleTimeoutMinutes)
	}
	if c.CleanupPlayerRecheckSeconds != 30 || c.IdlePlayerPollSeconds != 60 {
		t.Errorf("cleanup poll defaults = %d/%d s, want 30/60",
			c.CleanupPlayerRecheckSeconds, c.IdlePlayerPollSeconds)
	}
}

func TestLoadRejectsUnknownKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte("daemon_port = 24817\nnot_a_real_key = true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil || !strings.Contains(err.Error(), "not_a_real_key") {
		t.Fatalf("unknown key was not rejected: %v", err)
	}
}

func TestLoadProjectOverrides(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	dir := filepath.ToSlash(t.TempDir())
	body := "project_registry = ['" + dir + "']\n" +
		"project_overrides = { '" + dir + "' = { task = \"clean build\", jar_glob = \"build/libs/*.jar\", timeout_minutes = 15 } }\n"
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	o, ok := c.ProjectOverrides[dir]
	if !ok {
		t.Fatalf("override not loaded: %+v", c.ProjectOverrides)
	}
	if o.Task != "clean build" || o.JarGlob != "build/libs/*.jar" || o.TimeoutMinutes != 15 {
		t.Fatalf("override = %+v", o)
	}
}

func TestPatchIsAtomicUnderConcurrentWriters(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	c := Default()
	c.ProjectRegistry = []string{t.TempDir()}
	c.ApprovedRoots = []string{t.TempDir()}
	if err := Save(path, c); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := Patch(path, func(c *Config) error {
				c.MaxConcurrentInstances++
				return nil
			}); err != nil {
				t.Errorf("patch: %v", err)
			}
		}()
	}
	wg.Wait()

	c, err := Load(path)
	if err != nil {
		t.Fatalf("file not parseable after concurrent patches: %v", err)
	}
	if c.MaxConcurrentInstances != 5 {
		t.Fatalf("lost update: MaxConcurrentInstances = %d, want 5", c.MaxConcurrentInstances)
	}
}

func TestValidateDirectories(t *testing.T) {
	valid := t.TempDir()
	other := t.TempDir()
	file := filepath.Join(valid, "not-a-dir")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	// base configures both directory lists with real directories, so each case
	// varies only the list it tests.
	base := func() Config {
		c := Default()
		c.ProjectRegistry = []string{valid}
		c.ApprovedRoots = []string{valid}
		return c
	}
	ok := base()
	ok.ProjectRegistry = []string{valid, other}
	ok.ApprovedRoots = []string{valid, other}
	if err := ok.Validate(); err != nil {
		t.Fatalf("valid directories rejected: %v", err)
	}
	withRegistry := func(reg ...string) Config { c := base(); c.ProjectRegistry = reg; return c }
	withRoots := func(roots ...string) Config { c := base(); c.ApprovedRoots = roots; return c }
	overrideCfg := base()
	overrideCfg.ProjectOverrides = map[string]ProjectOverride{"relative": ProjectOverride{}}
	for _, tc := range []struct {
		name string
		cfg  Config
	}{
		{"registry relative", withRegistry("relative/path")},
		{"registry empty", withRegistry("")},
		{"registry duplicate", withRegistry(valid, valid)},
		{"registry missing", withRegistry(filepath.Join(valid, "missing"))},
		{"registry not a dir", withRegistry(file)},
		{"approved relative", withRoots("relative/path")},
		{"approved empty", withRoots("")},
		{"approved duplicate", withRoots(valid, valid)},
		{"approved missing", withRoots(filepath.Join(valid, "missing"))},
		{"override relative", overrideCfg},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.cfg.Validate(); err == nil {
				t.Fatalf("Validate accepted an invalid directory list")
			}
		})
	}
}

// Two registered directories with the same base name would both answer to
// the same project id, so validation must reject them instead of letting
// lookup pick one silently.
func TestValidateProjectIDCollision(t *testing.T) {
	a := filepath.Join(t.TempDir(), "core")
	b := filepath.Join(t.TempDir(), "core")
	for _, dir := range []string{a, b} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	c := Default()
	c.ProjectRegistry = []string{a, b}
	c.ApprovedRoots = []string{t.TempDir()}
	err := c.Validate()
	if err == nil || !strings.Contains(err.Error(), "core") {
		t.Fatalf("Validate accepted two project dirs sharing the id \"core\": %v", err)
	}
}

func TestValidateMaxConcurrentBuilds(t *testing.T) {
	c := Default()
	c.ProjectRegistry = []string{t.TempDir()}
	c.ApprovedRoots = []string{t.TempDir()}
	c.MaxConcurrentBuilds = 0
	if err := c.Validate(); err == nil {
		t.Fatal("Validate accepted max_concurrent_builds = 0")
	}
	c.MaxConcurrentBuilds = 2
	if err := c.Validate(); err != nil {
		t.Fatalf("valid max_concurrent_builds rejected: %v", err)
	}
}
