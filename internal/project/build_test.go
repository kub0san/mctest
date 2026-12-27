package project

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"mctest/internal/daemon/auth"
	"mctest/internal/fsutil"
	"mctest/internal/instance/winproc"
	"mctest/internal/store"

	"database/sql"
)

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

// projectDir creates a registered project layout with a build/libs dir.
func projectDir(t *testing.T, name string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), name)
	if err := os.MkdirAll(filepath.Join(dir, "build", "libs"), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

func newProjects(t *testing.T, dirs ...string) *Projects {
	t.Helper()
	db, _ := newTestDB(t)
	return NewProjects(Config{DB: db, Registry: NewRegistry(dirs)})
}

func adminCtx() context.Context {
	return auth.WithInternalPrincipal(context.Background(), "test")
}

// canonical resolves a test path the way the service records it.
func canonical(t *testing.T, path string) string {
	t.Helper()
	c, err := fsutil.CanonicalPath(path)
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Clean(c)
}

// fakeProc is a contained build process whose stdio the test drives.
type fakeProc struct {
	stdoutR *io.PipeReader
	stdoutW *io.PipeWriter
	stderrR *io.PipeReader
	stderrW *io.PipeWriter
	release chan struct{}
	once    sync.Once
	code    int
}

func newFakeProc() *fakeProc {
	or, ow := io.Pipe()
	er, ew := io.Pipe()
	return &fakeProc{stdoutR: or, stdoutW: ow, stderrR: er, stderrW: ew, release: make(chan struct{})}
}

func (f *fakeProc) PID() uint32                  { return 4242 }
func (f *fakeProc) Stdout() io.ReadCloser        { return f.stdoutR }
func (f *fakeProc) Stderr() io.ReadCloser        { return f.stderrR }
func (f *fakeProc) WaitExit(time.Duration) error { <-f.release; return nil }
func (f *fakeProc) ExitCode() (int, bool)        { return f.code, true }
func (f *fakeProc) KillJob() error               { f.finish(1); return nil }

// CloseJob models kill-on-close: the whole fake tree dies.
func (f *fakeProc) CloseJob() { f.finish(1) }

// Close mirrors winproc.Proc: it releases the handles (which unblocks a wait)
// and closes the pipes.
func (f *fakeProc) Close() {
	f.once.Do(func() { close(f.release) })
	f.stdoutR.Close()
	f.stderrR.Close()
	f.stdoutW.Close()
	f.stderrW.Close()
}

func (f *fakeProc) finish(code int) {
	f.code = code
	f.once.Do(func() { close(f.release) })
	f.stdoutW.Close()
	f.stderrW.Close()
}

// fakeLaunch runs fn in a goroutine while Build reads the process output.
func fakeLaunch(fn func(dir string) []string) func(winproc.LaunchOpts) (BuildProcess, error) {
	return func(o winproc.LaunchOpts) (BuildProcess, error) {
		proc := newFakeProc()
		go func() {
			for _, line := range fn(o.Dir) {
				io.WriteString(proc.stdoutW, line)
			}
			proc.finish(0)
		}()
		return proc, nil
	}
}

func TestRegistryDefaults(t *testing.T) {
	r := NewRegistry([]string{`C:\Projects\pvp-core`})
	e, ok := r.Get("PVP-CORE")
	if !ok {
		t.Fatal("entry not found by case-insensitive id")
	}
	if e.Task != DefaultTask || e.JarGlob != DefaultJarGlob || e.Timeout != DefaultTimeout {
		t.Fatalf("defaults not applied: %+v", e)
	}
	if _, ok := r.Get("nope"); ok {
		t.Fatal("unknown project matched")
	}
}

func TestAgentBuildNeedsAllowBuild(t *testing.T) {
	dir := projectDir(t, "pvp-core")
	p := newProjects(t, dir)
	jar := filepath.Join(dir, "build", "libs", "pvp-core-1.0.jar")
	p.Launch = fakeLaunch(func(string) []string {
		os.WriteFile(jar, []byte("jar-v1"), 0o644)
		return []string{"BUILD SUCCESSFUL\n"}
	})

	agent := auth.WithPrincipal(context.Background(), auth.Principal{Class: "agent", CredentialID: "c1", SessionID: "s1"})
	if _, err := p.Build(agent, "pvp-core"); auth.CodeOf(err) != "FORBIDDEN_SCOPE" {
		t.Fatalf("agent without allow_build: code = %q, err = %v", auth.CodeOf(err), err)
	}

	allowed := auth.WithPrincipal(context.Background(), auth.Principal{Class: "agent", CredentialID: "c1", SessionID: "s1", AllowBuild: true})
	art, err := p.Build(allowed, "pvp-core")
	if err != nil {
		t.Fatal(err)
	}
	if art.SHA256 == "" || !strings.EqualFold(filepath.Clean(art.Path), canonical(t, jar)) {
		t.Fatalf("artifact = %+v, want the built jar %s", art, jar)
	}
}

func TestExactlyOneNewArtifact(t *testing.T) {
	dir := projectDir(t, "pvp-core")
	libs := filepath.Join(dir, "build", "libs")
	if err := os.WriteFile(filepath.Join(libs, "stale.jar"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}

	// One new jar next to an unchanged stale one: the new one is selected.
	p := newProjects(t, dir)
	fresh := filepath.Join(libs, "fresh.jar")
	p.Launch = fakeLaunch(func(string) []string {
		os.WriteFile(fresh, []byte("new"), 0o644)
		return nil
	})
	art, err := p.Build(adminCtx(), "pvp-core")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.EqualFold(filepath.Clean(art.Path), canonical(t, fresh)) {
		t.Fatalf("selected %s, want %s (never a stale jar)", art.Path, fresh)
	}

	// Nothing new: ambiguous, never the stale jar.
	pNone := newProjects(t, dir)
	pNone.Launch = fakeLaunch(func(string) []string { return nil })
	if _, err := pNone.Build(adminCtx(), "pvp-core"); auth.CodeOf(err) != "AMBIGUOUS_BUILD_OUTPUT" {
		t.Fatalf("no new artifact: code = %q, err = %v", auth.CodeOf(err), err)
	}

	// Two new jars: ambiguous.
	pTwo := newProjects(t, dir)
	pTwo.Launch = fakeLaunch(func(string) []string {
		os.WriteFile(filepath.Join(libs, "a.jar"), []byte("a"), 0o644)
		os.WriteFile(filepath.Join(libs, "b.jar"), []byte("b"), 0o644)
		return nil
	})
	if _, err := pTwo.Build(adminCtx(), "pvp-core"); auth.CodeOf(err) != "AMBIGUOUS_BUILD_OUTPUT" {
		t.Fatalf("two new artifacts: code = %q, err = %v", auth.CodeOf(err), err)
	}
}

// TestProjectBuildRetentionKeepsLatest (#204): the project_builds history is
// pruned to the configured per-project count after every recorded build.
func TestProjectBuildRetentionKeepsLatest(t *testing.T) {
	dir := projectDir(t, "pvp-core")
	db, _ := newTestDB(t)
	p := NewProjects(Config{DB: db, Registry: NewRegistry([]string{dir}), MaxBuildsPerProject: 2})
	jar := filepath.Join(dir, "build", "libs", "pvp-core.jar")

	var shas []string
	for i := 0; i < 3; i++ {
		content := fmt.Sprintf("jar-%d", i)
		p.Launch = fakeLaunch(func(string) []string {
			os.WriteFile(jar, []byte(content), 0o644)
			return nil
		})
		art, err := p.Build(adminCtx(), "pvp-core")
		if err != nil {
			t.Fatal(err)
		}
		shas = append(shas, art.SHA256)
	}

	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM project_builds`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("kept %d build rows, want 2", n)
	}
	var kept string
	if err := db.QueryRow(`SELECT sha256 FROM project_builds ORDER BY created_at DESC, rowid DESC LIMIT 1`).Scan(&kept); err != nil {
		t.Fatal(err)
	}
	if kept != shas[2] {
		t.Fatalf("kept newest %s, want %s", kept, shas[2])
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM project_builds WHERE sha256 = ?`, shas[0]).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatal("the oldest build was not pruned")
	}
}

