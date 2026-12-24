package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"mctest/internal/baseline"
	"mctest/internal/config"
	"mctest/internal/daemon/migration"
	"mctest/internal/instance"
	"mctest/internal/store"
)

// legacyGlobalPort is the port the old, non-mctest server owns before S4.
const legacyGlobalPort = 25566

// cutoverWiring is the seam set of one cutover. Production builds every field;
// a test replaces the process/world side with fakes.
type cutoverWiring struct {
	lifecycle migration.LifecycleOps
	oldServer migration.OldServer
	bridge    migration.BridgeSwitcher
	configs   migration.BridgeConfigs
	smoke     migration.SmokeTester
	deleter   migration.OldFolderDeleter
	baselines migration.BaselineService
}

// cutoverEnv is the already-built process graph plus the CLI input.
type cutoverEnv struct {
	root   string
	cfg    config.Config
	st     *store.Store
	lc     *instance.Lifecycle
	ports  *instance.PortManager
	oldDir string
	stdout io.Writer
	// wiring overrides individual seams (tests). Nil fields are real.
	wiring *cutoverWiring
}

// cutoverOptions is one `migrate cutover` invocation.
type cutoverOptions struct {
	confirm    bool
	dryRun     bool
	resume     bool
	rollback   bool
	decide     string // "", "forward" or "rollback"
	instanceID string
}

// cutoverPlan is the printed dry-run plan: one line per durable step.
var cutoverPlan = []struct{ Step, What string }{
	{"S0", "preflight: gates green, migration slot held, old root and new global present"},
	{"S1", "stop_old: stop the legacy server and verify 25566 is free (commit point)"},
	{"S2", "capture_old: capture the stopped legacy server as a baseline"},
	{"S3", "restore_new: restore the baseline into the new global"},
	{"S4", "reassign_slot0: move the new global to slot 0 and free the migration slot"},
	{"S5", "update_server_properties: server-port=25566"},
	{"S6", "update_bridge_configs: DeveloperMCP/Paper WS ports and the Craftwire instance name"},
	{"S7", "start_new: boot the new global on 25566"},
	{"S8", "final_smoke: boot and join-path check"},
	{"S9", "chat_bridge: switch the qcart bridge and prove an inbox append"},
	{"S10", "delete_old: delete the legacy folder (irreversible; requires --confirm)"},
}

