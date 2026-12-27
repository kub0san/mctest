package migration

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"mctest/internal/daemon/hub"
	"mctest/internal/instance"
	"mctest/internal/project"
	"mctest/internal/provision"
)

// GateResult is one §18 step-2 verification gate's outcome. Evidence is the
// raw proof collected for it (log lines, ports, hashes, identities) so a
// failure report never hides which jar or service failed.
type GateResult struct {
	Name     string
	Passed   bool
	Evidence []string
	Detail   string
}

// AllGreen reports whether every gate passed. Gates are independent: one red
// gate never stops the others from being evaluated and reported.
func AllGreen(results []GateResult) bool {
	for _, r := range results {
		if !r.Passed {
			return false
		}
	}
	return true
}

// DefaultMigrationJars is every bridged/utility/project jar A1 requires to load
// and enable on Paper 26.3, in dependency order (service plugins first, the
// paper bridge before the project plugins that may use it).
var DefaultMigrationJars = []string{
	"packetevents",
	"WorldEdit",
	"WorldGuard",
	"Multiverse-Core",
	"Citizens",
	"BetterModel",
	"Craftwire",
	"DeveloperMCP",
	"minecraft-mcp-paper",
	"pvp-core",
	"login-core",
	"battlegrounds-core",
}

// DefaultDeployProjects are the deploy A/B/C gates (§18 step 2).
var DefaultDeployProjects = []string{"pvp-core", "login-core", "battlegrounds-core"}

// DefaultMinecraftMCPCapabilities is every tool minecraft-mcp-paper advertises,
// read from the server.tool registrations in
// C:\Projects\_tools\minecraft-mcp\packages\mcp-server-paper\src (2026-12-17).
// Console dispatch is known broken (R17); each capability must be mapped to a
// proving test before the bridge may stay in the default set.
var DefaultMinecraftMCPCapabilities = []string{
	// commands.ts
	"run_console_command",
	"list_online_players",
	// javadocs.ts
	"search_javadocs",
	"fetch_javadoc_page",
	// logs.ts
	"get_server_logs",
	"subscribe_server_logs",
	"unsubscribe_server_logs",
	// plugins.ts
	"list_plugins",
	"install_plugin",
	"reload_plugin",
	"restart_server",
	// reflection.ts
	"reflect_invoke",
	"reflect_get_field",
	"reflect_set_field",
	"reflect_new_instance",
	"get_class_info",
	"var_get",
	"var_list",
	"var_delete",
	"var_clear",
}

// ReadinessAssessor is the readiness seam: *instance.Readiness in production.
type ReadinessAssessor interface {
	Assess(ctx context.Context, inst instance.Instance, spawn instance.LogMark) ([]instance.Outcome, error)
}

// HubProbe is the Craftwire seam: the hub handshake (list_instances) plus the
// server_info identity assertion.
type HubProbe interface {
	Status(ctx context.Context) hub.Status
	ServerInfo(ctx context.Context, instanceName string) (map[string]string, error)
}

// ProjectGates is the project build/deploy seam: *project.Projects in
// production. Deploy performs the full restart and requires the plugin to
// enable, so a nil deploy error is the restart+enable proof.
type ProjectGates interface {
	Build(ctx context.Context, id string) (project.BuildArtifact, error)
	Deploy(ctx context.Context, instanceID, jarPath string) error
}

// JavaManager is the Java runtime seam: *provision.JavaMgr in production.
type JavaManager interface {
	Detect() ([]provision.JavaRuntime, error)
	Resolve(minMajor int) (provision.JavaRuntime, error)
}

// GateDeps wires the gate runner's collaborators. A missing seam fails its
// gates loudly; it is never assumed green.
type GateDeps struct {
	Readiness ReadinessAssessor
	Hub       HubProbe
	Projects  ProjectGates
	Java      JavaManager
}

