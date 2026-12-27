package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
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

// parseInterspersed parses flags anywhere in args (Go's flag package stops at
// the first positional argument, silently ignoring documented forms such as
// "server logs <id> --limit 2"). It returns the positional arguments in order.
func parseInterspersed(fs *flag.FlagSet, args []string) ([]string, error) {
	var flags, pos []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			pos = append(pos, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			pos = append(pos, a)
			continue
		}
		name := strings.TrimLeft(a, "-")
		if eq := strings.IndexByte(name, '='); eq >= 0 {
			name = name[:eq]
		} else if strings.HasPrefix(name, "no-") {
			// Go's flag has no --no-<bool> syntax; translate it for
			// documented forms such as --no-autostart.
			base := strings.TrimPrefix(name, "no-")
			if f := fs.Lookup(base); f != nil {
				if bf, ok := f.Value.(interface{ IsBoolFlag() bool }); ok && bf.IsBoolFlag() {
					a = "-" + base + "=false"
					name = base
				}
			}
		}
		flags = append(flags, a)
		if !strings.Contains(a, "=") {
			if f := fs.Lookup(name); f != nil {
				isBool := false
				if bf, ok := f.Value.(interface{ IsBoolFlag() bool }); ok {
					isBool = bf.IsBoolFlag()
				}
				if !isBool && i+1 < len(args) {
					i++
					flags = append(flags, args[i])
				}
			}
		}
	}
	if err := fs.Parse(flags); err != nil {
		return nil, err
	}
	return append(pos, fs.Args()...), nil
}

// stringSliceFlag collects repeatable string flags (--op, --whitelist-player).
type stringSliceFlag []string

func (s *stringSliceFlag) String() string { return strings.Join(*s, ",") }
func (s *stringSliceFlag) Set(v string) error {
	*s = append(*s, v)
	return nil
}

func runServerCLI(args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("server: create|list|get|start|stop|restart|logs|console|deploy|destroy required")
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
		var ops, whitelistPlayers stringSliceFlag
		fs.Var(&ops, "op", "operator identity for ops.json (repeatable; defaults to config ops_identities)")
		whitelist := fs.Bool("whitelist", false, "enable server whitelist (defaults to config whitelist_enabled)")
		fs.Var(&whitelistPlayers, "whitelist-player", "identity for whitelist.json (repeatable)")
		pos, err := parseInterspersed(fs, args[1:])
		if err != nil {
			return err
		}
		if len(pos) > 0 {
			return fmt.Errorf("server create: unexpected arguments %v", pos)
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
		if len(ops) > 0 {
			req["Ops"] = []string(ops)
		}
		if whitelistPlayers != nil {
			req["WhitelistPlayers"] = []string(whitelistPlayers)
		}
		if *whitelist {
			req["Whitelist"] = true
		}
		var op instance.Operation
		if err := c.do(http.MethodPost, "/api/v1/instances", req, &op); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "operation %s (%s) instance %s\n", op.ID, op.State, op.InstanceID)
		return nil

	case "list":
		if _, err := parseInterspersed(fs, args[1:]); err != nil {
			return err
		}
		c, err := e.client()
		if err != nil {
			return err
		}
		var insts []api.InstanceView
		if err := c.do(http.MethodGet, "/api/v1/instances", nil, &insts); err != nil {
			return err
		}
		for _, in := range insts {
			fmt.Fprintf(stdout, "%s\t%s\t%s\t%s\t%d\n", in.ID, in.State, in.Category, in.Owner, in.GamePort)
		}
		return nil

	case "get":
		pos, err := parseInterspersed(fs, args[1:])
		if err != nil {
			return err
		}
		if len(pos) < 1 {
			return fmt.Errorf("server get: instance id required")
		}
		if len(pos) > 1 {
			return fmt.Errorf("server get: unexpected arguments %v", pos[1:])
		}
		c, err := e.client()
		if err != nil {
			return err
		}
		var in api.InstanceView
		if err := c.do(http.MethodGet, "/api/v1/instances/"+url.PathEscape(pos[0]), nil, &in); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "id\t%s\nstate\t%s\ncategory\t%s\nowner\t%s\ngame_port\t%d\naddress\t%s\n",
			in.ID, in.State, in.Category, in.Owner, in.GamePort, in.Address)
		return nil

	case "start", "stop", "restart", "destroy":
		confirm := fs.Bool("confirm", false, "confirm an irreversible destroy")
		pos, err := parseInterspersed(fs, args[1:])
		if err != nil {
			return err
		}
		if len(pos) < 1 {
			return fmt.Errorf("server %s: instance id required", sub)
		}
		if len(pos) > 1 {
			return fmt.Errorf("server %s: unexpected arguments %v", sub, pos[1:])
		}
		if sub == "destroy" && !*confirm {
			return fmt.Errorf("server destroy: --confirm is required (this permanently deletes the instance and its files)")
		}
		c, err := e.client()
		if err != nil {
			return err
		}
		id := pos[0]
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
		pos, err := parseInterspersed(fs, args[1:])
		if err != nil {
			return err
		}
		if len(pos) < 1 {
			return fmt.Errorf("server logs: instance id required")
		}
		if len(pos) > 1 {
			return fmt.Errorf("server logs: unexpected arguments %v", pos[1:])
		}
		c, err := e.client()
		if err != nil {
			return err
		}
		var chunk api.LogChunk
		path := fmt.Sprintf("/api/v1/instances/%s/logs?limit=%d&cursor=%d", url.PathEscape(pos[0]), *limit, *cursor)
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
		var resp api.ConsoleResponse
		body := map[string]string{"command": strings.Join(fs.Args()[1:], " ")}
		if err := c.do(http.MethodPost, "/api/v1/instances/"+url.PathEscape(fs.Arg(0))+"/console", body, &resp); err != nil {
			return err
		}
		if resp.Output != "" {
			fmt.Fprint(stdout, resp.Output)
			if !strings.HasSuffix(resp.Output, "\n") {
				fmt.Fprintln(stdout)
			}
		}
		return nil

	case "deploy":
		pos, err := parseInterspersed(fs, args[1:])
		if err != nil {
			return err
		}
		if len(pos) != 2 {
			return fmt.Errorf("server deploy: instance id and jar path required")
		}
		c, err := e.client()
		if err != nil {
			return err
		}
		imported, err := importLocalJar(pos[1], e.dataRoot)
		if err != nil {
			return err
		}
		if err := c.do(http.MethodPost, "/api/v1/instances/"+url.PathEscape(pos[0])+"/deploy",
			map[string]string{"jar_path": imported}, nil); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "deployed %s to %s\n", filepath.Base(pos[1]), pos[0])
		return nil

	default:
		return fmt.Errorf("server: unknown subcommand %q", sub)
	}
}