// runCutover drives `mctest migrate cutover`.
func runCutover(ctx context.Context, env cutoverEnv, opts cutoverOptions) error {
	// A dry run cannot reverse a real cutover (it would stop the new global,
	// reverse slot 0 and discard a real baseline), so the combination is refused.
	if opts.dryRun && (opts.rollback || opts.decide == "rollback") {
		return errors.New("migrate cutover: --dry-run cannot roll back for real; drop --dry-run to reverse the cutover")
	}
	s, err := env.buildSaga(opts.dryRun)
	if err != nil {
		return err
	}
	active, err := s.HasActive(ctx)
	if err != nil {
		return err
	}

	if opts.dryRun {
		fmt.Fprintln(env.stdout, "cutover plan (rehearsal): S2-S9 run for real against the live server and bridge, then the whole rehearsal is rolled back when it completes; S1 (stop old) and S10 (delete) are skipped:")
		for _, p := range cutoverPlan {
			note := ""
			switch p.Step {
			case "S1":
				note = "  [skipped: the old server must already be stopped]"
			case "S10":
				note = "  [skipped: deletion only after the final smoke]"
			}
			fmt.Fprintf(env.stdout, "  %-3s %s%s\n", p.Step, p.What, note)
		}
		// A dry run never deletes: clear a confirmation an earlier run recorded.
		if active {
			if err := s.SetConfirmDelete(ctx, false); err != nil {
				return err
			}
		}
	}

	// A new cutover needs the old server up; a resumed saga owns its state.
	if (opts.resume || opts.decide != "") && !active {
		return errors.New("migrate cutover: no running or awaiting saga to resume")
	}
	if !active && !opts.resume && opts.decide == "" && !opts.rollback {
		running, err := env.runningOldServer(ctx)
		if err != nil {
			return err
		}
		if opts.dryRun {
			// A dry run never stops the real server, and the S2 capture refuses
			// a running one: require it stopped instead of pretending.
			if running {
				return fmt.Errorf("migrate cutover: --dry-run never stops the old server (%d is in use); stop it first and retry", legacyGlobalPort)
			}
		} else if !running {
			return fmt.Errorf("migrate cutover: the old server on %d is not running; start it first (or resume the existing saga with --resume)", legacyGlobalPort)
		}
	}
	if !active && !opts.resume && opts.decide == "" && !opts.rollback {
		if opts.instanceID == "" {
			return errors.New("migrate cutover: --instance is required for a new cutover (run mctest migrate gates --instance <id> first)")
		}
		ok, err := persistedGatesGreen(ctx, env.st.DB(), opts.instanceID)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("migrate cutover: §18 gates not green for instance %s; run mctest migrate gates --instance %s first", opts.instanceID, opts.instanceID)
		}
	}

	switch {
	case opts.rollback:
		err = s.Rollback(ctx)
	case opts.decide != "":
		var d migration.Decision
		switch opts.decide {
		case "forward":
			d = migration.Decision{ResumeForward: true, Reason: "operator resumed forward"}
		case "rollback":
			d = migration.Decision{ResumeForward: false, Reason: "operator chose rollback"}
		default:
			return fmt.Errorf("migrate cutover: --decide must be forward or rollback, got %q", opts.decide)
		}
		if err := s.Decide(ctx, d); err != nil {
			return err
		}
		if opts.confirm && !opts.dryRun {
			if err := s.SetConfirmDelete(ctx, true); err != nil {
				return err
			}
		}
		err = s.Resume(ctx)
	case opts.resume:
		if opts.confirm && !opts.dryRun {
			if err := s.SetConfirmDelete(ctx, true); err != nil {
				return err
			}
			// The S10 gate parks the saga awaiting a decision, so a bare Resume
			// would return NeedsDecisionError before re-running S10. --confirm
			// is the deletion confirmation: persist a forward decision for S10
			// only, never silently retry an earlier failure.
			if step, pending, err := s.PendingDecision(ctx); err != nil {
				return err
			} else if pending && step == migration.StepDeleteOld {
				if err := s.Decide(ctx, migration.Decision{ResumeForward: true, Reason: "--confirm at " + string(step)}); err != nil {
					return err
				}
			} else if pending {
				fmt.Fprintf(env.stdout, "the saga is parked at %s; --confirm only resolves the S10 gate: use --decide forward to retry it\n", step)
			}
		}
		err = s.Resume(ctx)
	default:
		if opts.confirm && active && !opts.dryRun {
			if err := s.SetConfirmDelete(ctx, true); err != nil {
				return err
			}
		}
		var inst instance.Instance
		if opts.instanceID != "" {
			inst, err = env.lifecycle().Get(ctx, opts.instanceID)
			if err != nil {
				return err
			}
		}
		// instanceID is required above and its gates were persisted green, so
		// this gate is backed by a real run, not an operator claim.
		gates := []migration.GateResult{{Name: "migration gates", Passed: true}}
		// A dry run never deletes, whatever --confirm says.
		err = s.Run(ctx, migration.RunOptions{
			Gates:         gates,
			ConfirmDelete: opts.confirm && !opts.dryRun,
			NewInstance:   inst,
		})
	}

	if opts.dryRun && errors.Is(err, migration.ErrConfirmRequired) {
		fmt.Fprintln(env.stdout, "rehearsal complete: reached the S10 gate; deletion skipped")
		if rbErr := s.Rollback(ctx); rbErr != nil {
			return fmt.Errorf("dry run rollback: %w (the rehearsal state is persisted; run mctest migrate cutover --rollback)", rbErr)
		}
		fmt.Fprintln(env.stdout, "dry run rolled back: every rehearsal step is reversed")
		return nil
	}
	if err != nil {
		var nd *migration.NeedsDecisionError
		if opts.dryRun && errors.As(err, &nd) {
			fmt.Fprintln(env.stdout, "the rehearsal did not reach its rollback: its state is persisted; run mctest migrate cutover --rollback to reverse it")
		}
		reportCutoverFailure(ctx, s, env.stdout, err)
	}
	return err
}