// TestRecordedBuildLogIsCapped (#204): the 1 MiB bound holds at the storage
// boundary, not only in the build's ring buffer.
func TestRecordedBuildLogIsCapped(t *testing.T) {
	db, _ := newTestDB(t)
	p := NewProjects(Config{DB: db})
	err := p.recordArtifact(context.Background(), BuildArtifact{
		ID: "b1", ProjectID: "pvp-core", SHA256: "sha", Path: "pvp-core.jar", Size: 1,
		Log: strings.Repeat("x", maxBuildLogBytes+10), CreatedAt: time.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}
	var got int
	if err := db.QueryRow(`SELECT length(log) FROM project_builds WHERE id = 'b1'`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != maxBuildLogBytes {
		t.Fatalf("stored log = %d bytes, want the %d cap", got, maxBuildLogBytes)
	}
}

// TestDefaultGlobPrefersPlainArtifact (#201): Gradle's sources/javadoc/dev
// classifier jars sit next to the main jar and must not make the build
// ambiguous. An explicit glob is still honoured verbatim.
func TestDefaultGlobPrefersPlainArtifact(t *testing.T) {
	dir := projectDir(t, "pvp-core")
	libs := filepath.Join(dir, "build", "libs")
	main := filepath.Join(libs, "pvp-core-1.0.jar")
	p := newProjects(t, dir)
	p.Launch = fakeLaunch(func(string) []string {
		for _, name := range []string{
			"pvp-core-1.0.jar",
			"pvp-core-1.0-sources.jar",
			"pvp-core-1.0-javadoc.jar",
			"pvp-core-1.0-dev.jar",
			"pvp-core-1.0-plain.jar",
		} {
			if err := os.WriteFile(filepath.Join(libs, name), []byte(name), 0o644); err != nil {
				t.Error(err)
			}
		}
		return nil
	})
	art, err := p.Build(adminCtx(), "pvp-core")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.EqualFold(filepath.Clean(art.Path), canonical(t, main)) {
		t.Fatalf("selected %s, want the plain artifact %s", art.Path, main)
	}
}

func buildWinLaunchHelper(t *testing.T) string {
	t.Helper()
	exe := filepath.Join(t.TempDir(), "helper.exe")
	cmd := exec.Command("go", "build", "-o", exe, "mctest/docs/probes/winlaunch/helper")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build helper: %v\n%s", err, out)
	}
	return exe
}

// noCloseProc keeps the job handle open so the test can inspect the tree
// after Build returned.
type noCloseProc struct{ *winproc.Proc }

func (noCloseProc) Close() {}

func TestDaemonShutdownDuringBuildKillsTree(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Job Object containment is Windows-only")
	}
	exe := buildWinLaunchHelper(t)
	dir := projectDir(t, "pvp-core")
	p := newProjects(t, dir)

	var launched *winproc.Proc
	p.Launch = func(winproc.LaunchOpts) (BuildProcess, error) {
		proc, err := winproc.Launch(winproc.LaunchOpts{Exe: exe})
		if err != nil {
			return nil, err
		}
		launched = proc
		return noCloseProc{proc}, nil
	}
	t.Cleanup(func() {
		if launched != nil {
			launched.Close()
		}
	})

	ctx, cancel := context.WithCancel(adminCtx())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := p.Build(ctx, "pvp-core")
		done <- err
	}()

	// The helper spawns its descendant immediately: wait until both are in
	// the same Job Object.
	deadline := time.Now().Add(15 * time.Second)
	for {
		if launched != nil {
			pids, err := launched.JobPIDs()
			if err != nil {
				t.Fatal(err)
			}
			if len(pids) >= 2 {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("job never held the process tree")
		}
		time.Sleep(20 * time.Millisecond)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("Build did not return after shutdown")
	}

	deadline = time.Now().Add(5 * time.Second)
	for {
		pids, err := launched.JobPIDs()
		if err != nil {
			t.Fatal(err)
		}
		if len(pids) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("descendants survived shutdown: %v", pids)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestBuildLogsAreBoundedAndRedacted(t *testing.T) {
	dir := projectDir(t, "pvp-core")
	p := newProjects(t, dir)
	t.Setenv("MCTEST_TEST_API_TOKEN", "supersecret-token-value")
	const token = "ghp_abcdefghijklmnopqrstuvwxyz0123456789"
	jar := filepath.Join(dir, "build", "libs", "a.jar")

	p.Launch = func(winproc.LaunchOpts) (BuildProcess, error) {
		proc := newFakeProc()
		go func() {
			io.WriteString(proc.stdoutW, strings.Repeat("x", maxBuildLogBytes*2))
			fmt.Fprintf(proc.stdoutW, "\ntoken=%s env=%s\n", token, os.Getenv("MCTEST_TEST_API_TOKEN"))
			os.WriteFile(jar, []byte("jar"), 0o644)
			proc.finish(0)
		}()
		return proc, nil
	}

	art, err := p.Build(adminCtx(), "pvp-core")
	if err != nil {
		t.Fatal(err)
	}
	if len(art.Log) > maxBuildLogBytes {
		t.Fatalf("log is %d bytes, cap is %d", len(art.Log), maxBuildLogBytes)
	}
	if strings.Contains(art.Log, token) || strings.Contains(art.Log, "supersecret") {
		t.Fatal("secret leaked into the operation log")
	}
	if !strings.Contains(art.Log, "[REDACTED]") {
		t.Fatal("no redaction marker in the log")
	}
}

func TestProjectPathValidation(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("junctions are Windows-only")
	}
	outside := t.TempDir()
	root := t.TempDir()
	link := filepath.Join(root, "proj")
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", link, outside).CombinedOutput(); err != nil {
		t.Fatalf("create junction: %v (%s)", err, out)
	}
	t.Cleanup(func() { os.Remove(link) })

	p := newProjects(t, link)
	p.Launch = fakeLaunch(func(string) []string { return nil })
	_, err := p.Build(adminCtx(), "proj")
	if auth.CodeOf(err) != "FORBIDDEN_PATH" {
		t.Fatalf("registry dir through a reparse point: code = %q, err = %v", auth.CodeOf(err), err)
	}
}

