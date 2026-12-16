package main

import (
	"flag"
	"fmt"
	"io"
	"net/http"

	"mctest/internal/provision"
)

// runJavaCLI implements `mctest java list|install`.
func runJavaCLI(args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("java: list|install required")
	}
	sub := args[0]
	fs := flag.NewFlagSet("java "+sub, flag.ContinueOnError)
	e := &cliEnv{}
	addGlobalFlags(fs, e)

	switch sub {
	case "list":
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		c, err := e.client()
		if err != nil {
			return err
		}
		var out struct {
			Runtimes []provision.JavaRuntime `json:"runtimes"`
		}
		if err := c.do(http.MethodGet, "/api/v1/java", nil, &out); err != nil {
			return err
		}
		for _, r := range out.Runtimes {
			fmt.Fprintf(stdout, "java %d  %-12s %-25s %s\n", r.Major, r.Version, r.Implementor, r.Path)
		}
		return nil
	case "install":
		major := fs.Int("major", 25, "Java major version to install (Adoptium)")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		c, err := e.client()
		if err != nil {
			return err
		}
		var out provision.JavaRuntime
		if err := c.do(http.MethodPost, "/api/v1/java/install", map[string]any{"major": *major}, &out); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "installed java %d at %s\n", out.Major, out.Path)
		return nil
	}
	return fmt.Errorf("unknown java subcommand %q", sub)
}
