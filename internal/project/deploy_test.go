package project

import (
	"archive/zip"
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"mctest/internal/baseline"
	"mctest/internal/daemon/auth"
	"mctest/internal/instance"
	"mctest/internal/provision"
)

// writeClassJar writes a minimal jar holding one class file with the given
// class-file major version; extra makes jars with different bytes.
func writeClassJar(t *testing.T, path string, major int, extra string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	w, err := zw.Create("com/example/Main.class")
	if err != nil {
		t.Fatal(err)
	}
	// magic CAFEBABE, minor 0, major, then a few bytes of body.
	hdr := []byte{0xCA, 0xFE, 0xBA, 0xBE, 0, 0, byte(major >> 8), byte(major)}
	w.Write(append(hdr, make([]byte, 10)...))
	if extra != "" {
		e, err := zw.Create("extra.txt")
		if err != nil {
			t.Fatal(err)
		}
		e.Write([]byte(extra))
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

// recordJar records jar as a build output of this daemon and returns its sha.
func recordJar(t *testing.T, p *Projects, jar string) string {
	t.Helper()
	sum, err := fileSHA256(jar)
	if err != nil {
		t.Fatal(err)
	}
	_, err = p.DB.Exec(`INSERT INTO project_builds(id, project_id, sha256, jar_path, size, log)
		VALUES (?,?,?,?,?,?)`, "build-"+sum[:12], "pvp-core", sum, jar, 1, "")
	if err != nil {
		t.Fatal(err)
	}
	return sum
}

func seedInstance(t *testing.T, db *sql.DB, id string, st instance.State, cat instance.Category, owner, dir string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, "server", "plugins"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, err := db.Exec(`INSERT INTO instances(id, state, category, owner, cleanup_policy, heap_mb, dir)
		VALUES (?,?,?,?,?,?,?)`, id, string(st), string(cat), owner, "manual", 1024, dir)
	if err != nil {
		t.Fatal(err)
	}
}

func newDeployEnv(t *testing.T) (*Projects, *sql.DB, instance.Instance, string) {
	t.Helper()
	db, root := newTestDB(t)
	pm, err := instance.NewPorts(8)
	if err != nil {
		t.Fatal(err)
	}
	lc := instance.NewLifecycle(db, pm, instance.LifecycleConfig{
		MaxConcurrentInstances: 3,
		RAMBudgetMB:            8192,
		DiskBudgetBytes:        20 << 30,
		DefaultHeapMB:          1024,
		MinHeapMB:              512,
	})
	instDir := filepath.Join(root, "instances", "inst1")
	seedInstance(t, db, "inst1", instance.STOPPED, instance.Temporary, "user", instDir)
	if _, err := db.Exec(`INSERT INTO credentials(id, class, name, token_sha256) VALUES ('c1','agent','test','sha-c1')`); err != nil {
		t.Fatal(err)
	}
	inst, err := lc.Get(adminCtx(), "inst1")
	if err != nil {
		t.Fatal(err)
	}
	p := NewProjects(Config{
		DB:        db,
		Refs:      &baseline.ArtifactRefs{DB: db},
		Lifecycle: lc,
		DataRoot:  root,
	})
	p.Restart = func(context.Context, string) (instance.Operation, error) {
		return instance.Operation{State: instance.OpSucceeded}, nil
	}
	p.VerifyEnabled = func(context.Context, instance.Instance, string) error { return nil }
	p.RuntimeMajor = func(instance.Instance) (int, error) { return 21, nil }
	return p, db, inst, instDir
}

func pluginJars(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(strings.ToLower(e.Name()), ".jar") {
			out = append(out, e.Name())
		}
	}
	return out
}

func TestDeployProvenance(t *testing.T) {
	p, _, inst, _ := newDeployEnv(t)
	jar := filepath.Join(t.TempDir(), "arbitrary.jar")
	writeClassJar(t, jar, 61, "")

	if err := p.Deploy(adminCtx(), inst.ID, jar); auth.CodeOf(err) != "FORBIDDEN_PATH" {
		t.Fatalf("arbitrary path: code = %q, err = %v", auth.CodeOf(err), err)
	}

	recordJar(t, p, jar)
	if err := p.Deploy(adminCtx(), inst.ID, jar); err != nil {
		t.Fatalf("recorded build output rejected: %v", err)
	}

	// The bytes changed after the record: the sha no longer names a build.
	os.WriteFile(jar, []byte("tampered"), 0o644)
	if err := p.Deploy(adminCtx(), inst.ID, jar); auth.CodeOf(err) != "FORBIDDEN_PATH" {
		t.Fatalf("tampered build output: code = %q, err = %v", auth.CodeOf(err), err)
	}
}

func TestDeployCustomJarRoute(t *testing.T) {
	p, _, inst, _ := newDeployEnv(t)
	approved := t.TempDir()
	p.ApprovedRoots = []string{approved}
	p.CacheDir = filepath.Join(t.TempDir(), "cache")
	custom := filepath.Join(approved, "custom.jar")
	writeClassJar(t, custom, 61, "")

	if err := p.Deploy(adminCtx(), inst.ID, custom); err != nil {
		t.Fatalf("approved custom jar rejected: %v", err)
	}
}

// writePluginJar writes a plugin jar with a declared plugin.yml name and a
// class file; the file name deliberately does not have to match the plugin.
func writePluginJar(t *testing.T, path, pluginName, extra string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	p, err := zw.Create("plugin.yml")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = p.Write([]byte("name: " + pluginName + "\nversion: 1.0\nmain: com.example.Main\n"))
	c, err := zw.Create("com/example/Main.class")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = c.Write([]byte{0xCA, 0xFE, 0xBA, 0xBE, 0, 0, 0, 0x41})
	if extra != "" {
		e, err := zw.Create("extra.txt")
		if err != nil {
			t.Fatal(err)
		}
		_, _ = e.Write([]byte(extra))
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
}

func TestJarPluginNameReadsPluginYml(t *testing.T) {
	dir := t.TempDir()
	jar := filepath.Join(dir, "bin", "0123456789abcdef0123456789abcdef.jar")
	writePluginJar(t, jar, "MyPlugin", "")
	if got := jarPluginName(jar); got != "MyPlugin" {
		t.Fatalf("jarPluginName = %q, want MyPlugin (jar filename is a sha256)", got)
	}
	plain := filepath.Join(dir, "plain.jar")
	writeClassJar(t, plain, 65, "")
	if got := jarPluginName(plain); got != "" {
		t.Fatalf("jarPluginName(no plugin.yml) = %q, want empty", got)
	}
}

func TestDeployReplacesSamePluginAtomically(t *testing.T) {
	p, db, inst, instDir := newDeployEnv(t)
	plugins := filepath.Join(instDir, "server", "plugins")

	jar1 := filepath.Join(t.TempDir(), "myplugin-1.0.jar")
	writePluginJar(t, jar1, "MyPlugin", "v1")
	sha1 := recordJar(t, p, jar1)
	if err := p.Deploy(adminCtx(), inst.ID, jar1); err != nil {
		t.Fatal(err)
	}

	jar2 := filepath.Join(t.TempDir(), "myplugin-1.1.jar")
	writePluginJar(t, jar2, "MyPlugin", "v2")
	recordJar(t, p, jar2)
	if err := p.Deploy(adminCtx(), inst.ID, jar2); err != nil {
		t.Fatal(err)
	}

	if jars := pluginJars(t, plugins); len(jars) != 1 {
		t.Fatalf("plugins = %v, want exactly one jar (same plugin replaced, never duplicated)", jars)
	}
	// A verified deploy ends the rollback window: the .bak and its artifact
	// ref are released.
	bak := filepath.Join(plugins, pluginJars(t, plugins)[0]+".bak")
	if _, err := os.Stat(bak); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf(".bak survived a verified deploy: %v", err)
	}
	var refs int
	if err := db.QueryRow(`SELECT COUNT(*) FROM artifact_refs WHERE sha256=? AND ref_type='plugin_bak'`, sha1).Scan(&refs); err != nil {
		t.Fatal(err)
	}
	if refs != 0 {
		t.Fatalf("artifact_refs rows for the .bak = %d, want 0", refs)
	}
	// With the ref released, GC can prune the superseded jar from the cache.
	cache := filepath.Join(t.TempDir(), "cache")
	if err := os.MkdirAll(cache, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cache, sha1), []byte("cached previous jar"), 0o644); err != nil {
		t.Fatal(err)
	}
	pruned, err := (&baseline.ArtifactRefs{DB: db, CacheDir: cache}).GC(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(pruned) != 1 || pruned[0] != sha1 {
		t.Fatalf("GC pruned %v, want [%s] (the .bak ref still pins it)", pruned, sha1)
	}
}

func TestFirstDeployFailsEnableWithoutBak(t *testing.T) {
	p, _, inst, instDir := newDeployEnv(t)
	plugins := filepath.Join(instDir, "server", "plugins")
	restarts := 0
	p.Restart = func(context.Context, string) (instance.Operation, error) {
		restarts++
		return instance.Operation{State: instance.OpSucceeded}, nil
	}
	p.VerifyEnabled = func(context.Context, instance.Instance, string) error {
		return auth.Coded("PLUGIN_NOT_ENABLED", "plugin did not enable")
	}
	jar := filepath.Join(t.TempDir(), "myplugin-1.0.jar")
	writeClassJar(t, jar, 61, "")
	recordJar(t, p, jar)

	err := p.Deploy(adminCtx(), inst.ID, jar)
	if auth.CodeOf(err) != "PLUGIN_NOT_ENABLED" {
		t.Fatalf("code = %q, err = %v (the enable failure must not be hidden)", auth.CodeOf(err), err)
	}
	if jars := pluginJars(t, plugins); len(jars) != 0 {
		t.Fatalf("new jar left behind on a failed first deploy: %v", jars)
	}
	if _, err := os.Stat(filepath.Join(plugins, "myplugin.jar.bak")); err == nil {
		t.Fatal("bogus .bak created on a first deploy")
	}
	if restarts != 2 {
		t.Fatalf("restarts = %d, want deploy restart + restart back", restarts)
	}
}

func TestRollbackFailureIsReported(t *testing.T) {
	p, _, inst, instDir := newDeployEnv(t)
	plugins := filepath.Join(instDir, "server", "plugins")

	jar1 := filepath.Join(t.TempDir(), "myplugin-1.0.jar")
	writePluginJar(t, jar1, "MyPlugin", "v1")
	recordJar(t, p, jar1)
	if err := p.Deploy(adminCtx(), inst.ID, jar1); err != nil {
		t.Fatal(err)
	}

	jar2 := filepath.Join(t.TempDir(), "myplugin-1.1.jar")
	writePluginJar(t, jar2, "MyPlugin", "v2")
	recordJar(t, p, jar2)
	p.VerifyEnabled = func(context.Context, instance.Instance, string) error {
		return auth.Coded("PLUGIN_NOT_ENABLED", "plugin did not enable")
	}
	p.Rename = func(oldpath, newpath string) error {
		if strings.HasSuffix(oldpath, ".bak") {
			return errors.New("file is locked")
		}
		return os.Rename(oldpath, newpath)
	}

	err := p.Deploy(adminCtx(), inst.ID, jar2)
	if auth.CodeOf(err) != "DEPLOY_ROLLBACK_FAILED" {
		t.Fatalf("code = %q, err = %v", auth.CodeOf(err), err)
	}
	for _, want := range []string{"inst1", ".bak"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("rollback failure report %q does not name %q", err, want)
		}
	}
	if _, statErr := os.Stat(filepath.Join(plugins, "myplugin.jar.bak")); statErr != nil {
		t.Fatalf("the un-restored backup should still exist for diagnosis: %v", statErr)
	}
}

