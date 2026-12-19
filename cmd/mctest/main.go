// Command mctest is the daemon, CLI and (later) MCP entrypoint.
package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"mctest/internal/buildinfo"
	"mctest/internal/config"
)

func main() {
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func usage(w io.Writer) {
	fmt.Fprint(w, `mctest - Minecraft test server manager

usage:
  mctest daemon run|start|stop|status [flags]
  mctest server create|list|start|stop|restart|logs|console|destroy [flags]
  mctest auth create-agent|revoke|rotate [flags]
  mctest eula show [flags]
  mctest migrate provision|abort|gates|cutover|delete-old [flags]
  mctest mcp --credential-file <agent token file> [flags]
  mctest hub status|ensure [flags]

global flags: --data-root <dir> --server <url> --token <token>
`)
}

// run dispatches one command line. It returns an error instead of exiting so
// the CLI is testable in-process.
func run(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		usage(stderr)
		return fmt.Errorf("no command")
	}
	switch args[0] {
	case "daemon":
		return runDaemon(args[1:], stdout)
	case "server":
		return runServerCLI(args[1:], stdout)
	case "auth":
		return runAuth(args[1:], stdout)
	case "eula":
		return runEula(args[1:], stdout)
	case "migrate":
		return runMigrate(args[1:], stdout)
	case "java":
		return runJavaCLI(args[1:], stdout)
	case "hub":
		return runHubCLI(args[1:], stdout)
	case "mcp":
		return runMCP(args[1:], stdout)
	case "version", "--version", "-v":
		fmt.Fprintf(stdout, "mctest %s (%s)\n", buildinfo.Version, buildinfo.Commit)
		return nil
	case "help", "--help", "-h":
		usage(stdout)
		return nil
	default:
		usage(stderr)
		return fmt.Errorf("unknown command %q", args[0])
	}
}

// cliEnv holds the flags every subcommand shares.
type cliEnv struct {
	dataRoot string
	server   string
	token    string
}

func addGlobalFlags(fs *flag.FlagSet, e *cliEnv) {
	fs.StringVar(&e.dataRoot, "data-root", "", "data root (default %LOCALAPPDATA%\\mctest)")
	fs.StringVar(&e.server, "server", "", "daemon base URL (default http://127.0.0.1:<daemon_port>)")
	fs.StringVar(&e.token, "token", "", "credential token (default: MCTEST_TOKEN or <data-root>\\credentials\\cli.token)")
}

// resolveDataRoot applies flag > MCTEST_DATA_ROOT > %LOCALAPPDATA%\mctest.
func resolveDataRoot(flagValue string) (string, error) {
	if flagValue != "" {
		return flagValue, nil
	}
	if v := os.Getenv("MCTEST_DATA_ROOT"); v != "" {
		return v, nil
	}
	if v := os.Getenv("LOCALAPPDATA"); v != "" {
		return filepath.Join(v, "mctest"), nil
	}
	return "", fmt.Errorf("cannot determine the data root: pass --data-root")
}

// configPath is <data-root>\config.toml.
func configPath(dataRoot string) string { return filepath.Join(dataRoot, "config.toml") }

// daemonPort reads daemon_port from the data root's config, defaulting to 24817.
func daemonPort(dataRoot string) int {
	cfg, err := config.Load(configPath(dataRoot))
	if err != nil || cfg.DaemonPort == 0 {
		return 24817
	}
	return cfg.DaemonPort
}

// baseURL is --server or the loopback address at daemon_port.
func (e *cliEnv) baseURL(dataRoot string) string {
	if e.server != "" {
		return strings.TrimRight(e.server, "/")
	}
	return "http://127.0.0.1:" + strconv.Itoa(daemonPort(dataRoot))
}

// resolveToken applies MCTEST_TOKEN first, then --token, then the cli.token
// file under the data root.
func (e *cliEnv) resolveToken(dataRoot string) string {
	if v := os.Getenv("MCTEST_TOKEN"); v != "" {
		return v
	}
	if e.token != "" {
		return e.token
	}
	b, err := os.ReadFile(filepath.Join(dataRoot, "credentials", "cli.token"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// env resolves the data root and builds the API client for one subcommand.
func (e *cliEnv) client() (*apiClient, error) {
	root, err := resolveDataRoot(e.dataRoot)
	if err != nil {
		return nil, err
	}
	return &apiClient{base: e.baseURL(root), token: e.resolveToken(root)}, nil
}
