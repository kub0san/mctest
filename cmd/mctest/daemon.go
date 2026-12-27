package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/windows"

	"mctest/internal/baseline"
	"mctest/internal/config"
	"mctest/internal/daemon"
	"mctest/internal/daemon/api"
	"mctest/internal/daemon/auth"
	"mctest/internal/daemon/eula"
	"mctest/internal/daemon/hub"
	"mctest/internal/daemon/sessions"
	"mctest/internal/daemon/ws"
	"mctest/internal/instance"
	"mctest/internal/instance/winproc"
	"mctest/internal/project"
	"mctest/internal/provision"
)

func runDaemon(args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("daemon: run|start|stop|status required")
	}
	switch args[0] {
	case "run":
		return daemonRun(args[1:], stdout)
	case "start":
		return daemonStart(args[1:], stdout)
	case "stop":
		return daemonStop(args[1:], stdout)
	case "status":
		return daemonStatus(args[1:], stdout)
	default:
		return fmt.Errorf("daemon: unknown subcommand %q", args[0])
	}
}

func daemonRun(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("daemon run", flag.ContinueOnError)
	e := &cliEnv{}
	addGlobalFlags(fs, e)
	if err := fs.Parse(args); err != nil {
		return err
	}
	root, err := resolveDataRoot(e.dataRoot)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	return daemonServe(ctx, root, stdout)
}

