package instance

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"mctest/internal/daemon/auth"
	"mctest/internal/daemon/eula"
	"mctest/internal/provision"
)

// SoftwareSource is the subset of a Fill v3 provider the create flow needs.
// *provision.FillV3 satisfies it.
type SoftwareSource interface {
	SelectBuild(ctx context.Context, version, want string) (provision.Build, string, error)
	Download(ctx context.Context, b provision.Build) (string, error)
	// VersionMinimum is the server's required Java major from provider metadata.
	VersionMinimum(ctx context.Context, version string) (int, error)
}

// JavaResolver picks a runtime for the bytecode floor. *provision.JavaMgr
// satisfies it.
type JavaResolver interface {
	Resolve(minMajor int) (provision.JavaRuntime, error)
}

// ProvisionConfig wires the create flow's services and policy. Every seam is
// injectable so tests drive the real flow without network, JDK or processes.
type ProvisionConfig struct {
	DataRoot string
	// Providers maps a software id ("paper", "leaf") to its Fill deployment.
	Providers map[string]SoftwareSource
	Java      JavaResolver
	// JavaMinMajor is the server's required Java major (default 21).
	JavaMinMajor int
	Catalog      *provision.Catalog
	Profile      Profile
	// Ops lists identities kept in the generated ops.json.
	Ops []string
	// Whitelist enables white-list in server.properties and writes
	// whitelist.json for WhitelistPlayers.
	Whitelist        bool
	WhitelistPlayers []string
	// Eula reports the recorded acceptance; eula.txt is generated only from it.
	Eula func() (eula.Status, error)
	// StartProcess launches the server. Nil falls back to the lifecycle's.
	StartProcess func(ctx context.Context, inst Instance) (Process, error)
	// JarCacheDir and ApprovedRoots bound where a custom jar may come from.
	JarCacheDir   string
	ApprovedRoots []string
	// CraftwireHubURL is probed as an Integration check when the resolved
	// plugin set contains a Craftwire plugin.
	CraftwireHubURL string
	Readiness       ReadinessConfig
}

// Provisioner drives a create from reservation to READY (or STOPPED for
// autostart=false): validate, download, lay out, configure, install plugins,
// launch and assess readiness.
type Provisioner struct {
	Lifecycle *Lifecycle
	cfg       ProvisionConfig
}

// NewProvisioner builds a provisioner over the lifecycle and cfg.
func NewProvisioner(l *Lifecycle, cfg ProvisionConfig) *Provisioner {
	if cfg.JavaMinMajor == 0 {
		cfg.JavaMinMajor = 21
	}
	return &Provisioner{Lifecycle: l, cfg: cfg}
}

// Create reserves and provisions synchronously, returning the finished
// operation. Tests and the CLI use it; the HTTP API uses Start.
func (p *Provisioner) Create(ctx context.Context, req CreateRequest) (Operation, error) {
	op, err := p.Lifecycle.Create(ctx, req)
	if err != nil {
		return op, err
	}
	if op.State != OpRunning {
		// autostart=false defers only the process start; the server files
		// are still provisioned so a later start finds a complete server.
		return p.provisionStopped(ctx, op, req)
	}
	return p.provision(ctx, op, req)
}

// Start reserves, then provisions in the background: the caller gets the
// running operation immediately and polls it. An autostart=false create has
// no process to wait for, so its file provisioning runs before returning.
func (p *Provisioner) Start(ctx context.Context, req CreateRequest) (Operation, error) {
	op, err := p.Lifecycle.Create(ctx, req)
	if err != nil {
		return op, err
	}
	if op.State != OpRunning {
		return p.provisionStopped(ctx, op, req)
	}
	bg := context.WithoutCancel(ctx)
	go func() {
		// The instance must stay PROVISIONING while this goroutine runs, or a
		// concurrent destroy already deleted its files: re-check before any
		// write and bail out silently if the row left PROVISIONING.
		cur, err := loadInstance(context.Background(), p.Lifecycle.db, op.InstanceID)
		if err == nil && cur.State == PROVISIONING {
			_, _ = p.provision(bg, op, req)
		}
	}()
	return op, nil
}