// GateConfig is the instance under test plus the operator inputs.
type GateConfig struct {
	Instance instance.Instance
	// CraftwireName is the generated hub-visible name (<slot>-<shortid>).
	CraftwireName string
	// Jars overrides DefaultMigrationJars (dependency order).
	Jars []string
	// Projects overrides DefaultDeployProjects.
	Projects []string
	// JavaMajor is the runtime floor (default RequiredJavaMajor).
	JavaMajor int
	// Spawn is the log mark taken before the boot under test (nil marks the
	// current end of the log).
	Spawn *instance.LogMark
	// QcartJoinConfirmed is the operator's confirmation that qcart joined;
	// QcartPlayerCountLine and QcartJoinLogLine are the evidence it must carry.
	QcartJoinConfirmed   bool
	QcartPlayerCountLine string
	QcartJoinLogLine     string
	// Capabilities overrides DefaultMinecraftMCPCapabilities.
	Capabilities []string
	// Proven maps a minecraft-mcp-paper capability to the test that proves it.
	// A capability without an entry is UNPROVEN.
	Proven map[string]string
}

// Gates runs the §18 step 2 verification gates against one migration instance.
type Gates struct {
	cfg  GateConfig
	deps GateDeps
}

// NewGates builds the gate runner.
func NewGates(cfg GateConfig, deps GateDeps) *Gates {
	if len(cfg.Jars) == 0 {
		cfg.Jars = DefaultMigrationJars
	}
	if len(cfg.Projects) == 0 {
		cfg.Projects = DefaultDeployProjects
	}
	if cfg.JavaMajor == 0 {
		cfg.JavaMajor = RequiredJavaMajor
	}
	if len(cfg.Capabilities) == 0 {
		cfg.Capabilities = DefaultMinecraftMCPCapabilities
	}
	if cfg.Proven == nil {
		cfg.Proven = MinecraftMCPProven()
	}
	return &Gates{cfg: cfg, deps: deps}
}

// RunAll runs every gate and returns their results in report order. It never
// early-exits on a failure: the report names every failing jar, bridge and
// deploy. The error is only context cancellation.
func (g *Gates) RunAll(ctx context.Context) ([]GateResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// One readiness run feeds the clean-boot, jar-load and DeveloperMCP gates:
	// a second assessment would read a different boot.
	var outcomes []instance.Outcome
	var assessErr error
	if g.deps.Readiness == nil {
		assessErr = fmt.Errorf("readiness service is not configured")
	} else {
		var spawn instance.LogMark
		if g.cfg.Spawn != nil {
			spawn = *g.cfg.Spawn
		} else {
			spawn, assessErr = instance.MarkLog(g.cfg.Instance)
		}
		if assessErr == nil {
			outcomes, assessErr = g.deps.Readiness.Assess(ctx, g.cfg.Instance, spawn)
		}
	}

	results := []GateResult{
		cleanBootGate(outcomes, assessErr),
		g.javaGate(),
		g.jarLoadGate(outcomes),
		g.capabilityGate(),
		g.craftwireSeesGate(ctx),
		g.craftwireIdentityGate(ctx),
		g.developerMCPGate(outcomes),
	}
	results = append(results, g.deployGates(ctx)...)
	results = append(results, g.qcartGate())
	return results, ctx.Err()
}

// cleanBootGate is `Done (` plus no SEVERE plugin errors.
func cleanBootGate(outcomes []instance.Outcome, assessErr error) GateResult {
	r := GateResult{Name: "clean boot"}
	booted := false
	for _, o := range outcomes {
		switch {
		case o.Check == "booted":
			if o.Status == instance.StatusPass {
				booted = true
			} else {
				r.Evidence = append(r.Evidence, fmt.Sprintf("booted: %s %s", o.Status, o.Detail))
			}
		case strings.HasPrefix(o.Check, "plugin:") && o.Status == instance.StatusFail:
			r.Evidence = append(r.Evidence, fmt.Sprintf("%s: %s", o.Check, o.Detail))
		case o.Check == "diagnostics" && isSevere(o.Detail):
			r.Evidence = append(r.Evidence, "SEVERE: "+o.Detail)
		}
	}
	if assessErr != nil {
		r.Evidence = append(r.Evidence, "readiness: "+assessErr.Error())
	}
	switch {
	case !booted:
		r.Detail = "no Done ( evidence"
	case len(r.Evidence) > 0:
		r.Detail = "errors during boot"
	default:
		r.Passed = true
		r.Evidence = append(r.Evidence, "Done ( observed; no SEVERE plugin errors")
	}
	return r
}

