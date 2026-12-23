package instance

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"mctest/internal/daemon/eula"
	"mctest/internal/provision"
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
	project  string
	version  string
	jar      []byte
	minima   map[string]int
	versions []string
	server   *httptest.Server
	mu       sync.Mutex
	requests []string
}

func newFakeFillHost(t *testing.T, project, version string, jar []byte) *fakeFillHost {
	t.Helper()
	f := &fakeFillHost{
		project:  project,
		version:  version,
		jar:      jar,
		minima:   map[string]int{version: 21},
		versions: []string{version},
	}
	f.server = httptest.NewTLSServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.server.Close)
	return f
}

// addVersion makes the fake host know about another version with a Java floor.
func (f *fakeFillHost) addVersion(version string, javaMajor int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.minima[version] = javaMajor
	f.versions = append(f.versions, version)
}

func (f *fakeFillHost) url() string { return f.server.URL }

func (f *fakeFillHost) client() *http.Client { return f.server.Client() }

func (f *fakeFillHost) handle(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.requests = append(f.requests, r.URL.Path)
	minima := make(map[string]int, len(f.minima))
	for k, v := range f.minima {
		minima[k] = v
	}
	versions := append([]string(nil), f.versions...)
	f.mu.Unlock()
	sum := sha256.Sum256(f.jar)
	switch {
	case r.URL.Path == "/projects/"+f.project:
		vm := make(map[string][]string, len(versions))
		for _, v := range versions {
			vm[v] = []string{v}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"project":  map[string]any{"id": f.project},
			"versions": vm,
		})
	case strings.HasPrefix(r.URL.Path, "/projects/"+f.project+"/versions/"):
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/projects/"+f.project+"/versions/"), "/")
		version := parts[0]
		min := 21
		if m, ok := minima[version]; ok {
			min = m
		}
		switch {
		case len(parts) == 1:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"version": map[string]any{
					"id":     version,
					"java":   map[string]any{"version": map[string]any{"minimum": min}},
					"builds": []int{1},
				},
			})
		case len(parts) == 2 && parts[1] == "builds":
			_ = json.NewEncoder(w).Encode([]map[string]any{{
				"id": 1, "channel": "STABLE",
				"downloads": map[string]any{"server:default": map[string]any{
					"name": f.project + "-" + version + "-1.jar",
					"url":  f.server.URL + "/jar/1", "size": len(f.jar),
					"checksums": map[string]string{"sha256": hex.EncodeToString(sum[:])},
				}},
			}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	case r.URL.Path == "/jar/1":
		_, _ = w.Write(f.jar)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// jdkFixture writes a fake JDK 21 directory and returns the Java search path.
func jdkFixture(t *testing.T, root string) string {
	t.Helper()
	dir := filepath.Join(root, "jdk-21")
	if err := os.MkdirAll(filepath.Join(dir, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bin", "java.exe"), []byte("fake java"), 0o644); err != nil {
		t.Fatal(err)
	}
	release := "JAVA_VERSION=\"21.0.5\"\nIMPLEMENTOR=\"Eclipse Adoptium\"\n"
	if err := os.WriteFile(filepath.Join(dir, "release"), []byte(release), 0o644); err != nil {
		t.Fatal(err)
	}
	return root
}

// fakeServerProcess is a live process until exit is set; it speaks console.
type fakeServerProcess struct {
	mu      sync.Mutex
	dir     string
	exit    bool
	code    int
	console func(string)
}

func (p *fakeServerProcess) PID() uint32 { return 4242 }
func (p *fakeServerProcess) WaitExit(time.Duration) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.exit {
		return nil
	}
	return errors.New("still running")
}
func (p *fakeServerProcess) KillJob() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.exit = true
	return nil
}
func (p *fakeServerProcess) Close() {}
func (p *fakeServerProcess) ExitCode() (int, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.code, p.exit
}
func (p *fakeServerProcess) ConsoleWrite(cmd string) error {
	if p.console != nil {
		p.console(cmd)
	}
	return nil
}

type testProvEnv struct {
	db        *sql.DB
	dataRoot  string
	lc        *Lifecycle
	prov      *Provisioner
	paper     *fakeFillHost
	leaf      *fakeFillHost
	startDirs []string
	lastProc  *fakeServerProcess
}

// newProvisionEnv wires a Provisioner over a real store, a fake Fill host, a
// fake JDK and a fake process whose log reaches READY.
func newProvisionEnv(t *testing.T, pluginLines []string) *testProvEnv {
	t.Helper()
	db, root := newTestDB(t)
	dataRoot := filepath.Join(root, "data")
	jdkRoot := jdkFixture(t, root)
	javaMgr := provision.NewJavaMgr([]string{jdkRoot}, "")

	env := &testProvEnv{db: db, dataRoot: dataRoot}
	env.paper = newFakeFillHost(t, "paper", "26.3", classJar(t, 65))
	env.leaf = newFakeFillHost(t, "leaf", "1.21.11", classJar(t, 65))

	lc := testLifecycle(t, db, LifecycleConfig{
		DataRoot: dataRoot,
		StartProcess: func(_ context.Context, inst Instance) (Process, error) {
			// A start must find a fully provisioned server, even after an
			// autostart=false create.
			dir := inst.WorkingDir(dataRoot)
			if _, err := os.Stat(filepath.Join(dir, "server.jar")); err != nil {
				return nil, fmt.Errorf("start without a provisioned server: %w", err)
			}
			return &fakeServerProcess{dir: dir}, nil
		},
	})
	env.lc = lc

	cacheDir := filepath.Join(root, "cache")
	catalog := provision.OpenCatalog(db, cacheDir, func(ctx context.Context, url, sha string) (string, error) {
		p := filepath.Join(cacheDir, "plugin.jar")
		if err := os.MkdirAll(cacheDir, 0o755); err != nil {
			return "", err
		}
		return p, os.WriteFile(p, classJar(t, 65), 0o644)
	})

	start := func(_ context.Context, inst Instance) (Process, error) {
		dir := inst.WorkingDir(dataRoot)
		env.startDirs = append(env.startDirs, dir)
		logDir := filepath.Join(dir, "logs")
		if err := os.MkdirAll(logDir, 0o755); err != nil {
			return nil, err
		}
		var b strings.Builder
		b.WriteString(testDoneLine + "\n")
		for _, l := range pluginLines {
			b.WriteString(l + "\n")
		}
		logPath := filepath.Join(logDir, "latest.log")
		if err := os.WriteFile(logPath, []byte(b.String()), 0o644); err != nil {
			return nil, err
		}
		proc := &fakeServerProcess{dir: dir}
		env.lastProc = proc
		proc.console = func(cmd string) {
			if cmd != "list" {
				return
			}
			f, err := os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0o644)
			if err != nil {
				return
			}
			defer f.Close()
			fmt.Fprintln(f, `[12:00:05] [Server thread/INFO]: There are 0 of a max of 20 players online:`)
		}
		return proc, nil
	}

	acc := eula.Acceptance{AcceptedAt: time.Now().UTC(), AcceptedBy: "admin-1", EulaTextSHA256: "x"}
	ua := "mctest-test/0.1 (contact: test@localhost)"
	env.prov = NewProvisioner(lc, ProvisionConfig{
		DataRoot: dataRoot,
		Providers: map[string]SoftwareSource{
			"paper": provision.NewFillV3(env.paper.url(), "paper", ua, env.paper.client(), cacheDir),
			"leaf":  provision.NewFillV3(env.leaf.url(), "leaf", ua, env.leaf.client(), cacheDir),
		},
		Java:         javaMgr,
		JavaMinMajor: 21,
		Catalog:      catalog,
		Profile:      DefaultProfile(),
		Eula:         func() (eula.Status, error) { return eula.Status{Accepted: true, Acceptance: &acc}, nil },
		StartProcess: start,
		Readiness: ReadinessConfig{
			StartupTimeout: 2 * time.Second,
			Stabilization:  10 * time.Millisecond,
			PollInterval:   5 * time.Millisecond,
			ProbeTimeout:   100 * time.Millisecond,
		},
	})
	return env
}