// provisionStopped provisions the files of a reservation-only create and
// leaves the instance STOPPED.
func (p *Provisioner) provisionStopped(ctx context.Context, op Operation, req CreateRequest) (Operation, error) {
	l := p.Lifecycle
	inst, err := loadInstance(ctx, l.db, op.InstanceID)
	if err != nil {
		return Operation{}, err
	}
	if _, err := p.provisionFiles(ctx, inst, req); err != nil {
		p.failProvision(ctx, inst, op, err)
		return l.loadOp(ctx, op.ID)
	}
	return op, nil
}

// provisionRun is the per-create readiness material.
type provisionRun struct {
	plugins     []PluginSpec
	bridges     []BridgeSpec
	craftwire   CraftwireSpec
	instanceDir string
}

func (p *Provisioner) provision(ctx context.Context, op Operation, req CreateRequest) (Operation, error) {
	l := p.Lifecycle
	inst, err := loadInstance(ctx, l.db, op.InstanceID)
	if err != nil {
		return Operation{}, err
	}
	run, err := p.provisionFiles(ctx, inst, req)
	if err != nil {
		p.failProvision(ctx, inst, op, err)
		return l.loadOp(ctx, op.ID)
	}
	inst, err = loadInstance(ctx, l.db, inst.ID)
	if err != nil {
		return Operation{}, err
	}
	return p.launch(ctx, inst, op, run)
}

func (p *Provisioner) failProvision(ctx context.Context, inst Instance, op Operation, cause error) {
	l := p.Lifecycle
	if cur, err := loadInstance(ctx, l.db, inst.ID); err == nil {
		inst = cur // never drive the transition from a stale state
	}

	// A failed create never leaves a live server behind.
	l.mu.Lock()
	proc, hasProc := l.procs[inst.ID]
	if hasProc {
		delete(l.procs, inst.ID)
	}
	l.mu.Unlock()
	if hasProc {
		_ = proc.KillJob()
		proc.Close()
	}

	// Nor does it hold quota: the slot and the reservation are released. The
	// FAILED row stays for inspection and destroy (releasing again is a no-op).
	// This is the same idempotent helper cleanup and startup reconciliation
	// use (#42); a failure to release is surfaced on the operation instead of
	// being silently swallowed.
	if err := l.releaseQuota(ctx, inst.ID); err != nil {
		cause = fmt.Errorf("%w; releasing quota failed: %v", cause, err)
	}

	code := auth.CodeOf(cause)
	if code == "" {
		code = "PROVISIONING_FAILED"
	}
	oe := &OpError{Code: code, Message: cause.Error(), Diagnostics: cause.Error()}
	switch inst.State {
	case PROVISIONING:
		_ = l.transitionLocked(ctx, inst.ID, PROVISIONING, EvExit)
	case STARTING:
		_ = l.transitionLocked(ctx, inst.ID, STARTING, EvExit)
	case STOPPED:
		// A reservation-only create already completed its operation, so the
		// row is STOPPED: leaving it there would look startable with a failed
		// operation and no slot. Record the failure on the row too. The write
		// is a CAS because a concurrent destroy may already own the row; a
		// lost transition is reported on the operation, never dropped.
		if err := setStateFrom(ctx, l.db, inst.ID, STOPPED, FAILED); err != nil {
			oe.Diagnostics += "; instance state not marked FAILED: " + err.Error()
		}
	}
	_ = setOpState(ctx, l.db, op.ID, OpFailed, oe)
	l.writeMirror(ctx, inst.ID)
}

