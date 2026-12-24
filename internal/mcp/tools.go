package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"mctest/internal/instance"
)

const (
	logLimitDefault = 200
	logLimitMax     = 2000
	waitTimeoutMax  = 30000
)

// emptyIn is the input of tools that take no arguments.
type emptyIn struct{}

// addTool registers one strict tool: unknown JSON fields are rejected before
// the handler runs, and errors become tool errors (never protocol errors).
func addTool[In any](s *sdk.Server, name, description string, fn func(context.Context, In) (any, error)) {
	sdk.AddTool(s, &sdk.Tool{Name: name, Description: description},
		func(ctx context.Context, req *sdk.CallToolRequest, _ In) (*sdk.CallToolResult, any, error) {
			in, err := strictArgs[In](req)
			if err != nil {
				return nil, nil, err
			}
			out, err := fn(ctx, in)
			if err != nil {
				return nil, nil, err
			}
			return nil, out, nil
		})
}

// strictArgs re-decodes the raw arguments with DisallowUnknownFields so an
// input can never smuggle owner/category/credential/session/migration fields
// past the typed struct (the SDK decodes into the struct and drops extras).
func strictArgs[In any](req *sdk.CallToolRequest) (In, error) {
	var in In
	if req == nil || req.Params == nil || len(req.Params.Arguments) == 0 {
		return in, nil
	}
	dec := json.NewDecoder(bytes.NewReader(req.Params.Arguments))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		return in, fmt.Errorf("INVALID_REQUEST: %v", err)
	}
	return in, nil
}

// decodeAny turns one daemon response body into a JSON value.
func decodeAny(raw []byte) (any, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return map[string]any{"ok": true}, nil
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, err
	}
	return v, nil
}

// operationID pulls the id out of a 202 operation reply.
func operationID(v any) string {
	op, _ := v.(map[string]any)
	id, _ := op["ID"].(string)
	return id
}

// awaitOperation waits for a persisted operation to finish. The daemon's wait
// endpoint answers TIMEOUT when its bounded wait expires, so that code keeps
// waiting; a failed operation becomes a tool error with the daemon's own code.
func awaitOperation(ctx context.Context, c DaemonClient, id string) error {
	path := "/api/v1/operations/" + url.PathEscape(id) + "/wait"
	for {
		raw, err := c.Call(ctx, http.MethodPost, path, map[string]int{"timeout_ms": waitTimeoutMax})
		if err != nil {
			var de *DaemonError
			if errors.As(err, &de) && de.Code == "TIMEOUT" {
				continue
			}
			return err
		}
		v, err := decodeAny(raw)
		if err != nil {
			return err
		}
		op, _ := v.(map[string]any)
		switch op["State"] {
		case "succeeded":
			return nil
		case "failed":
			if oe, ok := op["Error"].(map[string]any); ok {
				return fmt.Errorf("%v: %v", oe["Code"], oe["Message"])
			}
			return fmt.Errorf("operation %s failed", id)
		default:
			return nil
		}
	}
}

// latestBaseline reads the baseline a just-finished capture registered. The
// operation row carries no result id, so the newest row of the instance is it;
// one mutating operation per instance makes that unambiguous.
func latestBaseline(ctx context.Context, c DaemonClient, instanceID string) (any, error) {
	raw, err := c.Call(ctx, http.MethodGet, "/api/v1/baselines?instance="+instanceID, nil)
	if err != nil {
		return nil, err
	}
	var rows []struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &rows); err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("capture finished but no baseline was listed for %s", instanceID)
	}
	raw, err = c.Call(ctx, http.MethodGet, "/api/v1/baselines/"+url.PathEscape(rows[0].ID), nil)
	if err != nil {
		return nil, err
	}
	return decodeAny(raw)
}

func instanceID(id string) (string, error) {
	if id == "" {
		return "", fmt.Errorf("INVALID_REQUEST: instance_id required")
	}
	return url.PathEscape(id), nil
}

func logsPath(id string, cursor int64, limit int) string {
	return "/api/v1/instances/" + id + "/logs?cursor=" + strconv.FormatInt(cursor, 10) +
		"&limit=" + strconv.Itoa(limit)
}

func clamp(n, def, max int) int {
	if n <= 0 {
		return def
	}
	if n > max {
		return max
	}
	return n
}

