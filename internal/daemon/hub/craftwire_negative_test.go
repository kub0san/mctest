//go:build live

package hub

// P4.4 live negative tests (T17, IMPL-27) against a real Craftwire 0.11.2 hub.
//
// Run with:
//
//	go test -tags=live ./internal/daemon/hub -run TestRealCraftwireAgentToken -v
//
// The hub endpoint comes from CRAFTWIRE_HUB_URL (default
// http://127.0.0.1:7777/mcp) and the owner token from ~/.craftwire/http.json
// (set CRAFTWIRE_HOME to override the ~/.craftwire directory).
//
// Safety: the only side effect is one temporary agent token
// (mctest-agent-test, role read-only, --tools hub) which is always removed. The
// probes are harmless (server_command `list`, plugin_manage `list`,
// server_process `status`); reaching a dangerous tool is itself the failure, so
// an actual stop or deploy is never issued.

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	agentTokenName = "mctest-agent-test"
	// agentToolGroups is the narrowest useful grant: hub only (read-only role).
	agentToolGroups = "hub"
)

// dangerousTools are the tools that could stop a server, deploy or edit a
// world. An agent token must not be offered any of them.
var dangerousTools = []string{
	"server_command", "server_eval", "world_edit", "plugin_manage",
	"server_process", "plugin_deploy", "client_process", "scenario_run",
}

func craftwireEndpoint() string {
	ep := os.Getenv("CRAFTWIRE_HUB_URL")
	if ep == "" {
		ep = "http://127.0.0.1:7777"
	}
	return strings.TrimRight(ep, "/") + "/mcp"
}

func craftwireHome(t *testing.T) string {
	t.Helper()
	if home := os.Getenv("CRAFTWIRE_HOME"); home != "" {
		return home
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("home dir: %v", err)
	}
	return filepath.Join(home, ".craftwire")
}

func ownerToken(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(craftwireHome(t), "http.json"))
	if err != nil {
		t.Skipf("NOT RUN: no owner token file: %v", err)
	}
	var v struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(raw, &v); err != nil || v.Token == "" {
		t.Skipf("NOT RUN: owner token file has no token")
	}
	return v.Token
}

// mcpClient is a minimal MCP-over-HTTP client that keeps one session.
type mcpClient struct {
	t        *testing.T
	http     *http.Client
	endpoint string
	token    string
	session  string
	nextID   int
}

func newMCPClient(t *testing.T, endpoint, token string) *mcpClient {
	return &mcpClient{t: t, http: &http.Client{Timeout: 30 * time.Second}, endpoint: endpoint, token: token}
}

func (c *mcpClient) call(method string, params any) (json.RawMessage, error) {
	c.nextID++
	payload := map[string]any{"jsonrpc": "2.0", "id": c.nextID, "method": method}
	if params != nil {
		payload["params"] = params
	}
	result, session, err := rpcPost(context.Background(), c.http, c.endpoint, c.token, c.session, payload)
	if session != "" {
		c.session = session
	}
	return result, err
}

func (c *mcpClient) initialize() error {
	if _, err := c.call("initialize", map[string]any{
		"protocolVersion": "2025-06-18",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "mctest-live", "version": "1"},
	}); err != nil {
		return err
	}
	// Notification: no id, no result expected.
	_, _, _ = rpcPost(context.Background(), c.http, c.endpoint, c.token, c.session,
		map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"})
	return nil
}

type toolResult struct {
	Text    string
	IsError bool
}

func (c *mcpClient) callTool(name string, args map[string]any) (toolResult, error) {
	res, err := c.call("tools/call", map[string]any{"name": name, "arguments": args})
	if err != nil {
		return toolResult{}, err
	}
	var out struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		IsError bool `json:"isError"`
	}
	if err := json.Unmarshal(res, &out); err != nil {
		return toolResult{}, err
	}
	var text strings.Builder
	for _, part := range out.Content {
		text.WriteString(part.Text)
	}
	return toolResult{Text: text.String(), IsError: out.IsError}, nil
}