// provisionFiles does the PROVISIONING work: validation, download, layout,
// configs, secrets and plugins.
func (p *Provisioner) provisionFiles(ctx context.Context, inst Instance, req CreateRequest) (provisionRun, error) {
	var run provisionRun
	l := p.Lifecycle

	if p.cfg.Eula == nil {
		return run, auth.Coded("EULA_NOT_ACCEPTED", "no EULA acceptance source configured")
	}
	eu, err := p.cfg.Eula()
	if err != nil {
		return run, err
	}
	if !eu.Accepted || eu.Acceptance == nil {
		return run, auth.Coded("EULA_NOT_ACCEPTED", "accept the Minecraft EULA first (mctest eula accept)")
	}

	if req.WorldSource.Kind != "" && req.WorldSource.Kind != "fresh" {
		return run, auth.Coded("INVALID_REQUEST", "world source %q is not supported yet (fresh only)", req.WorldSource.Kind)
	}

	// Resolve the plugin set against the target MC version before downloading.
	var rs provision.ResolvedSet
	if p.cfg.Catalog != nil {
		rs, err = p.cfg.Catalog.ResolveSet(ctx, req.Version, req.PluginSets, req.ExplicitPlugins, req.ExcludePlugins)
		if err != nil {
			return run, err
		}
	} else if len(req.PluginSets)+len(req.ExplicitPlugins) > 0 {
		return run, auth.Coded("INVALID_REQUEST", "plugin catalog not available")
	}

	// The server jar: Fill for Paper/Leaf, an approved cached jar for Custom.
	var serverJar string
	serverMin := p.cfg.JavaMinMajor
	custom := strings.EqualFold(req.Software, "custom")
	if custom {
		serverJar, err = p.approvedJar(req.CustomJarPath)
		if err != nil {
			return run, err
		}
	} else {
		if req.Version == "" {
			return run, auth.Coded("INVALID_REQUEST", "version is required for %s", req.Software)
		}
		provider := p.cfg.Providers[strings.ToLower(req.Software)]
		if provider == nil {
			return run, auth.Coded("INVALID_REQUEST", "unknown software %q", req.Software)
		}
		serverMin, err = provider.VersionMinimum(ctx, req.Version)
		if err != nil {
			return run, err
		}
		build, warn, err := provider.SelectBuild(ctx, req.Version, req.Build)
		if err != nil {
			return run, err
		}
		if warn != "" {
			rs.Warnings = append(rs.Warnings, warn)
		}
		serverJar, err = provider.Download(ctx, build)
		if err != nil {
			return run, err
		}
	}

	if p.cfg.Java == nil {
		return run, auth.Coded("JAVA_MISSING", "no Java manager configured")
	}

	// Install catalog plugins into the cache first: the runtime is chosen for
	// the computed bytecode floor, max(server minimum, every jar's floor), so
	// a plugin needing a newer Java selects it instead of being rejected.
	type installed struct {
		entry provision.Entry
		path  string
	}
	var jars []installed
	requiredMajor := serverMin
	if p.cfg.Catalog != nil {
		for _, e := range rs.Included {
			path, err := p.cfg.Catalog.Install(ctx, e.Name)
			if err != nil {
				return run, err
			}
			if max, err := provision.MaxClassMajor(path); err == nil && max-44 > requiredMajor {
				requiredMajor = max - 44
			}
			jars = append(jars, installed{entry: e, path: path})
		}
	}
	if custom {
		if max, err := provision.MaxClassMajor(serverJar); err == nil && max-44 > requiredMajor {
			requiredMajor = max - 44
		}
	}
	rt, err := p.cfg.Java.Resolve(requiredMajor)
	if err != nil {
		return run, err
	}
	for _, j := range jars {
		if err := checkBytecode(j.path, rt.Major); err != nil {
			return run, err
		}
	}
	if custom {
		if err := checkBytecode(serverJar, rt.Major); err != nil {
			return run, err
		}
	}

	// Layout: instance root holds instance.json; everything the server sees
	// lives under server\.
	root := InstanceRoot(p.cfg.DataRoot, inst.ID, "")
	serverDir := filepath.Join(root, "server")
	// Record the root before creating anything under it: a failure below goes
	// to failProvision, and Destroy can only remove a tree whose dir is on the
	// row. The CAS keeps a concurrent destroy that already moved the row on
	// from getting its directory recorded back.
	res, err := l.db.ExecContext(ctx, `UPDATE instances SET dir = ?, updated_at = ? WHERE id = ? AND state = ?`,
		root, nowTS(), inst.ID, string(inst.State))
	if err != nil {
		return run, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return run, ErrStateChanged
	}
	inst.Dir = root
	l.writeMirror(ctx, inst.ID)
	run.instanceDir = root

	for _, d := range []string{
		serverDir,
		filepath.Join(serverDir, "plugins"),
		filepath.Join(serverDir, "world"),
		filepath.Join(serverDir, "logs"),
		filepath.Join(serverDir, "config"),
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return run, err
		}
	}
	// shortcut: mctest.yml (devmcp_token, craftwire instance name) is written
	// with 0o600 but not given an explicit owner-only DACL on Windows. Direct
	// SetOwnerOnly calls during instance creation cause flakiness in unrelated
	// lifecycle tests (cross-process timing). Token files (admin/agent/hub)
	// are still protected via SetOwnerOnly in daemon/auth and daemon/hub.
	if err := copyFile(serverJar, filepath.Join(serverDir, "server.jar")); err != nil {
		return run, err
	}

	profile := p.cfg.Profile
	profile.ServerPort = inst.Slot.Game
	opsNames := p.cfg.Ops
	if req.Ops != nil {
		opsNames = req.Ops
	}
	whitelist := p.cfg.Whitelist
	if req.Whitelist != nil {
		whitelist = *req.Whitelist
	}
	whitelistNames := p.cfg.WhitelistPlayers
	if req.WhitelistPlayers != nil {
		whitelistNames = req.WhitelistPlayers
	}
	profile.Whitelist = whitelist
	if err := os.WriteFile(filepath.Join(serverDir, "server.properties"), []byte(GenerateServerProperties(profile)), 0o644); err != nil {
		return run, err
	}
	ops, err := GenerateOpsJSON(opsNames, nil)
	if err != nil {
		return run, err
	}
	if err := os.WriteFile(filepath.Join(serverDir, "ops.json"), ops, 0o644); err != nil {
		return run, err
	}
	wl, err := GenerateWhitelistJSON(whitelistNames)
	if err != nil {
		return run, err
	}
	if err := os.WriteFile(filepath.Join(serverDir, "whitelist.json"), wl, 0o644); err != nil {
		return run, err
	}
	if err := os.WriteFile(filepath.Join(serverDir, "eula.txt"), []byte(eula.GenerateEulaTxt(*eu.Acceptance)), 0o644); err != nil {
		return run, err
	}

	// Secrets and the generated Craftwire instance name (<slot>-<shortid>),
	// never derived from a folder name.
	short := inst.ID
	if len(short) > 8 {
		short = short[:8]
	}
	run.craftwire = CraftwireSpec{InstanceName: fmt.Sprintf("%d-%s", inst.Slot.Index, short)}
	secrets, err := BridgeSecrets(inst.ID, inst.Slot)
	if err != nil {
		return run, err
	}
	if err := os.WriteFile(filepath.Join(serverDir, "config", "mctest.yml"), secrets, 0o600); err != nil {
		return run, err
	}

	for _, j := range jars {
		dst := filepath.Join(serverDir, "plugins", fmt.Sprintf("%s-%s.jar", j.entry.Name, j.entry.Version))
		if err := copyFile(j.path, dst); err != nil {
			return run, err
		}
		run.plugins = append(run.plugins, PluginSpec{
			Name: j.entry.Name, Category: pluginCategory(j.entry),
			Depends: j.entry.Depends, SoftDepends: j.entry.SoftDepends,
		})
		switch NormalizePluginName(j.entry.Name) {
		case "developermcp":
			run.bridges = append(run.bridges, BridgeSpec{Name: "DeveloperMCP", Category: Required, Enabled: true, Port: inst.Slot.DevMCP, Kind: "http"})
		case "minecraft-mcp-paper":
			run.bridges = append(run.bridges, BridgeSpec{Name: "PaperWS", Category: Required, Enabled: true, Port: inst.Slot.PaperWS, Kind: "websocket"})
		case "craftwire":
			run.craftwire.Enabled = true
			run.craftwire.HubURL = p.cfg.CraftwireHubURL
		}
	}

	// Write the generated Craftwire plugin config (instance name <slot>-<shortid>)
	// so the hub handshake resolves the instance by name, not a folder fallback.
	// Mirrors cmd/mctest/cutover.go's instanceBridgeConfigs.Apply.
	if run.craftwire.Enabled {
		cw := NewCraftwire(inst, p.cfg.DataRoot, p.cfg.CraftwireHubURL)
		if err := cw.WriteConfig(inst, Toggles{}); err != nil {
			return run, err
		}
	}

	return run, nil
}

