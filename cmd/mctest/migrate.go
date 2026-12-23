package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"mctest/internal/baseline"
	"mctest/internal/config"
	"mctest/internal/daemon/auth"
	"mctest/internal/daemon/eula"
	"mctest/internal/daemon/hub"
	"mctest/internal/daemon/migration"
	"mctest/internal/instance"
	"mctest/internal/project"
	"mctest/internal/provision"
	"mctest/internal/store"
)

// runMigrate implements `mctest migrate provision|abort|gates|cutover|delete-old`.
// It works directly on the data root's database (the daemon owns no migration
// route yet), so the daemon must be stopped while the migration slot is
// managed.
func runMigrate(args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("migrate: provision|abort|gates|cutover|delete-old required")
	}
	sub := args[0]
	fs := flag.NewFlagSet("migrate "+sub, flag.ContinueOnError)
	e := &cliEnv{}
	addGlobalFlags(fs, e)
	oldDir := fs.String("old-server-dir", migration.DefaultOldServerDir, "legacy server folder")
	instanceID := fs.String("instance", "", "instance id (gates)")
	qcartConfirmed := fs.Bool("qcart-confirmed", false, "operator confirmed qcart joined (gates)")
	qcartCount := fs.String("qcart-player-count", "", "console player-count line (gates)")
	qcartJoin := fs.String("qcart-join-log", "", "join log line (gates)")
	confirm := fs.Bool("confirm", false, "confirm the irreversible deletion of the old server folder (delete-old, cutover)")
	dryRun := fs.Bool("dry-run", false, "cutover: run the non-destructive steps and stop before deletion")
	resume := fs.Bool("resume", false, "cutover: continue the persisted saga")
	rollback := fs.Bool("rollback", false, "cutover: reverse a cutover that has not deleted the old folder")
	decide := fs.String("decide", "", "cutover: resolve the pending step (forward|rollback)")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	switch sub {
	case "provision", "abort", "gates", "delete-old", "cutover":
	default:
		return fmt.Errorf("migrate: unknown subcommand %q", sub)
	}

	root, err := resolveDataRoot(e.dataRoot)
	if err != nil {
		return err
	}
	cfg, err := config.Load(configPath(root))
	if err != nil {
		return err
	}
	st, err := store.Open(filepath.Join(root, "db.sqlite"))
	if err != nil {
		return err
	}
	defer st.Close()

	ports, err := instance.NewPorts(cfg.PortPoolSize)
	if err != nil {
		return err
	}
	eu := eula.New(filepath.Join(root, "eula-acceptance.json"), eula.Text)
	ua := "mctest/0.1"
	if cfg.UserAgentContact != "" {
		ua += " (contact: " + cfg.UserAgentContact + ")"
	}
	httpClient := &http.Client{Timeout: 2 * time.Minute}
	jarCacheDir := filepath.Join(root, "cache")

	lcCfg := lifecycleConfig(root, cfg)
	// The migrate path boots and restarts the instance for the gates, so it
	// needs the same launcher the daemon uses (otherwise a restarted
	// operation stays STARTING and readiness times out).
	migJava := provision.NewJavaMgr(cfg.JavaSearchPaths, filepath.Join(jarCacheDir, "java"))
	lcCfg.StartProcess, lcCfg.StopProcess = serverProcessSeams(root, migJava, instance.NewSupervisor())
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
	lc := instance.NewLifecycle(st.DB(), ports, lcCfg)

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

	ctx := auth.WithInternalPrincipal(context.Background(), "migration")
	switch sub {
	case "provision":
		m := migration.New(migration.Config{
			DB:        st.DB(),
			Ports:     ports,
			Lifecycle: lc,
			Provision: instance.ProvisionConfig{
				DataRoot: root,
				Providers: map[string]instance.SoftwareSource{
					"paper": provision.NewFillV3(cfg.FillPaperBaseURL, "paper", ua, httpClient, filepath.Join(jarCacheDir, "server")),
				},
				Java:            provision.NewJavaMgr(cfg.JavaSearchPaths, filepath.Join(jarCacheDir, "java")),
				Catalog:         catalog,
				Eula:            eu.Status,
				JarCacheDir:     jarCacheDir,
				ApprovedRoots:   cfg.ApprovedRoots,
				CraftwireHubURL: "http://127.0.0.1:7777",
			},
			OldServerDir: *oldDir,
			AllowedOps:   cfg.AllowedPlayerIdentities,
		})
		inst, err := m.ProvisionGlobal(ctx)
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "migration instance %s on slot %d (game port %d)\n", inst.ID, inst.Slot.Index, inst.Slot.Game)
		return nil
	case "gates":
		return runMigrationGates(ctx, stdout, *instanceID, *qcartConfirmed, *qcartCount, *qcartJoin, root, cfg, st, lc, catalog, jarCacheDir)
	case "cutover":
		return runCutover(ctx, cutoverEnv{
			root:   root,
			cfg:    cfg,
			st:     st,
			lc:     lc,
			ports:  ports,
			oldDir: *oldDir,
			stdout: stdout,
		}, cutoverOptions{
			confirm:    *confirm,
			dryRun:     *dryRun,
			resume:     *resume,
			rollback:   *rollback,
			decide:     *decide,
			instanceID: *instanceID,
		})
	case "delete-old":
		m := migration.New(migration.Config{DB: st.DB(), OldServerDir: *oldDir})
		if !*confirm {
			fmt.Fprintf(stdout, "would delete %s (trusted parent %s)\n", *oldDir, filepath.Dir(*oldDir))
			return fmt.Errorf("migrate delete-old: --confirm is required")
		}
		if err := m.DeleteOld(ctx, true); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "deleted %s; retired launchers recorded in the migration journal\n", *oldDir)
		return nil
	default: // abort
		m := migration.New(migration.Config{DB: st.DB(), Ports: ports, Lifecycle: lc})
		if err := m.ReleaseSlot(ctx); err != nil {
			return err
		}
		fmt.Fprintln(stdout, "migration slot released")
		return nil
	}
}