func (env *testProvEnv) instance(t *testing.T, id string) Instance {
	t.Helper()
	inst, err := loadInstance(context.Background(), env.db, id)
	if err != nil {
		t.Fatal(err)
	}
	return inst
}

type recordingJavaResolver struct {
	minMajor int
	runtime  provision.JavaRuntime
}

func (r *recordingJavaResolver) Resolve(minMajor int) (provision.JavaRuntime, error) {
	r.minMajor = minMajor
	r.runtime = provision.JavaRuntime{Major: minMajor}
	return r.runtime, nil
}

func TestCreateUsesServerJavaMinimum(t *testing.T) {
	env := newProvisionEnv(t, nil)
	env.paper.addVersion("26.4.1", 25)
	rec := &recordingJavaResolver{}
	env.prov.cfg.Java = rec

	op, err := env.prov.Create(internalCtx(), CreateRequest{
		Software: "paper", Version: "26.4.1", HeapMB: 1024, Autostart: true, Category: Temporary,
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if op.State != OpSucceeded {
		t.Fatalf("operation state = %s, want succeeded (error %+v)", op.State, op.Error)
	}
	if rec.minMajor != 25 {
		t.Fatalf("JavaResolve min major = %d, want 25 from Fill java.version.minimum", rec.minMajor)
	}
	if rec.runtime.Major != 25 {
		t.Fatalf("runtime major = %d, want 25", rec.runtime.Major)
	}
}

func TestCreateRequestAutostartDefaultsTrue(t *testing.T) {
	var r CreateRequest
	if err := json.Unmarshal([]byte(`{"software":"paper","version":"26.4.1"}`), &r); err != nil {
		t.Fatal(err)
	}
	if !r.Autostart {
		t.Errorf("omitted autostart = false, want true (design 10.7)")
	}
	if err := json.Unmarshal([]byte(`{"software":"paper","autostart":false}`), &r); err != nil {
		t.Fatal(err)
	}
	if r.Autostart {
		t.Errorf("explicit false = true, want false")
	}
}

type drainProc struct {
	out, err io.ReadCloser
}

func (p *drainProc) Stdout() io.ReadCloser { return p.out }
func (p *drainProc) Stderr() io.ReadCloser { return p.err }

func TestDrainProcessCapturesStreams(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "latest.log")
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		fmt.Fprintln(outW, "stdout line")
		fmt.Fprintln(errW, "stderr line")
		_ = outW.Close()
		_ = errW.Close()
	}()
	drainProcess(&drainProc{out: outR, err: errR}, logPath)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		b, rerr := os.ReadFile(logPath)
		if rerr == nil && strings.Contains(string(b), "stdout line") && strings.Contains(string(b), "stderr line") {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	b, _ := os.ReadFile(logPath)
	t.Fatalf("log = %q, want both streams", b)
}

// TestDrainProcessDoesNotBlock: drainProcess returns without waiting for the
// process to exit (both streams are drained in the background). A still-running
// process with open pipe write ends must not stall launch() (#1).
func TestDrainProcessDoesNotBlock(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "latest.log")
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		outW.Close()
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		drainProcess(&drainProc{out: outR, err: errR}, logPath)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		outW.Close()
		errW.Close()
		t.Fatal("drainProcess blocked waiting for process exit")
	}
	outW.Close()
	errW.Close()
}