func isSevere(line string) bool {
	return strings.Contains(line, "SEVERE") || strings.Contains(line, "ERROR") || strings.Contains(line, "FATAL")
}

func (g *Gates) javaGate() GateResult {
	r := GateResult{Name: "java runtime"}
	if g.deps.Java == nil {
		r.Detail = "java manager is not configured"
		return r
	}
	rt, err := g.deps.Java.Resolve(g.cfg.JavaMajor)
	if err != nil {
		r.Detail = err.Error()
		r.Evidence = append(r.Evidence, fmt.Sprintf("required major %d: %v", g.cfg.JavaMajor, err))
		if rts, derr := g.deps.Java.Detect(); derr == nil {
			for _, d := range rts {
				r.Evidence = append(r.Evidence, fmt.Sprintf("detected java %d (%s) at %s", d.Major, d.Version, d.Path))
			}
		}
		return r
	}
	r.Passed = true
	r.Evidence = append(r.Evidence, fmt.Sprintf("java %d (%s, %s) at %s", rt.Major, rt.Version, rt.Implementor, rt.Path))
	return r
}

// jarLoadGate checks every expected jar against the readiness evidence. A jar
// with no evidence is reported by name, never silently dropped.
func (g *Gates) jarLoadGate(outcomes []instance.Outcome) GateResult {
	r := GateResult{Name: "jar load"}
	all := true
	for _, jar := range g.cfg.Jars {
		o, ok := pluginOutcome(outcomes, jar)
		switch {
		case !ok:
			all = false
			r.Evidence = append(r.Evidence, jar+": NO EVIDENCE (not silently dropped)")
		case o.Status == instance.StatusPass:
			r.Evidence = append(r.Evidence, jar+": loaded and enabled")
		default:
			all = false
			r.Evidence = append(r.Evidence, fmt.Sprintf("%s: %s %s", jar, o.Status, o.Detail))
		}
	}
	r.Passed = all
	if !all {
		r.Detail = "at least one jar did not load+enable; cutover is blocked"
	}
	return r
}

// pluginOutcome finds the readiness outcome for one jar. Names are folded the
// same way readiness folds them (version suffixes, prefixes), so a catalog
// name like craftwire-paper matches the Craftwire jar.
func pluginOutcome(outcomes []instance.Outcome, name string) (instance.Outcome, bool) {
	want := instance.NormalizePluginName(name)
	for _, o := range outcomes {
		got, ok := strings.CutPrefix(o.Check, "plugin:")
		if !ok {
			continue
		}
		// NormalizePluginName already folds bracketed names and version
		// suffixes. Bidirectional prefix matching accepted a shorter plugin
		// for a longer expected one (#191), producing false-green gates.
		if instance.NormalizePluginName(got) == want {
			return o, true
		}
	}
	return instance.Outcome{}, false
}