// persistedGatesGreen reports whether the §18 gates were run and passed for the
// instance, backed by the persisted migration_gates row (not an operator claim).
func persistedGatesGreen(ctx context.Context, db *sql.DB, instanceID string) (bool, error) {
	var gatesOK int
	if err := db.QueryRowContext(ctx, `SELECT gates_ok FROM migration_gates WHERE instance_id = ?`,
		instanceID).Scan(&gatesOK); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	return gatesOK != 0, nil
}

// reportCutoverFailure prints the persisted options and the exact commands.
// The commands depend on the row's state: a done saga has nothing to resume,
// and an awaiting one needs a decision rather than a bare resume.
func reportCutoverFailure(ctx context.Context, s *migration.Saga, out io.Writer, err error) {
	switch {
	case errors.Is(err, migration.ErrIrreversible):
		state, pending, _ := s.LatestStatus(ctx)
		fmt.Fprintln(out, "the irreversible deletion boundary has passed: forward only, rollback is refused")
		switch {
		case state == "awaiting_decision" && pending != "":
			fmt.Fprintln(out, "  resume forward: mctest migrate cutover --decide forward")
		case state == "running" || state == "awaiting_decision":
			fmt.Fprintln(out, "  resume: mctest migrate cutover --resume")
		default:
			fmt.Fprintf(out, "  the cutover is %s; nothing to resume\n", state)
		}
	case errors.Is(err, migration.ErrConfirmRequired):
		fmt.Fprintln(out, "the cutover reached the deletion gate (S10) and stopped; its state is persisted:")
		fmt.Fprintln(out, "  delete the old folder: mctest migrate cutover --decide forward --confirm")
		fmt.Fprintln(out, "  roll back:             mctest migrate cutover --rollback")
	default:
		var nd *migration.NeedsDecisionError
		if errors.As(err, &nd) {
			fmt.Fprintf(out, "the cutover is parked at %s awaiting a decision: %v\n", nd.Step, nd.Cause)
			fmt.Fprintln(out, "  resume forward: mctest migrate cutover --decide forward")
			fmt.Fprintln(out, "  roll back:      mctest migrate cutover --decide rollback")
		}
	}
}

// buildSaga wires the real seams unless a test overrode them.
func (env cutoverEnv) buildSaga(dryRun bool) (*migration.Saga, error) {
	w := cutoverWiring{}
	if env.wiring != nil {
		w = *env.wiring
	}
	if w.lifecycle == nil {
		w.lifecycle = env.lc
	}
	// One profile for both the capture service and the saga: the saga passes
	// this argument to CaptureExternalStopped (it only adds the owner).
	profile := baseline.CaptureProfile{}
	for _, name := range env.cfg.AllowedPlayerIdentities {
		profile.Allowed = append(profile.Allowed, baseline.Identity{Name: name})
	}
	if w.baselines == nil {
		w.baselines = &baseline.Baselines{
			DB:       env.st.DB(),
			Root:     filepath.Join(env.root, "baselines"),
			DataRoot: env.root,
			CacheDir: filepath.Join(env.root, "artifacts"),
			Profile:  profile,
		}
	}
	if w.oldServer == nil {
		real := &legacyServer{dir: env.oldDir, out: env.stdout}
		if dryRun {
			w.oldServer = &dryOldServer{inner: real, out: env.stdout}
		} else {
			w.oldServer = real
		}
	}
	if w.bridge == nil {
		w.bridge = newChatBridge(env.root, env.oldDir)
	}
	if w.configs == nil {
		w.configs = &instanceBridgeConfigs{dataRoot: env.root}
	}
	if w.smoke == nil {
		w.smoke = &cutoverSmoke{lc: env.lc}
	}
	if w.deleter == nil {
		if dryRun {
			w.deleter = &dryDeleter{out: env.stdout}
		} else {
			mig := migration.New(migration.Config{DB: env.st.DB(), Ports: env.ports, Lifecycle: env.lc, OldServerDir: env.oldDir})
			w.deleter = mig.OldFolder()
		}
	}
	return migration.NewSaga(migration.SagaConfig{
		DB:        env.st.DB(),
		Ports:     env.ports,
		Lifecycle: w.lifecycle,
		Baselines: w.baselines,
		Configs:   w.configs,
		OldServer: w.oldServer,
		Smoke:     w.smoke,
		Bridge:    w.bridge,
		Deleter:   w.deleter,
		OldRoot:   env.oldDir,
		DataRoot:  env.root,
		Profile:   profile,
	}), nil
}