// TestDrainProcessCreatesLogDir: the mctest console log lives under logs\,
// which may not exist yet on a restart of an old instance (#148).
func TestDrainProcessCreatesLogDir(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "logs", "mctest-console.log")
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		outW.Close()
		t.Fatal(err)
	}
	go func() {
		fmt.Fprintln(outW, "nested line")
		_ = outW.Close()
		_ = errW.Close()
	}()
	drainProcess(&drainProc{out: outR, err: errR}, logPath)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if b, rerr := os.ReadFile(logPath); rerr == nil && strings.Contains(string(b), "nested line") {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	b, _ := os.ReadFile(logPath)
	t.Fatalf("log = %q, want the drained line in the created logs dir", b)
}

func TestCreatePaperLayout(t *testing.T) {
	env := newProvisionEnv(t, nil)
	op, err := env.prov.Create(internalCtx(), CreateRequest{
		Software: "paper", Version: "26.3", HeapMB: 1024, Autostart: true, Category: Temporary,
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if op.State != OpSucceeded {
		t.Fatalf("operation state = %s, want succeeded (error %+v)", op.State, op.Error)
	}
	inst := env.instance(t, op.InstanceID)
	if inst.State != READY {
		t.Fatalf("instance state = %s, want READY", inst.State)
	}

	root := filepath.Join(env.dataRoot, "instances", inst.ID)
	server := filepath.Join(root, "server")
	for _, rel := range []string{"server.jar", "server.properties", "eula.txt", "plugins", "world", "logs"} {
		if _, err := os.Stat(filepath.Join(server, rel)); err != nil {
			t.Errorf("missing %s under server\\: %v", rel, err)
		}
	}
	if _, err := os.Stat(filepath.Join(root, MirrorName)); err != nil {
		t.Errorf("instance.json must live at the instance root: %v", err)
	}
	props, err := os.ReadFile(filepath.Join(server, "server.properties"))
	if err != nil {
		t.Fatal(err)
	}
	if want := fmt.Sprintf("server-port=%d", inst.Slot.Game); !strings.Contains(string(props), want) {
		t.Errorf("server.properties missing %q:\n%s", want, props)
	}
	eulaTxt, err := os.ReadFile(filepath.Join(server, "eula.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(eulaTxt), "eula=true") {
		t.Errorf("eula.txt = %q, want eula=true from the acceptance", eulaTxt)
	}
	if len(env.startDirs) != 1 || env.startDirs[0] != server {
		t.Fatalf("process cwd recorded as %v, want %s", env.startDirs, server)
	}
}

func TestCreateUsesReservationAndAutostartFalse(t *testing.T) {
	env := newProvisionEnv(t, nil)
	ctx := internalCtx()
	op, err := env.prov.Create(ctx, CreateRequest{
		Software: "paper", Version: "26.3", HeapMB: 1024, Autostart: false, Category: Temporary,
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if op.State != OpSucceeded {
		t.Fatalf("operation state = %s, want succeeded", op.State)
	}
	inst := env.instance(t, op.InstanceID)
	if inst.State != STOPPED {
		t.Fatalf("autostart=false must leave STOPPED, got %s", inst.State)
	}
	var countsRAM int
	if err := env.db.QueryRow(`SELECT counts_ram FROM reservations WHERE instance_id = ? AND released_at IS NULL`, inst.ID).
		Scan(&countsRAM); err != nil {
		t.Fatal(err)
	}
	if countsRAM != 0 {
		t.Fatalf("autostart=false must not count running RAM, counts_ram = %d", countsRAM)
	}
	if n := countRows(t, env.db, `SELECT COUNT(*) FROM ports WHERE instance_id = ?`, inst.ID); n != 1 {
		t.Fatalf("slot reservation = %d rows, want 1", n)
	}
	// autostart=false defers only the process start: the server directory is
	// fully provisioned, so a later start finds a real server.
	serverDir := filepath.Join(env.dataRoot, "instances", inst.ID, "server")
	for _, rel := range []string{"server.jar", "server.properties", "eula.txt", "plugins", "world", "logs"} {
		if _, err := os.Stat(filepath.Join(serverDir, rel)); err != nil {
			t.Errorf("autostart=false must still provision %s: %v", rel, err)
		}
	}

	if _, err := env.lc.Start(ctx, inst.ID); err != nil {
		t.Fatalf("start: %v", err)
	}
	if err := env.db.QueryRow(`SELECT counts_ram FROM reservations WHERE instance_id = ? AND released_at IS NULL`, inst.ID).
		Scan(&countsRAM); err != nil {
		t.Fatal(err)
	}
	if countsRAM != 1 {
		t.Fatalf("start must re-check and count RAM, counts_ram = %d", countsRAM)
	}
	if st := instanceState(t, env.db, inst.ID); st != READY {
		t.Fatalf("state after start = %s, want READY", st)
	}
}

// downloadMissingJar returns a server jar path that does not exist, so
// provisioning fails after the instance layout has been created.
type downloadMissingJar struct{ SoftwareSource }

func (downloadMissingJar) Download(context.Context, provision.Build) (string, error) {
	return filepath.Join(os.TempDir(), "mctest-no-such-server.jar"), nil
}

// TestFailedProvisionRecordsDirForCleanup: a provisioning failure after the
// layout was created must leave the dir on the row, or Destroy can never
// remove the orphaned tree (#164).
func TestFailedProvisionRecordsDirForCleanup(t *testing.T) {
	env := newProvisionEnv(t, nil)
	env.prov.cfg.Providers["paper"] = downloadMissingJar{env.prov.cfg.Providers["paper"]}
	ctx := internalCtx()
	req := CreateRequest{Software: "paper", Version: "26.3", HeapMB: 1024, Autostart: false, Category: Temporary}
	op, err := env.lc.Create(ctx, req)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	failed, err := env.prov.provisionStopped(ctx, op, req)
	if err != nil {
		t.Fatalf("provision: %v", err)
	}
	if failed.State != OpFailed {
		t.Fatalf("operation state = %s, want failed", failed.State)
	}
	inst := env.instance(t, failed.InstanceID)
	if inst.Dir == "" {
		t.Fatal("failed provisioning recorded no dir: destroy can never remove the created tree")
	}
	if _, err := env.lc.Destroy(ctx, inst.ID); err != nil {
		t.Fatalf("destroy after failed provisioning: %v", err)
	}
	if _, err := os.Stat(inst.Dir); !os.IsNotExist(err) {
		t.Fatalf("destroy left the provisioned tree behind: %v", err)
	}
}

// TestCreateStoppedProvisionFailureMarksFailed: a reservation-only create
// whose file provisioning fails must not stay STOPPED. STOPPED looks
// startable, but the failed operation released the slot and reservation, so
// the row must be FAILED instead (#163).
func TestCreateStoppedProvisionFailureMarksFailed(t *testing.T) {
	env := newProvisionEnv(t, nil)
	env.prov.cfg.Eula = func() (eula.Status, error) { return eula.Status{}, nil }
	op, err := env.prov.Create(internalCtx(), CreateRequest{
		Software: "paper", Version: "26.3", HeapMB: 1024, Autostart: false, Category: Temporary,
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if op.State != OpFailed {
		t.Fatalf("operation state = %s, want failed", op.State)
	}
	if op.Error == nil || op.Error.Code != "EULA_NOT_ACCEPTED" {
		t.Fatalf("operation error = %+v, want EULA_NOT_ACCEPTED", op.Error)
	}
	inst := env.instance(t, op.InstanceID)
	if inst.State != FAILED {
		t.Fatalf("instance state = %s, want FAILED: a failed provisioning must not look startable", inst.State)
	}
	if n := countRows(t, env.db, `SELECT COUNT(*) FROM reservations WHERE instance_id = ? AND released_at IS NULL`, inst.ID); n != 0 {
		t.Fatalf("held reservations after failed provisioning = %d, want 0", n)
	}
}

func TestCreateFailureKillsProcessAndReleasesSlot(t *testing.T) {
	env := newProvisionEnv(t, nil)
	ctx := internalCtx()

	var proc *fakeServerProcess
	env.prov.cfg.StartProcess = func(_ context.Context, inst Instance) (Process, error) {
		dir := inst.WorkingDir(env.dataRoot)
		logDir := filepath.Join(dir, "logs")
		if err := os.MkdirAll(logDir, 0o755); err != nil {
			return nil, err
		}
		// A server that never finishes booting: no Done ( line.
		if err := os.WriteFile(filepath.Join(logDir, "latest.log"),
			[]byte("[12:00:00] [Server thread/INFO]: Starting minecraft server version 1.21.11\n"), 0o644); err != nil {
			return nil, err
		}
		proc = &fakeServerProcess{dir: dir}
		return proc, nil
	}
	env.prov.cfg.Readiness.StartupTimeout = 100 * time.Millisecond

	op, err := env.prov.Create(ctx, CreateRequest{
		Software: "paper", Version: "26.3", HeapMB: 1024, Autostart: true, Category: Temporary,
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if op.State != OpFailed {
		t.Fatalf("operation state = %s, want failed", op.State)
	}
	inst := env.instance(t, op.InstanceID)
	if inst.State != FAILED {
		t.Fatalf("instance state = %s, want FAILED", inst.State)
	}
	if proc == nil || !proc.exit {
		t.Fatalf("the spawned process was not killed: %+v", proc)
	}
	if _, ok := env.lc.procs[inst.ID]; ok {
		t.Fatal("a failed create must not keep the process handle tracked")
	}
	if n := countRows(t, env.db, `SELECT COUNT(*) FROM ports WHERE instance_id = ?`, inst.ID); n != 0 {
		t.Fatalf("port rows after failed create = %d, want 0 (slot released)", n)
	}
	if n := countRows(t, env.db, `SELECT COUNT(*) FROM reservations WHERE instance_id = ? AND released_at IS NULL`, inst.ID); n != 0 {
		t.Fatalf("held reservations after failed create = %d, want 0", n)
	}
}

// create.go used to call GenerateOpsJSON(p.cfg.Ops, nil), which ignored the
// profile and always wrote []; a create must write the configured identities (#96).
func TestCreateGeneratesOpsFromProfile(t *testing.T) {
	env := newProvisionEnv(t, nil)
	env.prov.cfg.Ops = []string{"qcart"}
	ctx := internalCtx()

	op, err := env.prov.Create(ctx, CreateRequest{
		Software: "paper", Version: "26.3", HeapMB: 1024, Autostart: false, Category: Temporary,
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	inst := env.instance(t, op.InstanceID)
	raw, err := os.ReadFile(filepath.Join(inst.WorkingDir(env.dataRoot), "ops.json"))
	if err != nil {
		t.Fatal(err)
	}
	var entries []struct {
		UUID  string `json:"uuid"`
		Name  string `json:"name"`
		Level int    `json:"level"`
	}
	if err := json.Unmarshal(raw, &entries); err != nil {
		t.Fatalf("ops.json = %q: %v", raw, err)
	}
	if len(entries) != 1 || entries[0].Name != "qcart" || entries[0].UUID == "" || entries[0].Level != 4 {
		t.Fatalf("ops.json = %s, want one qcart entry with a UUID and level 4", raw)
	}
}

func TestCreateLeafEndToEnd(t *testing.T) {
	env := newProvisionEnv(t, []string{"[12:00:02] [Server thread/INFO]: [Essentials] Enabling Essentials v2.19.0"})
	ctx := internalCtx()

	if err := env.prov.cfg.Catalog.PutEntry(ctx, provision.Entry{
		Name: "Essentials", Version: "2.19", SourceURL: "https://example.invalid/essentials.jar",
		SHA256: "deadbeef", PluginSet: "testing",
		Compatibility: map[string]string{"1.21.11": provision.CompatVerified},
	}); err != nil {
		t.Fatal(err)
	}

	op, err := env.prov.Create(ctx, CreateRequest{
		Software: "leaf", Version: "1.21.11", HeapMB: 1024, Autostart: true, Category: Temporary,
		ExplicitPlugins: []string{"Essentials"},
	})
	if err != nil {
		t.Fatalf("leaf create: %v", err)
	}
	if op.State != OpSucceeded {
		t.Fatalf("operation state = %s, want succeeded (error %+v)", op.State, op.Error)
	}
	inst := env.instance(t, op.InstanceID)
	if inst.State != READY {
		t.Fatalf("leaf instance state = %s, want READY", inst.State)
	}
	if _, err := os.Stat(filepath.Join(inst.WorkingDir(env.dataRoot), "plugins", "Essentials-2.19.jar")); err != nil {
		t.Fatalf("plugin jar not installed: %v", err)
	}
	env.paper.mu.Lock()
	paperHits := len(env.paper.requests)
	env.paper.mu.Unlock()
	if paperHits != 0 {
		t.Fatalf("leaf create must never query the Paper host (%d requests)", paperHits)
	}

	plugins := &PluginSource{Lifecycle: env.lc, DataRoot: env.dataRoot}
	list, err := plugins.List(ctx, inst.ID)
	if err != nil {
		t.Fatal(err)
	}
	var essentials *PluginStatus
	for i := range list {
		if list[i].Name == "essentials" {
			essentials = &list[i]
		}
	}
	if essentials == nil || !essentials.Configured || !essentials.Enabled {
		t.Fatalf("plugin readiness record = %+v, want configured+enabled Essentials", list)
	}
}

func TestCreateWritesCraftwirePluginConfig(t *testing.T) {
	env := newProvisionEnv(t, []string{"[12:00:01] [Server thread/INFO]: [craftwire] Enabling craftwire v0.11.2.0"})
	// The fake server's "Done" lands immediately, but the env's default
	// 2s startup timeout is tight under load; widen it so this test
	// exercises config writing, not readiness timing.
	env.prov.cfg.Readiness.StartupTimeout = 10 * time.Second
	ctx := internalCtx()

	if err := env.prov.cfg.Catalog.PutEntry(ctx, provision.Entry{
		Name: "craftwire", Version: "0.11.2",
		SourceURL: "https://example.invalid/craftwire.jar",
		SHA256: "deadbeef",
		Compatibility: map[string]string{"1.21.11": provision.CompatVerified},
	}); err != nil {
		t.Fatal(err)
	}

	op, err := env.prov.Create(ctx, CreateRequest{
		Software: "leaf", Version: "1.21.11", HeapMB: 1024, Autostart: true, Category: Temporary,
		ExplicitPlugins: []string{"craftwire"},
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if op.State != OpSucceeded {
		t.Fatalf("operation state = %s, want succeeded", op.State)
	}
	inst := env.instance(t, op.InstanceID)
	if inst.State != READY {
		t.Fatalf("instance state = %s, want READY", inst.State)
	}

	path := filepath.Join(inst.WorkingDir(env.dataRoot), "plugins", "Craftwire", "config.yml")
	cfg, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("craftwire config.yml not written on create: %v", err)
	}
	short := inst.ID
	if len(short) > 8 {
		short = short[:8]
	}
	want := fmt.Sprintf("instance-name: %q\n", fmt.Sprintf("%d-%s", inst.Slot.Index, short))
	if !strings.Contains(string(cfg), want) {
		t.Fatalf("config.yml = %q, want instance-name %q", string(cfg), want)
	}
}

func TestPlayerSourceListParsesConsole(t *testing.T) {
	env := newProvisionEnv(t, nil)
	ctx := internalCtx()
	root := filepath.Join(env.dataRoot, "instances", "inst-1")
	seedInstance(t, env.db, "inst-1", READY, Temporary, "user", PreserveManual, root)
	seedOperation(t, env.db, "op-1", "create", "inst-1", OpSucceeded, "none")
	if _, err := env.db.Exec(`INSERT INTO ports(instance_id, slot, game, devmcp, paperws) VALUES ('inst-1', 1, 25567, 25375, 25576)`); err != nil {
		t.Fatal(err)
	}

	logPath := filepath.Join(root, "server", "logs", "latest.log")
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(logPath, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	proc := &fakeServerProcess{console: func(cmd string) {
		if cmd == "list" {
			appendLog(t, logPath, "[12:00:05] [Server thread/INFO]: There are 2 of a max of 20 players online: Alice, Bob\n")
		}
	}}
	env.lc.procs["inst-1"] = proc

	src := &PlayerSource{Lifecycle: env.lc, DataRoot: env.dataRoot, MaxAge: time.Minute, QueryTimeout: time.Second}
	players, err := src.List(ctx, "inst-1")
	if err != nil {
		t.Fatalf("list players: %v", err)
	}
	if len(players) != 2 || players[0].Name != "Alice" || players[1].Name != "Bob" {
		t.Fatalf("players = %+v, want Alice, Bob", players)
	}

	if _, err := env.db.Exec(`UPDATE instances SET state = 'STOPPED' WHERE id = 'inst-1'`); err != nil {
		t.Fatal(err)
	}
	if _, err := src.List(ctx, "inst-1"); err == nil || !strings.Contains(err.Error(), "INVALID_STATE") {
		t.Fatalf("stopped instance: %v, want INVALID_STATE", err)
	}
}