// daemonServe builds the daemon from the data root and serves until ctx ends.
// It is the one place the process graph is wired, so tests drive the same
// path as `mctest daemon run`.
func daemonServe(ctx context.Context, dataRoot string, stdout io.Writer) error {
	// The serving context is cancellable so POST /api/v1/shutdown can stop
	// accepting requests and let the deferred cleanup stop every instance.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cfgPath := configPath(dataRoot)
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}
	if _, err := os.Stat(cfgPath); errors.Is(err, os.ErrNotExist) {
		if err := config.Save(cfgPath, cfg); err != nil {
			return err
		}
	}
	// The CLI's `server deploy <id> <jar>` imports local jars through this
	// mctest-owned directory, so arbitrary local paths never have to be added
	// to the user's approved_roots trust boundary.
	importDir := filepath.Join(dataRoot, "imports")
	if err := os.MkdirAll(importDir, 0o700); err != nil {
		return err
	}
	cfg.ApprovedRoots = append(append([]string{}, cfg.ApprovedRoots...), importDir)
	// Bind the singleton BEFORE any recovery: a second daemon must fail here,
	// before Reconcile can mark a live daemon's operations failed or destroy
	// its instances, never after. This goes through api.Server.Listen, the
	// same path the tests exercise, so the two cannot drift.
	bind := &api.Server{Port: cfg.DaemonPort}
	ln, err := bind.Listen(ctx)
	if err != nil {
		return err
	}
	defer ln.Close()
	eu := eula.New(filepath.Join(dataRoot, "eula-acceptance.json"), eula.Text)

	// Provisioning services: one Fill deployment per software, one Java
	// manager over the configured JDK roots, and the supervised launcher.
	jarCacheDir := filepath.Join(dataRoot, "cache")
	ua := "mctest/0.1"
	if cfg.UserAgentContact != "" {
		ua += " (contact: " + cfg.UserAgentContact + ")"
	}
	httpClient := &http.Client{Timeout: 2 * time.Minute}
	paperFill := provision.NewFillV3(cfg.FillPaperBaseURL, "paper", ua, httpClient, filepath.Join(jarCacheDir, "server"))
	leafFill := provision.NewFillV3(cfg.FillLeafBaseURL, "leaf", ua, httpClient, filepath.Join(jarCacheDir, "server"))
	javaMgr := provision.NewJavaMgr(cfg.JavaSearchPaths, filepath.Join(jarCacheDir, "java"))
	sup := instance.NewSupervisor()
	startProcess, stopProcess := serverProcessSeams(dataRoot, javaMgr, sup)

	lcCfg := lifecycleConfig(dataRoot, cfg)
	lcCfg.StartProcess = startProcess
	lcCfg.StopProcess = stopProcess
	lcCfg.EulaGate = func() error {
		ok, err := eu.Accepted()
		if err != nil {
			return err
		}
		if !ok {
			return auth.Coded("EULA_NOT_ACCEPTED", "accept the Minecraft EULA first (mctest eula accept)")
		}
		return nil
	}
	rec, err := daemon.NewRecovery(daemon.RecoveryConfig{
		DataRoot:        dataRoot,
		PortPoolSize:    cfg.PortPoolSize,
		LifecycleConfig: lcCfg,
		CleanupConfig: instance.CleanupConfig{
			TempTTL:        time.Duration(cfg.TempTTLHours) * time.Hour,
			IdleTimeout:    time.Duration(cfg.IdleTimeoutMinutes) * time.Minute,
			PlayerRecheck:  time.Duration(cfg.CleanupPlayerRecheckSeconds) * time.Second,
			IdlePlayerPoll: time.Duration(cfg.IdlePlayerPollSeconds) * time.Second,
		},
		// Production player presence: console `list` for READY/STARTING,
		// zero for non-running states, unknown (error) otherwise so cleanup
		// defers instead of assuming zero. Built once the lifecycle exists.
		CleanupPlayers: func(lc *instance.Lifecycle) func(instanceID string) (int, error) {
			return func(instanceID string) (int, error) {
				inst, err := lc.Get(context.Background(), instanceID)
				if err != nil {
					return 0, err
				}
				switch inst.State {
				case instance.STOPPED, instance.FAILED, instance.CLEANUP, instance.CLEANUP_FAILED, instance.DELETED:
					return 0, nil
				}
				ps, err := (&instance.PlayerSource{Lifecycle: lc, DataRoot: dataRoot}).List(context.Background(), instanceID)
				if err != nil {
					return 0, err
				}
				return len(ps), nil
			}
		},
		SessionLeaseMinutes: cfg.SessionLeaseMinutes,
	})
	if err != nil {
		return err
	}
	if _, err := rec.Reconcile(ctx); err != nil {
		return err
	}
	st := rec.Store()
	defer st.Close()
	a, err := auth.NewAuthenticator(st.DB(), filepath.Join(dataRoot, "credentials"))
	if err != nil {
		return err
	}
	a.AgentTTL = time.Duration(cfg.AgentCredentialTTLDays) * 24 * time.Hour
	// A mirror rebuild empties the DB but leaves credentials/ui.token and
	// cli.token: re-derive the admin rows from the files (design: credentials
	// are re-derived from the files) before any admin call can 401.
	for _, id := range []string{"ui", "cli"} {
		if _, serr := os.Stat(filepath.Join(a.TokenDir(), id+".token")); serr == nil {
			if berr := a.BootstrapAdmin(id); berr != nil {
				return berr
			}
		}
	}
	// Revoking an agent credential also revokes its Craftwire hub token.
	const craftwireHubURL = "http://127.0.0.1:7777"
	hubTokens := hub.NewAgentHubTokens(st.DB(), dataRoot, craftwireHubURL)
	a.OnRevoke = hubTokens.RevokeCredential
	events := ws.NewEventBus(st.DB())
	events.Retention = cfg.EventRetention
	lc := rec.Lifecycle()
	// Startup orphan check: audit every tracked READY/STARTING process with
	// CheckOrphan (PID-reuse-safe: pid + exe + creation time + command line).
	// OrphanYes is expected (this daemon supervises it). OrphanNo means the
	// tracked pid was reused by a different process; OrphanUnknown means the
	// evidence could not be read (e.g. access denied). Both are reported for
	// an admin decision: CheckOrphan never auto-kills or auto-adopts.
	reportStartupOrphans(ctx, lc, stdout)

	diagnostics := &daemon.Diagnostics{
		Store:        st,
		Hub:          hub.New(hub.DefaultPort),
		Java:         javaMgr,
		Ports:        rec.Ports(),
		DataRoot:     dataRoot,
		DiskBudgetGB: cfg.DiskBudgetGB,
	}

	// Baselines: recover a killed restore (its aside dir may be the only good
	// copy of an instance) before discarding staging, then wire the capture
	// policy from config.
	identities := make([]baseline.Identity, 0, len(cfg.AllowedPlayerIdentities))
	for _, name := range cfg.AllowedPlayerIdentities {
		identities = append(identities, baseline.Identity{Name: name})
	}
	baselines := &baseline.Baselines{
		DB:       st.DB(),
		Root:     filepath.Join(dataRoot, "baselines"),
		DataRoot: dataRoot,
		CacheDir: filepath.Join(dataRoot, "artifacts"),
		Profile:  baseline.CaptureProfile{Allowed: identities},
	}
	if err := recoverBaselineDirs(ctx, baselines); err != nil {
		return err
	}

	pluginCache := filepath.Join(jarCacheDir, "plugins")
	catalog := provision.OpenCatalog(st.DB(), pluginCache, func(ctx context.Context, rawURL, sha string) (string, error) {
		u, err := url.Parse(rawURL)
		if err != nil {
			return "", err
		}
		return provision.DownloadFile(ctx, provision.DownloadOpts{
			URL:            rawURL,
			DestDir:        pluginCache,
			AllowedHosts:   []string{u.Hostname()},
			RedirectHosts:  provision.GitHubAssetHosts,
			Headers:        map[string]string{"User-Agent": ua},
			MaxBytes:       256 << 20,
			Timeout:        2 * time.Minute,
			HeaderTimeout:  30 * time.Second,
			MaxRetries:     2,
			ExpectedSHA256: sha,
			Client:         httpClient,
		})
	})
	if err := catalog.ValidateSeed(ctx); err != nil {
		return err
	}
	opsIdentities := cfg.OpsIdentities
	if opsIdentities == nil {
		// Pre-existing configs only had allowed_player_identities; keep the
		// historical op provisioning default while making the two roles
		// independently configurable.
		opsIdentities = cfg.AllowedPlayerIdentities
	}
	whitelistIdentities := cfg.WhitelistIdentities
	if cfg.WhitelistEnabled && whitelistIdentities == nil {
		whitelistIdentities = cfg.AllowedPlayerIdentities
	}
	prov := instance.NewProvisioner(lc, instance.ProvisionConfig{
		DataRoot: dataRoot,
		Providers: map[string]instance.SoftwareSource{
			"paper": paperFill,
			"leaf":  leafFill,
		},
		Java:         javaMgr,
		JavaMinMajor: 21,
		Catalog:      catalog,
		Profile:      instance.DefaultProfile(),
		// ops.json and whitelist.json are generated from explicit identity
		// lists, never copied wholesale from a legacy server (design 11).
		Ops:              opsIdentities,
		Whitelist:        cfg.WhitelistEnabled,
		WhitelistPlayers: whitelistIdentities,
		Eula:             eu.Status,
		StartProcess:     startProcess,
		JarCacheDir:      jarCacheDir,
		ApprovedRoots:    cfg.ApprovedRoots,
		CraftwireHubURL:  craftwireHubURL,
		Readiness: instance.ReadinessConfig{
			StartupTimeout: time.Duration(cfg.StartupTimeoutSeconds) * time.Second,
			Stabilization:  time.Duration(cfg.StabilizationSeconds) * time.Second,
			PollInterval:   500 * time.Millisecond,
			ProbeTimeout:   5 * time.Second,
		},
	})

	projects := project.NewProjects(project.Config{
		DB:                  st.DB(),
		Refs:                &baseline.ArtifactRefs{DB: st.DB()},
		Lifecycle:           lc,
		DataRoot:            dataRoot,
		Registry:            project.NewRegistry(cfg.ProjectRegistry).WithOverrides(projectOverrides(cfg.ProjectOverrides)),
		MaxConcurrentBuilds: cfg.MaxConcurrentBuilds,
		MaxBuildsPerProject: cfg.RetentionMaxProjectBuilds,
		Java:                javaMgr,
		ApprovedRoots:       cfg.ApprovedRoots,
		CacheDir:            filepath.Join(jarCacheDir, "custom"),
	})

	reset := instance.NewReset(lc, instance.ResetConfig{
		// CaptureStopped captures and verifies a snapshot of the stopped
		// instance before anything is deleted; a failed capture aborts the
		// reset with nothing deleted.
		SafetySnapshot: func(ctx context.Context, instanceID, kind string) error {
			_, err := baselines.CaptureStopped(ctx, instanceID, kind)
			return err
		},
	})

	// WS tickets share one issuer with the daemon so revoke/rotate can also
	// terminate the credential's live streams (not just block new tickets).
	tickets := ws.NewTicketIssuer().WithCheck(a.CredentialStillExists)
	a.OnStreamCancel = tickets.CancelStreams

	srv := &api.Server{
		Auth:        a,
		Sessions:    rec.Sessions(),
		Lifecycle:   lc,
		Reset:       reset,
		Provisioner: prov,
		Java:        javaMgr,
		Projects:    projects,
		Provisioning: &api.ProvisioningAPI{
			Plugins: &instance.PluginSource{Lifecycle: lc, DataRoot: dataRoot},
			Players: &instance.PlayerSource{Lifecycle: lc, DataRoot: dataRoot},
			Providers: map[string]api.ProviderSource{
				"paper": paperFill,
				"leaf":  leafFill,
			},
		},
		Recovery:    rec,
		Diagnostics: diagnostics,
		Baselines:   baselines,
		Tickets:     tickets,
		Events:      events,
		ConfigPath:  cfgPath,
		DataRoot:    dataRoot,
		Port:        cfg.DaemonPort,
		StartedAt:   time.Now(),
		Eula:        eu,
		Hub:         diagnostics.Hub,
		Streams:     ws.NewStreamLimit(ws.DefaultStreamLimit),
		Shutdown:    func() error { cancel(); return nil },
	}
	// Periodic verified backups along the same path the recovery test uses.
	if cfg.DBBackupIntervalHours > 0 {
		st.ConfigureBackups(filepath.Join(dataRoot, "backups"), cfg.DBBackupRetention)
		go st.StartBackupTimer(ctx, time.Duration(cfg.DBBackupIntervalHours)*time.Hour, nil)
	}
	// Periodic maintenance: the session sweeper is what makes TTL/idle/session-
	// end cleanup and the §10.6 policies real in production. Baseline retention
	// and artifact GC ride the same loop.
	retention := &baseline.Retention{
		Baselines:       baselines,
		MaxCount:        cfg.RetentionMaxBaselines,
		DiskBudgetBytes: int64(cfg.DiskBudgetGB) << 30,
	}
	refs := &baseline.ArtifactRefs{DB: st.DB(), CacheDir: baselines.CacheDir}
	go runMaintenance(ctx, sessions.NewSweeper(rec.Sessions(), rec.Cleanup()), retention, refs, stdout)
	fmt.Fprintf(stdout, "mctest daemon listening on 127.0.0.1:%d\n", cfg.DaemonPort)
	// Graceful exit on any path after this point: console-stop every server
	// within the configured per-server timeout, then close the store. Never
	// deletes files; the process exit reaps whatever the sweep could not stop.
	defer func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), daemonStopBudget(cfg))
		defer stopCancel()
		if err := lc.Shutdown(stopCtx); err != nil {
			fmt.Fprintf(stdout, "daemon shutdown: %v\n", err)
		}
		// Graceful stop takes a final verified backup (#43) before the store
		// closes: the periodic timer never marks "last known good" at exit.
		if cfg.DBBackupIntervalHours > 0 {
			if _, err := st.Backup(filepath.Join(dataRoot, "backups")); err != nil {
				fmt.Fprintf(stdout, "daemon shutdown backup: %v\n", err)
			}
		}
	}()
	return srv.Serve(ctx, ln)
}