// runMigrationGates boots the migration instance once, runs every §18 step-2
// gate against that boot and prints the report. It never starts a second boot:
// one readiness run feeds the boot, jar and bridge gates.
func runMigrationGates(ctx context.Context, stdout io.Writer, instanceID string, qcartConfirmed bool, qcartCountLine, qcartJoinLogLine, root string, cfg config.Config, st *store.Store, lc *instance.Lifecycle, catalog *provision.Catalog, jarCacheDir string) error {
	if instanceID == "" {
		return fmt.Errorf("migrate gates: --instance is required")
	}
	inst, err := lc.Get(ctx, instanceID)
	if err != nil {
		return err
	}

	// The join gate is manual: ask before the run so the report carries the
	// operator's answer and the two evidence lines verbatim.
	if !qcartConfirmed {
		qcartConfirmed, qcartCountLine, qcartJoinLogLine = promptQcart(stdout, inst.Slot.Game, qcartCountLine, qcartJoinLogLine)
	} else {
		qcartCountLine, qcartJoinLogLine = promptMissingLines(stdout, qcartCountLine, qcartJoinLogLine)
	}

	// The boot under test is a fresh restart: mark the log first so the
	// assessment only reads the new boot, never stale evidence.
	spawn, err := instance.MarkLog(inst)
	if err != nil {
		return err
	}
	if err := restartForGates(ctx, lc, inst.ID); err != nil {
		return err
	}

	rc := migrationReadiness(ctx, cfg, inst, catalog, root)
	rd := instance.NewReadiness(rc)
	if proc, ok := lc.Process(inst.ID); ok {
		rd.Alive = func() bool { return lc.HasProcess(inst.ID) }
		if c, ok := proc.(interface{ ConsoleWrite(string) error }); ok {
			rd.Console = c.ConsoleWrite
		}
	}

	javaMgr := provision.NewJavaMgr(cfg.JavaSearchPaths, filepath.Join(jarCacheDir, "java"))
	projects := project.NewProjects(project.Config{
		DB:                  st.DB(),
		Refs:                &baseline.ArtifactRefs{DB: st.DB()},
		Lifecycle:           lc,
		DataRoot:            root,
		Registry:            project.NewRegistry(cfg.ProjectRegistry).WithOverrides(projectOverrides(cfg.ProjectOverrides)),
		MaxConcurrentBuilds: cfg.MaxConcurrentBuilds,
		MaxBuildsPerProject: cfg.RetentionMaxProjectBuilds,
		Java:                javaMgr,
		ApprovedRoots:       cfg.ApprovedRoots,
		CacheDir:            filepath.Join(jarCacheDir, "custom"),
	})
	projects.ReadinessConfig = rc

	cw := instance.NewCraftwire(inst, root, "http://127.0.0.1:7777")
	g := migration.NewGates(migration.GateConfig{
		Instance:             inst,
		CraftwireName:        cw.InstanceName(),
		Jars:                 pluginNames(rc),
		Spawn:                &spawn,
		QcartJoinConfirmed:   qcartConfirmed,
		QcartPlayerCountLine: qcartCountLine,
		QcartJoinLogLine:     qcartJoinLogLine,
	}, migration.GateDeps{
		Readiness: rd,
		Hub:       &hubProbe{h: hub.New(hub.DefaultPort)},
		Projects:  projects,
		Java:      javaMgr,
	})

	results, err := g.RunAll(ctx)
	if err != nil {
		return err
	}
	failed := 0
	for _, r := range results {
		status := "PASS"
		if !r.Passed {
			status = "FAIL"
			failed++
		}
		fmt.Fprintf(stdout, "%s  %s", status, r.Name)
		if r.Detail != "" {
			fmt.Fprintf(stdout, " - %s", r.Detail)
		}
		fmt.Fprintln(stdout)
		for _, ev := range r.Evidence {
			fmt.Fprintf(stdout, "      %s\n", ev)
		}
	}
	// Persist the gate outcome keyed to the instance so the cutover can require
	// a real, green result instead of an unverified operator claim. A failed
	// run records gates_ok=0 so a later cutover is blocked until gates pass.
	evidence, _ := json.Marshal(results)
	_, serr := st.DB().ExecContext(ctx, `INSERT INTO migration_gates(instance_id, gates_ok, ran_at, evidence)
		VALUES (?,?,?,?)
		ON CONFLICT(instance_id) DO UPDATE SET gates_ok=excluded.gates_ok, ran_at=excluded.ran_at, evidence=excluded.evidence`,
		instanceID, boolToInt(failed == 0), time.Now().UTC().Format("2006-01-02T15:04:05.000Z"), evidence)
	if serr != nil {
		return serr
	}
	if failed > 0 {
		return fmt.Errorf("migration gates: %d gate(s) failed", failed)
	}
	return nil
}

