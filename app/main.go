// Command app is the mctest desktop shell (Wails v3 + React). It is a separate
// process from the daemon: it attaches to 127.0.0.1:24817, starting the daemon
// on first run, and closing the UI leaves the daemon running.

package main

import (
	"context"
	"fmt"
	"log"
	"path/filepath"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"

	"mctest/internal/buildinfo"
	"mctest/internal/config"
	"mctest/internal/daemon/auth"
)

// DaemonService is the thin Wails binding over the Bootstrapper. The bearer
// token never crosses into the frontend: the UI only receives the base URL and
// short-lived WS tickets.
type DaemonService struct{ Boot *Bootstrapper }

// ServiceName keeps the generated binding stable across renames.
func (d *DaemonService) ServiceName() string { return "Daemon" }

// EnsureDaemon starts the daemon when unreachable (bounded wait) and returns
// its base URL. A *StaleDaemonError asks the UI to prompt for a restart.
func (d *DaemonService) EnsureDaemon() (string, error) {
	if err := d.Boot.EnsureDaemon(context.Background()); err != nil {
		return "", err
	}
	return d.Boot.baseURL(), nil
}

// RestartDaemon is the stale-daemon prompt's action (stop, then start).
func (d *DaemonService) RestartDaemon() error {
	return d.Boot.RestartDaemon(context.Background())
}

// Credential reports the identity implied by ui.token.
func (d *DaemonService) Credential() (auth.Credential, error) {
	return d.Boot.Credential()
}

// Ticket mints a one-time WS ticket for scope; the UI sends it in the first
// frame, never in the URL.
func (d *DaemonService) Ticket(scope string) (string, error) {
	return d.Boot.Ticket(context.Background(), scope)
}

// BaseURL is the daemon address the UI connects to.
func (d *DaemonService) BaseURL() string { return d.Boot.baseURL() }

func main() {
	dataRoot, err := defaultDataRoot()
	if err != nil {
		log.Fatal(err)
	}
	cfg, err := config.Load(filepath.Join(dataRoot, "config.toml"))
	if err != nil {
		log.Fatal(err)
	}
	boot := &Bootstrapper{
		DataRoot:        dataRoot,
		BaseURL:         fmt.Sprintf("http://127.0.0.1:%d", cfg.DaemonPort),
		DaemonExe:       cfg.DaemonExe,
		ExpectedVersion: buildinfo.Version,
	}

	var win *application.WebviewWindow
	app := application.New(application.Options{
		Name:        "mctest",
		Description: "Minecraft test server manager",
		Services: []application.Service{
			application.NewService(&DaemonService{Boot: boot}),
		},
		Assets: application.AssetOptions{
			Handler: application.AssetFileServerFS(assets),
		},
		SingleInstance: &application.SingleInstanceOptions{
			UniqueID: "com.mctest.desktop",
			OnSecondInstanceLaunch: func(application.SecondInstanceData) {
				// A second launch must focus the first window, never open another.
				if secondLaunchAction(win != nil) == "focus" {
					win.Show().Focus()
				}
			},
		},
		Mac: application.MacOptions{
			ApplicationShouldTerminateAfterLastWindowClosed: true,
		},
	})

	win = app.Window.NewWithOptions(application.WebviewWindowOptions{
		Title:            "mctest",
		Width:            1280,
		Height:           800,
		BackgroundColour: application.NewRGB(6, 7, 15),
		URL:              "/",
	})

	// Closing the window minimises to the tray; Quit is a tray action that
	// closes the UI only.
	win.RegisterHook(events.Common.WindowClosing, func(e *application.WindowEvent) {
		e.Cancel()
		win.Hide()
	})
	setupTray(app, win)

	if err := app.Run(); err != nil {
		log.Fatal(err)
	}
}