// daemonStopBudget bounds a whole graceful stop: every server gets the
// configured per-server timeout, plus margin for the HTTP drain and process
// exit. A missing or invalid config falls back to the default 120s per server.
func daemonStopBudget(cfg config.Config) time.Duration {
	per := cfg.ServerStopTimeoutSeconds
	if per < 1 {
		per = 120
	}
	return time.Duration(per)*time.Second + 60*time.Second
}

func pidFilePath(root string) string { return filepath.Join(root, "daemon.pid") }

// serverProcessSeams is the one supervised launch/stop used by the daemon and
// the migration CLI. Java is resolved for the computed bytecode floor (the
// server jar's class major, at least 21), never a hardcoded major.
func serverProcessSeams(dataRoot string, javaMgr *provision.JavaMgr, sup *instance.Supervisor) (
	func(context.Context, instance.Instance) (instance.Process, error),
	func(context.Context, instance.Process, time.Duration) error,
) {
	start := func(ctx context.Context, inst instance.Instance) (instance.Process, error) {
		major := provision.RequiredJavaMajor(filepath.Join(inst.WorkingDir(dataRoot), "server.jar"), 21)
		rt, err := javaMgr.Resolve(major)
		if err != nil {
			return nil, err
		}
		xms := inst.HeapMB
		if xms > 512 {
			xms = 512
		}
		args := []string{
			fmt.Sprintf("-Xms%dm", xms),
			fmt.Sprintf("-Xmx%dm", inst.HeapMB),
			"-XX:MaxMetaspaceSize=512m",
			"-Doshi.util.wmi.timeout=30000",
			"-jar", "server.jar", "nogui",
		}
		return sup.Start(ctx, instance.SuperviseRequest{
			Exe:  filepath.Join(rt.Path, "bin", "java.exe"),
			Args: args,
			Dir:  inst.WorkingDir(dataRoot),
		})
	}
	stop := func(ctx context.Context, proc instance.Process, timeout time.Duration) error {
		if wp, ok := proc.(*winproc.Proc); ok {
			return sup.StopGraceful(ctx, wp, timeout)
		}
		_ = proc.WaitExit(timeout)
		return proc.KillJob()
	}
	return start, stop
}