// boolToInt maps a bool to the 1/0 SQLite stores for boolean flags.
func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// instanceRestarter is the lifecycle restart the gates CLI needs.
type instanceRestarter interface {
	Restart(ctx context.Context, instanceID string) (instance.Operation, error)
}

// restartForGates restarts the instance and refuses to continue on a failed
// operation: Lifecycle.Restart can report a failure through the operation with
// a nil error, and the readiness wait must never run against a dead server.
func restartForGates(ctx context.Context, r instanceRestarter, instanceID string) error {
	op, err := r.Restart(ctx, instanceID)
	if err != nil {
		return err
	}
	if op.State == instance.OpFailed {
		msg := "restart failed"
		if op.Error != nil {
			msg = op.Error.Code + ": " + op.Error.Message
		}
		return fmt.Errorf("migrate gates: restart %s: %s", instanceID, msg)
	}
	return nil
}

// promptQcart asks the operator for the manual join gate and captures the two
// evidence lines: the console player-count line and the join log line. Values
// already passed as flags are kept.
func promptQcart(stdout io.Writer, gamePort int, countLine, joinLine string) (bool, string, string) {
	fmt.Fprintf(stdout, "player join gate: have qcart join 127.0.0.1:%d and collect the console player-count line and the join log line.\n", gamePort)
	fmt.Fprint(stdout, "qcart joined and both lines are recorded? [y/N] ")
	reader := bufio.NewReader(os.Stdin)
	answer, _ := reader.ReadString('\n')
	if !isYes(answer) {
		return false, countLine, joinLine
	}
	return true,
		promptMissingLine(reader, stdout, "paste the console player-count line", countLine),
		promptMissingLine(reader, stdout, "paste the join log line", joinLine)
}

