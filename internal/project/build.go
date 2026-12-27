package project

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"mctest/internal/baseline"
	"mctest/internal/daemon/auth"
	"mctest/internal/fsutil"
	"mctest/internal/instance"
	"mctest/internal/instance/winproc"
	"mctest/internal/provision"
)

// maxBuildLogBytes bounds the captured build output kept on the record (1 MiB).
const maxBuildLogBytes = 1 << 20

// BuildProcess is the subset of a contained child process a build drives.
// *winproc.Proc satisfies it; tests use fakes.
type BuildProcess interface {
	PID() uint32
	Stdout() io.ReadCloser
	Stderr() io.ReadCloser
	WaitExit(timeout time.Duration) error
	ExitCode() (int, bool)
	KillJob() error
	// CloseJob releases the job handle only (kill-on-close), leaving the
	// process handle to the wait. *winproc.Proc implements it.
	CloseJob()
	Close()
}

// Config wires the project service.
type Config struct {
	DB        *sql.DB
	Refs      *baseline.ArtifactRefs
	Lifecycle *instance.Lifecycle
	DataRoot  string
	Registry  Registry

	// MaxConcurrentBuilds is the build semaphore size (config, default 1).
	MaxConcurrentBuilds int
	// MaxBuildsPerProject keeps the latest N build records per project
	// (retention_max_project_builds); zero disables pruning.
	MaxBuildsPerProject int
	// Java resolves the runtime for the deploy bytecode floor.
	Java *provision.JavaMgr
	// ApprovedRoots and CacheDir enable the custom-JAR route on deploy.
	ApprovedRoots []string
	CacheDir      string
}

// Projects builds registered projects and deploys their artifacts.
type Projects struct {
	DB        *sql.DB
	Refs      *baseline.ArtifactRefs
	Lifecycle *instance.Lifecycle
	DataRoot  string
	Registry  Registry
	Java      *provision.JavaMgr

	// MaxBuildsPerProject bounds the project_builds history; zero keeps all.
	MaxBuildsPerProject int

	ApprovedRoots []string
	CacheDir      string

	// ReadinessConfig tunes the post-restart enable assessment. Its Plugins
	// are filled in with the deployed plugin.
	ReadinessConfig instance.ReadinessConfig

	// Seams; nil means the production default. Tests set them.
	Launch        func(winproc.LaunchOpts) (BuildProcess, error)
	Command       func(Entry) (exe string, args []string)
	RuntimeMajor  func(instance.Instance) (int, error)
	Restart       func(ctx context.Context, instanceID string) (instance.Operation, error)
	VerifyEnabled func(ctx context.Context, inst instance.Instance, pluginName string) error
	Rename        func(oldpath, newpath string) error

	sem chan struct{}
}

// NewProjects builds the service with the build semaphore sized from config.
func NewProjects(cfg Config) *Projects {
	n := cfg.MaxConcurrentBuilds
	if n < 1 {
		n = 1
	}
	return &Projects{
		DB:                  cfg.DB,
		Refs:                cfg.Refs,
		Lifecycle:           cfg.Lifecycle,
		DataRoot:            cfg.DataRoot,
		Registry:            cfg.Registry,
		Java:                cfg.Java,
		MaxBuildsPerProject: cfg.MaxBuildsPerProject,
		ApprovedRoots:       cfg.ApprovedRoots,
		CacheDir:            cfg.CacheDir,
		sem:                 make(chan struct{}, n),
	}
}

// List returns the registered projects (GET /projects).
func (p *Projects) List() []Entry { return p.Registry.List() }