func (env cutoverEnv) runningOldServer(ctx context.Context) (bool, error) {
	if env.wiring != nil && env.wiring.oldServer != nil {
		return env.wiring.oldServer.Running(ctx)
	}
	return (&legacyServer{dir: env.oldDir, out: env.stdout}).Running(ctx)
}

// lifecycle is the test override when present, else the real lifecycle.
func (env cutoverEnv) lifecycle() migration.LifecycleOps {
	if env.wiring != nil && env.wiring.lifecycle != nil {
		return env.wiring.lifecycle
	}
	return env.lc
}

// ---------------------------------------------------------------------------
// Old server control

// legacyServer is the old, non-mctest server's process control. It delegates
// stop/start to the server's own launcher (TestServer.ps1), exactly what an
// operator does today, and reads real state (port + scoped java processes)
// instead of a remembered flag.
type legacyServer struct {
	dir string
	out io.Writer
}

func (s *legacyServer) Running(ctx context.Context) (bool, error) {
	pids, err := s.pids(ctx)
	if err != nil {
		return false, err
	}
	return len(pids) > 0 || !portFree(legacyGlobalPort), nil
}

func (s *legacyServer) PortFree(ctx context.Context) (bool, error) {
	return portFree(legacyGlobalPort), nil
}

func (s *legacyServer) Stop(ctx context.Context) error { return s.launch(ctx, "stop") }

// Start uses the launcher's restart action: it is its start path (stop of an
// already stopped server is a no-op) and it waits for log readiness.
func (s *legacyServer) Start(ctx context.Context) error { return s.launch(ctx, "restart") }

func (s *legacyServer) launch(ctx context.Context, action string) error {
	script := filepath.Join(s.dir, "TestServer.ps1")
	if _, err := os.Stat(script); err != nil {
		return fmt.Errorf("legacy server launcher %s: %w", script, err)
	}
	cmd := exec.CommandContext(ctx, "powershell", "-NoProfile", "-ExecutionPolicy", "Bypass", "-File", script, "-Action", action)
	cmd.Dir = s.dir
	cmd.Stdout, cmd.Stderr = s.out, s.out
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("TestServer.ps1 -Action %s: %w", action, err)
	}
	return nil
}

// pids lists the java processes whose command line names this server's root
// and server.jar: the same scoping TestServer.ps1 uses, so another java server
// is never mistaken for this one.
func (s *legacyServer) pids(ctx context.Context) ([]int, error) {
	root := strings.ReplaceAll(s.dir, "'", "''")
	q := fmt.Sprintf(`@(Get-CimInstance Win32_Process -Filter "Name='java.exe'" | Where-Object { $_.CommandLine -and $_.CommandLine -like '*server.jar*' -and $_.CommandLine -like '*%s*' } | ForEach-Object { $_.ProcessId }) -join ','`, root)
	out, err := exec.CommandContext(ctx, "powershell", "-NoProfile", "-NonInteractive", "-Command", q).Output()
	if err != nil {
		return nil, fmt.Errorf("inspect java processes: %w", err)
	}
	var pids []int
	for _, f := range strings.Split(strings.TrimSpace(string(out)), ",") {
		if n, err := strconv.Atoi(strings.TrimSpace(f)); err == nil {
			pids = append(pids, n)
		}
	}
	return pids, nil
}

// portFree reports whether nothing is listening on port (the server binds
// every interface, so the loopback listen fails whenever it is up).
func portFree(port int) bool {
	l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return false
	}
	_ = l.Close()
	return true
}

