package main

import "github.com/wailsapp/wails/v3/pkg/application"

// trayItem is one tray menu entry as data, so the menu wiring stays thin.
type trayItem struct{ Label, Action string }

// trayMenuModel: Show focuses the window, Quit closes the UI only - the daemon
// is a separate detached process and keeps running.
func trayMenuModel() []trayItem {
	return []trayItem{{Label: "Show", Action: "focus"}, {Label: "Quit", Action: "quit-ui"}}
}

// setupTray installs the system tray. The visible behaviour (icon, menu) is on
// the manual checklist; this function only wires the model.
func setupTray(app *application.App, win *application.WebviewWindow) {
	tray := app.SystemTray.New()
	menu := application.NewMenu()
	for _, item := range trayMenuModel() {
		switch item.Action {
		case "focus":
			menu.Add(item.Label).OnClick(func(*application.Context) { win.Show().Focus() })
		case "quit-ui":
			menu.Add(item.Label).OnClick(func(*application.Context) { app.Quit() })
		}
	}
	tray.SetMenu(menu)
	tray.SetLabel("mctest")
}
