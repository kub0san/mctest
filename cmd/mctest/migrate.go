package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"time"

	"mctest/internal/config"
	"mctest/internal/daemon/auth"
	"mctest/internal/daemon/eula"
	"mctest/internal/daemon/migration"
	"mctest/internal/instance"
	"mctest/internal/provision"
	"mctest/internal/store"
)

// runMigrate implements `mctest migrate provision|abort`. It works directly on
// the data root's database (the daemon owns no migration route yet), so the
// daemon must be stopped while the migration slot is managed.
func runMigrate(args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("migrate: provision|abort required")
	}
	sub := args[0]
	fs := flag.NewFlagSet("migrate "+sub, flag.ContinueOnError)
	e := &cliEnv{}
	addGlobalFlags(fs, e)
	oldDir := fs.String("old-server-dir", migration.DefaultOldServerDir, "legacy server folder")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if sub != "provision" && sub != "abort" {
		return fmt.Errorf("migrate: unknown subcommand %q", sub)
	}

	root, err := resolveDataRoot(e.dataRoot)
	if err != nil {
		return err
	}
	cfg, err := config.Load(configPath(root))
	if err != nil {
		return err
	}
	st, err := store.Open(filepath.Join(root, "db.sqlite"))
	if err != nil {
		return err
	}
	defer st.Close()

	ports, err := instance.NewPorts(cfg.PortPoolSize)
	if err != nil {
		return err
	}
	eu := eula.New(filepath.Join(root, "eula-acceptance.json"), eula.Text)
	ua := "mctest/0.1"
	if cfg.UserAgentContact != "" {
		ua += " (contact: " + cfg.UserAgentContact + ")"
	}
	httpClient := &http.Client{Timeout: 2 * time.Minute}
	jarCacheDir := filepath.Join(root, "cache")

	lc := instance.NewLifecycle(st.DB(), ports, instance.LifecycleConfig{
		DataRoot:               root,
		MaxConcurrentInstances: cfg.MaxConcurrentInstances,
		PortPoolSize:           cfg.PortPoolSize,
		DefaultHeapMB:          cfg.DefaultHeapMB,
		MinHeapMB:              cfg.MinHeapMB,
		TempTTLHours:           cfg.TempTTLHours,
		EulaGate: func() error {
			ok, err := eu.Accepted()
			if err != nil {
				return err
			}
			if !ok {
				return auth.Coded("EULA_NOT_ACCEPTED", "accept the Minecraft EULA first (mctest eula accept)")
			}
			return nil
		},
	})

	pluginCache := filepath.Join(jarCacheDir, "plugins")
	catalog := provision.OpenCatalog(st.DB(), pluginCache, func(ctx context.Context, rawURL, sha string) (string, error) {
		u, err := url.Parse(rawURL)
		if err != nil {
			return "", err
		}
		return provision.DownloadFile(ctx, provision.DownloadOpts{
			URL:            rawURL,
			DestDir:        pluginCache,
			AllowedHosts:   []string{u.Hostname()},
			Headers:        map[string]string{"User-Agent": ua},
			MaxBytes:       256 << 20,
			Timeout:        2 * time.Minute,
			HeaderTimeout:  30 * time.Second,
			MaxRetries:     2,
			ExpectedSHA256: sha,
			Client:         httpClient,
		})
	})

	m := migration.New(migration.Config{
		DB:        st.DB(),
		Ports:     ports,
		Lifecycle: lc,
		Provision: instance.ProvisionConfig{
			DataRoot: root,
			Providers: map[string]instance.SoftwareSource{
				"paper": provision.NewFillV3(cfg.FillPaperBaseURL, "paper", ua, httpClient, filepath.Join(jarCacheDir, "server")),
			},
			Java:            provision.NewJavaMgr(cfg.JavaSearchPaths, filepath.Join(jarCacheDir, "java")),
			Catalog:         catalog,
			Eula:            eu.Status,
			JarCacheDir:     jarCacheDir,
			ApprovedRoots:   cfg.ApprovedRoots,
			CraftwireHubURL: "http://127.0.0.1:7777",
		},
		OldServerDir: *oldDir,
		AllowedOps:   cfg.AllowedPlayerIdentities,
	})

	ctx := context.Background()
	switch sub {
	case "provision":
		inst, err := m.ProvisionGlobal(ctx)
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "migration instance %s on slot %d (game port %d)\n", inst.ID, inst.Slot.Index, inst.Slot.Game)
		return nil
	default: // abort
		if err := m.ReleaseSlot(ctx); err != nil {
			return err
		}
		fmt.Fprintln(stdout, "migration slot released")
		return nil
	}
}
