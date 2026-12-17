# Legacy audit: `global-test-server-26.3`

> **Historical record:** pre-mctest audit of the retired server folder. Old paths and script names below are historical references, not active configuration.

**Date:** 2026-12-16 · **Scope:** design §19 parity rows, re-verified against the live folder.
**Sources of truth:** `TestServer.ps1` + `logs\latest.log`; the Dec-07 docs (`README.md`, `GLOBAL_TEST_SERVER.md`) are stale hints only.

## Machine facts (re-measured 2026-12-16)

| Fact | Value | Prior survey | Note |
|---|---|---|---|
| Folder size | **15.92 GB** (17,099,324,950 bytes) | 11.5 GB | grew: baselines accumulated Dec 14–16 |
| Plugin jars in `plugins\` | **11** | 12 | `Citizens-2.0.45-b4282.jar` no longer present |
| Server | Leaf 26.3-39 (`API 26.3.build.39-alpha`) | "Leaf 26.3-27" in docs | docs stale, log authoritative |
| Java | `C:\Tools\Java\zulu25\bin\java.exe` (Zulu 25.0.5.1) | same | |
| Game port | 25566 | same | |
| JVM args | `-Xms512m -Xmx1024m -XX:MaxMetaspaceSize=512m -Doshi.util.wmi.timeout=30000 -jar server.jar nogui` (`TestServer.ps1:36`) | same | |

Jars present: battlegrounds-core, BetterModel, craftwire-paper, DeveloperMCP, login-core, minecraft-mcp-paper, Multiverse-Core, packetevents-spigot, pvp-core, WorldEdit, worldguard-bukkit.

## §19 parity inventory (function + line reference)

| §19 row | Legacy source | Verdict | New home |
|---|---|---|---|
| setup | `Invoke-Setup` (TestServer.ps1:561) | Keep (redesigned) | Create-wizard preflight + daemon doctor |
| deploy | `Invoke-Deploy` (:606) | Keep | Project deploy (design §13, plan P5.5) |
| restart | `Invoke-Restart` (:517), `Wait-ServerReady` (:500) | Keep | Lifecycle restart operation |
| status | `Invoke-Status` (:639) | Keep | `GET /instances`, daemon status |
| verify | `Invoke-Verify` (:679) | Keep (expanded) | Instance doctor (static invariants only, as before) |
| snapshot | `Invoke-Snapshot` (:706), `New-Snapshot` (:295), `Get-Baseline` (:311), `Assert-BaselineSanitized` (:328) | Keep | Snapshots/baselines (design §14) |
| reset | `Invoke-Reset` (:712) | Keep | `world-reset` / snapshot / baseline restore |
| stop (fail-closed) | `Stop-ServerProcess` (:431), `Assert-ServerConfirmedStopped` (:137), `Get-ServerProcesses` (:110), `Get-AmbiguousJavaServerProcesses` (:115), `Test-IsThisServerCommandLine` (:99) | Keep | Lifecycle stop; Job Object membership replaces the `-Dtestserver.root` marker |
| (stop helpers) | `Invoke-McpStopTool` (:357), `Try-StopViaDeveloperMcp` (:404), `Try-StopViaCraftwireHub` (:415) | Keep (concept) | Daemon graceful-stop sequence |
| cleanlogs | `Invoke-CleanLogs` (:195) | Redesign | Automatic retention pruning + manual purge |
| cleanbaselines | `Invoke-CleanBaselines` (:208) | Redesign | Retention caps (count + disk) prune oldest first |
| cleanpluginbackups | `Invoke-CleanPluginBackups` (:232) | Redesign | Retention pruning of plugin backups |
| oshi/JVM flags | `$JavaArgs` (:36), help text (:797-798) | Keep | Template JVM defaults (`-Doshi.util.wmi.timeout=30000`, metaspace 512m, heap 1024m) |
| start-server.cmd | `start-server.cmd`, `start-issue4-smoke.cmd` | Replace | Delete with the folder |
| TestServerWorktree.ps1 | `TestServerWorktree.ps1` (stale fork) | Drop | Delete with the folder |
| restart-opencode.ps1 | `C:\Users\marcus panget\restart-opencode.ps1` | Redesign | Calls `mctest restart` + `hub ensure` |
| qcart chat-bridge | `tools\qcart-chat-bridge\launch.ps1` (live daemon) | Keep, relocated | `C:\Projects\chat-bridge\launch.ps1` |
| Bridge MCP ownership split | minecraft-paper / developer (live), craftwire (E2E), minecode / minecraft-dev (syntax) | Keep | Unchanged roles |

Rows without a §19 verdict: none. (`status`/`verify` fold into the §19 restart/status/verify row; the MCP stop helpers fold into the stop row.)

## Migration edit checklist

One row per old-path reference class. Every ACTIVE reference must be edited or deleted at cutover (design §18, plan P6.1/P6.7).

| Reference class | Location | Action |
|---|---|---|
| scheduled tasks | Windows Task Scheduler (inventory at P6.1: `Get-ScheduledTask` actions matching `global-test-server`) | repoint or delete |
| `restart-opencode.ps1` | `C:\Users\marcus panget\restart-opencode.ps1` | calls `mctest` restart + `hub ensure` |
| OpenCode MCP configs | `C:\Projects\.opencode\opencode.json` | no direct old-path refs expected; re-check at P6.1 and update descriptions |
| `GLOBAL_TEST_SERVER.md` | `C:\Projects\GLOBAL_TEST_SERVER.md` | rewrite: ports, ownership (`TestServer.ps1` → mctest daemon), MCP map |
| `AGENTS.md` | `C:\Projects\AGENTS.md` | rewrite ownership/lifecycle lines |
| other launchers | `start-server.cmd`, `start-issue4-smoke.cmd`, `TestServerWorktree.ps1` | delete with the folder |
| chat-bridge | `C:\Tools\global-test-server-26.3\tools\qcart-chat-bridge\` | switch live daemon to `C:\Projects\chat-bridge` BEFORE deletion; verify inbox append; never run both |
| historical docs | old `README.md`, `HEADS-UP-login-core-cleanup.md` | deleted with the folder (historical only, no runtime refs) |

## Notes

- Folder-size and jar-count drift (15.92 GB vs 11.5 GB; 11 vs 12 jars) confirm the docs-vs-live drift risk: anchor every migration figure to a fresh measurement, not to this or any earlier survey.
- A3 stays locked: after all gates and the final smoke pass, the folder is deleted immediately (quarantine was considered and rejected).