// processOutput is the optional stdio surface of a launched process.
type processOutput interface {
	Stdout() io.ReadCloser
	Stderr() io.ReadCloser
}

// consoleLogPathFor is the mctest-owned capture of the raw process streams.
// It must not be latest.log: the server writes that file itself, and two
// unsynchronized writers corrupt lines (readiness can then miss "Done (").
func consoleLogPathFor(inst Instance) string {
	return filepath.Join(inst.WorkingDir(""), "logs", "mctest-console.log")
}

// drainProcess copies the process streams into the instance log so a server
// cannot block on a full pipe while the daemon only reads the log file. Both
// streams are drained in the background so launch() is not blocked waiting for
// the process to exit; the log file stays open until both drains finish.
func drainProcess(proc processOutput, logPath string) {
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		return
	}
	out, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	var wg sync.WaitGroup
	wg.Add(2)
	drain := func(rc io.ReadCloser) {
		defer wg.Done()
		if rc == nil {
			return
		}
		_, _ = io.Copy(out, rc)
		_ = rc.Close()
	}
	go drain(proc.Stdout())
	go drain(proc.Stderr())
	go func() {
		wg.Wait()
		out.Close()
	}()
}

// pluginCategory maps a catalog set to its readiness severity: bridges and
// deployed project jars are Required, utility plugins Optional. Optional is
// also the set minecraft-mcp-paper was moved to (P6.3: unproven capabilities).
func pluginCategory(e provision.Entry) CheckCategory {
	switch strings.ToLower(e.PluginSet) {
	case "bridges":
		return Required
	case "utility", "optional":
		return Optional
	}
	return Required
}