func TestDeployPrincipalAndOwnership(t *testing.T) {
	p, db, inst, instDir := newDeployEnv(t)
	jar := filepath.Join(t.TempDir(), "myplugin-1.0.jar")
	writeClassJar(t, jar, 61, "")
	recordJar(t, p, jar)

	agent := auth.WithPrincipal(context.Background(), auth.Principal{Class: "agent", CredentialID: "c1", SessionID: "s1"})
	if err := p.Deploy(agent, inst.ID, jar); auth.CodeOf(err) != "FORBIDDEN_OWNER" {
		t.Fatalf("agent on another owner's instance: code = %q, err = %v", auth.CodeOf(err), err)
	}

	persistDir := filepath.Join(filepath.Dir(instDir), "inst2")
	seedInstance(t, db, "inst2", instance.STOPPED, instance.Persistent, "user", persistDir)
	if err := p.Deploy(agent, "inst2", jar); auth.CodeOf(err) != "FORBIDDEN_SCOPE" {
		t.Fatalf("agent on a persistent instance: code = %q, err = %v", auth.CodeOf(err), err)
	}
}

func TestDeployBytecodeFloor(t *testing.T) {
	p, _, inst, _ := newDeployEnv(t)
	jar := filepath.Join(t.TempDir(), "myplugin-1.0.jar")
	writeClassJar(t, jar, 69, "") // Java 25 bytecode
	recordJar(t, p, jar)

	if err := p.Deploy(adminCtx(), inst.ID, jar); auth.CodeOf(err) != "BYTECODE_INCOMPATIBLE" {
		t.Fatalf("Java 25 jar on a Java 21 runtime: code = %q, err = %v", auth.CodeOf(err), err)
	}

	p.RuntimeMajor = func(instance.Instance) (int, error) { return 25, nil }
	if err := p.Deploy(adminCtx(), inst.ID, jar); err != nil {
		t.Fatalf("Java 25 jar on a Java 25 runtime: %v", err)
	}
}