// registerTools installs exactly the design §16.3 tool set on s.
func registerTools(s *sdk.Server, c DaemonClient) {
	// servers ---------------------------------------------------------------
	type createIn struct {
		Software  string `json:"software,omitempty"`
		Version   string `json:"version,omitempty"`
		Build     string `json:"build,omitempty"`
		Channel   string `json:"channel,omitempty"`
		HeapMB    int    `json:"heap_mb,omitempty"`
		Autostart bool   `json:"autostart,omitempty"`
	}
	addTool(s, "mctest_servers_list", "List the Minecraft instances you may see.", func(ctx context.Context, _ emptyIn) (any, error) {
		raw, err := c.Call(ctx, http.MethodGet, "/api/v1/instances", nil)
		if err != nil {
			return nil, err
		}
		v, err := decodeAny(raw)
		if err != nil {
			return nil, err
		}
		return map[string]any{"instances": v}, nil
	})
	addTool(s, "mctest_servers_create", "Create a temporary Minecraft instance owned by your credential and session.", func(ctx context.Context, in createIn) (any, error) {
		// Identity fields are deliberately absent: the daemon derives them
		// from the authenticated principal.
		req := instance.CreateRequest{
			Software: in.Software, Version: in.Version, Build: in.Build,
			Channel: in.Channel, HeapMB: in.HeapMB, Autostart: in.Autostart,
		}
		raw, err := c.Call(ctx, http.MethodPost, "/api/v1/instances", req)
		if err != nil {
			return nil, err
		}
		return decodeAny(raw)
	})
	type instanceIn struct {
		InstanceID string `json:"instance_id"`
	}
	addTool(s, "mctest_servers_get", "Inspect one instance you own.", func(ctx context.Context, in instanceIn) (any, error) {
		id, err := instanceID(in.InstanceID)
		if err != nil {
			return nil, err
		}
		raw, err := c.Call(ctx, http.MethodGet, "/api/v1/instances/"+id, nil)
		if err != nil {
			return nil, err
		}
		return decodeAny(raw)
	})
	addTool(s, "mctest_servers_destroy", "Destroy one instance you own.", func(ctx context.Context, in instanceIn) (any, error) {
		id, err := instanceID(in.InstanceID)
		if err != nil {
			return nil, err
		}
		raw, err := c.Call(ctx, http.MethodDelete, "/api/v1/instances/"+id, nil)
		if err != nil {
			return nil, err
		}
		return decodeAny(raw)
	})

	// lifecycle -------------------------------------------------------------
	for _, action := range []string{"start", "stop", "restart"} {
		action := action
		addTool(s, "mctest_server_"+action, "Request "+action+" on one instance you own; returns an operation id.", func(ctx context.Context, in instanceIn) (any, error) {
			id, err := instanceID(in.InstanceID)
			if err != nil {
				return nil, err
			}
			raw, err := c.Call(ctx, http.MethodPost, "/api/v1/instances/"+id+"/"+action, nil)
			if err != nil {
				return nil, err
			}
			return decodeAny(raw)
		})
	}
	type operationIn struct {
		OperationID string `json:"operation_id"`
	}
	opPath := func(id string) (string, error) {
		if id == "" {
			return "", fmt.Errorf("INVALID_REQUEST: operation_id required")
		}
		return "/api/v1/operations/" + url.PathEscape(id), nil
	}
	addTool(s, "mctest_operation_get", "Poll one operation you own.", func(ctx context.Context, in operationIn) (any, error) {
		path, err := opPath(in.OperationID)
		if err != nil {
			return nil, err
		}
		raw, err := c.Call(ctx, http.MethodGet, path, nil)
		if err != nil {
			return nil, err
		}
		return decodeAny(raw)
	})
	type waitIn struct {
		OperationID string `json:"operation_id"`
		TimeoutMS   int    `json:"timeout_ms,omitempty"`
	}
	addTool(s, "mctest_operation_wait", "Wait (bounded) for one operation you own to finish.", func(ctx context.Context, in waitIn) (any, error) {
		path, err := opPath(in.OperationID)
		if err != nil {
			return nil, err
		}
		timeout := in.TimeoutMS
		if timeout < 0 {
			timeout = 0
		}
		if timeout > waitTimeoutMax {
			timeout = waitTimeoutMax
		}
		raw, err := c.Call(ctx, http.MethodPost, path+"/wait", map[string]int{"timeout_ms": timeout})
		if err != nil {
			return nil, err
		}
		return decodeAny(raw)
	})

	// console + logs --------------------------------------------------------
	type consoleIn struct {
		InstanceID string `json:"instance_id"`
		Command    string `json:"command"`
	}
	addTool(s, "mctest_console_exec", "Run one command on your running instance's console.", func(ctx context.Context, in consoleIn) (any, error) {
		id, err := instanceID(in.InstanceID)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(in.Command) == "" {
			return nil, fmt.Errorf("INVALID_REQUEST: command required")
		}
		raw, err := c.Call(ctx, http.MethodPost, "/api/v1/instances/"+id+"/console", map[string]string{"command": in.Command})
		if err != nil {
			return nil, err
		}
		return decodeAny(raw)
	})
	type logsIn struct {
		InstanceID string `json:"instance_id"`
		Limit      int    `json:"limit,omitempty"`
		Cursor     int64  `json:"cursor,omitempty"`
	}
	// console_read returns the persisted console output (latest.log); live
	// streaming stays on the WS endpoint, which is not a tool in MVP.
	addTool(s, "mctest_console_read", "Read recent console output of your instance.", func(ctx context.Context, in logsIn) (any, error) {
		id, err := instanceID(in.InstanceID)
		if err != nil {
			return nil, err
		}
		raw, err := c.Call(ctx, http.MethodGet, logsPath(id, 0, clamp(in.Limit, logLimitDefault, logLimitMax)), nil)
		if err != nil {
			return nil, err
		}
		return decodeAny(raw)
	})
	addTool(s, "mctest_logs_tail", "Read a bounded chunk of your instance's log (200 lines default, 2000 max).", func(ctx context.Context, in logsIn) (any, error) {
		id, err := instanceID(in.InstanceID)
		if err != nil {
			return nil, err
		}
		cursor := in.Cursor
		if cursor < 0 {
			cursor = 0
		}
		raw, err := c.Call(ctx, http.MethodGet, logsPath(id, cursor, clamp(in.Limit, logLimitDefault, logLimitMax)), nil)
		if err != nil {
			return nil, err
		}
		return decodeAny(raw)
	})
	type searchIn struct {
		InstanceID string `json:"instance_id"`
		Query      string `json:"query"`
		Limit      int    `json:"limit,omitempty"`
		Cursor     int64  `json:"cursor,omitempty"`
	}
	addTool(s, "mctest_logs_search", "Search your instance's log for a substring from a cursor (bounded result).", func(ctx context.Context, in searchIn) (any, error) {
		id, err := instanceID(in.InstanceID)
		if err != nil {
			return nil, err
		}
		if in.Query == "" {
			return nil, fmt.Errorf("INVALID_REQUEST: query required")
		}
		cursor := in.Cursor
		if cursor < 0 {
			cursor = 0
		}
		raw, err := c.Call(ctx, http.MethodGet, "/api/v1/instances/"+id+"/logs/search?q="+url.QueryEscape(in.Query)+
			"&cursor="+strconv.FormatInt(cursor, 10)+"&limit="+strconv.Itoa(clamp(in.Limit, logLimitDefault, logLimitMax)), nil)
		if err != nil {
			return nil, err
		}
		var chunk struct {
			Lines      []string `json:"lines"`
			NextCursor int64    `json:"next_cursor"`
			Done       bool     `json:"done"`
		}
		if err := json.Unmarshal(raw, &chunk); err != nil {
			return nil, err
		}
		return map[string]any{"lines": chunk.Lines, "cursor": chunk.NextCursor, "done": chunk.Done}, nil
	})

	// projects --------------------------------------------------------------
	addTool(s, "mctest_projects_list", "List registered projects.", func(ctx context.Context, _ emptyIn) (any, error) {
		raw, err := c.Call(ctx, http.MethodGet, "/api/v1/projects", nil)
		if err != nil {
			return nil, err
		}
		return decodeAny(raw)
	})
	type projectIn struct {
		ProjectID string `json:"project_id"`
	}
	addTool(s, "mctest_project_build", "Build a registered project (requires allow_build on your credential).", func(ctx context.Context, in projectIn) (any, error) {
		if in.ProjectID == "" {
			return nil, fmt.Errorf("INVALID_REQUEST: project_id required")
		}
		raw, err := c.Call(ctx, http.MethodPost, "/api/v1/projects/"+url.PathEscape(in.ProjectID)+"/build", nil)
		if err != nil {
			return nil, err
		}
		return decodeAny(raw)
	})
	type deployIn struct {
		InstanceID string `json:"instance_id"`
		ProjectID  string `json:"project_id,omitempty"`
		JarPath    string `json:"jar_path,omitempty"`
	}
	addTool(s, "mctest_server_deploy", "Deploy a jar to one instance you own. With jar_path, deploy that approved jar directly (no build, no allow_build); with project_id, build the project first and deploy its artifact.", func(ctx context.Context, in deployIn) (any, error) {
		id, err := instanceID(in.InstanceID)
		if err != nil {
			return nil, err
		}
		jarPath := in.JarPath
		if jarPath == "" {
			if in.ProjectID == "" {
				return nil, fmt.Errorf("INVALID_REQUEST: jar_path or project_id required")
			}
			// Build first, then deploy the artifact this daemon produced: the
			// deploy API takes jar_path, not a project id.
			buildRaw, err := c.Call(ctx, http.MethodPost, "/api/v1/projects/"+url.PathEscape(in.ProjectID)+"/build", nil)
			if err != nil {
				return nil, err
			}
			var art struct {
				Path string `json:"path"`
			}
			if err := json.Unmarshal(buildRaw, &art); err != nil || art.Path == "" {
				return nil, fmt.Errorf("BUILD_FAILED: build returned no artifact path")
			}
			jarPath = art.Path
		}
		// The daemon still enforces provenance on jar_path (recorded build
		// output or approved custom jar), whichever route supplied it.
		raw, err := c.Call(ctx, http.MethodPost, "/api/v1/instances/"+id+"/deploy", map[string]string{"jar_path": jarPath})
		if err != nil {
			return nil, err
		}
		return decodeAny(raw)
	})

	// java ------------------------------------------------------------------
	addTool(s, "mctest_java_list", "List detected Java runtimes.", func(ctx context.Context, _ emptyIn) (any, error) {
		raw, err := c.Call(ctx, http.MethodGet, "/api/v1/java", nil)
		if err != nil {
			return nil, err
		}
		return decodeAny(raw)
	})

	// environments ---------------------------------------------------------
	addTool(s, "mctest_baselines_list", "List baselines.", func(ctx context.Context, _ emptyIn) (any, error) {
		raw, err := c.Call(ctx, http.MethodGet, "/api/v1/baselines", nil)
		if err != nil {
			return nil, err
		}
		return decodeAny(raw)
	})
	type baselineIn struct {
		InstanceID string `json:"instance_id"`
		Name       string `json:"name,omitempty"`
	}
	addTool(s, "mctest_baseline_create", "Capture a baseline from one stopped instance you own.", func(ctx context.Context, in baselineIn) (any, error) {
		id, err := instanceID(in.InstanceID)
		if err != nil {
			return nil, err
		}
		raw, err := c.Call(ctx, http.MethodPost, "/api/v1/baselines", map[string]string{"instance_id": id, "name": in.Name})
		if err != nil {
			return nil, err
		}
		op, err := decodeAny(raw)
		if err != nil {
			return nil, err
		}
		if opID := operationID(op); opID != "" {
			if err := awaitOperation(ctx, c, opID); err != nil {
				return nil, err
			}
			return latestBaseline(ctx, c, id)
		}
		return op, nil
	})
	type restoreIn struct {
		BaselineID string `json:"baseline_id"`
		InstanceID string `json:"instance_id"`
	}
	addTool(s, "mctest_baseline_restore", "Restore a baseline into one stopped instance you own.", func(ctx context.Context, in restoreIn) (any, error) {
		id, err := instanceID(in.InstanceID)
		if err != nil {
			return nil, err
		}
		if in.BaselineID == "" {
			return nil, fmt.Errorf("INVALID_REQUEST: baseline_id required")
		}
		raw, err := c.Call(ctx, http.MethodPost, "/api/v1/baselines/"+url.PathEscape(in.BaselineID)+"/restore",
			map[string]string{"instance_id": id})
		if err != nil {
			return nil, err
		}
		op, err := decodeAny(raw)
		if err != nil {
			return nil, err
		}
		if opID := operationID(op); opID != "" {
			if err := awaitOperation(ctx, c, opID); err != nil {
				return nil, err
			}
			return map[string]any{"ok": true}, nil
		}
		return op, nil
	})
	addTool(s, "mctest_snapshot_create", "Capture a world snapshot of one stopped instance you own.", func(ctx context.Context, in instanceIn) (any, error) {
		id, err := instanceID(in.InstanceID)
		if err != nil {
			return nil, err
		}
		raw, err := c.Call(ctx, http.MethodPost, "/api/v1/instances/"+id+"/snapshot", nil)
		if err != nil {
			return nil, err
		}
		op, err := decodeAny(raw)
		if err != nil {
			return nil, err
		}
		if opID := operationID(op); opID != "" {
			if err := awaitOperation(ctx, c, opID); err != nil {
				return nil, err
			}
			return latestBaseline(ctx, c, id)
		}
		return op, nil
	})
	type resetIn struct {
		InstanceID      string `json:"instance_id"`
		Mode            string `json:"mode,omitempty"`
		ClearPluginData bool   `json:"clear_plugin_data,omitempty"`
	}
	addTool(s, "mctest_server_reset", "Reset one stopped instance you own (world reset or snapshot restore).", func(ctx context.Context, in resetIn) (any, error) {
		id, err := instanceID(in.InstanceID)
		if err != nil {
			return nil, err
		}
		body := map[string]any{"mode": in.Mode, "clear_plugin_data": in.ClearPluginData}
		raw, err := c.Call(ctx, http.MethodPost, "/api/v1/instances/"+id+"/reset", body)
		if err != nil {
			return nil, err
		}
		return decodeAny(raw)
	})

	// diagnostics -----------------------------------------------------------
	addTool(s, "mctest_server_doctor", "Inspect one instance you own plus its log tail.", func(ctx context.Context, in instanceIn) (any, error) {
		id, err := instanceID(in.InstanceID)
		if err != nil {
			return nil, err
		}
		raw, err := c.Call(ctx, http.MethodGet, "/api/v1/instances/"+id, nil)
		if err != nil {
			return nil, err
		}
		inst, err := decodeAny(raw)
		if err != nil {
			return nil, err
		}
		out := map[string]any{"instance": inst}
		// A log-tail failure is reported next to the instance, not dropped:
		// an empty log_tail would look like the instance has no logs.
		logRaw, err := c.Call(ctx, http.MethodGet, logsPath(id, 0, logLimitDefault), nil)
		if err != nil {
			out["log_tail_error"] = err.Error()
		} else if tail, err := decodeAny(logRaw); err != nil {
			out["log_tail_error"] = err.Error()
		} else {
			out["log_tail"] = tail
		}
		return out, nil
	})
	addTool(s, "mctest_daemon_status", "Read the daemon health/status.", func(ctx context.Context, _ emptyIn) (any, error) {
		raw, err := c.Call(ctx, http.MethodGet, "/api/v1/health", nil)
		if err != nil {
			return nil, err
		}
		return decodeAny(raw)
	})
	addTool(s, "mctest_diagnostics", "Read daemon system diagnostics.", func(ctx context.Context, _ emptyIn) (any, error) {
		raw, err := c.Call(ctx, http.MethodGet, "/api/v1/system/info", nil)
		if err != nil {
			return nil, err
		}
		return decodeAny(raw)
	})

	// sessions --------------------------------------------------------------
	type activityIn struct {
		Cursor int64 `json:"cursor,omitempty"`
		Limit  int   `json:"limit,omitempty"`
	}
	addTool(s, "mctest_activity_list", "List your activity/audit feed.", func(ctx context.Context, in activityIn) (any, error) {
		limit := clamp(in.Limit, 100, 1000)
		cursor := in.Cursor
		if cursor < 0 {
			cursor = 0
		}
		raw, err := c.Call(ctx, http.MethodGet, "/api/v1/activity?cursor="+strconv.FormatInt(cursor, 10)+"&limit="+strconv.Itoa(limit), nil)
		if err != nil {
			return nil, err
		}
		return decodeAny(raw)
	})

	// integrations ----------------------------------------------------------
	addTool(s, "mctest_hub_status", "Read Craftwire hub status.", func(ctx context.Context, _ emptyIn) (any, error) {
		raw, err := c.Call(ctx, http.MethodGet, "/api/v1/hub", nil)
		if err != nil {
			return nil, err
		}
		return decodeAny(raw)
	})
}
