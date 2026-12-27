package migration

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"mctest/internal/daemon/auth"
	"mctest/internal/daemon/eula"
	"mctest/internal/instance"
	"mctest/internal/provision"
	"mctest/internal/store"
)

// classJar builds a minimal valid jar with one class file of the given major.
func classJar(t *testing.T, major int) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create("demo/Demo.class")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte{0xCA, 0xFE, 0xBA, 0xBE, 0, 0, byte(major >> 8), byte(major)}); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// fakeFillHost serves the Fill v3 shapes for one project over TLS.
type fakeFillHost struct {
	project string
	version string
	jar     []byte
	server  *httptest.Server
}

func newFakeFillHost(t *testing.T, project, version string, jar []byte) *fakeFillHost {
	t.Helper()
	f := &fakeFillHost{project: project, version: version, jar: jar}
	f.server = httptest.NewTLSServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeFillHost) url() string          { return f.server.URL }
func (f *fakeFillHost) client() *http.Client { return f.server.Client() }

func (f *fakeFillHost) handle(w http.ResponseWriter, r *http.Request) {
	sum := sha256.Sum256(f.jar)
	switch r.URL.Path {
	case "/projects/" + f.project:
		_ = json.NewEncoder(w).Encode(map[string]any{
			"project":  map[string]any{"id": f.project},
			"versions": map[string][]string{f.version: {f.version}},
		})
	case "/projects/" + f.project + "/versions/" + f.version:
		_ = json.NewEncoder(w).Encode(map[string]any{
			"version": map[string]any{
				"id":   f.version,
				"java": map[string]any{"version": map[string]any{"minimum": 25}},
			},
		})
	case "/projects/" + f.project + "/versions/" + f.version + "/builds":
		_ = json.NewEncoder(w).Encode([]map[string]any{{
			"id": 1, "channel": "STABLE",
			"downloads": map[string]any{"server:default": map[string]any{
				"name": f.project + "-" + f.version + "-1.jar",
				"url":  f.server.URL + "/jar/1", "size": len(f.jar),
				"checksums": map[string]string{"sha256": hex.EncodeToString(sum[:])},
			}},
		}})
	case "/jar/1":
		_, _ = w.Write(f.jar)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// jdkFixture writes a fake JDK of the given major and returns the search root.
func jdkFixture(t *testing.T, root string, major int) string {
	t.Helper()
	dir := filepath.Join(root, "jdk")
	if err := os.MkdirAll(filepath.Join(dir, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bin", "java.exe"), []byte("fake java"), 0o644); err != nil {
		t.Fatal(err)
	}
	release := "JAVA_VERSION=\"" + itoa(major) + ".0.1\"\nIMPLEMENTOR=\"Azul Systems, Inc.\"\n"
	if err := os.WriteFile(filepath.Join(dir, "release"), []byte(release), 0o644); err != nil {
		t.Fatal(err)
	}
	return root
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}

func newTestDB(t *testing.T) (*sql.DB, string) {
	t.Helper()
	dir := t.TempDir()
	s, err := store.Open(filepath.Join(dir, "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s.DB(), dir
}

func mustExec(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatalf("exec %q: %v", query, err)
	}
}

func slotOf(t *testing.T, db *sql.DB, instanceID string) instance.Slot {
	t.Helper()
	s := instance.Slot{InstanceID: instanceID}
	if err := db.QueryRow(`SELECT slot, game, devmcp, paperws FROM ports WHERE instance_id = ?`,
		instanceID).Scan(&s.Index, &s.Game, &s.DevMCP, &s.PaperWS); err != nil {
		t.Fatalf("slot of %s: %v", instanceID, err)
	}
	return s
}

func portCount(t *testing.T, db *sql.DB, instanceID string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM ports WHERE instance_id = ?`, instanceID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// countPoolSlots is the number of non-global (migration/ephemeral) slots
// currently held in the pool.
func countPoolSlots(t *testing.T, db *sql.DB) int {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM ports WHERE slot <> 0`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func parseProperties(t *testing.T, path string) map[string]string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if k, v, ok := strings.Cut(line, "="); ok {
			out[k] = v
		}
	}
	return out
}

// migrationEnv is the fully faked provisioning graph.
type migrationEnv struct {
	db       *sql.DB
	root     string
	dataRoot string
	ports    *instance.PortManager
	lc       *instance.Lifecycle
	oldDir   string
	catalog  *provision.Catalog
	migrator *Migrator
}

func newMigrationEnv(t *testing.T) *migrationEnv {
	t.Helper()
	db, root := newTestDB(t)
	dataRoot := filepath.Join(root, "data")
	ports, err := instance.NewPorts(8)
	if err != nil {
		t.Fatal(err)
	}
	lc := instance.NewLifecycle(db, ports, instance.LifecycleConfig{
		DataRoot:               dataRoot,
		MaxConcurrentInstances: 8,
		RAMBudgetMB:            8192,
		DiskBudgetBytes:        20 << 30,
	})
	// The old server still holds 25566: slot 0.
	mustExec(t, db, `INSERT INTO ports(instance_id, slot, game, devmcp, paperws) VALUES ('global', 0, 25566, 25374, 25575)`)

	jdkRoot := jdkFixture(t, filepath.Join(root, "jdk-root"), 25)
	paper := newFakeFillHost(t, "paper", PaperVersion, classJar(t, 65))

	cacheDir := filepath.Join(root, "cache")
	catalog := provision.OpenCatalog(db, cacheDir, func(ctx context.Context, url, sha string) (string, error) {
		p := filepath.Join(cacheDir, "plugin.jar")
		if err := os.MkdirAll(cacheDir, 0o755); err != nil {
			return "", err
		}
		return p, os.WriteFile(p, classJar(t, 65), 0o644)
	})
	// The seeded catalog entries become verified for 26.3, as P2 does in the
	// real data: without a verified source/sha a set can never be installed.
	for _, e := range []provision.Entry{
		{Name: "craftwire-paper", Version: "0.11.2", SourceURL: "https://example.invalid/craftwire.jar", SHA256: "aa", PluginSet: "bridges",
			Compatibility: map[string]string{PaperVersion: provision.CompatVerified}},
		{Name: "WorldEdit", Version: "7.4.6", SourceURL: "https://example.invalid/worldedit.jar", SHA256: "bb", PluginSet: "utility",
			Compatibility: map[string]string{PaperVersion: provision.CompatVerified}},
	} {
		if err := catalog.PutEntry(context.Background(), e); err != nil {
			t.Fatal(err)
		}
	}

	oldDir := filepath.Join(root, "old-server")
	if err := os.MkdirAll(oldDir, 0o755); err != nil {
		t.Fatal(err)
	}
	props := strings.Join([]string{
		"#Minecraft server properties",
		"motd=Old Global Test",
		"gamemode=survival",
		"difficulty=hard",
		"view-distance=10",
		"simulation-distance=4",
		"max-players=30",
		"level-name=legacy-world",
		"online-mode=false",
		"white-list=true",
		"server-port=25566",
		"",
	}, "\n")
	if err := os.WriteFile(filepath.Join(oldDir, "server.properties"), []byte(props), 0o644); err != nil {
		t.Fatal(err)
	}
	ops := `[
  {"uuid":"u1","name":"qcart","level":4,"bypassesPlayerLimit":false},
  {"uuid":"u2","name":"stale-bot","level":4,"bypassesPlayerLimit":false},
  {"uuid":"u3","name":"AgentView","level":4,"bypassesPlayerLimit":false}
]`
	if err := os.WriteFile(filepath.Join(oldDir, "ops.json"), []byte(ops), 0o644); err != nil {
		t.Fatal(err)
	}

	acc := eula.Acceptance{AcceptedBy: "admin-1", EulaTextSHA256: "x"}
	env := &migrationEnv{db: db, root: root, dataRoot: dataRoot, ports: ports, lc: lc, oldDir: oldDir, catalog: catalog}
	env.migrator = New(Config{
		DB:        db,
		Ports:     ports,
		Lifecycle: lc,
		Provision: instance.ProvisionConfig{
			DataRoot: dataRoot,
			Providers: map[string]instance.SoftwareSource{
				"paper": provision.NewFillV3(paper.url(), "paper", "mctest-test", paper.client(), filepath.Join(cacheDir, "server")),
			},
			Java:        provision.NewJavaMgr([]string{jdkRoot}, ""),
			Catalog:     catalog,
			Eula:        func() (eula.Status, error) { return eula.Status{Accepted: true, Acceptance: &acc}, nil },
			JarCacheDir: cacheDir,
			Readiness:   instance.ReadinessConfig{},
		},
		OldServerDir: oldDir,
		AllowedOps:   []string{"qcart"},
	})
	return env
}

func TestMigrationSlotNeverHardcoded(t *testing.T) {
	env := newMigrationEnv(t)
	inst, err := env.migrator.ProvisionGlobal(context.Background())
	if err != nil {
		t.Fatalf("provision global: %v", err)
	}

	// The new global runs on the reserved migration slot: one pool slot is
	// held for it (#37), never two. The instance itself now owns the row.
	if lockRows := portCount(t, env.db, MigrationLockID); lockRows != 0 {
		t.Fatalf("migration lock rows after provisioning = %d, want 0 (the instance adopted the slot)", lockRows)
	}
	if inst.Slot.Index == 0 {
		t.Fatalf("new global slot = %d, must be a normal pool slot", inst.Slot.Index)
	}
	if got := slotOf(t, env.db, inst.ID); got != inst.Slot {
		t.Fatalf("ports row for %s = %+v, want the instance's slot %+v", inst.ID, got, inst.Slot)
	}
	if n := countPoolSlots(t, env.db); n != 1 {
		t.Fatalf("pool slots held for the new global = %d, want exactly 1", n)
	}
	if inst.Slot.Game != 25566+inst.Slot.Index || inst.Slot.DevMCP != 25374+inst.Slot.Index || inst.Slot.PaperWS != 25575+inst.Slot.Index {
		t.Fatalf("slot ports %+v are not base+slot", inst.Slot)
	}
	// The old server keeps 25566 untouched.
	if old := slotOf(t, env.db, "global"); old.Game != 25566 {
		t.Fatalf("old global port changed: %+v", old)
	}
	if inst.Slot.Game == 25566 {
		t.Fatalf("new global took the old server's game port: %+v", inst.Slot)
	}

	serverDir := inst.WorkingDir(env.dataRoot)
	props := parseProperties(t, filepath.Join(serverDir, "server.properties"))
	for k, want := range map[string]string{
		"motd":                "Old Global Test",
		"gamemode":            "survival",
		"difficulty":          "hard",
		"view-distance":       "10",
		"simulation-distance": "4",
		"max-players":         "30",
		"level-name":          "legacy-world",
		"white-list":          "false",
		"server-port":         itoa(inst.Slot.Game),
	} {
		if props[k] != want {
			t.Errorf("server.properties %s = %q, want %q", k, props[k], want)
		}
	}

	for _, jar := range []string{"craftwire-paper-0.11.2.jar", "WorldEdit-7.4.6.jar"} {
		if _, err := os.Stat(filepath.Join(serverDir, "plugins", jar)); err != nil {
			t.Errorf("missing resolved plugin %s: %v", jar, err)
		}
	}
	if _, err := os.Stat(filepath.Join(serverDir, "eula.txt")); err != nil {
		t.Errorf("eula.txt missing: %v", err)
	}
	ops, err := os.ReadFile(filepath.Join(serverDir, "ops.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(ops), "stale-bot") || strings.Contains(string(ops), "AgentView") || !strings.Contains(string(ops), "qcart") {
		t.Errorf("ops.json not trimmed to the configured identities: %s", ops)
	}
	secrets, err := os.ReadFile(filepath.Join(serverDir, "config", "mctest.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if want := "craftwire_instance: " + itoa(inst.Slot.Index) + "-"; !strings.Contains(string(secrets), want) {
		t.Errorf("mctest.yml missing %q:\n%s", want, secrets)
	}
}

func TestMigrationSlotIsLockedAgainstCreates(t *testing.T) {
	env := newMigrationEnv(t)
	ctx := auth.WithInternalPrincipal(context.Background(), "migration")

	if _, err := env.migrator.lockSlot(ctx); err != nil {
		t.Fatalf("lock: %v", err)
	}
	// Idempotent: the same reservation comes back, never a second row.
	if _, err := env.migrator.lockSlot(ctx); err != nil {
		t.Fatalf("re-lock: %v", err)
	}
	if n := portCount(t, env.db, MigrationLockID); n != 1 {
		t.Fatalf("migration lock rows = %d, want 1", n)
	}
	lock := slotOf(t, env.db, MigrationLockID)

	create := func() instance.Slot {
		op, err := env.lc.Create(ctx, instance.CreateRequest{
			Software: "paper", Version: PaperVersion, HeapMB: 1024, Autostart: false,
		})
		if err != nil {
			t.Fatalf("ordinary create: %v", err)
		}
		return slotOf(t, env.db, op.InstanceID)
	}
	first := create()
	if first.Index == lock.Index || first.Index == 0 {
		t.Fatalf("ordinary create took slot %d while the migration held %d", first.Index, lock.Index)
	}

	if err := env.migrator.ReleaseSlot(ctx); err != nil {
		t.Fatalf("release: %v", err)
	}
	if n := portCount(t, env.db, MigrationLockID); n != 0 {
		t.Fatalf("migration lock rows after release = %d, want 0", n)
	}
	second := create()
	if second.Index != lock.Index {
		t.Fatalf("freed migration slot %d not reused by the next create (got %d)", lock.Index, second.Index)
	}

	// A second release is a no-op: it must never free someone else's slot.
	if err := env.migrator.ReleaseSlot(ctx); err != nil {
		t.Fatalf("double release: %v", err)
	}
	if got := slotOf(t, env.db, second.InstanceID); got.Index != second.Index {
		t.Fatalf("double release freed the new holder's slot: %+v", got)
	}
	if got := slotOf(t, env.db, first.InstanceID); got.Index != first.Index {
		t.Fatalf("double release freed the first create's slot: %+v", got)
	}
}