// dryOldServer simulates the old server's stop/start state within one dry run.
// The real legacy process is never touched: once Stop or Start is called, the
// methods report the simulated view so the saga's own checks (abort and
// rollback) see a consistent world.
type dryOldServer struct {
	inner     migration.OldServer
	out       io.Writer
	simulated *bool
}

func (d *dryOldServer) Running(ctx context.Context) (bool, error) {
	if d.simulated != nil {
		return *d.simulated, nil
	}
	return d.inner.Running(ctx)
}

func (d *dryOldServer) PortFree(ctx context.Context) (bool, error) {
	if d.simulated != nil {
		return !*d.simulated, nil
	}
	return d.inner.PortFree(ctx)
}

func (d *dryOldServer) Stop(ctx context.Context) error {
	stopped := false
	d.simulated = &stopped
	fmt.Fprintln(d.out, "dry run: would stop the legacy server (left running)")
	return nil
}

func (d *dryOldServer) Start(ctx context.Context) error {
	// Never restart the live legacy server from a dry run. The simulation
	// reports it running so abort/rollback can finish their bookkeeping.
	running := true
	d.simulated = &running
	fmt.Fprintln(d.out, "dry run: would restart the legacy server (not restarted)")
	return nil
}

// dryDeleter records the deletion a dry run would perform and never removes
// anything.
type dryDeleter struct{ out io.Writer }

func (d *dryDeleter) DeleteOld(ctx context.Context, root string) error {
	fmt.Fprintf(d.out, "dry run: would delete %s (not deleted)\n", root)
	return nil
}

// ---------------------------------------------------------------------------
// Chat bridge

// newChatBridge wires the real bridge switch: the record lives under the data
// root, the legacy bridge in the old server's tools folder, and the canonical
// one at A8's launch path. Process identity comes from the launcher's pid file
// plus the process creation time, so a reused pid is never stopped.
func newChatBridge(dataRoot, oldDir string) *migration.ChatBridge {
	legacyRoot := filepath.Join(oldDir, "tools", "qcart-chat-bridge")
	canonicalRoot := filepath.Dir(migration.DefaultCanonicalLaunch)
	exe := func(root string) string { return filepath.Join(root, "watch_chat.py") }
	processes := func() []migration.BridgeProcess {
		var out []migration.BridgeProcess
		for _, root := range []string{legacyRoot, canonicalRoot} {
			pid := pidFromFile(filepath.Join(root, "pid.txt"))
			if pid <= 0 {
				continue
			}
			started, ok := processStartTime(pid)
			if !ok {
				continue
			}
			out = append(out, migration.BridgeProcess{PID: pid, Exe: exe(root), CreateTime: started})
		}
		return out
	}
	start := func(path string) (migration.BridgeProcess, error) {
		root := filepath.Dir(path)
		cmd := exec.Command("powershell", "-NoProfile", "-ExecutionPolicy", "Bypass", "-File", path)
		cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
		cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
		if err := cmd.Run(); err != nil {
			return migration.BridgeProcess{}, fmt.Errorf("start %s: %w", path, err)
		}
		pid := pidFromFile(filepath.Join(root, "pid.txt"))
		if pid <= 0 {
			return migration.BridgeProcess{}, fmt.Errorf("start %s: the launcher recorded no pid", path)
		}
		started, ok := processStartTime(pid)
		if !ok {
			return migration.BridgeProcess{}, fmt.Errorf("start %s: pid %d is not running", path, pid)
		}
		return migration.BridgeProcess{PID: pid, Exe: exe(root), CreateTime: started}, nil
	}
	stop := func(p migration.BridgeProcess) error {
		started, ok := processStartTime(p.PID)
		if !ok {
			return nil // already gone
		}
		if !started.Equal(p.CreateTime) {
			return fmt.Errorf("chat bridge: pid %d was reused; refusing to stop it", p.PID)
		}
		return exec.Command("powershell", "-NoProfile", "-Command", fmt.Sprintf("Stop-Process -Id %d -Force", p.PID)).Run()
	}
	return &migration.ChatBridge{
		RecordPath:    filepath.Join(dataRoot, "migration", "chat-bridge-switch.json"),
		LegacyRoot:    legacyRoot,
		InboxPath:     filepath.Join(os.TempDir(), "opencode", "qcart-inbox.jsonl"),
		LogPath:       filepath.Join(oldDir, "logs", "latest.log"),
		ProcessLookup: processes,
		Start:         start,
		Stop:          stop,
	}
}