func checkBytecode(jar string, runtimeMajor int) error {
	max, err := provision.EffectiveMaxClassMajor(jar, runtimeMajor)
	if err != nil {
		return auth.Coded("BYTECODE_INCOMPATIBLE", "%s: %v", filepath.Base(jar), err)
	}
	if !provision.Compatible(max, runtimeMajor) {
		return auth.Coded("BYTECODE_INCOMPATIBLE",
			"%s needs class major %d but Java %d only supports %d", filepath.Base(jar), max, runtimeMajor, runtimeMajor+44)
	}
	return nil
}

func (p *Provisioner) approvedJar(path string) (string, error) {
	if path == "" {
		return "", auth.Coded("INVALID_REQUEST", "custom_jar_path is required for custom software")
	}
	roots := append([]string{}, p.cfg.ApprovedRoots...)
	if p.cfg.JarCacheDir != "" {
		roots = append(roots, p.cfg.JarCacheDir)
	}
	// The hardened resolver canonicalizes (junction/reparse aware) and copies
	// the jar into the content-addressed cache; a lexical containment check
	// would let a junction under an approved root escape it.
	cacheDir := p.cfg.JarCacheDir
	if cacheDir == "" {
		cacheDir = filepath.Join(os.TempDir(), "mctest-custom-jars")
	}
	jar, err := provision.ResolveCustomJar(path, roots, cacheDir)
	if err != nil {
		code := "FORBIDDEN_PATH"
		if strings.Contains(err.Error(), "CUSTOM_JAR_INVALID") {
			code = "INVALID_REQUEST"
		}
		return "", auth.Coded(code, "%v", err)
	}
	return jar, nil
}

func randomToken() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// BridgeSecrets returns the per-instance mctest.yml content: a freshly
// generated devmcp token and a craftwire instance name derived from this
// instance's slot, never copied from another instance. It is used both at
// creation and after restore so a restored instance never reuses another
// instance's bridge secrets.
func BridgeSecrets(instanceID string, slot Slot) ([]byte, error) {
	short := instanceID
	if len(short) > 8 {
		short = short[:8]
	}
	token, err := randomToken()
	if err != nil {
		return nil, err
	}
	return []byte(fmt.Sprintf("instance: %s\ncraftwire_instance: %s\ndevmcp_port: %d\ndevmcp_token: %s\n",
		instanceID, fmt.Sprintf("%d-%s", slot.Index, short), slot.DevMCP, token)), nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".tmp"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dst)
}

