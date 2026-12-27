# mctest user guide

Walkthrough for operators: desktop app, CLI, instances, projects, baselines, migration.  
Audience: humans clicking through the Wails app or running `mctest` from a terminal.  
For agents/sessions (MCP, automation) see `docs/AGENT_GUIDE.md`.

## 1. Get the app running

### Build once

```powershell
# From C:\Tools\mctest
cd app
wails3 build          # -> app\bin\mctest-app.exe (production)
```

### Launch

```powershell
# From C:\Tools\mctest
app\bin\mctest-app.exe
```

The app calls `DaemonService.EnsureDaemon()`: if the daemon isn't healthy it starts `mctest daemon run` detached, then connects to `127.0.0.1:24817`. The connection badge in the topbar shows **Daemon connected** / **Daemon stale** / **Daemon unreachable**.

If the badge says **Daemon stale**, a blocking confirmation asks you to restart it — the UI never talks to a stale daemon silently.

## 2. The desktop shell

The sidebar has six destinations plus the create action:

| Destination | Purpose |
|-------------|---------|
| **Overview** | Fleet summary: instance counts by state, recent activity, RAM/disk diagnostics |
| **Instances** | Instance table; click one to open its detail view |
| **Projects** | Registered project roots, build records, per-project retention |
| **Baselines** | Named instance snapshots; capture/restore as detached operations |
| **Activity** | Agent sessions and events (cursor-replay window) |
| **System** | Configuration, admin credentials (create/revoke/rotate), daemon health |

**"Create instance"** is a sidebar action button, not a nav tab. It opens the create wizard.

Each instance detail has six tabs: **Overview**, **Console** (xterm.js), **Files**, **Logs**, **Players**, **Plugins**.

## 3. Create an instance

Sidebar → **Create instance** (or CLI `mctest server create`).

Wizard steps:

1. **Software** — Paper or Leaf.
2. **Version / build** — exact build selection (not just "latest"); choose from the Fill index.
3. **Heap MB** — server heap (default 1024; min 512; capped at 512 Xms).
4. **Autostart** — start right after create (default on).
5. **Category** — `persistent` or `temporary` (temp instances get a TTL).
6. **Admin credentials panel** (admin only) — create/revoke the tokens this instance's agents will use.

Submit → detached create returns `operation { id, state, instance_id }`. The instance card shows the operation progressing (queued → provisioning → starting → ready). Every button maps to a real API operation; destructive actions need explicit confirmation.

### CLI equivalent

```powershell
mctest server create --software paper --version 1.21 --build latest --heap 1024 --autostart --category persistent
# -> operation <id> (queued) instance <instance-id>
```

Poll the operation (desktop does this automatically):

```powershell
# via the API the desktop uses; no CLI op-poll command yet
```

## 4. Manage an instance

Click an instance in **Instances** to open its detail.

| Tab | What it does |
|-----|--------------|
| Overview | Instance state, slot, game port, heap, uptime, start/stop/restart/destroy buttons |
| Console | xterm.js terminal; send commands to the running server |
| Files | Browse the instance working directory |
| Logs | Tail the server log (cursor-paginated) |
| Players | Online players (from console `list`) |
| Plugins | Installed plugins |

Lifecycle (each returns an operation id the header tracks):

- **Start** — `POST /api/v1/instances/<id>/start`
- **Stop** — `POST /api/v1/instances/<id>/stop` (graceful; console `stop` within `server_stop_timeout_seconds`)
- **Restart** — stop then start
- **Destroy** — `DELETE /api/v1/instances/<id>` (confirmation required in UI and `--confirm` in CLI)

### CLI equivalent

```powershell
mctest server list                 # includes game_port (connect to 127.0.0.1:<game_port>)
mctest server get <id>             # game_port and address
mctest server start <id>
mctest server stop <id>
mctest server restart <id>
mctest server destroy <id> --confirm
mctest server deploy <id> C:\path\to\MyPlugin.jar
mctest server logs <id> --limit 200 --cursor 0
mctest server console <id> list    # prints the server's response lines
```

To turn on a whitelist and grant operator rights, either set `ops_identities`, `whitelist_enabled` and `whitelist_identities` in `config.toml` before creating the instance, or pass `--op <name> --whitelist --whitelist-player <name>` to `server create`. `allowed_player_identities` is the baseline-capture filter; it is only the default source for ops/whitelist when the dedicated settings are unset.

## 5. Projects

**Projects** page lists the registered roots from `config.toml` `project_registry` (`C:\Projects\pvp-core`, `login-core`, `battlegrounds-core`) plus overrides (`project_overrides`: task, jar_glob, timeout).

Each project shows its latest build records, capped at `retention_max_project_builds` (default 20; 0 disables pruning). Builds run through the project registry with the configured task/jar_glob/timeout.

## 6. Baselines

**Baselines** page lists named snapshots (from summary columns, not every manifest). Each baseline is a point-in-time copy of an instance's world + config.

Capture and restore run as **detached operations** (202 + operation id) so large worlds don't block the UI. The header follows the operation to completion.

Retention: `retention_max_baselines` (default 12) caps the total kept; `disk_budget_gb` (default 20) caps disk. The maintenance loop prunes baselines and garbage-collects unreferenced artifacts every 30s.

## 7. Activity

**Activity** page shows agent sessions and events. Sessions have a lease (`session_lease_minutes`, default 10) renewed by activity; expired sessions are swept by the maintenance loop. The event table supports cursor replay within `event_retention` (default 1000).

## 8. System (admin)

**System** page is admin-only:

