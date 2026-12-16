// Package buildinfo carries version metadata injected at build time.
package buildinfo

// Version and Commit are overridden via -ldflags "-X mctest/internal/buildinfo.Version=...".
var (
	Version = "dev"
	Commit  = "none"
)

// PinnedToolchain is the exact Go toolchain recorded by the P0.1 probe
// (VERIFY-AT-P0) and pinned in go.mod's toolchain directive.
const PinnedToolchain = "go1.27.5"
