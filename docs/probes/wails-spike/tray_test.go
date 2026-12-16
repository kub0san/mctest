package main

import "testing"

func TestTrayMenuModel(t *testing.T) {
	items := trayMenuModel()
	if len(items) != 2 {
		t.Fatalf("want 2 tray items, got %d", len(items))
	}
	if items[0].Label != "Show" || items[0].Action != "focus" {
		t.Errorf("first item = %+v", items[0])
	}
	if items[1].Label != "Quit" || items[1].Action != "quit-ui" {
		t.Errorf("second item = %+v", items[1])
	}
}

func TestSecondLaunchFocusesExistingWindow(t *testing.T) {
	if got := secondLaunchAction(true); got != "focus" {
		t.Errorf("with window: want focus, got %s", got)
	}
	if got := secondLaunchAction(false); got != "open" {
		t.Errorf("without window: want open, got %s", got)
	}
}
