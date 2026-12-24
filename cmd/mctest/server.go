package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"mctest/internal/daemon/api"
	"mctest/internal/instance"
)

// apiClient is the CLI's thin HTTP client for the v1 daemon API.
type apiClient struct {
	base  string
	token string
	hc    *http.Client
}

func (c *apiClient) httpClient() *http.Client {
	if c.hc != nil {
		return c.hc
	}
	return &http.Client{Timeout: 30 * time.Second}
}

// maxResponseBytes bounds one API response body. Reading limit+1 lets do tell a
// complete body from one the daemon would have cut off mid-JSON.
const maxResponseBytes = 4 << 20

// do performs one request. API errors surface as "<code>: <message>" (the
// daemon's §6.2 error envelope decoded), so the CLI exits non-zero with the same
// code the API reported.
func (c *apiClient) do(method, path string, body, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, c.base+path, rd)
	if err != nil {
		return err
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return fmt.Errorf("DAEMON_UNREACHABLE: %w", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return err
	}
	if len(data) > maxResponseBytes {
		return fmt.Errorf("daemon response exceeds %d MiB and was truncated: narrow the query (limit/filter) and retry", maxResponseBytes>>20)
	}
	if resp.StatusCode >= 300 {
		// The daemon always answers errors with the §6.2 envelope
		// {"code","message",...}: decode it so the CLI prints "code: message"
		// instead of the raw JSON.
		var env struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		}
		if json.Unmarshal(data, &env) == nil && env.Code != "" {
			if env.Message != "" {
				return fmt.Errorf("%s: %s", env.Code, env.Message)
			}
			return fmt.Errorf("%s", env.Code)
		}
		msg := strings.TrimSpace(string(data))
		if msg == "" {
			msg = resp.Status
		}
		return fmt.Errorf("%s", msg)
	}
	if out != nil && len(data) > 0 {
		return json.Unmarshal(data, out)
	}
	return nil
}

func runServerCLI(args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("server: create|list|start|stop|restart|logs|console|destroy required")
	}
	sub := args[0]
	fs := flag.NewFlagSet("server "+sub, flag.ContinueOnError)
	e := &cliEnv{}
	addGlobalFlags(fs, e)

	switch sub {
	case "create":
		software := fs.String("software", "paper", "server software")
		version := fs.String("version", "", "Minecraft version")
		build := fs.String("build", "latest", "build id or latest")
		channel := fs.String("channel", "", "release channel")
		heap := fs.Int("heap", 0, "heap MB")
		autostart := fs.Bool("autostart", true, "start after create")
		category := fs.String("category", "", "persistent|temporary")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		c, err := e.client()
		if err != nil {
			return err
		}
		req := map[string]any{
			"Software": *software, "Version": *version, "Build": *build,
			"Channel": *channel, "HeapMB": *heap, "Autostart": *autostart,
		}
		if *category != "" {
			req["Category"] = *category
		}
		var op instance.Operation
		if err := c.do(http.MethodPost, "/api/v1/instances", req, &op); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "operation %s (%s) instance %s\n", op.ID, op.State, op.InstanceID)
		return nil

	case "list":
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		c, err := e.client()
		if err != nil {
			return err
		}
		var insts []instance.Instance
		if err := c.do(http.MethodGet, "/api/v1/instances", nil, &insts); err != nil {
			return err
		}
		for _, in := range insts {
			fmt.Fprintf(stdout, "%s\t%s\t%s\t%s\n", in.ID, in.State, in.Category, in.Owner)
		}
		return nil

	case "start", "stop", "restart", "destroy":
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if fs.NArg() < 1 {
			return fmt.Errorf("server %s: instance id required", sub)
		}
		c, err := e.client()
		if err != nil {
			return err
		}
		id := fs.Arg(0)
		var op instance.Operation
		var err2 error
		switch sub {
		case "start":
			err2 = c.do(http.MethodPost, "/api/v1/instances/"+url.PathEscape(id)+"/start", nil, &op)
		case "stop":
			err2 = c.do(http.MethodPost, "/api/v1/instances/"+url.PathEscape(id)+"/stop", nil, &op)
		case "restart":
			err2 = c.do(http.MethodPost, "/api/v1/instances/"+url.PathEscape(id)+"/restart", nil, &op)
		case "destroy":
			err2 = c.do(http.MethodDelete, "/api/v1/instances/"+url.PathEscape(id), nil, &op)
		}
		if err2 != nil {
			return err2
		}
		fmt.Fprintf(stdout, "operation %s (%s)\n", op.ID, op.State)
		return nil

	case "logs":
		limit := fs.Int("limit", 200, "max lines (200 default, 2000 max)")
		cursor := fs.Int64("cursor", 0, "byte offset from a previous call")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if fs.NArg() < 1 {
			return fmt.Errorf("server logs: instance id required")
		}
		c, err := e.client()
		if err != nil {
			return err
		}
		var chunk api.LogChunk
		path := fmt.Sprintf("/api/v1/instances/%s/logs?limit=%d&cursor=%d", url.PathEscape(fs.Arg(0)), *limit, *cursor)
		if err := c.do(http.MethodGet, path, nil, &chunk); err != nil {
			return err
		}
		for _, line := range chunk.Lines {
			fmt.Fprintln(stdout, line)
		}
		fmt.Fprintf(stdout, "cursor %d\n", chunk.Cursor)
		return nil

	case "console":
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if fs.NArg() < 2 {
			return fmt.Errorf("server console: instance id and command required")
		}
		c, err := e.client()
		if err != nil {
			return err
		}
		var resp struct {
			Output string `json:"output"`
		}
		body := map[string]string{"command": strings.Join(fs.Args()[1:], " ")}
		if err := c.do(http.MethodPost, "/api/v1/instances/"+url.PathEscape(fs.Arg(0))+"/console", body, &resp); err != nil {
			return err
		}
		fmt.Fprint(stdout, resp.Output)
		return nil

	default:
		return fmt.Errorf("server: unknown subcommand %q", sub)
	}
}