// capabilityGate enumerates minecraft-mcp-paper's advertised tools and maps
// each to a proving test or marks it UNPROVEN. Any unproven capability records
// the decision that the bridge is dropped from the default set.
func (g *Gates) capabilityGate() GateResult {
	r := GateResult{Name: "minecraft-mcp-paper capabilities"}
	var unproven []string
	for _, c := range g.cfg.Capabilities {
		if test, ok := g.cfg.Proven[c]; ok && test != "" {
			r.Evidence = append(r.Evidence, fmt.Sprintf("%s: proven by %s", c, test))
		} else {
			unproven = append(unproven, c)
			r.Evidence = append(r.Evidence, c+": UNPROVEN")
		}
	}
	if len(unproven) == 0 {
		r.Passed = true
		r.Detail = "every advertised capability has a proving test"
		r.Evidence = append(r.Evidence, "all advertised capabilities are proven: minecraft-mcp-paper may return to the bridges set (0013_bridge_defaults.sql)")
		return r
	}
	r.Detail = fmt.Sprintf("%d of %d advertised capabilities have no proving test", len(unproven), len(g.cfg.Capabilities))
	// The bridge is known broken for console dispatch; keeping it by default
	// with unproven tools is the silent failure this gate exists to prevent.
	// 0013_bridge_defaults.sql moves it out of the bridges set (optional).
	r.Evidence = append(r.Evidence, "DECISION: minecraft-mcp-paper dropped from the default bridge set (optional only) until every advertised capability has a proving test")
	if !g.jarExpected("minecraft-mcp-paper") {
		// Already dropped: nothing broken ships by default, so it cannot block.
		r.Passed = true
		r.Evidence = append(r.Evidence, "minecraft-mcp-paper is not installed in this instance: the unproven tools are not in the default set")
	}
	return r
}

// jarExpected reports whether name is in the instance's expected jar set.
func (g *Gates) jarExpected(name string) bool {
	want := instance.NormalizePluginName(name)
	for _, jar := range g.cfg.Jars {
		if instance.NormalizePluginName(jar) == want {
			return true
		}
	}
	return false
}

func (g *Gates) craftwireSeesGate(ctx context.Context) GateResult {
	r := GateResult{Name: "craftwire sees instance"}
	if g.deps.Hub == nil {
		r.Detail = "hub is not configured"
		return r
	}
	st := g.deps.Hub.Status(ctx)
	r.Evidence = append(r.Evidence, fmt.Sprintf("hub %s: healthy=%t compatible=%t version=%q instances=%v",
		st.Endpoint, st.Healthy, st.Compatible, st.Version, st.Instances))
	if !st.Healthy {
		r.Detail = "hub handshake failed: " + st.Detail
		return r
	}
	if !containsString(st.Instances, g.cfg.CraftwireName) {
		r.Detail = fmt.Sprintf("list_instances does not contain %q", g.cfg.CraftwireName)
		return r
	}
	r.Passed = true
	return r
}

// craftwireIdentityGate is the server_info assertion: the hub must report the
// instance under test, not just any instance.
func (g *Gates) craftwireIdentityGate(ctx context.Context) GateResult {
	r := GateResult{Name: "craftwire identity"}
	if g.deps.Hub == nil {
		r.Detail = "hub is not configured"
		return r
	}
	info, err := g.deps.Hub.ServerInfo(ctx, g.cfg.CraftwireName)
	if err != nil {
		r.Detail = "server_info: " + err.Error()
		return r
	}
	for _, k := range sortedKeys(info) {
		r.Evidence = append(r.Evidence, fmt.Sprintf("server_info %s=%s", k, info[k]))
	}
	name := infoIdentity(info)
	if name != g.cfg.CraftwireName {
		r.Detail = fmt.Sprintf("server_info identity %q != %q", name, g.cfg.CraftwireName)
		return r
	}
	r.Passed = true
	return r
}