// fakeJDK writes a JDK-like directory with a release file under root.
func fakeJDK(t *testing.T, root, name, version string) {
	t.Helper()
	dir := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Join(dir, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bin", "java.exe"), []byte("fake"), 0o644); err != nil {
		t.Fatal(err)
	}
	release := "JAVA_VERSION=\"" + version + "\"\nIMPLEMENTOR=\"test\"\n"
	if err := os.WriteFile(filepath.Join(dir, "release"), []byte(release), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestDeployBytecodeFloorUsesInstanceJavaNotHighestJDK: a Java 22 jar must be
// rejected for a Java-21 instance even when a Java 25 JDK is installed. The
// floor is the instance's Java, not the highest runtime Resolve would pick.
func TestDeployBytecodeFloorUsesInstanceJavaNotHighestJDK(t *testing.T) {
	p, _, inst, instDir := newDeployEnv(t)
	p.RuntimeMajor = nil // exercise the production default
	// The instance's server jar is Java 21 bytecode (class major 65).
	writeClassJar(t, filepath.Join(instDir, "server", "server.jar"), 65, "")
	jdkRoot := t.TempDir()
	fakeJDK(t, jdkRoot, "jdk-21", "21.0.13.1")
	fakeJDK(t, jdkRoot, "zulu25", "25.0.5.1")
	p.Java = provision.NewJavaMgr([]string{jdkRoot}, "")

	jar := filepath.Join(t.TempDir(), "myplugin-1.0.jar")
	writeClassJar(t, jar, 66, "") // Java 22 bytecode
	recordJar(t, p, jar)

	if err := p.Deploy(adminCtx(), inst.ID, jar); auth.CodeOf(err) != "BYTECODE_INCOMPATIBLE" {
		t.Fatalf("Java 22 jar on a Java 21 instance (Java 25 installed): code = %q, err = %v", auth.CodeOf(err), err)
	}
}

func appendLog(t *testing.T, path, lines string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(lines); err != nil {
		t.Fatal(err)
	}
}

// TestDeployVerifyFreshReadiness proves the enable check is a real assessment
// over the log after the restart, not the stale readiness record.
func TestDeployVerifyFreshReadiness(t *testing.T) {
	p, _, inst, instDir := newDeployEnv(t)
	p.VerifyEnabled = nil
	p.ReadinessConfig = instance.ReadinessConfig{StartupTimeout: 2 * time.Second, PollInterval: 5 * time.Millisecond}
	logPath := filepath.Join(instDir, "server", "logs", "latest.log")
	appendLog(t, logPath, "[old] [Server thread/INFO]: [MyPlugin] Enabling MyPlugin v0.9\n")

	p.Restart = func(context.Context, string) (instance.Operation, error) {
		appendLog(t, logPath, `[12:00:00] [Server thread/INFO]: Done (5.0s)! For help, type "help"
[12:00:00] [Server thread/INFO]: [MyPlugin] Enabling MyPlugin v1.0
`)
		return instance.Operation{State: instance.OpSucceeded}, nil
	}
	jar := filepath.Join(t.TempDir(), "myplugin-1.0.jar")
	writeClassJar(t, jar, 61, "")
	recordJar(t, p, jar)

	if err := p.Deploy(adminCtx(), inst.ID, jar); err != nil {
		t.Fatalf("fresh enable evidence not recognized: %v", err)
	}
}

// TestDeployVerifyCannotVerify proves old enable lines never count and that no
// fresh evidence is an explicit error, not a stale success.
func TestDeployVerifyCannotVerify(t *testing.T) {
	p, _, inst, instDir := newDeployEnv(t)
	p.VerifyEnabled = nil
	p.ReadinessConfig = instance.ReadinessConfig{StartupTimeout: 300 * time.Millisecond, PollInterval: 5 * time.Millisecond}
	logPath := filepath.Join(instDir, "server", "logs", "latest.log")
	appendLog(t, logPath, "[old] [Server thread/INFO]: [MyPlugin] Enabling MyPlugin v0.9\n")

	p.Restart = func(context.Context, string) (instance.Operation, error) {
		return instance.Operation{State: instance.OpSucceeded}, nil
	}
	jar := filepath.Join(t.TempDir(), "myplugin-1.0.jar")
	writeClassJar(t, jar, 61, "")
	recordJar(t, p, jar)

	err := p.Deploy(adminCtx(), inst.ID, jar)
	if auth.CodeOf(err) != "PLUGIN_VERIFY_FAILED" || !strings.Contains(err.Error(), "cannot verify") {
		t.Fatalf("no fresh evidence: code = %q, err = %v", auth.CodeOf(err), err)
	}
}

// TestAgentWithoutAllowBuildCannotDeployCustomJar (#63): the custom-JAR route
// is admin / allow_build territory; an agent without allow_build may only
// deploy recorded build artifacts.
func TestAgentWithoutAllowBuildCannotDeployCustomJar(t *testing.T) {
	p, db, _, _ := newDeployEnv(t)
	approved := t.TempDir()
	p.ApprovedRoots = []string{approved}
	p.CacheDir = filepath.Join(t.TempDir(), "cache")
	custom := filepath.Join(approved, "custom.jar")
	writeClassJar(t, custom, 61, "")

	agentDir := filepath.Join(t.TempDir(), "instances", "agent1")
	seedInstance(t, db, "agent1", instance.STOPPED, instance.Temporary, "agent:c1:s1", agentDir)
	agent := auth.WithPrincipal(context.Background(), auth.Principal{Class: "agent", CredentialID: "c1", SessionID: "s1"})
	if err := p.Deploy(agent, "agent1", custom); auth.CodeOf(err) != "FORBIDDEN_SCOPE" {
		t.Fatalf("agent without allow_build custom jar: code = %q, err = %v", auth.CodeOf(err), err)
	}
	if _, err := os.Stat(filepath.Join(agentDir, "server", "plugins", "custom.jar")); err == nil {
		t.Fatal("refused custom jar was installed")
	}

	builder := auth.WithPrincipal(context.Background(), auth.Principal{Class: "agent", CredentialID: "c1", SessionID: "s1", AllowBuild: true})
	if err := p.Deploy(builder, "agent1", custom); err != nil {
		t.Fatalf("agent with allow_build custom jar: %v", err)
	}

	recorded := filepath.Join(t.TempDir(), "built.jar")
	writeClassJar(t, recorded, 61, "built")
	recordJar(t, p, recorded)
	if err := p.Deploy(agent, "agent1", recorded); err != nil {
		t.Fatalf("agent without allow_build recorded artifact: %v", err)
	}
}

// TestDeployRejectsSwappedSourceJar (#66): the bytes that are installed must
// be the bytes that were verified; a swap after provenance resolution is
// refused before anything reaches the plugins dir.
func TestDeployRejectsSwappedSourceJar(t *testing.T) {
	p, _, inst, instDir := newDeployEnv(t)
	jar := filepath.Join(t.TempDir(), "myplugin.jar")
	writeClassJar(t, jar, 61, "original")
	recordJar(t, p, jar)

	afterResolveDeployJar = func() {
		writeClassJar(t, jar, 61, "swapped")
	}
	t.Cleanup(func() { afterResolveDeployJar = nil })

	err := p.Deploy(adminCtx(), inst.ID, jar)
	if auth.CodeOf(err) != "FORBIDDEN_PATH" {
		t.Fatalf("swapped jar: code = %q, err = %v", auth.CodeOf(err), err)
	}
	entries, _ := os.ReadDir(filepath.Join(instDir, "server", "plugins"))
	if len(entries) != 0 {
		t.Fatalf("swapped jar left files behind: %v", entries)
	}
}