func TestMaxConcurrentBuildsIsOne(t *testing.T) {
	dir := projectDir(t, "pvp-core")
	p := newProjects(t, dir)

	var mu sync.Mutex
	active, peak := 0, 0
	release := make(chan struct{})
	var n int32
	p.Launch = func(winproc.LaunchOpts) (BuildProcess, error) {
		mu.Lock()
		active++
		if active > peak {
			peak = active
		}
		mu.Unlock()
		proc := newFakeProc()
		go func() {
			<-release
			name := fmt.Sprintf("jar-%d.jar", atomic.AddInt32(&n, 1))
			os.WriteFile(filepath.Join(dir, "build", "libs", name), []byte(name), 0o644)
			proc.finish(0)
			mu.Lock()
			active--
			mu.Unlock()
		}()
		return proc, nil
	}

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := p.Build(adminCtx(), "pvp-core")
			errs <- err
		}()
	}

	deadline := time.Now().Add(10 * time.Second)
	for {
		mu.Lock()
		a := active
		mu.Unlock()
		if a == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("first build never launched")
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond) // give the second build a chance to (wrongly) launch
	mu.Lock()
	got := peak
	mu.Unlock()
	if got != 1 {
		t.Fatalf("peak concurrent builds = %d, want 1", got)
	}

	close(release)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestRegistryMergesOverrides(t *testing.T) {
	r := NewRegistry([]string{`C:\Projects\pvp-core`, `C:\Projects\login-core`}).WithOverrides(map[string]Override{
		`c:\projects\PVP-CORE`: {Task: "clean build", Timeout: 15 * time.Minute},
	})
	e, ok := r.Get("pvp-core")
	if !ok {
		t.Fatal("pvp-core missing")
	}
	if e.Task != "clean build" || e.Timeout != 15*time.Minute || e.JarGlob != DefaultJarGlob {
		t.Fatalf("overridden entry = %+v", e)
	}
	l, _ := r.Get("login-core")
	if l.Task != DefaultTask || l.Timeout != DefaultTimeout {
		t.Fatalf("un-overridden entry = %+v", l)
	}
}

