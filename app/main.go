// Command app is the mctest desktop shell (Wails v3 + React). It is a separate
// process from the daemon: it attaches to 127.0.0.1:24817, starting the daemon
// on first run, and closing the UI leaves the daemon running.

package main

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"

	"mctest/internal/buildinfo"
	"mctest/internal/config"
	"mctest/internal/daemon/auth"
)

// DaemonService is the thin Wails binding over the Bootstrapper. The UI gets
// the daemon address and (via APIConfig only) the ui.token bearer, which it
// never logs and never puts in a URL; WS sockets still use short-lived tickets.
type DaemonService struct{ Boot *Bootstrapper }

// ServiceName labels the service in Wails logs; the generated TS bindings are
// named after the Go type (DaemonService), not this string.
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

// APIConfigResult is what the UI needs to build its typed client: the daemon
// base URL, the ui.token bearer and the credential class ("admin" or "agent")
// that gates admin-only wizard controls. The token never appears in a URL or a
// log.
type APIConfigResult struct {
	BaseURL string
	Token   string
	Class   string
}

// APIConfig hands the UI its daemon address, bearer token and credential class
// at startup.
func (d *DaemonService) APIConfig() (*APIConfigResult, error) {
	token, err := d.Boot.Token()
	if err != nil {
		return nil, err
	}
	cred, err := d.Boot.Credential()
	if err != nil {
		return nil, err
	}
	return &APIConfigResult{BaseURL: d.Boot.baseURL(), Token: token, Class: cred.Class}, nil
}

func main() {
	dataRoot, err := config.DataRoot("")
	if err != nil {
		fatalStartup(err)
	}
	cfg, err := config.Load(filepath.Join(dataRoot, "config.toml"))
	if err != nil {
		fatalStartup(err)
	}
	boot := &Bootstrapper{
		DataRoot:        dataRoot,
		BaseURL:         fmt.Sprintf("http://127.0.0.1:%d", cfg.DaemonPort),
		DaemonExe:       cfg.DaemonExe,
		ExpectedVersion: buildinfo.Version,
	}

	var win *application.WebviewWindow
	var launch secondLaunch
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
				launch.request()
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
	// The single-instance callback runs on Wails' goroutine and may have fired
	// before the window existed; setFocus replays such a request.
	launch.setFocus(func() { win.Show().Focus() })

	// Closing the window minimises to the tray; Quit is a tray action that
	// closes the UI only.
	win.RegisterHook(events.Common.WindowClosing, func(e *application.WindowEvent) {
		e.Cancel()
		win.Hide()
	})
	setupTray(app, win)

	if err := app.Run(); err != nil {
		fatalStartup(err)
	}
}