// launch occupies the ports, spawns the server and runs readiness. A failed
// launch leaves the instance FAILED with the log tail as diagnostics.
func (p *Provisioner) launch(ctx context.Context, inst Instance, op Operation, run provisionRun) (Operation, error) {
	l := p.Lifecycle
	if err := l.ports.OccupyStart(ctx, l.db, inst.ID); err != nil {
		p.failProvision(ctx, inst, op, auth.Coded("PORT_UNAVAILABLE", "%v", err))
		return l.loadOp(ctx, op.ID)
	}
	mark, err := markLog(logPathFor(inst))
	if err != nil {
		return Operation{}, err
	}
	if err := setStateFrom(ctx, l.db, inst.ID, PROVISIONING, STARTING); err != nil {
		return Operation{}, err
	}
	inst.State = STARTING
	_ = setLastActivity(ctx, l.db, inst.ID, time.Now())

	start := p.cfg.StartProcess
	if start == nil {
		start = l.cfg.StartProcess
	}
	if start == nil {
		p.failProvision(ctx, inst, op, auth.Coded("START_FAILED", "no launcher configured in this build"))
		return l.loadOp(ctx, op.ID)
	}
	proc, err := start(ctx, inst)
	if err != nil {
		p.failProvision(ctx, inst, op, err)
		return l.loadOp(ctx, op.ID)
	}
	// Track the process only if the row is still ours to drive: a destroy that
	// ran during the launch must not get a live JVM attached after it finished.
	l.mu.Lock()
	cur, err := loadInstance(ctx, l.db, inst.ID)
	if err != nil || cur.State != STARTING || l.stopping[inst.ID] {
		l.mu.Unlock()
		_ = proc.KillJob()
		proc.Close()
		if err != nil {
			return Operation{}, err
		}
		return Operation{}, ErrStateChanged
	}
	l.procs[inst.ID] = proc
	l.mu.Unlock()
	if out, ok := proc.(processOutput); ok {
		drainProcess(out, consoleLogPathFor(inst))
	}

	cfg := p.cfg.Readiness
	cfg.Plugins = run.plugins
	cfg.Bridges = run.bridges
	cfg.Craftwire = run.craftwire
	r := NewReadiness(cfg)
	r.Alive = func() bool { return proc.WaitExit(0) != nil }
	if ex, ok := proc.(interface{ ExitCode() (int, bool) }); ok {
		r.ExitCode = ex.ExitCode
	}
	if cw, ok := proc.(interface{ ConsoleWrite(string) error }); ok {
		r.Console = cw.ConsoleWrite
	}

	outcomes, assessErr := r.Assess(ctx, inst, mark)
	state := "FAILED"
	if assessErr == nil && Ready(outcomes) {
		state = "READY"
	}
	_ = WriteReadinessRecord(run.instanceDir, ReadinessRecord{At: time.Now().UTC(), State: state, Outcomes: outcomes})
	if assessErr != nil || !Ready(outcomes) {
		if assessErr == nil {
			assessErr = auth.Coded("READINESS_FAILED", "required readiness checks failed")
		}
		p.failProvision(ctx, inst, op, assessErr)
		return l.loadOp(ctx, op.ID)
	}
	if err := l.transitionLocked(ctx, inst.ID, STARTING, EvReadinessOK); err != nil {
		// Never leave a launched JVM untracked (or tracked by nobody) when the
		// state moved on: release it unless another path already owns it.
		l.mu.Lock()
		owned := l.procs[inst.ID] == proc
		if owned {
			delete(l.procs, inst.ID)
		}
		l.mu.Unlock()
		if owned {
			_ = proc.KillJob()
			proc.Close()
		}
		return Operation{}, err
	}
	// Watch the READY process from here: an early exit before this point is
	// already covered by readiness (Alive), and a late exit must not stay READY.
	go l.watchProcess(inst.ID, proc, Operation{})
	if err := setOpState(ctx, l.db, op.ID, OpSucceeded, nil); err != nil {
		return Operation{}, err
	}
	l.writeMirror(ctx, inst.ID)
	return l.loadOp(ctx, op.ID)
}

// ---------------------------------------------------------------------------
// Readiness record + read sources

// ReadinessRecord is the last assessment persisted beside instance.json so
// plugin and player endpoints report configured-vs-enabled without replaying logs.
type ReadinessRecord struct {
	At       time.Time `json:"at"`
	State    string    `json:"state"`
	Outcomes []Outcome `json:"outcomes"`
}

// ReadinessRecordName is the file under the instance root.
const ReadinessRecordName = "readiness.json"

// WriteReadinessRecord persists rec under instanceRoot.
func WriteReadinessRecord(instanceRoot string, rec ReadinessRecord) error {
	if instanceRoot == "" {
		return nil
	}
	b, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(instanceRoot, ReadinessRecordName), b, 0o644)
}

// ReadReadinessRecord reads the last assessment, if any.
func ReadReadinessRecord(instanceRoot string) (ReadinessRecord, error) {
	b, err := os.ReadFile(filepath.Join(instanceRoot, ReadinessRecordName))
	if err != nil {
		return ReadinessRecord{}, err
	}
	var rec ReadinessRecord
	if err := json.Unmarshal(b, &rec); err != nil {
		return ReadinessRecord{}, err
	}
	return rec, nil
}