// heldPipeProc models a descendant that inherited the wrapper's stdout handle:
// the parent closes its own handles but the pipe stays open.
type heldPipeProc struct{ *fakeProc }

func (h heldPipeProc) Close() {
	h.stdoutR.Close()
	h.stderrR.Close()
}

func TestBuildDrainsAfterDescendantHoldsPipe(t *testing.T) {
	dir := projectDir(t, "pvp-core")
	p := newProjects(t, dir)
	jar := filepath.Join(dir, "build", "libs", "a.jar")
	base := newFakeProc()
	defer base.stdoutW.Close() // the "descendant" releases it only later

	p.Launch = func(winproc.LaunchOpts) (BuildProcess, error) {
		go func() {
			io.WriteString(base.stdoutW, "BUILD SUCCESSFUL\n")
			os.WriteFile(jar, []byte("jar"), 0o644)
			close(base.release) // the wrapper exits; the descendant keeps the handle
		}()
		return heldPipeProc{base}, nil
	}

	done := make(chan error, 1)
	go func() {
		_, err := p.Build(adminCtx(), "pvp-core")
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Build hung draining the pipes held by a descendant")
	}
}

type failingKillProc struct{ *fakeProc }

func (f failingKillProc) KillJob() error { return errors.New("access denied") }

// killFailProc observes job-handle closure and wait completion.
type killFailProc struct {
	*fakeProc
	jobClosed chan struct{}
	waited    chan struct{}
}

