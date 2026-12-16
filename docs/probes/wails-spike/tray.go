package main

// Pure helpers behind the tray menu and second-launch handling, kept small and
// testable without a GUI (the visible behaviour is on the manual checklist).

// trayMenuModel is the tray menu as data: label -> action id.
func trayMenuModel() []struct{ Label, Action string } {
	return []struct{ Label, Action string }{
		{"Show", "focus"},
		{"Quit", "quit-ui"},
	}
}

// secondLaunchAction decides what a second launch does: focus the existing
// window when one exists, otherwise open one.
func secondLaunchAction(hasWindow bool) string {
	if hasWindow {
		return "focus"
	}
	return "open"
}