// infoIdentity is the instance name in a server_info reply. The exact shape is
// VERIFY-IN-P4, so the obvious keys are accepted.
func infoIdentity(info map[string]string) string {
	for _, k := range []string{"name", "instance", "instance_name", "id"} {
		if v := info[k]; v != "" {
			return v
		}
	}
	return ""
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func containsString(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

// developerMCPGate is the DeveloperMCP HTTP bridge probe recorded by readiness.
func (g *Gates) developerMCPGate(outcomes []instance.Outcome) GateResult {
	r := GateResult{Name: "DeveloperMCP bridge"}
	port := g.cfg.Instance.Slot.DevMCP
	var found *instance.Outcome
	for i := range outcomes {
		if outcomes[i].Check == "bridge:DeveloperMCP" {
			found = &outcomes[i]
			break
		}
	}
	if found == nil {
		r.Detail = fmt.Sprintf("no bridge probe evidence for DeveloperMCP on port %d", port)
		return r
	}
	if found.Status != instance.StatusPass {
		r.Detail = found.Detail
		r.Evidence = append(r.Evidence, fmt.Sprintf("DeveloperMCP port %d: %s %s", port, found.Status, found.Detail))
		return r
	}
	r.Passed = true
	r.Evidence = append(r.Evidence, fmt.Sprintf("DeveloperMCP answered HTTP on port %d", port))
	return r
}

// deployGates runs A/B/C independently: each is build -> deploy (which restarts
// and requires the plugin to enable). A failure in one never skips the rest.
func (g *Gates) deployGates(ctx context.Context) []GateResult {
	out := make([]GateResult, 0, len(g.cfg.Projects))
	for _, id := range g.cfg.Projects {
		r := GateResult{Name: "project deploy " + id}
		if g.deps.Projects == nil {
			r.Detail = "project service is not configured"
			out = append(out, r)
			continue
		}
		art, err := g.deps.Projects.Build(ctx, id)
		if err != nil {
			r.Detail = "build failed"
			r.Evidence = append(r.Evidence, "build: "+err.Error())
			out = append(out, r)
			continue
		}
		r.Evidence = append(r.Evidence, fmt.Sprintf("build: %s (sha256 %s)", art.Path, art.SHA256))
		if err := g.deps.Projects.Deploy(ctx, g.cfg.Instance.ID, art.Path); err != nil {
			r.Detail = "deploy/restart/enable failed"
			r.Evidence = append(r.Evidence, "deploy: "+err.Error())
			out = append(out, r)
			continue
		}
		r.Passed = true
		r.Evidence = append(r.Evidence, "deploy: jar installed, full restart, plugin enabled")
		out = append(out, r)
	}
	return out
}

// qcartGate is the operator-confirmed join on the migration game port. The
// confirmation alone is not evidence: the player-count line and the join log
// line are captured verbatim, and the gate fails when either is missing.
func (g *Gates) qcartGate() GateResult {
	r := GateResult{Name: "player join (qcart)"}
	if !g.cfg.QcartJoinConfirmed {
		r.Detail = "PENDING: operator confirmation required"
		r.Evidence = append(r.Evidence,
			fmt.Sprintf("have qcart join 127.0.0.1:%d (ops state documented)", g.cfg.Instance.Slot.Game),
			"collect the console line: There are N of a max of M players online: ... qcart ...",
			"collect the join log line: qcart joined the game",
			"re-run with the confirmation and both lines once recorded")
		return r
	}
	r.Evidence = append(r.Evidence, "operator-confirmed")
	var missing []string
	if strings.TrimSpace(g.cfg.QcartPlayerCountLine) == "" {
		missing = append(missing, "player-count line")
	}
	if strings.TrimSpace(g.cfg.QcartJoinLogLine) == "" {
		missing = append(missing, "join log line")
	}
	if len(missing) > 0 {
		r.Detail = "confirmation without evidence: missing " + strings.Join(missing, ", ")
		r.Evidence = append(r.Evidence, r.Detail)
		return r
	}
	r.Passed = true
	r.Evidence = append(r.Evidence,
		fmt.Sprintf("qcart joined the migration server on port %d", g.cfg.Instance.Slot.Game),
		"player count: "+g.cfg.QcartPlayerCountLine,
		"join log: "+g.cfg.QcartJoinLogLine)
	return r
}
