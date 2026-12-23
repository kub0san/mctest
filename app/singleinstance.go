package main

import "sync"

// secondLaunch serialises the single-instance callback with window creation:
// Wails runs the callback on its own goroutine, which can fire before main has
// created the window. An early launch is remembered and focused as soon as the
// window exists - never lost, and never a race on the window pointer.
type secondLaunch struct {
	mu      sync.Mutex
	focus   func()
	pending bool
}

// request is the single-instance callback: focus the first window, or remember
// the request if the window does not exist yet.
func (s *secondLaunch) request() {
	s.mu.Lock()
	focus := s.focus
	if focus == nil {
		s.pending = true
	}
	s.mu.Unlock()
	if focus != nil {
		focus()
	}
}

// setFocus publishes the window action and replays an earlier request.
func (s *secondLaunch) setFocus(focus func()) {
	s.mu.Lock()
	s.focus = focus
	pending := s.pending
	s.pending = false
	s.mu.Unlock()
	if pending {
		focus()
	}
}