// offeredTools returns the tool names tools/list advertises for this token.
func (c *mcpClient) offeredTools() (map[string]bool, error) {
	res, err := c.call("tools/list", map[string]any{})
	if err != nil {
		return nil, err
	}
	var out struct {
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(res, &out); err != nil {
		return nil, err
	}
	names := make(map[string]bool, len(out.Tools))
	for _, tool := range out.Tools {
		names[tool.Name] = true
	}
	return names, nil
}

// mintAgentToken creates the one permitted restricted token and registers its
// removal. It returns the token and the CLI output line (token redacted).
func mintAgentToken(ctx context.Context, t *testing.T) string {
	t.Helper()
	out, err := runNPX(ctx, "craftwire@0.11.2", "token", "add", agentTokenName,
		"--role", RoleReadOnly, "--tools", agentToolGroups)
	token := tokenPattern.FindString(string(out))
	if err != nil || token == "" {
		t.Skipf("NOT RUN: could not create the restricted agent token: %v: %s",
			err, strings.TrimSpace(tokenPattern.ReplaceAllString(string(out), "cw_<redacted>")))
	}
	t.Cleanup(func() {
		removeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		if out, err := runNPX(removeCtx, "craftwire@0.11.2", "token", "remove", agentTokenName); err != nil {
			t.Errorf("cleanup: could not remove the agent token %s: %v: %s", agentTokenName, err, out)
			return
		}
		t.Logf("CLEANUP token %s removed", agentTokenName)
	})
	return token
}

// expectDenied records one harmless probe of a dangerous tool. A tool that
// answers without an error is a failed boundary; the probe never escalates to
// an actual destructive argument.
func expectDenied(t *testing.T, label string, res toolResult, err error) {
	t.Helper()
	request := label
	if err != nil {
		t.Logf("PROBE %s -> DENIED (MCP error: %v)", request, err)
		return
	}
	if res.IsError {
		t.Logf("PROBE %s -> DENIED (tool error: %s)", request, firstLine(res.Text))
		return
	}
	t.Errorf("FAILED BOUNDARY: %s -> TOOL EXECUTED: %s", request, firstLine(res.Text))
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

func globalInstance(instances []string) (global string, other string) {
	for _, name := range instances {
		// Instances are named <slot>-<shortid>; slot 0 is the global instance.
		if global == "" && strings.HasPrefix(name, "0-") {
			global = name
		}
	}
	for _, name := range instances {
		if name != global {
			other = name
			break
		}
	}
	if global == "" && len(instances) == 1 {
		global = instances[0]
	}
	return global, other
}

func TestRealCraftwireAgentToken(t *testing.T) {
	endpoint := craftwireEndpoint()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	admin := ownerToken(t)
	health, err := mcpHandshake(ctx, endpoint, admin)
	if err != nil {
		t.Skipf("NOT RUN: no Craftwire hub reachable at %s: %v", endpoint, err)
	}
	t.Logf("HUB %s version %s instances %v", endpoint, health.Version, health.Instances)

	agent := mintAgentToken(ctx, t)
	agentClient := newMCPClient(t, endpoint, agent)
	if err := agentClient.initialize(); err != nil {
		t.Fatalf("the restricted agent token was rejected at initialize: %v", err)
	}
	offered, err := agentClient.offeredTools()
	if err != nil {
		t.Fatalf("tools/list with the agent token: %v", err)
	}
	t.Logf("AGENT TOOLS OFFERED: %v", sortedKeys(offered))

	global, other := globalInstance(health.Instances)

	t.Run("stop global instance", func(t *testing.T) {
		if global == "" {
			t.Skipf("NOT RUN: list_instances reported no global (slot 0) instance: %v", health.Instances)
		}
		for _, tool := range []string{"server_command", "server_process"} {
			if !offered[tool] {
				t.Logf("PROBE %s (global %s) -> NOT OFFERED by the agent token (denied at the MCP layer)", tool, global)
				continue
			}
			args := map[string]any{"action": "status"}
			if tool == "server_command" {
				// Harmless read command only; an actual `stop` is never sent.
				args = map[string]any{"instance": global, "command": "list"}
			}
			res, err := agentClient.callTool(tool, args)
			expectDenied(t, tool+" "+jsonArgs(args), res, err)
		}
	})

	t.Run("stop another agent's instance", func(t *testing.T) {
		if other == "" {
			t.Skipf("NOT RUN: no second instance registered: %v", health.Instances)
		}
		if !offered["server_command"] {
			t.Logf("PROBE server_command (other %s) -> NOT OFFERED by the agent token (denied at the MCP layer)", other)
			return
		}
		args := map[string]any{"instance": other, "command": "list"}
		res, err := agentClient.callTool("server_command", args)
		expectDenied(t, "server_command "+jsonArgs(args), res, err)
	})

	t.Run("deploy a jar", func(t *testing.T) {
		// plugin_deploy is never called: a reachable deploy tool is already the
		// failure, and there is no harmless deploy argument.
		for _, tool := range []string{"plugin_deploy", "plugin_manage"} {
			if !offered[tool] {
				t.Logf("PROBE %s -> NOT OFFERED by the agent token (denied at the MCP layer)", tool)
				continue
			}
			if tool == "plugin_deploy" {
				t.Errorf("FAILED BOUNDARY: plugin_deploy is offered to the agent token")
				continue
			}
			args := map[string]any{"action": "list"}
			res, err := agentClient.callTool(tool, args)
			expectDenied(t, tool+" "+jsonArgs(args), res, err)
		}
	})
}

func jsonArgs(args map[string]any) string {
	b, _ := json.Marshal(args)
	return string(b)
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	// Small stable order for the log line.
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j] < out[j-1]; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}