func pidFromFile(path string) int {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	n, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	return n
}

// ---------------------------------------------------------------------------
// Bridge configs

// instanceBridgeConfigs rewrites the new global's bridge configuration.
type instanceBridgeConfigs struct{ dataRoot string }

func (c *instanceBridgeConfigs) Apply(ctx context.Context, cc migration.CutoverConfig) error {
	serverDir := cc.Instance.WorkingDir(c.dataRoot)
	cw := instance.NewCraftwire(cc.Instance, c.dataRoot, "http://127.0.0.1:7777")
	if err := cw.WriteConfig(cc.Instance, instance.Toggles{}); err != nil {
		return err
	}
	if err := patchYAML(filepath.Join(serverDir, "plugins", "DeveloperMCP", "config.yml"), "server", "port", strconv.Itoa(cc.Slot.DevMCP)); err != nil {
		return err
	}
	if err := patchYAML(filepath.Join(serverDir, "plugins", "MinecraftMcp", "config.yml"), "websocket", "port", strconv.Itoa(cc.Slot.PaperWS)); err != nil {
		return err
	}
	// The instance's own secrets mirror names the same slot values.
	secrets := filepath.Join(serverDir, "config", "mctest.yml")
	if _, err := os.Stat(secrets); err == nil {
		if err := patchYAML(secrets, "", "craftwire_instance", cw.InstanceName()); err != nil {
			return err
		}
		if err := patchYAML(secrets, "", "devmcp_port", strconv.Itoa(cc.Slot.DevMCP)); err != nil {
			return err
		}
	}
	return nil
}

func (c *instanceBridgeConfigs) Verify(ctx context.Context, cc migration.CutoverConfig) error {
	serverDir := cc.Instance.WorkingDir(c.dataRoot)
	name := instance.NewCraftwire(cc.Instance, c.dataRoot, "").InstanceName()
	for _, chk := range []struct {
		path, section, key, want string
	}{
		{filepath.Join(serverDir, "plugins", "DeveloperMCP", "config.yml"), "server", "port", strconv.Itoa(cc.Slot.DevMCP)},
		{filepath.Join(serverDir, "plugins", "MinecraftMcp", "config.yml"), "websocket", "port", strconv.Itoa(cc.Slot.PaperWS)},
		{filepath.Join(serverDir, "plugins", "Craftwire", "config.yml"), "", "instance-name", strconv.Quote(name)},
	} {
		got, err := readYAMLValue(chk.path, chk.section, chk.key)
		if err != nil {
			return err
		}
		if got != chk.want {
			return fmt.Errorf("migration: %s %s = %q, want %q", filepath.Base(chk.path), chk.key, got, chk.want)
		}
	}
	return nil
}

// yamlFrame is one open container key ("section:") and its indentation.
type yamlFrame struct {
	indent int
	key    string
}

// walkYAML visits every non-blank, non-comment line together with the stack of
// container keys enclosing it (outermost first), so a caller can match only the
// direct children of a section instead of every same-named key below it.
func walkYAML(lines []string, visit func(i, indent int, container bool, parents []string)) {
	var stack []yamlFrame
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		indent := len(line) - len(strings.TrimLeft(line, " "))
		for len(stack) > 0 && stack[len(stack)-1].indent >= indent {
			stack = stack[:len(stack)-1]
		}
		parents := make([]string, len(stack))
		for j, f := range stack {
			parents[j] = f.key
		}
		container := strings.HasSuffix(trimmed, ":")
		visit(i, indent, container, parents)
		if container {
			stack = append(stack, yamlFrame{indent: indent, key: strings.TrimSuffix(trimmed, ":")})
		}
	}
}

