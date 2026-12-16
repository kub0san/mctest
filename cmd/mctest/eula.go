package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// runEula shows the EULA status from the data root. Accepting is admin-only and
// goes through the daemon (POST /eula/accept, owned by P2.4), so this CLI only
// reads until that route exists.
func runEula(args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("eula: show required")
	}
	sub := args[0]
	fs := flag.NewFlagSet("eula "+sub, flag.ContinueOnError)
	e := &cliEnv{}
	addGlobalFlags(fs, e)
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	root, err := resolveDataRoot(e.dataRoot)
	if err != nil {
		return err
	}
	switch sub {
	case "show":
		status := "not accepted"
		b, err := os.ReadFile(filepath.Join(root, "eula-acceptance.json"))
		switch {
		case err == nil:
			status = "accepted " + strings.TrimSpace(string(b))
		case errors.Is(err, os.ErrNotExist):
		default:
			return err
		}
		fmt.Fprintf(stdout, "Minecraft EULA: https://aka.ms/MinecraftEULA\nstatus: %s\n", status)
		return nil
	case "accept":
		c, err := e.client()
		if err != nil {
			return err
		}
		var out map[string]any
		if err := c.do(http.MethodPost, "/api/v1/eula/accept", nil, &out); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "Minecraft EULA accepted: %v\n", out)
		return nil
	default:
		return fmt.Errorf("eula: unknown subcommand %q", sub)
	}
}
