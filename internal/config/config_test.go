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
	body := `project_registry = ['C:\Projects\pvp-core']
project_overrides = { 'C:\Projects\pvp-core' = { task = "clean build", jar_glob = "build/libs/*.jar", timeout_minutes = 15 } }
`
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	o, ok := c.ProjectOverrides[`C:\Projects\pvp-core`]
	if !ok {
		t.Fatalf("override not loaded: %+v", c.ProjectOverrides)
	}
	if o.Task != "clean build" || o.JarGlob != "build/libs/*.jar" || o.TimeoutMinutes != 15 {
		t.Fatalf("override = %+v", o)
	}
}

func TestPatchIsAtomicUnderConcurrentWriters(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := Save(path, Default()); err != nil {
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

func TestValidateProjectRegistry(t *testing.T) {
	valid := t.TempDir()
	other := valid + "-2"
	if err := os.MkdirAll(other, 0o755); err != nil {
		t.Fatal(err)
	}
	ok := Default()
	ok.ProjectRegistry = []string{valid, other}
	if err := ok.Validate(); err != nil {
		t.Fatalf("valid registry rejected: %v", err)
	}
	withRegistry := func(reg ...string) Config {
		c := Default()
		c.ProjectRegistry = reg
		return c
	}
	overrideCfg := Default()
	overrideCfg.ProjectOverrides = map[string]ProjectOverride{"relative": ProjectOverride{}}
	for _, tc := range []struct {
		name string
		cfg  Config
	}{
		{"relative", withRegistry("relative/path")},
		{"empty", withRegistry("")},
		{"duplicate", withRegistry(valid, valid)},
		{"override relative", overrideCfg},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.cfg.Validate(); err == nil {
				t.Fatalf("Validate accepted invalid registry %+v", tc.cfg.ProjectRegistry)
			}
		})
	}
}