// Build runs the registered project's Gradle task under Job Object
// containment, then selects the exactly-one new or changed jar as the
// deployable artifact. A stale jar is never returned.
func (p *Projects) Build(ctx context.Context, id string) (BuildArtifact, error) {
	principal, ok := auth.PrincipalFrom(ctx)
	if !ok {
		return BuildArtifact{}, auth.Coded("FORBIDDEN", "authentication required")
	}
	if !principal.Internal && principal.Class != "admin" && !(principal.Class == "agent" && principal.AllowBuild) {
		return BuildArtifact{}, auth.Coded("FORBIDDEN_SCOPE", "build requires an admin credential or an agent with allow_build")
	}
	entry, ok := p.Registry.Get(id)
	if !ok {
		return BuildArtifact{}, auth.Coded("NOT_FOUND", "project %q is not registered", id)
	}
	root, err := canonicalProjectRoot(entry.Dir)
	if err != nil {
		return BuildArtifact{}, err
	}

	select {
	case p.sem <- struct{}{}:
		defer func() { <-p.sem }()
	case <-ctx.Done():
		return BuildArtifact{}, ctx.Err()
	}

	before, err := snapshotJars(root, entry.JarGlob)
	if err != nil {
		return BuildArtifact{}, err
	}

	logText, err := p.runBuild(ctx, entry)
	if err != nil {
		return BuildArtifact{}, err
	}

	after, err := snapshotJars(root, entry.JarGlob)
	if err != nil {
		return BuildArtifact{}, err
	}
	changed := changedJars(before, after)
	if entry.JarGlob == DefaultJarGlob {
		changed = plainArtifacts(changed)
	}
	if len(changed) != 1 {
		return BuildArtifact{}, auth.Coded("AMBIGUOUS_BUILD_OUTPUT",
			"build of %s produced %d new or changed artifacts matching %s; exactly one is required (%s)",
			id, len(changed), entry.JarGlob, candidateList(changed))
	}

	jar := changed[0]
	canon, err := fsutil.CanonicalPath(jar.Path)
	if err != nil {
		return BuildArtifact{}, auth.Coded("FORBIDDEN_PATH", "resolve build output %s: %v", jar.Path, err)
	}
	if err := fsutil.CheckContained(root, canon); err != nil {
		return BuildArtifact{}, auth.Coded("FORBIDDEN_PATH", "build output %s escapes the project root: %v", jar.Path, err)
	}

	art := BuildArtifact{
		ID:        newID(),
		ProjectID: id,
		SHA256:    jar.SHA256,
		Path:      canon,
		Size:      jar.Size,
		Log:       logText,
		CreatedAt: time.Now().UTC(),
	}
	if err := p.recordArtifact(ctx, art); err != nil {
		return BuildArtifact{}, err
	}
	return art, nil
}

// canonicalProjectRoot rejects a registry dir that resolves elsewhere through
// a reparse point: builds run only in the registered, real directory.
func canonicalProjectRoot(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", auth.Coded("FORBIDDEN_PATH", "project dir %s: %v", dir, err)
	}
	canon, err := fsutil.CanonicalPath(abs)
	if err != nil {
		return "", auth.Coded("FORBIDDEN_PATH", "project dir %s: %v", dir, err)
	}
	fi, err := os.Stat(canon)
	if err != nil || !fi.IsDir() {
		return "", auth.Coded("FORBIDDEN_PATH", "project dir %s is not a directory", dir)
	}
	// A reparse point at the final component makes canon differ from the
	// canonical parent plus the base name. Comparing against the parent also
	// tolerates 8.3/short-name forms elsewhere in the path.
	canonParent, err := fsutil.CanonicalPath(filepath.Dir(abs))
	if err != nil {
		return "", auth.Coded("FORBIDDEN_PATH", "project dir %s: %v", dir, err)
	}
	expected := filepath.Join(canonParent, filepath.Base(abs))
	if !strings.EqualFold(filepath.Clean(canon), filepath.Clean(expected)) {
		return "", auth.Coded("FORBIDDEN_PATH", "project dir %s resolves through a reparse point to %s", abs, canon)
	}
	return canon, nil
}

// killWaitTimeout bounds how long a kill waits for the process to report exit.
// It is a var so tests can shorten it.
var killWaitTimeout = 10 * time.Second

