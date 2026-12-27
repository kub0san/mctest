package migration

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"mctest/internal/daemon/hub"
	"mctest/internal/instance"
	"mctest/internal/project"
	"mctest/internal/provision"
)

// ---------------------------------------------------------------------------
// Fakes: the gate runner never starts a real server in these tests.
// ---------------------------------------------------------------------------

type fakeReadiness struct {
	outcomes []instance.Outcome
	err      error
	calls    int
}

func (f *fakeReadiness) Assess(ctx context.Context, inst instance.Instance, spawn instance.LogMark) ([]instance.Outcome, error) {
	f.calls++
	return f.outcomes, f.err
}

type fakeHub struct {
	status  hub.Status
	info    map[string]string
	infoErr error
}

func (f *fakeHub) Status(ctx context.Context) hub.Status { return f.status }

func (f *fakeHub) ServerInfo(ctx context.Context, instanceName string) (map[string]string, error) {
	return f.info, f.infoErr
}

type fakeProjects struct {
	artifacts map[string]string
	buildErr  map[string]error
	deployErr map[string]error
	built     []string
	deployed  []string
}

func (f *fakeProjects) Build(ctx context.Context, id string) (project.BuildArtifact, error) {
	f.built = append(f.built, id)
	if err := f.buildErr[id]; err != nil {
		return project.BuildArtifact{}, err
	}
	path := f.artifacts[id]
	if path == "" {
		path = `C:\builds\` + id + `.jar`
	}
	return project.BuildArtifact{ProjectID: id, Path: path, SHA256: "sha-" + id}, nil
}

func (f *fakeProjects) Deploy(ctx context.Context, instanceID, jarPath string) error {
	f.deployed = append(f.deployed, instanceID+":"+jarPath)
	for id, err := range f.deployErr {
		if strings.Contains(jarPath, id) {
			return err
		}
	}
	return nil
}

type fakeJava struct {
	runtimes []provision.JavaRuntime
	err      error
	asked    int
}

func (f *fakeJava) Detect() ([]provision.JavaRuntime, error) { return f.runtimes, f.err }

func (f *fakeJava) Resolve(minMajor int) (provision.JavaRuntime, error) {
	f.asked = minMajor
	for _, r := range f.runtimes {
		if r.Major >= minMajor {
			return r, nil
		}
	}
	return provision.JavaRuntime{}, errors.New("JAVA_MISSING: no runtime")
}

func testInstance(t *testing.T) instance.Instance {
	t.Helper()
	return instance.Instance{
		ID:   "i-migration",
		Dir:  t.TempDir(),
		Slot: instance.Slot{Index: 1, InstanceID: "i-migration", Game: 25567, DevMCP: 25375, PaperWS: 25576},
	}
}

// goodOutcomes is a clean boot where every default jar enabled.
func goodOutcomes() []instance.Outcome {
	out := []instance.Outcome{
		{Check: "booted", Category: instance.Required, Status: instance.StatusPass},
		{Check: "responsive", Category: instance.Required, Status: instance.StatusPass},
		{Check: "bridge:DeveloperMCP", Category: instance.Required, Status: instance.StatusPass},
	}
	for _, jar := range DefaultMigrationJars {
		out = append(out, instance.Outcome{
			Check:    "plugin:" + instance.NormalizePluginName(jar),
			Category: instance.Required,
			Status:   instance.StatusPass,
		})
	}
	return out
}

func setOutcome(outcomes []instance.Outcome, check string, o instance.Outcome) []instance.Outcome {
	for i := range outcomes {
		if outcomes[i].Check == check {
			outcomes[i] = o
			return outcomes
		}
	}
	return append(outcomes, o)
}

func allProven() map[string]string {
	proven := map[string]string{}
	for _, c := range DefaultMinecraftMCPCapabilities {
		proven[c] = "TestProves" + c
	}
	return proven
}

func healthyHub(name string) *fakeHub {
	return &fakeHub{
		status: hub.Status{
			Port: 7777, Endpoint: "http://127.0.0.1:7777",
			Listening: true, Healthy: true, Compatible: true,
			Version:   "0.11.2",
			Instances: []string{name, "global-test-server-26.3"},
		},
		info: map[string]string{"name": name, "version": "26.3"},
	}
}

func goodGates(t *testing.T, ready *fakeReadiness, h *fakeHub, p *fakeProjects, j *fakeJava) *Gates {
	t.Helper()
	return NewGates(GateConfig{
		Instance:      testInstance(t),
		CraftwireName: "1-i-migrat",
		Proven:        allProven(),
	}, GateDeps{Readiness: ready, Hub: h, Projects: p, Java: j})
}

func goodDeps(t *testing.T, outcomes []instance.Outcome) (*fakeReadiness, *fakeHub, *fakeProjects, *fakeJava) {
	t.Helper()
	return &fakeReadiness{outcomes: outcomes},
		healthyHub("1-i-migrat"),
		&fakeProjects{},
		&fakeJava{runtimes: []provision.JavaRuntime{{Major: 25, Version: "25.0.2", Implementor: "Zulu", Path: `C:\Tools\Java\zulu-25`}}}
}

func findGate(t *testing.T, results []GateResult, name string) GateResult {
	t.Helper()
	for _, r := range results {
		if r.Name == name {
			return r
		}
	}
	t.Fatalf("gate %q missing from report %v", name, gateNames(results))
	return GateResult{}
}

func gateNames(results []GateResult) []string {
	names := make([]string, len(results))
	for i, r := range results {
		names[i] = r.Name
	}
	return names
}

func evidenceContains(r GateResult, sub string) bool {
	for _, e := range r.Evidence {
		if strings.Contains(e, sub) {
			return true
		}
	}
	return false
}

func evidencePrefix(r GateResult, prefix string) bool {
	for _, e := range r.Evidence {
		if strings.HasPrefix(e, prefix) {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

// TestFailingJarBlocksCutover: one failing jar makes AllGreen false and the
// failing jar is NAMED in the report - never silently dropped.
func TestFailingJarBlocksCutover(t *testing.T) {
	ready, h, p, j := goodDeps(t, setOutcome(goodOutcomes(), "plugin:login-core",
		instance.Outcome{Check: "plugin:login-core", Category: instance.Required, Status: instance.StatusFail, Detail: "disabled: [login-core] Error occurred while enabling login-core"}))
	g := goodGates(t, ready, h, p, j)

	results, err := g.RunAll(context.Background())
	if err != nil {
		t.Fatalf("RunAll: %v", err)
	}
	jar := findGate(t, results, "jar load")
	if jar.Passed {
		t.Fatalf("jar load passed with a failing jar: %+v", jar)
	}
	if !evidenceContains(jar, "login-core") {
		t.Fatalf("failing jar not named in evidence: %v", jar.Evidence)
	}
	if AllGreen(results) {
		t.Fatal("AllGreen true with a failing jar")
	}
	// Every gate still ran: no early exit after the first failure.
	for _, name := range []string{"clean boot", "minecraft-mcp-paper capabilities", "craftwire sees instance", "craftwire identity", "DeveloperMCP bridge", "project deploy pvp-core", "project deploy login-core", "project deploy battlegrounds-core", "player join (qcart)"} {
		findGate(t, results, name)
	}
}

// TestMinecraftMCPInspectionEnumeration: every advertised capability is
// mapped to a proving test or marked UNPROVEN; any unproven capability records
// the decision that the jar is dropped from the default bridge set.
func TestMinecraftMCPInspectionEnumeration(t *testing.T) {
	if len(DefaultMinecraftMCPCapabilities) != 20 {
		t.Fatalf("expected the 20 tools advertised by minecraft-mcp-paper, got %d", len(DefaultMinecraftMCPCapabilities))
	}
	seen := map[string]bool{}
	for _, c := range DefaultMinecraftMCPCapabilities {
		if seen[c] {
			t.Fatalf("duplicate capability %q", c)
		}
		seen[c] = true
	}

	ready, h, p, j := goodDeps(t, goodOutcomes())
	g := goodGates(t, ready, h, p, j)
	g.cfg.Proven = map[string]string{"get_server_logs": "TestGetServerLogs"}

	results, err := g.RunAll(context.Background())
	if err != nil {
		t.Fatalf("RunAll: %v", err)
	}
	cap := findGate(t, results, "minecraft-mcp-paper capabilities")
	if cap.Passed {
		t.Fatalf("capability gate passed with unproven capabilities: %+v", cap)
	}
	for _, c := range DefaultMinecraftMCPCapabilities {
		if !evidenceContains(cap, c) {
			t.Fatalf("capability %q silently omitted from the report: %v", c, cap.Evidence)
		}
	}
	if !evidencePrefix(cap, "get_server_logs: proven by TestGetServerLogs") {
		t.Fatalf("proving test not recorded: %v", cap.Evidence)
	}
	if !evidencePrefix(cap, "run_console_command: UNPROVEN") {
		t.Fatalf("unproven capability not marked: %v", cap.Evidence)
	}
	if !evidenceContains(cap, "dropped from the default bridge set") {
		t.Fatalf("drop decision not recorded: %v", cap.Evidence)
	}

	// Already dropped from the default bridge set: the unproven tools are
	// recorded but cannot ship by default, so the gate no longer blocks.
	g.cfg.Proven = nil
	g.cfg.Jars = []string{"packetevents", "Craftwire", "DeveloperMCP", "pvp-core", "login-core", "battlegrounds-core"}
	results, err = g.RunAll(context.Background())
	if err != nil {
		t.Fatalf("RunAll: %v", err)
	}
	if cap := findGate(t, results, "minecraft-mcp-paper capabilities"); !cap.Passed ||
		!evidenceContains(cap, "not installed") || !evidenceContains(cap, "run_console_command: UNPROVEN") {
		t.Fatalf("dropped-bridge capacity gate = %+v", cap)
	}

	// All capabilities proven: the bridge may stay and the gate is green.
	g.cfg.Jars = DefaultMigrationJars
	g.cfg.Proven = allProven()
	results, err = g.RunAll(context.Background())
	if err != nil {
		t.Fatalf("RunAll: %v", err)
	}
	if cap := findGate(t, results, "minecraft-mcp-paper capabilities"); !cap.Passed ||
		!evidenceContains(cap, "may return to the bridges set") {
		t.Fatalf("capability gate failed with every capability proven: %+v", cap)
	}
}

// TestCapabilityRegistryNamesRealTests guards the in-repo proving-test
// registry: every entry is an advertised tool and names a test that exists.
func TestCapabilityRegistryNamesRealTests(t *testing.T) {
	advertised := map[string]bool{}
	for _, c := range DefaultMinecraftMCPCapabilities {
		advertised[c] = true
	}
	tests := map[string]bool{}
	files, err := filepath.Glob("*_test.go")
	if err != nil {
		t.Fatal(err)
	}
	re := regexp.MustCompile(`func (Test[A-Za-z0-9_]+)\(`)
	for _, f := range files {
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range re.FindAllStringSubmatch(string(src), -1) {
			tests[m[1]] = true
		}
	}
	for capability, test := range MinecraftMCPProven() {
		if !advertised[capability] {
			t.Errorf("registry entry %q is not an advertised capability", capability)
		}
		if !tests[test] {
			t.Errorf("registry maps %q to %q, which is not a test in this package", capability, test)
		}
	}
}

// TestCapabilityRegistryFeedsTheGate: the registry is the gate's default
// proven source, so adding a proving test can return the bridge to the set.
func TestCapabilityRegistryFeedsTheGate(t *testing.T) {
	old := minecraftMCPProven
	minecraftMCPProven = map[string]string{"get_server_logs": "TestGetServerLogs"}
	defer func() { minecraftMCPProven = old }()

	g := NewGates(GateConfig{Instance: testInstance(t), CraftwireName: "1-i-migrat"}, GateDeps{})
	cap := g.capabilityGate()
	if !evidencePrefix(cap, "get_server_logs: proven by TestGetServerLogs") {
		t.Fatalf("registry entry not used by the gate: %v", cap.Evidence)
	}
	if !evidencePrefix(cap, "run_console_command: UNPROVEN") {
		t.Fatalf("unregistered capability not marked unproven: %v", cap.Evidence)
	}
}

// TestQcartJoinIsOperatorConfirmed: qcart join is a manual gate - PENDING with
// the exact evidence to collect until the operator confirms it, and the
// confirmed gate must carry the two lines verbatim.
func TestQcartJoinIsOperatorConfirmed(t *testing.T) {
	ready, h, p, j := goodDeps(t, goodOutcomes())
	g := goodGates(t, ready, h, p, j)

	results, err := g.RunAll(context.Background())
	if err != nil {
		t.Fatalf("RunAll: %v", err)
	}
	q := findGate(t, results, "player join (qcart)")
	if q.Passed {
		t.Fatalf("qcart join passed without operator confirmation: %+v", q)
	}
	if !strings.HasPrefix(q.Detail, "PENDING") {
		t.Fatalf("unconfirmed join detail = %q, want PENDING", q.Detail)
	}
	joined := strings.Join(q.Evidence, "\n")
	if !strings.Contains(joined, "players online") || !strings.Contains(joined, "joined the game") {
		t.Fatalf("exact evidence to collect not recorded: %v", q.Evidence)
	}

	// Confirmed without the lines: a mistaken --qcart-confirmed is not a join.
	g.cfg.QcartJoinConfirmed = true
	results, err = g.RunAll(context.Background())
	if err != nil {
		t.Fatalf("RunAll: %v", err)
	}
	if q := findGate(t, results, "player join (qcart)"); q.Passed ||
		!strings.Contains(q.Detail, "player-count line") || !strings.Contains(q.Detail, "join log line") {
		t.Fatalf("confirmed without evidence = %+v", q)
	}

	const countLine = `There are 1 of a max of 20 players online: qcart`
	const joinLine = `[12:00:01] [Server thread/INFO]: qcart joined the game`
	g.cfg.QcartPlayerCountLine = countLine
	g.cfg.QcartJoinLogLine = joinLine
	results, err = g.RunAll(context.Background())
	if err != nil {
		t.Fatalf("RunAll: %v", err)
	}
	q = findGate(t, results, "player join (qcart)")
	if !q.Passed || !evidenceContains(q, "operator-confirmed") {
		t.Fatalf("confirmed join gate = %+v", q)
	}
	if !evidenceContains(q, countLine) || !evidenceContains(q, joinLine) {
		t.Fatalf("evidence lines not captured verbatim: %v", q.Evidence)
	}
}

// TestCraftwireGates: list_instances must contain the instance name AND
// server_info must return it - a handshake alone is not identity.
func TestCraftwireGates(t *testing.T) {
	ready, h, p, j := goodDeps(t, goodOutcomes())
	g := goodGates(t, ready, h, p, j)

	results, _ := g.RunAll(context.Background())
	if r := findGate(t, results, "craftwire sees instance"); !r.Passed {
		t.Fatalf("sees gate = %+v", r)
	}
	if r := findGate(t, results, "craftwire identity"); !r.Passed {
		t.Fatalf("identity gate = %+v", r)
	}

	// server_info returns a DIFFERENT instance: identity fails, not just handshake.
	h.info = map[string]string{"name": "0-other"}
	results, _ = g.RunAll(context.Background())
	if r := findGate(t, results, "craftwire sees instance"); !r.Passed {
		t.Fatalf("sees gate should still pass: %+v", r)
	}
	if r := findGate(t, results, "craftwire identity"); r.Passed {
		t.Fatalf("identity gate passed with a mismatched server_info: %+v", r)
	}

	// Not listed by list_instances: the sees gate fails.
	h.status.Instances = []string{"global-test-server-26.3"}
	results, _ = g.RunAll(context.Background())
	if r := findGate(t, results, "craftwire sees instance"); r.Passed {
		t.Fatalf("sees gate passed without the instance in list_instances: %+v", r)
	}
}

// TestDeployGatesRunAllAndNameFailures: A/B/C are independent gates; a failure
// in one never skips the others and every failure names its stage.
func TestDeployGatesRunAllAndNameFailures(t *testing.T) {
	ready, h, j := &fakeReadiness{outcomes: goodOutcomes()}, healthyHub("1-i-migrat"), &fakeJava{runtimes: []provision.JavaRuntime{{Major: 25}}}
	p := &fakeProjects{
		buildErr:  map[string]error{"login-core": errors.New("gradle: compileJava failed")},
		deployErr: map[string]error{"battlegrounds-core": errors.New("restart failed")},
	}
	g := goodGates(t, ready, h, p, j)

	results, err := g.RunAll(context.Background())
	if err != nil {
		t.Fatalf("RunAll: %v", err)
	}
	if r := findGate(t, results, "project deploy pvp-core"); !r.Passed {
		t.Fatalf("pvp-core = %+v", r)
	}
	if r := findGate(t, results, "project deploy login-core"); r.Passed || !evidenceContains(r, "compileJava failed") {
		t.Fatalf("login-core = %+v", r)
	}
	if r := findGate(t, results, "project deploy battlegrounds-core"); r.Passed || !evidenceContains(r, "restart failed") {
		t.Fatalf("battlegrounds-core = %+v", r)
	}
	if len(p.built) != 3 {
		t.Fatalf("built = %v, want all three attempted", p.built)
	}
	if len(p.deployed) != 2 {
		t.Fatalf("deployed = %v, want the two builds that succeeded", p.deployed)
	}
}

// TestDeveloperMCPBridgeReachable: the DeveloperMCP gate is its HTTP bridge
// probe, not a bare TCP connect.
func TestDeveloperMCPBridgeReachable(t *testing.T) {
	ready, h, p, j := goodDeps(t, setOutcome(goodOutcomes(), "bridge:DeveloperMCP",
		instance.Outcome{Check: "bridge:DeveloperMCP", Category: instance.Required, Status: instance.StatusFail, Detail: "no HTTP response on port 25375"}))
	g := goodGates(t, ready, h, p, j)

	results, _ := g.RunAll(context.Background())
	if r := findGate(t, results, "DeveloperMCP bridge"); r.Passed || !evidenceContains(r, "25375") {
		t.Fatalf("bridge gate = %+v", r)
	}

	ready.outcomes = goodOutcomes()
	results, _ = g.RunAll(context.Background())
	if r := findGate(t, results, "DeveloperMCP bridge"); !r.Passed {
		t.Fatalf("bridge gate = %+v", r)
	}
}

// TestCleanBootAndJavaGates: no Done ( is no clean boot, and Java below the
// migration floor fails the runtime gate.
func TestCleanBootAndJavaGates(t *testing.T) {
	ready, h, p, j := goodDeps(t, setOutcome(goodOutcomes(), "booted",
		instance.Outcome{Check: "booted", Category: instance.Required, Status: instance.StatusFail, Detail: "startup timeout"}))
	j.runtimes = []provision.JavaRuntime{{Major: 21, Version: "21.0.4", Path: `C:\Tools\Java\temurin-21`}}
	g := goodGates(t, ready, h, p, j)

	results, _ := g.RunAll(context.Background())
	if r := findGate(t, results, "clean boot"); r.Passed {
		t.Fatalf("clean boot passed without Done (: %+v", r)
	}
	if r := findGate(t, results, "java runtime"); r.Passed || !evidenceContains(r, "21") {
		t.Fatalf("java gate = %+v", r)
	}
	if j.asked != RequiredJavaMajor {
		t.Fatalf("java gate asked for %d, want %d", j.asked, RequiredJavaMajor)
	}
}

// TestPluginNamesDoNotMatchByPrefix (#191): shorter plugin names must not
// satisfy longer expected ones.
func TestPluginNamesDoNotMatchByPrefix(t *testing.T) {
	outcomes := []instance.Outcome{
		{Check: "plugin:login", Category: instance.Required, Status: instance.StatusPass},
	}
	if _, ok := pluginOutcome(outcomes, "login-core"); ok {
		t.Fatal("plugin:login falsely satisfied login-core")
	}
	g := &Gates{cfg: GateConfig{Jars: []string{`C:\plugins\login-1.0.jar`}}}
	if g.jarExpected("login-core") {
		t.Fatal("jar login-1.0.jar falsely satisfied login-core")
	}
	if _, ok := pluginOutcome([]instance.Outcome{
		{Check: "plugin:login-core-1.2.3", Status: instance.StatusPass},
	}, "login-core"); !ok {
		t.Fatal("versioned enabled outcome should still match canonical name")
	}
}