// maintenanceInterval is how often the daemon runs the session sweeper,
// baseline retention and artifact GC. A variable so tests can shorten it.
var maintenanceInterval = 30 * time.Second

// runMaintenance drives the periodic cleanup until ctx ends. Each pass is the
// same policy applier used by the API: expired sessions, TTL/idle instances,
// then baseline retention and unreferenced artifact GC. Failures are logged and
// retried on the next tick, never fatal to the daemon.
func runMaintenance(ctx context.Context, sweeper *sessions.Sweeper, retention *baseline.Retention, refs *baseline.ArtifactRefs, out io.Writer) {
	pass := func() {
		if err := sweeper.RunOnce(ctx); err != nil && ctx.Err() == nil {
			fmt.Fprintf(out, "maintenance: session sweep: %v\n", err)
		}
		if retention != nil {
			if _, err := retention.Prune(ctx); err != nil && ctx.Err() == nil {
				fmt.Fprintf(out, "maintenance: baseline retention: %v\n", err)
			}
		}
		if refs != nil && refs.CacheDir != "" {
			if _, err := refs.GC(ctx); err != nil && ctx.Err() == nil {
				fmt.Fprintf(out, "maintenance: artifact GC: %v\n", err)
			}
		}
	}
	pass()
	ticker := time.NewTicker(maintenanceInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			pass()
		}
	}
}

