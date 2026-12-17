package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"mctest/internal/config"
	"mctest/internal/instance"
	"mctest/internal/provision"
	"mctest/internal/store"
)

// TestMigrationReadinessResolvesCatalogNamesCaseInsensitively: jar filenames
// fold to lowercase but plugin_catalog.name keeps upstream casing. Every jar
// must still find its row (depends metadata and its real set category).
func TestMigrationReadinessResolvesCatalogNamesCaseInsensitively(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cat := provision.OpenCatalog(st.DB(), filepath.Join(dir, "jars"), nil)
	for _, e := range []provision.Entry{
		{Name: "WorldEdit", Version: "7.4.6", PluginSet: "utility", Depends: []string{"packetevents"}},
		{Name: "Citizens", Version: "2.0.45-b4282", PluginSet: "utility", Depends: []string{"WorldEdit"}},
		{Name: "BetterModel", Version: "3.8.0-paper", PluginSet: "utility"},
		{Name: "Multiverse-Core", Version: "5.8.2", PluginSet: "utility"},
		{Name: "DeveloperMCP", Version: "2.0.0", PluginSet: "bridges"},
	} {
		if err := cat.PutEntry(context.Background(), e); err != nil {
			t.Fatalf("put %s: %v", e.Name, err)
		}
	}

	inst := instance.Instance{ID: "i-1", Dir: dir, Slot: instance.Slot{Index: 1, Game: 25567, DevMCP: 25375, PaperWS: 25576}}
	plugins := filepath.Join(inst.WorkingDir(""), "plugins")
	if err := os.MkdirAll(plugins, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{
		"WorldEdit-7.4.6.jar",
		"Citizens-2.0.45-b4282.jar",
		"BetterModel-3.8.0-paper.jar",
		"Multiverse-Core-5.8.2.jar",
		"DeveloperMCP-2.0.0.jar",
	} {
		if err := os.WriteFile(filepath.Join(plugins, f), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	rc := migrationReadiness(context.Background(), config.Default(), inst, cat, "")
	specs := map[string]instance.PluginSpec{}
	for _, s := range rc.Plugins {
		specs[instance.NormalizePluginName(s.Name)] = s
	}

	for name, want := range map[string]instance.CheckCategory{
		"worldedit":       instance.Optional,
		"citizens":        instance.Optional,
		"bettermodel":     instance.Optional,
		"multiverse-core": instance.Optional,
		"developermcp":    instance.Required,
	} {
		sp, ok := specs[name]
		if !ok {
			t.Fatalf("%s missing from readiness spec: %+v", name, rc.Plugins)
		}
		if sp.Category != want {
			t.Errorf("%s category = %s, want %s (catalog row not resolved?)", name, sp.Category, want)
		}
	}
	if got := specs["citizens"].Depends; !reflect.DeepEqual(got, []string{"WorldEdit"}) {
		t.Errorf("citizens depends = %v, want its catalog dependency", got)
	}
	if got := specs["worldedit"].Depends; !reflect.DeepEqual(got, []string{"packetevents"}) {
		t.Errorf("worldedit depends = %v, want its catalog dependency", got)
	}
}

// fakeRestarter returns a canned operation, like Lifecycle.Restart can report
// a failure through the operation with a nil error.
type fakeRestarter struct {
	op     instance.Operation
	err    error
	called string
}

func (f *fakeRestarter) Restart(ctx context.Context, instanceID string) (instance.Operation, error) {
	f.called = instanceID
	return f.op, f.err
}

// TestRestartForGatesChecksOperationState: a failed restart operation must
// stop the gates, never fall through to a readiness wait on a dead server.
func TestRestartForGatesChecksOperationState(t *testing.T) {
	failed := &fakeRestarter{op: instance.Operation{State: instance.OpFailed, Error: &instance.OpError{Code: "START_FAILED", Message: "server exited"}}}
	err := restartForGates(context.Background(), failed, "i-1")
	if err == nil || !strings.Contains(err.Error(), "START_FAILED") || !strings.Contains(err.Error(), "i-1") {
		t.Fatalf("failed op error = %v, want the operation's code and instance", err)
	}
	if failed.called != "i-1" {
		t.Fatalf("restart called for %q", failed.called)
	}

	ok := &fakeRestarter{op: instance.Operation{State: instance.OpSucceeded}}
	if err := restartForGates(context.Background(), ok, "i-1"); err != nil {
		t.Fatalf("succeeded op = %v", err)
	}

	lifecycleErr := errors.New("database is locked")
	if err := restartForGates(context.Background(), &fakeRestarter{err: lifecycleErr}, "i-1"); !errors.Is(err, lifecycleErr) {
		t.Fatalf("lifecycle error = %v, want it propagated", err)
	}
}

// TestFlattenStringsIsDeterministic: the same reply must always produce the
// same identity, whatever Go's map order is, and number/bool leaves are kept.
func TestFlattenStringsIsDeterministic(t *testing.T) {
	raw := []byte(`{"b":{"name":"second"},"a":{"name":"first"},"count":42,"enabled":true,"nothing":null}`)
	want := map[string]string{"name": "first", "count": "42", "enabled": "true"}
	for i := 0; i < 100; i++ {
		out := map[string]string{}
		flattenStrings(raw, out)
		if !reflect.DeepEqual(out, want) {
			t.Fatalf("run %d = %v, want %v (map order must not change the identity)", i, out, want)
		}
	}
}
