// Package project builds registered project repositories and deploys their
// artifacts onto instances with provenance and rollback.
package project

import (
	"path/filepath"
	"strings"
	"time"
)

// Per-project defaults (spec §13: {dir, task=build, jar_glob, timeout=10m}).
const (
	DefaultTask    = "build"
	DefaultJarGlob = "build/libs/*.jar"
	DefaultTimeout = 10 * time.Minute
)

// Entry is one registered project: where it lives and how to build it.
type Entry struct {
	Dir     string        `json:"dir"`
	Task    string        `json:"task"`
	JarGlob string        `json:"jar_glob"`
	Timeout time.Duration `json:"timeout_ns"`
}

// normalized fills the registry defaults.
func (e Entry) normalized() Entry {
	if e.Task == "" {
		e.Task = DefaultTask
	}
	if e.JarGlob == "" {
		e.JarGlob = DefaultJarGlob
	}
	if e.Timeout <= 0 {
		e.Timeout = DefaultTimeout
	}
	return e
}

// ID is the project's API identifier: the directory's base name.
func (e Entry) ID() string { return filepath.Base(filepath.Clean(e.Dir)) }

// Registry is the approved project list from config.toml (admin-only edits).
type Registry struct {
	Entries []Entry
}

// Override customizes one registry entry; empty fields keep the default.
type Override struct {
	Task    string
	JarGlob string
	Timeout time.Duration
}

// NewRegistry derives entries from the configured directories, applying the
// per-project defaults.
func NewRegistry(dirs []string) Registry {
	entries := make([]Entry, 0, len(dirs))
	for _, d := range dirs {
		entries = append(entries, Entry{Dir: d})
	}
	return Registry{Entries: entries}
}

// WithOverrides merges config.ProjectOverrides into the entries. Directories
// match case-insensitively after cleaning.
func (r Registry) WithOverrides(overrides map[string]Override) Registry {
	entries := append([]Entry(nil), r.Entries...)
	for i, e := range entries {
		for dir, o := range overrides {
			if !strings.EqualFold(filepath.Clean(dir), filepath.Clean(e.Dir)) {
				continue
			}
			if o.Task != "" {
				entries[i].Task = o.Task
			}
			if o.JarGlob != "" {
				entries[i].JarGlob = o.JarGlob
			}
			if o.Timeout > 0 {
				entries[i].Timeout = o.Timeout
			}
		}
	}
	return Registry{Entries: entries}
}

// List returns every entry with defaults applied.
func (r Registry) List() []Entry {
	out := make([]Entry, 0, len(r.Entries))
	for _, e := range r.Entries {
		out = append(out, e.normalized())
	}
	return out
}

// Get finds one entry by its ID (case-insensitive base name).
func (r Registry) Get(id string) (Entry, bool) {
	for _, e := range r.Entries {
		if strings.EqualFold(e.ID(), id) {
			return e.normalized(), true
		}
	}
	return Entry{}, false
}
