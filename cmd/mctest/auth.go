package main

import (
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
)

func runAuth(args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("auth: create-agent|revoke|rotate required")
	}
	sub := args[0]
	fs := flag.NewFlagSet("auth "+sub, flag.ContinueOnError)
	e := &cliEnv{}
	addGlobalFlags(fs, e)

	switch sub {
	case "create-agent":
		allowBuild := fs.Bool("allow-build", false, "agent may run project builds")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		name := fs.Arg(0)
		if name == "" {
			return fmt.Errorf("auth create-agent: name required")
		}
		c, err := e.client()
		if err != nil {
			return err
		}
		var minted struct{ ID, Token string }
		if err := c.do(http.MethodPost, "/api/v1/auth/agents",
			map[string]any{"name": name, "allow_build": *allowBuild}, &minted); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "%s %s\n", minted.ID, minted.Token)
		return nil

	case "revoke":
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		id := fs.Arg(0)
		if id == "" {
			return fmt.Errorf("auth revoke: credential id required")
		}
		c, err := e.client()
		if err != nil {
			return err
		}
		if err := c.do(http.MethodDelete, "/api/v1/auth/credentials/"+url.PathEscape(id), nil, nil); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "revoked %s\n", id)
		return nil

	case "rotate":
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		id := fs.Arg(0)
		if id == "" {
			return fmt.Errorf("auth rotate: credential id required")
		}
		c, err := e.client()
		if err != nil {
			return err
		}
		var minted struct{ Token string }
		if err := c.do(http.MethodPost, "/api/v1/auth/credentials/"+url.PathEscape(id)+"/rotate", nil, &minted); err != nil {
			return err
		}
		fmt.Fprintln(stdout, minted.Token)
		return nil

	default:
		return fmt.Errorf("auth: unknown subcommand %q", sub)
	}
}