func newKillFailProc() *killFailProc {
	return &killFailProc{fakeProc: newFakeProc(), jobClosed: make(chan struct{}), waited: make(chan struct{})}
}

func (f *killFailProc) KillJob() error { return errors.New("access denied") }

// CloseJob models kill-on-close: the whole tree dies, so the wait completes.
func (f *killFailProc) CloseJob() {
	select {
	case <-f.jobClosed:
	default:
		close(f.jobClosed)
		f.fakeProc.CloseJob()
	}
}

func (f *killFailProc) WaitExit(d time.Duration) error {
	err := f.fakeProc.WaitExit(d)
	close(f.waited)
	return err
}

// TestBuildFailedKillClosesJobAndWaits: when KillJob fails, closing the job
// handle still kills the tree (kill-on-close), and the build must not return
// (releasing the semaphore) before the wait sees the tree gone.
func TestBuildFailedKillClosesJobAndWaits(t *testing.T) {
	dir := projectDir(t, "pvp-core")
	p := newProjects(t, dir)
	proc := newKillFailProc()
	oldWait := killWaitTimeout
	killWaitTimeout = 500 * time.Millisecond
	t.Cleanup(func() {
		killWaitTimeout = oldWait
		proc.fakeProc.Close()
	})
	p.Launch = func(winproc.LaunchOpts) (BuildProcess, error) { return proc, nil }

	ctx, cancel := context.WithCancel(adminCtx())
	done := make(chan error, 1)
	go func() {
		_, err := p.Build(ctx, "pvp-core")
		done <- err
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		if auth.CodeOf(err) != "BUILD_KILL_FAILED" {
			t.Fatalf("code = %q, err = %v", auth.CodeOf(err), err)
		}
		select {
		case <-proc.jobClosed:
		default:
			t.Fatal("job handle was not closed after a failed kill (kill-on-close never fires)")
		}
		select {
		case <-proc.waited:
		default:
			t.Fatal("build returned before the wait completed: the tree may still run while the semaphore is free")
		}
	case <-time.After(15 * time.Second):
		t.Fatal("Build hung")
	}
}