// runBuild launches the wrapper contained, captures bounded output and kills
// the whole tree on context cancellation or timeout.
func (p *Projects) runBuild(ctx context.Context, entry Entry) (string, error) {
	command := p.Command
	if command == nil {
		command = defaultCommand
	}
	exe, args := command(entry)
	launch := p.Launch
	if launch == nil {
		launch = func(o winproc.LaunchOpts) (BuildProcess, error) { return winproc.Launch(o) }
	}
	proc, err := launch(winproc.LaunchOpts{Exe: exe, Args: args, Dir: entry.Dir})
	if err != nil {
		return "", auth.Coded("BUILD_FAILED", "launch gradle in %s: %v", entry.Dir, err)
	}

	var ring logRing
	// Keep a small overlap beyond the recorded cap so a secret split by the
	// 1 MiB boundary is still whole when redaction runs (#72).
	ring.max = maxBuildLogBytes + redactOverlap
	var wg sync.WaitGroup
	copyStream := func(r io.ReadCloser) {
		defer wg.Done()
		if r != nil {
			io.Copy(&ring, r)
		}
	}
	wg.Add(2)
	go copyStream(proc.Stdout())
	go copyStream(proc.Stderr())

	// The wait goroutine owns the process handle: it reads the exit status and
	// closes exactly once, only after the wait has completed. Self has no other
	// Close, so a handle is never closed while WaitForSingleObject is using it.
	type waitResult struct {
		err   error
		code  int
		known bool
	}
	waitCh := make(chan waitResult, 1)
	go func() {
		err := proc.WaitExit(-1)
		code, known := proc.ExitCode()
		proc.Close()
		waitCh <- waitResult{err: err, code: code, known: known}
	}()
	timer := time.NewTimer(entry.Timeout)
	defer timer.Stop()

	var (
		killed   bool
		timedOut bool
		killErr  error
		res      waitResult
	)
	select {
	case <-ctx.Done():
		killed = true
		killErr = proc.KillJob()
	case <-timer.C:
		killed, timedOut = true, true
		killErr = proc.KillJob()
	case res = <-waitCh:
	}

	if killed {
		if killErr != nil {
			// TerminateJobObject failed, but the job is kill-on-close:
			// releasing the job handle kills the tree, and the wait goroutine
			// can then finish and release the process handle itself.
			proc.CloseJob()
		}
		select {
		case res = <-waitCh:
		case <-time.After(killWaitTimeout):
			res.err = fmt.Errorf("process did not exit within %s after the kill", killWaitTimeout)
		}
	}

	// Drain boundedly: the wait goroutine closes the pipes once the process
	// exits, but a descendant (a Gradle daemon) may hold the inherited handles
	// longer. Never block the build (and its semaphore) on that.
	drained := make(chan struct{})
	go func() { wg.Wait(); close(drained) }()
	select {
	case <-drained:
	case <-time.After(killWaitTimeout):
	}
	logText := trimLog(redactLog(ring.String(), entry.Dir), maxBuildLogBytes)

	if killed {
		if killErr != nil {
			return logText, auth.Coded("BUILD_KILL_FAILED",
				"could not terminate the build tree: %v (wait: %v): %s", killErr, res.err, tail(logText, 4096))
		}
		if timedOut {
			return logText, auth.Coded("BUILD_TIMEOUT", "build of %s exceeded %s: %s", entry.ID(), entry.Timeout, tail(logText, 4096))
		}
		return logText, auth.Coded("BUILD_CANCELED", "build of %s canceled: %s", entry.ID(), tail(logText, 4096))
	}
	if res.err != nil {
		return logText, auth.Coded("BUILD_FAILED", "wait for gradle: %v: %s", res.err, tail(logText, 4096))
	}
	if !res.known {
		return logText, auth.Coded("BUILD_FAILED", "gradle exit code unreadable: %s", tail(logText, 4096))
	}
	if res.code != 0 {
		return logText, auth.Coded("BUILD_FAILED", "gradle exited %d: %s", res.code, tail(logText, 4096))
	}
	return logText, nil
}

// defaultCommand runs the project's gradlew.bat wrapper with the entry task.
func defaultCommand(e Entry) (string, []string) {
	comspec := os.Getenv("ComSpec")
	if comspec == "" {
		comspec = "cmd.exe"
	}
	gradlew := filepath.Join(e.Dir, "gradlew.bat")
	// --no-daemon keeps Gradle inside this build's Job Object: a reused
	// external daemon would survive the timeout kill and a per-build daemon
	// would be killed when the job closes anyway (#65).
	return comspec, append(append([]string{"/c", gradlew}, strings.Fields(e.Task)...), "--no-daemon")
}

// jarCandidate is one jar's identity at a point in time.
type jarCandidate struct {
	Path    string
	Size    int64
	ModTime time.Time
	SHA256  string
}

// snapshotJars hashes every regular file matching glob under root. The glob
// is resolved inside the project only: absolute patterns, parent escapes and
// malformed patterns are refused with structured errors instead of hashing
// outside files or leaking their paths (#71).
func snapshotJars(root, glob string) (map[string]jarCandidate, error) {
	if strings.TrimSpace(glob) == "" {
		return nil, auth.Coded("INVALID_REQUEST", "jar_glob is empty")
	}
	if filepath.IsAbs(glob) {
		return nil, auth.Coded("FORBIDDEN_PATH", "jar_glob %q must be relative to the project root", glob)
	}
	canonRoot, err := fsutil.CanonicalPath(root)
	if err != nil {
		return nil, auth.Coded("FORBIDDEN_PATH", "resolve project root %s: %v", root, err)
	}
	matches, err := filepath.Glob(filepath.Join(canonRoot, glob))
	if err != nil {
		return nil, auth.Coded("INVALID_REQUEST", "invalid jar_glob %q: %v", glob, err)
	}
	out := make(map[string]jarCandidate, len(matches))
	for _, m := range matches {
		canon, err := fsutil.CanonicalPath(m)
		if err != nil {
			return nil, auth.Coded("FORBIDDEN_PATH", "resolve build output %s: %v", m, err)
		}
		if err := fsutil.CheckContained(canonRoot, canon); err != nil {
			return nil, auth.Coded("FORBIDDEN_PATH", "jar_glob %q matches %s outside the project root", glob, m)
		}
		fi, err := os.Stat(canon)
		if err != nil || fi.IsDir() {
			continue
		}
		sum, err := fileSHA256(canon)
		if err != nil {
			return nil, err
		}
		clean := filepath.Clean(canon)
		out[clean] = jarCandidate{Path: clean, Size: fi.Size(), ModTime: fi.ModTime(), SHA256: sum}
	}
	return out, nil
}