// PluginStatus is one plugin's configured and enabled view.
type PluginStatus struct {
	Name       string        `json:"name"`
	Configured bool          `json:"configured"`
	Enabled    bool          `json:"enabled"`
	Category   CheckCategory `json:"category,omitempty"`
	Detail     string        `json:"detail,omitempty"`
}

// PluginSource answers GET /instances/{id}/plugins from the installed jars and
// the last readiness record.
type PluginSource struct {
	Lifecycle *Lifecycle
	DataRoot  string
}

// List reports every installed plugin with its readiness evidence.
func (p *PluginSource) List(ctx context.Context, instanceID string) ([]PluginStatus, error) {
	inst, err := p.Lifecycle.Get(ctx, instanceID)
	if err != nil {
		return nil, err
	}
	root := InstanceRoot(p.DataRoot, inst.ID, inst.Dir)
	byName := map[string]*PluginStatus{}
	entries, err := os.ReadDir(filepath.Join(inst.WorkingDir(p.DataRoot), "plugins"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(strings.ToLower(e.Name()), ".jar") {
			continue
		}
		n := NormalizePluginName(strings.TrimSuffix(e.Name(), filepath.Ext(e.Name())))
		byName[n] = &PluginStatus{Name: n, Configured: true}
	}
	if rec, err := ReadReadinessRecord(root); err == nil {
		for _, o := range rec.Outcomes {
			n := strings.TrimPrefix(o.Check, "plugin:")
			if n == o.Check {
				continue
			}
			st, ok := byName[n]
			if !ok {
				st = &PluginStatus{Name: n}
				byName[n] = st
			}
			st.Enabled = o.Status == StatusPass
			st.Category = o.Category
			st.Detail = o.Detail
		}
	}
	out := make([]PluginStatus, 0, len(byName))
	for _, st := range byName {
		out = append(out, *st)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// Player is one online player.
type Player struct {
	Name string `json:"name"`
}

type playerCache struct {
	players []Player
	at      time.Time
}

// PlayerSource answers GET /instances/{id}/players by issuing the console
// `list` command and parsing its response, cached for MaxAge.
type PlayerSource struct {
	Lifecycle    *Lifecycle
	DataRoot     string
	MaxAge       time.Duration // default 5s
	QueryTimeout time.Duration // default 3s

	mu    sync.Mutex
	cache map[string]playerCache
}

// List returns the players online. It is INVALID_STATE unless the instance is
// READY with a live, console-capable process.
func (p *PlayerSource) List(ctx context.Context, instanceID string) ([]Player, error) {
	inst, err := p.Lifecycle.Get(ctx, instanceID)
	if err != nil {
		return nil, err
	}
	if inst.State != READY {
		return nil, auth.Coded("INVALID_STATE", "instance is not running (state %s)", inst.State)
	}
	proc, ok := p.Lifecycle.Process(instanceID)
	if !ok {
		return nil, auth.Coded("INVALID_STATE", "instance has no running process")
	}
	console, ok := proc.(interface{ ConsoleWrite(string) error })
	if !ok {
		return nil, auth.Coded("INVALID_STATE", "console is not available")
	}
	maxAge, timeout := p.MaxAge, p.QueryTimeout
	if maxAge <= 0 {
		maxAge = 5 * time.Second
	}
	if timeout <= 0 {
		timeout = 3 * time.Second
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if c, ok := p.cache[instanceID]; ok && time.Since(c.at) < maxAge {
		return append([]Player(nil), c.players...), nil
	}

	logPath := logPathFor(inst)
	mark, err := markLog(logPath)
	if err != nil {
		return nil, err
	}
	if err := console.ConsoleWrite("list"); err != nil {
		return nil, auth.Coded("INVALID_STATE", "console write failed: %v", err)
	}
	tail := newLogTail(logPath, mark)
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		lines, _ := tail.poll()
		for _, line := range lines {
			m := listResponseRe.FindStringSubmatch(line)
			if m == nil {
				continue
			}
			var players []Player
			for _, name := range strings.Split(m[3], ",") {
				name = strings.TrimSpace(name)
				if name != "" {
					players = append(players, Player{Name: name})
				}
			}
			if p.cache == nil {
				p.cache = map[string]playerCache{}
			}
			p.cache[instanceID] = playerCache{players: players, at: time.Now()}
			return players, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
	return nil, auth.Coded("TIMEOUT", "no console list response within %s", timeout)
}