// importLocalJar stages a local jar into <data-root>\imports\<sha256>.jar,
// which the daemon adds to its approved roots. This keeps arbitrary user paths
// out of the config trust boundary while preserving deploy provenance checks
// (bytecode scan, enablement verification and rollback).
func importLocalJar(jarPath, dataRootOverride string) (string, error) {
	abs, err := filepath.Abs(jarPath)
	if err != nil {
		return "", err
	}
	in, err := os.Open(abs)
	if err != nil {
		return "", err
	}
	defer in.Close()
	fi, err := in.Stat()
	if err != nil || fi.IsDir() {
		return "", fmt.Errorf("server deploy: %s is not a readable jar file", jarPath)
	}
	h := sha256.New()
	if _, err := io.Copy(h, in); err != nil {
		return "", err
	}
	sum := hex.EncodeToString(h.Sum(nil))
	root, err := resolveDataRoot(dataRootOverride)
	if err != nil {
		return "", err
	}
	importDir := filepath.Join(root, "imports")
	if err := os.MkdirAll(importDir, 0o700); err != nil {
		return "", err
	}
	dst := filepath.Join(importDir, sum+".jar")
	if _, err := os.Stat(dst); err == nil {
		return dst, nil
	}
	// Re-open from the start to write the staged copy.
	if _, err := in.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	out, err := os.CreateTemp(importDir, "import-*.tmp")
	if err != nil {
		return "", err
	}
	tmp := out.Name()
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(tmp)
		return "", err
	}
	if err := out.Sync(); err != nil {
		out.Close()
		os.Remove(tmp)
		return "", err
	}
	if err := out.Close(); err != nil {
		os.Remove(tmp)
		return "", err
	}
	if err := os.Rename(tmp, dst); err != nil {
		os.Remove(tmp)
		return "", err
	}
	return dst, nil
}
