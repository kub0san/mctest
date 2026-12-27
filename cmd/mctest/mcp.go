package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"mctest/internal/mcp"
)

// runMCP serves the stdio MCP proxy: `mctest mcp --credential-file <agent token>`.
// The daemon base URL comes from --server or the data root's daemon_port.
func runMCP(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	e := &cliEnv{}
	addGlobalFlags(fs, e)
	credFile := fs.String("credential-file", "", "agent credential token file")
	if err := fs.Parse(args); err != nil {
		return err
	}
	root, err := resolveDataRoot(e.dataRoot)
	if err != nil {
		return err
	}
	client := mcp.NewHTTPClient(e.baseURL(root), nil)
	cred := *credFile
	if cred == "" {
		cred = strings.TrimSpace(os.Getenv("MCTEST_CREDENTIAL_FILE"))
	}
	// MCP runs with agent credentials only: never fall back to the admin
	// cli.token file the daemon created on first run.
	token := ""
	if v := os.Getenv("MCTEST_TOKEN"); v != "" {
		token = v
	} else if e.token != "" {
		token = e.token
	}
	if token != "" && cred == "" {
		client.Authenticate(token)
		cred = ""
	} else if cred == "" {
		return fmt.Errorf("mcp: agent credential required (--credential-file, MCTEST_CREDENTIAL_FILE, --token or MCTEST_TOKEN)")
	}
	return mcp.Run(context.Background(), os.Stdin, stdout, client, cred)
}