- **Configuration** — view/edit `config.toml` values (daemon port, heap, budgets, timeouts, Java search paths, Fill URLs, player identities, approved roots). Changes require a daemon restart.
- **Credentials** — admin credential management panel:
  - `ui.token` / `cli.token` — desktop/CLI admin tokens, re-derived from `<data-root>\credentials\` at startup.
  - Agent tokens — create (`mctest auth create-agent`), revoke, rotate. Revoking terminates the credential's live WS streams.
- **Daemon** — health, uptime, diagnostics (RAM warn/block thresholds, port pool, disk budget).

## 9. CLI (headless / automation)

The CLI is a thin HTTP client to the same API the desktop uses. Use it for scripts, CI, and agents that don't run the desktop.

```powershell
$env:MCTEST_DATA_ROOT = "%LOCALAPPDATA%\mctest"
$env:MCTEST_TOKEN = Get-Content "$env:MCTEST_DATA_ROOT\credentials\cli.token"

# Daemon
mctest daemon start
mctest daemon status
mctest daemon stop

# Instances (each mutating call returns an operation id)
mctest server create --software paper --version 1.21 --build latest --heap 1024 --category persistent
mctest server list
mctest server start <id>
mctest server stop <id>
mctest server logs <id>
mctest server console <id> list

# Auth (agent credentials)
mctest auth create-agent --ttl-days 30
mctest auth revoke <token>
mctest auth rotate <token>

# EULA
mctest eula show
mctest eula accept

# Java / hub
mctest java list
mctest java resolve <server.jar>
mctest hub status

# Version
mctest version
```

Global flags: `--data-root <dir>`, `--server <url>`, `--token <token>`. Token resolution: `MCTEST_TOKEN` env → `--token` → `<data-root>\credentials\cli.token`.

## 10. Migration (legacy PowerShell test server → mctest)

Move from the retired PowerShell test server (it owns port 25566 before S4). See also `docs/migration-preflight.md` and `tools/check-preflight.ps1`.

```powershell
# 1. Provision the new global on a reserved migration slot
mctest migrate provision

# 2. Run §18 gates for the new instance (persisted)
mctest migrate gates --instance <id>

# 3. Cutover (S0-S10 saga): stop old -> capture -> restore -> reassign slot 0
#    -> update bridge configs -> start new -> smoke -> chat bridge -> delete old
mctest migrate cutover --instance <id> --confirm

# Dry run (rehearses S2-S9 for real, then rolls back; skips S1 stop and S10 delete)
mctest migrate cutover --instance <id> --dry-run

# If the saga parks awaiting a decision:
mctest migrate cutover --decide forward      # resume forward
mctest migrate cutover --decide rollback    # roll back
mctest migrate cutover --rollback           # reverse an in-flight saga

# Abort an in-flight saga
mctest migrate abort
```

S10 (delete old folder) is irreversible and requires `--confirm`. A dry run never deletes.

## 11. Configuration (`config.toml`)

Sole settings source: `<data-root>\config.toml` (no settings table in SQLite). Edit via the desktop **System** page, or hand-edit and restart the daemon.

Commonly changed:

| Key | Default | Meaning |
|-----|---------|---------|
| daemon_port | 24817 | API bind |
| max_concurrent_instances | 3 | servers running at once |
| max_concurrent_builds | 1 | parallel project builds |
| port_pool_size | 8 | total slots incl. slot 0 |
| disk_budget_gb | 20 | baseline/artifact disk budget (GB) |
| temp_ttl_hours | 8 | temp instance TTL |
| idle_timeout_minutes | 30 | idle instance cleanup |
| default_heap_mb | 1024 | default server heap (MB) |
| retention_max_baselines | 12 | max baselines kept |
| retention_max_project_builds | 20 | max build records per project |
| allowed_player_identities | ["AgentView","qcart"] | baseline-capture identity filter |
| ops_identities | (unset = allowed_player_identities) | level-4 ops in generated `ops.json` |
| whitelist_enabled | false | enable `white-list` in `server.properties` |
| whitelist_identities | (unset = allowed_player_identities) | identities in generated `whitelist.json` |
| java_search_paths | ["C:\Tools\Java"] | JDK roots |
| session_lease_minutes | 10 | agent session lease |
| agent_credential_ttl_days | 0 | agent credential expiry (0 = never) |
| server_stop_timeout_seconds | 120 | graceful stop budget |
| startup_timeout_seconds | 180 | STARTING→READY budget |
| ram_warn_percent / ram_block_percent | 70 / 85 | diagnostics RAM thresholds |

## 12. Where state lives

`%LOCALAPPDATA%\mctest\` (or `--data-root`):

| Subdir | Contents |
|--------|----------|
| config.toml | sole settings source |
| credentials\ | ui.token, cli.token, agent tokens |
| daemon.log, daemon.pid | daemon process records |
| instances\ | per-instance server dirs |
| baselines\ | named snapshots |
| backups\ | verified periodic DB backups |
| cache\ | Fill jar cache, Java cache, plugin cache |
| logs\ | daemon and server logs |
| migration\ | cutover saga state, chat-bridge switch record |

Nothing in the data root is generated by hand; the source repo stays at `C:\Tools\mctest\`.

## 13. Verification

```powershell
# Go
go build ./... && go vet ./... && go test ./...

# Desktop frontend
cd app
npm test
npm run build
```

Full Go suite + frontend (129 tests) green on the overhaul branch. A wire-contract test (Go golden fixture + TS `satisfies`) catches Go/TS API drift.