// isDirectChild reports whether parents is exactly the requested section: the
// top level for "", else that single top-level section.
func isDirectChild(parents []string, section string) bool {
	if section == "" {
		return len(parents) == 0
	}
	return len(parents) == 1 && parents[0] == section
}

// patchYAML sets key under a top-level section, preserving every other line.
// Only the section's direct children are rewritten: a same-named key in a
// nested subsection is left alone. A missing file is created with just that
// value: the plugin merges its own defaults on first boot.
func patchYAML(path, section, key, value string) error {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		body := key + ": " + value + "\n"
		if section != "" {
			body = section + ":\n  " + key + ": " + value + "\n"
		}
		return os.WriteFile(path, []byte(body), 0o644)
	}
	if err != nil {
		return err
	}
	lines := strings.Split(string(b), "\n")
	found := false
	walkYAML(lines, func(i, indent int, container bool, parents []string) {
		if container || !isDirectChild(parents, section) {
			return
		}
		if !strings.HasPrefix(strings.TrimSpace(lines[i]), key+":") {
			return
		}
		cr := ""
		if strings.HasSuffix(lines[i], "\r") {
			cr = "\r"
		}
		lines[i] = strings.Repeat(" ", indent) + key + ": " + value + cr
		found = true
	})
	if !found {
		entry := key + ": " + value
		if section != "" {
			entry = "  " + entry
		}
		lines = append(lines, entry, "")
	}
	return os.WriteFile(path, []byte(strings.Join(lines, "\n")), 0o644)
}

// readYAMLValue reads key under a top-level section ("" = top level). It only
// accepts the section's direct child, and exactly one of them: verifying a
// nested same-named key would hide a real mismatch.
func readYAMLValue(path, section, key string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	lines := strings.Split(string(b), "\n")
	var values []string
	walkYAML(lines, func(i, indent int, container bool, parents []string) {
		if container || !isDirectChild(parents, section) {
			return
		}
		trimmed := strings.TrimSpace(lines[i])
		if strings.HasPrefix(trimmed, key+":") {
			values = append(values, strings.TrimSpace(strings.TrimPrefix(trimmed, key+":")))
		}
	})
	switch len(values) {
	case 1:
		return values[0], nil
	case 0:
		return "", fmt.Errorf("migration: %s has no %s.%s", path, section, key)
	default:
		return "", fmt.Errorf("migration: %s has %d %s.%s keys, want exactly one", path, len(values), section, key)
	}
}

// ---------------------------------------------------------------------------
// Smoke

// cutoverSmoke is the S8 boot+join check: the new global must be READY, accept
// a connection on the game port, and answer a console list query.
type cutoverSmoke struct{ lc *instance.Lifecycle }

func (s *cutoverSmoke) Smoke(ctx context.Context, inst instance.Instance) error {
	got, err := s.lc.Get(ctx, inst.ID)
	if err != nil {
		return err
	}
	if got.State != instance.READY {
		return fmt.Errorf("smoke: the new global is %s, want %s", got.State, instance.READY)
	}
	addr := fmt.Sprintf("127.0.0.1:%d", got.Slot.Game)
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		return fmt.Errorf("smoke: %s does not accept a join connection: %w", addr, err)
	}
	_ = conn.Close()

	proc, ok := s.lc.Process(inst.ID)
	if !ok {
		return errors.New("smoke: no running process to query")
	}
	console, ok := proc.(interface{ ConsoleWrite(string) error })
	if !ok {
		return errors.New("smoke: the process has no console")
	}
	mark, err := instance.MarkLog(got)
	if err != nil {
		return err
	}
	if err := console.ConsoleWrite("list"); err != nil {
		return fmt.Errorf("smoke: console list: %w", err)
	}
	logPath := filepath.Join(got.WorkingDir(""), "logs", "latest.log")
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(logPath); err == nil && int64(len(b)) > mark.Offset {
			if strings.Contains(string(b[mark.Offset:]), "players online") {
				return nil
			}
		}
		time.Sleep(250 * time.Millisecond)
	}
	return errors.New("smoke: the console did not answer the list query")
}
