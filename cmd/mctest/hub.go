package main

import (
	"flag"
	"fmt"
	"io"
	"net/http"
)

// hubStatus is the JSON body returned by GET /api/v1/hub and POST
// /api/v1/hub/ensure.
type hubStatus struct {
	Port       int      `json:"port"`
	Endpoint   string   `json:"endpoint"`
	Listening  bool     `json:"listening"`
	Healthy    bool     `json:"healthy"`
	Compatible bool     `json:"compatible"`
	Owned      bool     `json:"owned"`
	Spawned    bool     `json:"spawned"`
	Version    string   `json:"version"`
	Instances  []string `json:"instances"`
	Detail     string   `json:"detail"`
}

// runHubCLI implements `mctest hub status|ensure` (§16.2).
func runHubCLI(args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("hub: status|ensure required")
	}
	sub := args[0]
	fs := flag.NewFlagSet("hub "+sub, flag.ContinueOnError)
	e := &cliEnv{}
	addGlobalFlags(fs, e)

	printStatus := func(out hubStatus) error {
		fmt.Fprintf(stdout, "hub %s on %s: listening=%t healthy=%t compatible=%t owned=%t spawned=%t instances=%d",
			out.Version, out.Endpoint, out.Listening, out.Healthy, out.Compatible, out.Owned, out.Spawned, len(out.Instances))
		if out.Detail != "" {
			fmt.Fprintf(stdout, " (%s)", out.Detail)
		}
		fmt.Fprintln(stdout)
		return nil
	}

	switch sub {
	case "status":
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		c, err := e.client()
		if err != nil {
			return err
		}
		var out hubStatus
		if err := c.do(http.MethodGet, "/api/v1/hub", nil, &out); err != nil {
			return err
		}
		return printStatus(out)
	case "ensure":
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		c, err := e.client()
		if err != nil {
			return err
		}
		var out hubStatus
		if err := c.do(http.MethodPost, "/api/v1/hub/ensure", nil, &out); err != nil {
			return err
		}
		return printStatus(out)
	}
	return fmt.Errorf("unknown hub subcommand %q", sub)
}