// projectOverrides converts the config table into the registry's override type.
func projectOverrides(in map[string]config.ProjectOverride) map[string]project.Override {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]project.Override, len(in))
	for dir, o := range in {
		out[dir] = project.Override{
			Task:    o.Task,
			JarGlob: o.JarGlob,
			Timeout: time.Duration(o.TimeoutMinutes) * time.Minute,
		}
	}
	return out
}

// daemonUp reports whether something answers the health check at base.
func daemonUp(base string) bool {
	c := &http.Client{Timeout: 500 * time.Millisecond}
	resp, err := c.Get(base + "/api/v1/health")
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// daemonStart launches `daemon run` detached, records its pid and waits for
// health. An already-healthy daemon is reported instead of spawning a second
// one (the port bind would refuse it anyway).
func daemonStart(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("daemon start", flag.ContinueOnError)
	e := &cliEnv{}
	addGlobalFlags(fs, e)
	if err := fs.Parse(args); err != nil {
		return err
	}
	root, err := resolveDataRoot(e.dataRoot)
	if err != nil {
		return err
	}
	base := e.baseURL(root)
	if daemonUp(base) {
		fmt.Fprintln(stdout, "daemon already running")
		return nil
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(root, "logs"), 0o755); err != nil {
		return err
	}
	logf, err := os.OpenFile(filepath.Join(root, "logs", "daemon.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer logf.Close()
	cmd := exec.Command(exe, "daemon", "run", "--data-root", root)
	cmd.Stdout = logf
	cmd.Stderr = logf
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: windows.DETACHED_PROCESS | windows.CREATE_NEW_PROCESS_GROUP,
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	pid := cmd.Process.Pid
	// Track the daemon before waiting: a failure after this point must never
	// leave a running daemon that `daemon stop` cannot find.
	if err := writePIDFile(root, pid); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return err
	}
	_ = cmd.Process.Release()
	return awaitDaemonHealth(base, pid, root, stdout, daemonStartHealthBudget, daemonUp, processAlive)
}

// daemonStartHealthBudget bounds waiting for a detached daemon to answer
// health. A cold start runs recovery over the whole data root first, which can
// take far longer than the old fixed 15 s on a large root.
const daemonStartHealthBudget = 60 * time.Second

// daemonStartPoll is the health retry cadence while starting.
const daemonStartPoll = 100 * time.Millisecond

// awaitDaemonHealth waits for base to answer health, bounded by budget. It is
// status-aware: an exited process fails immediately (and its pid file is
// dropped), while a process still alive at the deadline is reported as
// started-but-not-healthy instead of a failure that would spawn a duplicate.
func awaitDaemonHealth(base string, pid int, root string, stdout io.Writer, budget time.Duration,
	up func(string) bool, alive func(int) bool) error {
	deadline := time.Now().Add(budget)
	for time.Now().Before(deadline) {
		if up(base) {
			fmt.Fprintf(stdout, "daemon started (pid %d)\n", pid)
			return nil
		}
		if !alive(pid) {
			_ = os.Remove(pidFilePath(root))
			return fmt.Errorf("daemon exited before becoming healthy at %s; see %s", base, filepath.Join(root, "logs", "daemon.log"))
		}
		time.Sleep(daemonStartPoll)
	}
	fmt.Fprintf(stdout, "daemon started (pid %d) but not yet healthy at %s\n", pid, base)
	return nil
}

// processAlive checks a pid without assuming it is our child.
func processAlive(pid int) bool {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	var code uint32
	if err := windows.GetExitCodeProcess(h, &code); err != nil {
		return false
	}
	return code == 259 // STILL_ACTIVE
}

// processStartTime reads a process's creation time. A stale pid file is only
// trusted when the pid still names the same process (no PID reuse).
func processStartTime(pid int) (time.Time, bool) {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return time.Time{}, false
	}
	defer windows.CloseHandle(h)
	var creation, exit, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(h, &creation, &exit, &kernel, &user); err != nil {
		return time.Time{}, false
	}
	return instance.FiletimeToTime(creation), true
}

// writePIDFile records pid + creation time so a later stop cannot kill an
// unrelated process that reused the pid.
func writePIDFile(root string, pid int) error {
	started, ok := processStartTime(pid)
	if !ok {
		return fmt.Errorf("cannot read start time of process %d", pid)
	}
	return os.WriteFile(pidFilePath(root), []byte(fmt.Sprintf("%d %d", pid, started.UnixNano())), 0o644)
}

// readPIDFile parses "<pid> <unix-nano start>".
func readPIDFile(root string) (int, time.Time, error) {
	b, err := os.ReadFile(pidFilePath(root))
	if err != nil {
		return 0, time.Time{}, err
	}
	var pid int
	var started int64
	if _, err := fmt.Sscanf(strings.TrimSpace(string(b)), "%d %d", &pid, &started); err != nil {
		return 0, time.Time{}, fmt.Errorf("daemon pid file is corrupt: %w", err)
	}
	return pid, time.Unix(0, started), nil
}

// daemonStop asks the running daemon to shut down gracefully (console-stop
// every server within the configured per-server timeout, then exit) and waits
// for the process to go. --force terminates immediately instead, skipping the
// graceful wait and the documented risk that world data is not flushed.
// --graceful-only fails instead of terminating when the graceful path cannot
// complete, so callers such as the desktop restart never kill live servers.
func daemonStop(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("daemon stop", flag.ContinueOnError)
	e := &cliEnv{}
	addGlobalFlags(fs, e)
	force := fs.Bool("force", false, "terminate immediately instead of the graceful shutdown")
	gracefulOnly := fs.Bool("graceful-only", false, "fail instead of terminating when a graceful shutdown is impossible")
	if err := fs.Parse(args); err != nil {
		return err
	}
	root, err := resolveDataRoot(e.dataRoot)
	if err != nil {
		return err
	}
	pid, started, err := readPIDFile(root)
	if errors.Is(err, os.ErrNotExist) {
		fmt.Fprintln(stdout, "daemon is not running")
		return nil
	}
	if err != nil {
		return err
	}
	cur, ok := processStartTime(pid)
	if !ok || !cur.Equal(started) {
		fmt.Fprintln(stdout, "daemon is not running (stale pid file)")
		_ = os.Remove(pidFilePath(root))
		return nil
	}
	if *force {
		if err := terminate(pid, 10*time.Second); err != nil {
			return err
		}
		_ = os.Remove(pidFilePath(root))
		fmt.Fprintln(stdout, "daemon stopped (forced)")
		return nil
	}
	// Ask the daemon to drain: it stops accepting requests, console-stops every
	// server and exits. The handler answers 202 immediately.
	client := &apiClient{base: e.baseURL(root), token: e.resolveToken(root)}
	if err := client.do(http.MethodPost, "/api/v1/shutdown", nil, nil); err != nil {
		if *gracefulOnly {
			return fmt.Errorf("daemon did not shut down gracefully (%w); it was left running so its servers are not killed", err)
		}
		// An older daemon without the endpoint: fall back to a hard stop with a
		// warning instead of leaving it running.
		fmt.Fprintf(stdout, "daemon shutdown request failed (%v); terminating\n", err)
		if err := terminate(pid, 10*time.Second); err != nil {
			return err
		}
		_ = os.Remove(pidFilePath(root))
		fmt.Fprintln(stdout, "daemon stopped (forced fallback)")
		return nil
	}
	cfg, _ := config.Load(configPath(root)) // defaults when missing/invalid
	budget := daemonStopBudget(cfg)
	if err := waitExit(pid, budget); err != nil {
		if *gracefulOnly {
			return fmt.Errorf("daemon did not exit within %s (%w); it was left running so its servers are not killed", budget, err)
		}
		fmt.Fprintf(stdout, "daemon did not exit within %s; terminating\n", budget)
		if err := terminate(pid, 10*time.Second); err != nil {
			return err
		}
		_ = os.Remove(pidFilePath(root))
		fmt.Fprintln(stdout, "daemon stopped (forced after timeout)")
		return nil
	}
	_ = os.Remove(pidFilePath(root))
	fmt.Fprintln(stdout, "daemon stopped")
	return nil
}

// terminate kills the daemon and waits up to budget for it to disappear.
func terminate(pid int, budget time.Duration) error {
	proc, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	if err := proc.Kill(); err != nil {
		return err
	}
	deadline := time.Now().Add(budget)
	for time.Now().Before(deadline) {
		if !processAlive(pid) {
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	if processAlive(pid) {
		return fmt.Errorf("process %d still alive after terminate", pid)
	}
	return nil
}

// waitExit polls the pid until it disappears or the budget expires.
func waitExit(pid int, budget time.Duration) error {
	deadline := time.Now().Add(budget)
	for time.Now().Before(deadline) {
		if !processAlive(pid) {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	if processAlive(pid) {
		return fmt.Errorf("process %d still alive after %s", pid, budget)
	}
	return nil
}

// reportStartupOrphans audits every tracked READY/STARTING process with
// CheckOrphan. OrphanYes is expected (this daemon supervises it). OrphanNo
// means the tracked pid was reused by a different process; OrphanUnknown means
// the evidence could not be read (e.g. access denied). Both are reported for
// an admin decision: CheckOrphan never auto-kills or auto-adopts. After a
// daemon restart the in-memory proc table is empty, so there is nothing to
// audit until processes are (re)launched.
// shortcut: cross-restart orphan detection needs the spawn evidence (pid,
// exe, creation time, command line) persisted in the store; until a persisted
// ProcRecord lands this audit only sees processes this daemon launched.
// Upgrade when process records survive a daemon restart.
func reportStartupOrphans(ctx context.Context, lc *instance.Lifecycle, stdout io.Writer) {
	insts, err := lc.List(ctx)
	if err != nil {
		fmt.Fprintf(stdout, "startup orphan check: list instances: %v\n", err)
		return
	}
	var reports []string
	for _, inst := range insts {
		if inst.State != instance.READY && inst.State != instance.STARTING {
			continue
		}
		proc, ok := lc.Process(inst.ID)
		if !ok {
			continue
		}
		src, ok := proc.(interface {
			PID() uint32
			Exe() string
			Created() time.Time
			Cmdline() string
		})
		if !ok {
			continue
		}
		verdict, err := instance.CheckOrphan(instance.OrphanRecord{
			PID:     src.PID(),
			Exe:     src.Exe(),
			Created: src.Created(),
			Cmdline: src.Cmdline(),
		})
		switch {
		case err != nil:
			reports = append(reports, fmt.Sprintf("%s (pid %d): check failed: %v", inst.ID, src.PID(), err))
		case verdict == instance.OrphanYes:
			// This daemon supervises the process: expected, not an orphan.
			continue
		case verdict == instance.OrphanNo:
			reports = append(reports, fmt.Sprintf("%s (pid %d, exe %s): tracked pid reused by a different process", inst.ID, src.PID(), src.Exe()))
		default: // OrphanUnknown
			reports = append(reports, fmt.Sprintf("%s (pid %d, exe %s): could not verify process evidence", inst.ID, src.PID(), src.Exe()))
		}
	}
	if len(reports) > 0 {
		fmt.Fprintf(stdout, "startup orphan check: admin decision required: %s\n", strings.Join(reports, "; "))
	}
}

func daemonStatus(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("daemon status", flag.ContinueOnError)
	e := &cliEnv{}
	addGlobalFlags(fs, e)
	if err := fs.Parse(args); err != nil {
		return err
	}
	root, err := resolveDataRoot(e.dataRoot)
	if err != nil {
		return err
	}
	base := e.baseURL(root)
	if !daemonUp(base) {
		fmt.Fprintln(stdout, "daemon is not running")
		return nil
	}
	fmt.Fprintf(stdout, "daemon running at %s\n", base)
	return nil
}

// recoverBaselineDirs repairs a killed restore before discarding staging: the
// aside dir may be the only good copy of an instance, so recovery runs first.
// An interrupted prune/purge leaves DELETING rows; finishing them is
// idempotent.
func recoverBaselineDirs(ctx context.Context, b *baseline.Baselines) error {
	if err := b.RecoverRestores(); err != nil {
		return err
	}
	if err := b.DiscardStaging(); err != nil {
		return err
	}
	// A kill between a capture's rename and its row transaction leaves an
	// unregistered final baseline dir; sweep it before serving (#54).
	if err := b.RecoverOrphanDirs(); err != nil {
		return err
	}
	return b.ReconcileDeleting(ctx)
}