// changedJars returns candidates that are new or whose content changed.
func changedJars(before, after map[string]jarCandidate) []jarCandidate {
	var out []jarCandidate
	for path, c := range after {
		if b, ok := before[path]; !ok || b.SHA256 != c.SHA256 {
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

// classifierSuffixes name the extra jars Gradle publishes beside the main
// artifact. The default glob matches them, but they are never deployable.
var classifierSuffixes = []string{"-sources", "-javadoc", "-tests", "-test", "-dev", "-plain"}

// plainArtifacts drops classifier jars from a changed set. It is applied only
// to the default glob: an explicit glob is exactly what the operator asked for.
func plainArtifacts(cs []jarCandidate) []jarCandidate {
	out := make([]jarCandidate, 0, len(cs))
	for _, c := range cs {
		name := strings.TrimSuffix(strings.ToLower(filepath.Base(c.Path)), ".jar")
		classified := false
		for _, suffix := range classifierSuffixes {
			if strings.HasSuffix(name, suffix) {
				classified = true
				break
			}
		}
		if !classified {
			out = append(out, c)
		}
	}
	return out
}

func candidateList(cs []jarCandidate) string {
	if len(cs) == 0 {
		return "none"
	}
	paths := make([]string, len(cs))
	for i, c := range cs {
		paths[i] = c.Path
	}
	return strings.Join(paths, ", ")
}

// logRing keeps the last max bytes written: a huge build log cannot grow the
// operation record without bound.
type logRing struct {
	mu  sync.Mutex
	max int
	buf []byte
}

func (r *logRing) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.buf = append(r.buf, p...)
	if len(r.buf) > r.max {
		r.buf = r.buf[len(r.buf)-r.max:]
	}
	return len(p), nil
}

func (r *logRing) String() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return string(r.buf)
}

var (
	// Token-like values in any log line.
	tokenLikeRe = regexp.MustCompile(`(?i)(gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|sk-[A-Za-z0-9]{20,}|xox[abposr]-[A-Za-z0-9-]{10,}|AKIA[0-9A-Z]{16}|Bearer\s+[A-Za-z0-9._~+/=-]{10,})`)
	// Environment keys whose values are secrets.
	secretEnvKeyRe = regexp.MustCompile(`(?i)(TOKEN|SECRET|PASSWORD|PASSWD|API[_-]?KEY|CREDENTIAL|AUTH)`)
)

// redactOverlap is the extra ring bytes kept past maxBuildLogBytes so a
// secret split by the recorded-log truncation is redacted before the trim (#72).
const redactOverlap = 4096

// redactLog removes token-like values and secret-looking values from the
// daemon environment and from the project's gradle.properties /
// local.properties files. Redaction runs on the whole retained buffer before
// it is trimmed to maxBuildLogBytes (#72).
func redactLog(s, projectDir string) string {
	s = tokenLikeRe.ReplaceAllString(s, "[REDACTED]")
	for _, v := range secretValues(projectDir) {
		s = strings.ReplaceAll(s, v, "[REDACTED]")
	}
	return s
}

// secretValues collects secret-looking values from the process environment
// and the project's property files.
func secretValues(projectDir string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(k, v string) {
		v = strings.TrimSpace(v)
		if len(v) < 6 || !secretEnvKeyRe.MatchString(k) || seen[v] {
			return
		}
		seen[v] = true
		out = append(out, v)
	}
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			add(k, v)
		}
	}
	if projectDir != "" {
		for _, name := range []string{"gradle.properties", "local.properties"} {
			b, err := os.ReadFile(filepath.Join(projectDir, name))
			if err != nil {
				continue
			}
			for _, line := range strings.Split(string(b), "\n") {
				line = strings.TrimSpace(line)
				if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "!") {
					continue
				}
				cut := strings.IndexAny(line, "=:")
				if cut <= 0 {
					continue
				}
				key := strings.TrimSpace(line[:cut])
				val := strings.Trim(strings.TrimSpace(line[cut+1:]), "\"'")
				add(key, val)
			}
		}
	}
	return out
}

// trimLog keeps the last max bytes of an already-redacted log.
func trimLog(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[len(s)-max:]
}

func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return "..." + s[len(s)-n:]
}

func fileSHA256(path string) (string, error) {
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

func newID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}