func TestBuildKillFailureIsReported(t *testing.T) {
	dir := projectDir(t, "pvp-core")
	p := newProjects(t, dir)
	base := newFakeProc()
	oldWait := killWaitTimeout
	killWaitTimeout = 200 * time.Millisecond
	t.Cleanup(func() {
		killWaitTimeout = oldWait
		base.Close() // release the wait goroutine left behind by the failed kill
	})
	p.Launch = func(winproc.LaunchOpts) (BuildProcess, error) { return failingKillProc{base}, nil }

	ctx, cancel := context.WithCancel(adminCtx())
	done := make(chan error, 1)
	go func() {
		_, err := p.Build(ctx, "pvp-core")
		done <- err
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		if auth.CodeOf(err) != "BUILD_KILL_FAILED" {
			t.Fatalf("code = %q, err = %v", auth.CodeOf(err), err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Build hung after KillJob failed")
	}
}

// TestDefaultCommandDisablesGradleDaemon (#65): the build must not reuse an
// external Gradle daemon that would outlive the Job Object kill on timeout.
func TestDefaultCommandDisablesGradleDaemon(t *testing.T) {
	dir := t.TempDir()
	_, args := defaultCommand(Entry{Dir: dir, Task: "clean build"})
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "--no-daemon") {
		t.Fatalf("default command args = %q, want --no-daemon", joined)
	}
	if !strings.Contains(joined, "clean build") {
		t.Fatalf("default command args = %q, want the entry task", joined)
	}
}

// TestJarGlobContainedAndStructured (#71): parent escapes are refused before
// hashing outside files, and malformed patterns return a coded error.
func TestJarGlobContainedAndStructured(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "proj")
	if err := os.MkdirAll(filepath.Join(root, "build", "libs"), 0o755); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(base, "outside")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "secret.jar"), []byte("outside"), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := snapshotJars(root, "../outside/*.jar"); auth.CodeOf(err) != "FORBIDDEN_PATH" {
		t.Fatalf("escaping glob: code = %q, err = %v", auth.CodeOf(err), err)
	}
	if _, err := snapshotJars(root, "["); auth.CodeOf(err) != "INVALID_REQUEST" {
		t.Fatalf("malformed glob: code = %q, err = %v", auth.CodeOf(err), err)
	}
	if _, err := snapshotJars(root, filepath.Join(outside, "*.jar")); auth.CodeOf(err) != "FORBIDDEN_PATH" {
		t.Fatalf("absolute glob: code = %q, err = %v", auth.CodeOf(err), err)
	}
}

// TestBuildRedactsFileSourcedAndBoundarySecrets (#72): secrets from
// gradle.properties/local.properties are redacted, and a token straddling the
// 1 MiB log cap is redacted before truncation.
func TestBuildRedactsFileSourcedAndBoundarySecrets(t *testing.T) {
	dir := projectDir(t, "pvp-core")
	p := newProjects(t, dir)
	secret := "file-sourced-secret-value"
	if err := os.WriteFile(filepath.Join(dir, "local.properties"), []byte("signing.password="+secret+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	const token = "ghp_abcdefghijklmnopqrstuvwxyz0123456789"
	jar := filepath.Join(dir, "build", "libs", "a.jar")
	p.Launch = func(winproc.LaunchOpts) (BuildProcess, error) {
		proc := newFakeProc()
		go func() {
			io.WriteString(proc.stdoutW, strings.Repeat("x", maxBuildLogBytes-10))
			io.WriteString(proc.stdoutW, token+"\nlocal="+secret+"\n")
			os.WriteFile(jar, []byte("jar"), 0o644)
			proc.finish(0)
		}()
		return proc, nil
	}
	art, err := p.Build(adminCtx(), "pvp-core")
	if err != nil {
		t.Fatal(err)
	}
	if len(art.Log) > maxBuildLogBytes {
		t.Fatalf("log is %d bytes, cap is %d", len(art.Log), maxBuildLogBytes)
	}
	if strings.Contains(art.Log, token) || strings.Contains(art.Log, secret) {
		t.Fatal("secret leaked into the operation log")
	}
	if !strings.Contains(art.Log, "[REDACTED]") {
		t.Fatal("no redaction marker in the log")
	}
}
