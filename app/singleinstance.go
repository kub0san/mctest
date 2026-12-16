package main

// secondLaunchAction decides what a second launch does with the first window.
// By the time a second instance can launch, the first one owns a window, so the
// answer is to show and focus it - never to open another.
func secondLaunchAction(hasWindow bool) string {
	if hasWindow {
		return "focus"
	}
	return "open"
}
