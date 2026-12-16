# mctest

Local Minecraft plugin testing platform: one daemon owning every test server on this machine, with a Wails desktop app, CLI and MCP proxy as thin clients.

- Design: `docs/superpowers/specs/2026-12-16-mctest-design.md`
- Implementation plan: `docs/superpowers/plans/2026-12-16-mctest-implementation-plan.md`

## Toolchain

- Go **go1.27.5** (pinned in `go.mod` `toolchain` directive; installed at `C:\Tools\go`)
- Node + npm for the desktop frontend (lockfile committed)
- Wails v3.1.0 (`wails3` CLI) for the desktop app
- JDK: `C:\Tools\Java\zulu25` (Java 25) / `C:\Tools\Java\jdk-21` (Java 21) for Minecraft servers