// promptMissingLines fills the evidence lines for an already-confirmed gate.
func promptMissingLines(stdout io.Writer, countLine, joinLine string) (string, string) {
	reader := bufio.NewReader(os.Stdin)
	return promptMissingLine(reader, stdout, "paste the console player-count line", countLine),
		promptMissingLine(reader, stdout, "paste the join log line", joinLine)
}

func promptMissingLine(reader *bufio.Reader, stdout io.Writer, label, have string) string {
	if strings.TrimSpace(have) != "" {
		return have
	}
	fmt.Fprintf(stdout, "%s: ", label)
	line, _ := reader.ReadString('\n')
	return strings.TrimRight(line, "\r\n")
}

func isYes(answer string) bool {
	answer = strings.TrimSpace(answer)
	return strings.EqualFold(answer, "y") || strings.EqualFold(answer, "yes")
}

// migrationReadiness rebuilds the readiness policy for an existing instance
// from its installed plugins and the catalog's dependency metadata.
func migrationReadiness(ctx context.Context, cfg config.Config, inst instance.Instance, catalog *provision.Catalog, dataRoot string) instance.ReadinessConfig {
	rc := instance.ReadinessConfig{
		StartupTimeout: time.Duration(cfg.StartupTimeoutSeconds) * time.Second,
		Stabilization:  time.Duration(cfg.StabilizationSeconds) * time.Second,
		PollInterval:   500 * time.Millisecond,
		ProbeTimeout:   5 * time.Second,
		Craftwire:      instance.CraftwireSpec{HubURL: "http://127.0.0.1:7777"},
	}
	jars, _ := filepath.Glob(filepath.Join(inst.WorkingDir(dataRoot), "plugins", "*.jar"))
	for _, path := range jars {
		name := strings.TrimSuffix(filepath.Base(path), ".jar")
		spec := instance.PluginSpec{Name: name, Category: instance.Required}
		if e, err := catalog.Entry(ctx, instance.NormalizePluginName(name)); err == nil {
			spec.Name = e.Name
			spec.Depends = e.Depends
			spec.SoftDepends = e.SoftDepends
			switch strings.ToLower(e.PluginSet) {
			case "utility", "optional":
				spec.Category = instance.Optional
			}
		}
		rc.Plugins = append(rc.Plugins, spec)
		switch instance.NormalizePluginName(spec.Name) {
		case "developermcp":
			rc.Bridges = append(rc.Bridges, instance.BridgeSpec{Name: "DeveloperMCP", Category: instance.Required, Enabled: true, Port: inst.Slot.DevMCP, Kind: "http"})
		case "minecraft-mcp-paper":
			rc.Bridges = append(rc.Bridges, instance.BridgeSpec{Name: "PaperWS", Category: instance.Required, Enabled: true, Port: inst.Slot.PaperWS, Kind: "websocket"})
		case "craftwire", "craftwire-paper":
			rc.Craftwire.Enabled = true
		}
	}
	return rc
}

// pluginNames is the installed jar set in dependency order as readiness sees
// it (the catalog already pulls required dependencies in).
func pluginNames(rc instance.ReadinessConfig) []string {
	out := make([]string, 0, len(rc.Plugins))
	for _, p := range rc.Plugins {
		out = append(out, p.Name)
	}
	return out
}

// hubProbe adds the server_info identity assertion to hub.Hub's handshake.
type hubProbe struct{ h *hub.Hub }

func (p *hubProbe) Status(ctx context.Context) hub.Status { return p.h.Status(ctx) }

func (p *hubProbe) ServerInfo(ctx context.Context, instanceName string) (map[string]string, error) {
	return hubServerInfo(ctx, p.h.Endpoint(), p.h.Token, instanceName)
}

// hubServerInfo speaks the minimum MCP over HTTP for the server_info tool:
// initialize, then tools/call. The exact argument and reply shapes are
// VERIFY-IN-P4, so the reply text is parsed leniently into flat string fields.
func hubServerInfo(ctx context.Context, endpoint, token, instanceName string) (map[string]string, error) {
	if !strings.HasSuffix(strings.TrimRight(endpoint, "/"), "/mcp") {
		endpoint = strings.TrimRight(endpoint, "/") + "/mcp"
	}
	client := &http.Client{Timeout: 10 * time.Second}
	init := map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "initialize",
		"params": map[string]any{
			"protocolVersion": "2025-06-18",
			"capabilities":    map[string]any{},
			"clientInfo":      map[string]any{"name": "mctest", "version": "1"},
		},
	}
	_, session, err := hubRPC(ctx, client, endpoint, token, "", init)
	if err != nil {
		return nil, err
	}
	_, _, _ = hubRPC(ctx, client, endpoint, token, session,
		map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"})
	call := map[string]any{
		"jsonrpc": "2.0", "id": 2, "method": "tools/call",
		"params": map[string]any{"name": "server_info", "arguments": map[string]any{"instance": instanceName}},
	}
	result, _, err := hubRPC(ctx, client, endpoint, token, session, call)
	if err != nil {
		return nil, err
	}
	var reply struct {
		Content []struct{ Text string } `json:"content"`
		IsError bool                    `json:"isError"`
	}
	if err := json.Unmarshal(result, &reply); err != nil {
		return nil, fmt.Errorf("server_info reply: %w", err)
	}
	if reply.IsError {
		return nil, fmt.Errorf("server_info failed for %s", instanceName)
	}
	info := map[string]string{}
	for _, c := range reply.Content {
		flattenStrings([]byte(c.Text), info)
	}
	return info, nil
}

// flattenStrings collects JSON leaves into out. Map keys are visited in sorted
// order and the first value for a key wins, so the identity is deterministic
// despite Go's random map order. Strings are kept verbatim, numbers and
// booleans via their JSON text; null and nested containers are skipped.
func flattenStrings(raw []byte, out map[string]string) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if dec.Decode(&v) != nil {
		return
	}
	var walk func(key string, x any)
	walk = func(key string, x any) {
		switch val := x.(type) {
		case map[string]any:
			keys := make([]string, 0, len(val))
			for k := range val {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				walk(k, val[k])
			}
		case []any:
			for _, e := range val {
				walk(key, e)
			}
		case string:
			if key != "" && out[key] == "" {
				out[key] = val
			}
		case json.Number:
			if key != "" && out[key] == "" {
				out[key] = val.String()
			}
		case bool:
			if key != "" && out[key] == "" {
				out[key] = strconv.FormatBool(val)
			}
		}
	}
	walk("", v)
}

// hubRPC posts one JSON-RPC message and returns its result plus the MCP
// session id. The protocol helper stays here: the hub package's handshake is
// list_instances-only.
func hubRPC(ctx context.Context, client *http.Client, endpoint, token, session string, payload any) (json.RawMessage, string, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, session, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, session, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if session != "" {
		req.Header.Set("Mcp-Session-Id", session)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, session, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if id := resp.Header.Get("Mcp-Session-Id"); id != "" {
		session = id
	}
	if resp.StatusCode >= 400 {
		return nil, session, fmt.Errorf("hub MCP HTTP %d", resp.StatusCode)
	}
	for _, part := range rpcParts(raw, resp.Header.Get("Content-Type")) {
		var envelope struct {
			Result json.RawMessage           `json:"result"`
			Error  *struct{ Message string } `json:"error"`
		}
		if json.Unmarshal(part, &envelope) != nil {
			continue
		}
		if envelope.Error != nil {
			return nil, session, fmt.Errorf("hub MCP error: %s", envelope.Error.Message)
		}
		if envelope.Result != nil {
			return envelope.Result, session, nil
		}
	}
	return nil, session, fmt.Errorf("hub MCP: no JSON-RPC response")
}

// rpcParts splits a JSON or SSE body into candidate JSON-RPC messages.
func rpcParts(raw []byte, contentType string) [][]byte {
	if !strings.Contains(contentType, "text/event-stream") {
		return [][]byte{raw}
	}
	var out [][]byte
	for _, line := range strings.Split(string(raw), "\n") {
		if data, ok := strings.CutPrefix(strings.TrimSpace(line), "data:"); ok {
			if data = strings.TrimSpace(data); data != "" {
				out = append(out, []byte(data))
			}
		}
	}
	return out
}
