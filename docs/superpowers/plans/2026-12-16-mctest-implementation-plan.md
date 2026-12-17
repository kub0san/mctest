# mctest Implementation Plan

> **Historical paths:** task text quotes the pre-mctest server paths on purpose. They are historical references, not active configuration.

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.
>
> **Revision:** plan revision 2, 2026-12-16. Revised against design **revision 3** and the external review guide. All C1â€“C7 and H1â€“H23 findings are addressed and Â§4 inconsistencies 1â€“18 are fixed; see **Revision summary**. A3 stands (immediate deletion after the final smoke) and is not re-litigated.

**Goal:** Build the mctest daemon, CLI, desktop app, MCP proxy and Craftwire integration so every Minecraft test server on this machine is managed by one local engine, then migrate the global server and delete the old folder.

**Architecture:** One CGO-free Go daemon owns all instance state (SQLite WAL), ports, generated configs and Minecraft processes supervised in Windows Job Objects; thin clients (Wails desktop, CLI, stdio MCP proxy) speak only the versioned loopback HTTP/WS API. A second artefact from the same Go module is the Wails desktop app.

**Tech Stack:** Go 1.26+ pinned exact at P0, Wails v3.1.0, React+TS+Vite+Tailwind+xterm.js, modernc.org/sqlite, modelcontextprotocol/go-sdk v1.9.1, `x/sys/windows` Job Objects + `CreateProcessW`.

**Spec:** docs/superpowers/specs/2026-12-16-mctest-design.md (revision 3; amended by the revision-4 reconciliation recorded below).

## Global Constraints

- Loopback only: daemon API on `127.0.0.1:24817` (`daemon_port`); never bind `0.0.0.0`; `Host` and `Origin` validated on every request including WS upgrades (Â§7).
- Per-client credentials, never one shared token: `admin` (UI/CLI) and `agent` (+ per-credential `allow_build`, default false); the DB stores SHA-256 hashes only; token files are user-ACL'd (Â§7, A5/A6).
- **Principal is a service-layer contract.** Every mutating/readable service method takes identity from `PrincipalFrom(ctx)`; a missing principal is `FORBIDDEN`. Internal daemon work uses `Principal{Internal:true}` through `WithInternalPrincipal`, never a fabricated admin credential.
- Data root `%LOCALAPPDATA%\mctest`; `config.toml` is the sole settings source (no settings table); source repo stays `C:\Tools\mctest` (Â§17, A4, B23).
- Ports: one pool of **8 total slots including slot 0** (7 ephemeral by default); 25566 global game; 25567+ ephemeral game; 25374+ DeveloperMCP; 25575+ Paper WS; 7777 external Craftwire hub; slot 0 reserved for global (Â§10.5).
- Heap default 1024m, validated â‰¥ 512m at create; `-XX:MaxMetaspaceSize=512m`; fixed at spawn, no mid-boot escalation (Â§10.4, B3).
- Quotas: 3 concurrent instances including global, 20 GB disk; RAM accounting = Î£(heap + 512 MB) + 256 MB daemon reserve; warn > 70 %, block > 85 % (Â§10.4, R14). Quota check + slot + resource reservation + instance row + operation row commit in **one** SQLite transaction (`ReserveCreateTx`).
- Fill v3 hosts in config: Paper `https://fill.papermc.io/v3`, Leaf `https://dl.leafmc.one/v3`; download URL used verbatim; verify sha256 AND size; non-generic `User-Agent` with contact (Â§9.1). All downloads are bounded and hardened (HTTPS-only, redirect/host policy, timeouts, max size, `.part` + atomic rename, retries, safe ZIP extraction).
- Channel policy: default `latest-stable` else `latest` with warning; alpha selectable only with a channel warning; never trust `/builds/latest` channel filtering (Â§9.1, A10).
- EULA: no silent accept; admin-only acceptance recorded in `eula-acceptance.json`; provisioning blocked `EULA_NOT_ACCEPTED`; agents can never accept (Â§11, R6).
- `server.properties` defaults: `online-mode=false`, `enable-rcon=false`, `enable-query=false`, management server disabled (Â§11, R7).
- Deploys are full restarts, never plugman; ordinary `stop` never deletes files; deletion only on explicit destroy, session-end/expiry cleanup or TTL/idle expiry (Â§10.6, R19).
- Windows-first: process control via `x/sys/windows`; **only** the `winproc` abstraction launches processes (Minecraft and Gradle): `CreateProcessW` SUSPENDED â†’ Job Object â†’ assign â†’ `ResumeThread` â†’ close thread handle â†’ retain process + job handles (Â§8, R23, C1).
- Backups are real: interval, unique naming, retention, integrity verification before eligibility, restore with sidecar handling and reopen-check (Â§17, R20, C6).
- WS auth: no long-lived token in a query string. Short-lived single-use ticket from `POST /ws-ticket`, redeemed as the first WS frame (Â§7, C5).
- Pinned exact, never `@latest`: Go toolchain (probed at P0, Â§5), Wails v3.1.0, MCP Go SDK v1.9.1; SQLite and x/sys pinned at P1 start (Â§5).
- The daemon is the only writer of instance state, ports, configs and the DB; `instance.json` is a mirror written after the DB commit, DB wins (Â§17, R10).
- Conventional atomic commit per verified task; repo initialized in P0.1; no git push without explicit approval.
- **Snippet convention:** code blocks are Go. Production-signature blocks are real Go; test blocks are sketches that call task-local helpers (`newTestDaemon`, `beginTx`, `fakeFill`, â€¦) and are therefore `// pseudocode`, not standalone files. Every snippet that is meant to compile is exercised by the named `go test` command in the same step. Shell commands are exact and runnable.

## Design reconciliation

Design v3 already fixed most of C7. Checked against Â§10.6 and Â§23 R19:

| Area | Design v3 status | Plan treatment |
|---|---|---|
| Ordinary stop | **Already fixed by R19/Â§10.2/Â§10.6:** stop is lifecycle-only (`READYâ†’STOPPINGâ†’STOPPED`), never deletes; `immediate` = destroy on session end/expiry, not stop; T13 proves stopâ†’inspectâ†’start; T14 proves player deferral | Plan follows v3 exactly; no design change |
| Explicit destroy | Â§10.2 `STOPPED â†’ CLEANUP` on destroy; destroy from READY goes through stop then cleanup (durable intent in P1.5) | Plan adds the persisted destroy intent (H6); no design change |
| Player-online deferral | Â§10.6 defers destroy and re-checks every `cleanup_player_recheck_seconds`, but observes presence only with a periodic console `list` poll | **Genuinely missing:** plan requires log join/leave lines (`joined the game` / `left the game`) plus periodic `list` cross-check, and unknown counts defer. Appended to the design |
| Defaults per category | Not stated | **Genuinely missing:** agent temp default `timeout` (TTL 8 h / idle 30 min) unless the session sets a policy; admin/user temp default `preserve-manual`; persistent never auto-deletes. Appended to the design |
| Slot reassignment ports | Â§18 step 4 already says "ports table: game 25566 + bridge offsets" | Plan makes it explicit: DB row, `server.properties`, DeveloperMCP config, Paper WS config, Craftwire instance name |
| A3 deletion | Locked: delete immediately after final smoke; quarantine rejected | Unchanged; `--confirm` is consumed up front / once at the smoke gate, never an indefinite hold |

**Design doc changed: yes.** Minimal, section-scoped "revision-4 reconciliation" appended to `2026-12-16-mctest-design.md`: one R29 decision row (Â§23), two amended paragraphs in Â§10.6 (per-category defaults; player observation), and one acceptance test T24 (Â§24, with the Â§24 intro line updated). Nothing else in the design changed.

## Review Focus

1. **RF1 â€” Corrupt/partial on-disk state:** corrupt `db.sqlite`, missing DB, invalid backup, half-copied baseline dir, interrupted operation â†’ recovery paths behave. Owned by **P1.8** (T15, IMPL-11/12), **P5.1** (interrupted capture discarded), **P5.2** (staged restore).
2. **RF2 â€” Concurrent agents racing:** same-instance operations, quota+slot allocation, restore-vs-purge on one artifact. Owned by **P1.5** (IMPL-03/04, same-instance ops), **P1.3** (port allocation race), **P5.2** (T16, IMPL-21).
3. **RF3 â€” Hostile/weird inputs:** `level-name` escaping `server\`, junction inside `world` to outside, jar with no `.class` files / truncated jar, oversized log lines, malformed multi-release jars. Owned by **P2.3**, **P5.4** (T21/T9, IMPL-23), **P1.7** (oversized log line).
4. **RF4 â€” Processes that refuse to die:** console `stop` ignored, breakaway child escapes the job, `Done (` never arrives. Owned by **P0.5** and **P1.4** (T19, suspended-launch proof).
5. **RF5 â€” External world changes mid-flight:** port claimed by a foreign process after bind-test, second Craftwire hub appears, Fill host 404s a version, hub absent at READY check. Owned by **P1.3**, **P2.1**, **P4.3**.

## File Structure

Per Â§17 (exact paths; all Minecraft-relative paths resolve under `instances\<id>\server\`):

```
cmd/mctest/                  entrypoint: daemon run|start|stop|status, app, mcp, migrate,
                             server create|list|start|stop|restart|logs|console|deploy|snapshot|reset|destroy,
                             java list|install, baseline create|list|get|restore, auth create-agent|revoke|rotate,
                             eula show|accept, hub status|ensure
internal/daemon/             api/ (REST routes per the matrix), ws/ (console, events, ticket), auth/ (auth.go,
                             principal.go, middleware.go), sessions/, ops/, hub/, eula/, recovery.go,
                             diagnostics.go, migration/ (saga.go, gates.go, provision.go, journal.go, bridge.go)
internal/instance/           lifecycle.go, state.go, reservation.go, ports.go, bind.go, supervisor.go,
                             orphan.go, configgen.go, readiness.go, create.go, cleanup.go, reset.go,
                             craftwire.go, winproc/ (proc.go, launch_windows.go, job_windows.go)
internal/provision/          fillv3.go, channel.go, cache.go, download.go, java.go, catalog.go, bytecode.go,
                             customjar.go
internal/baseline/           snapshot.go, manifest.go, sanitize.go, refs.go, gc.go, restore.go, retention.go,
                             capture_external.go
internal/project/            registry.go, build.go, deploy.go, artifact.go
internal/store/              store.go, migrate.go, backup.go, artifactrefs.go, migrations/0001_init.sql â€¦
internal/mcp/                proxy.go, tools.go
internal/fsutil/             safedelete.go, zip.go
internal/config/             config.go
internal/buildinfo/          buildinfo.go (version/commit/toolchain)
app/                         Wails v3 desktop (main.go, tray.go, singleinstance.go, bootstrap.go)
app/frontend/                package.json + package-lock.json (committed), src/api/{client,types}.ts,
                             src/pages/{Dashboard,Instances,Projects,System,AgentActivity,CreateWizard}.tsx,
                             src/pages/instance/{Overview,Console,Plugins,Files,Players,Logs}.tsx,
                             src/components/{ConsoleXterm,EulaDialog,RecoveredDialog,InstanceCard}.tsx,
                             src/components/wizard/
docs/                        specs/, plans/, legacy-audit.md, craftwire-capability-audit.md,
                             opencode-mcp-setup.md, migration-preflight.md, migration-chat-bridge.md,
                             probes/ (fillv3/, wails-spike/, winlaunch/), probes/winlaunch/
```

## Interface Contracts

Names below are locked for the whole plan; every task's Interfaces block reuses them verbatim. Snippets in this document are Go signatures or compilable Go; anything that is not compilable is explicitly marked `// pseudocode`.

| Package | Symbol | Signature |
|---|---|---|
| internal/config | `Load` | `Load(path string) (Config, error)` |
| internal/config | `Default` | `Default() Config` |
| internal/config | `Save` | `Save(path string, c Config) error` |
| internal/config | `Patch` | `Patch(path string, mutate func(*Config) error) (Config, error)` |
| internal/store | `Open` | `Open(path string) (*Store, error)` |
| internal/store | `Store.Close` | `(*Store) Close() error` |
| internal/store | `Store.Backup` | `(*Store) Backup(ctx context.Context, destDir string) (BackupInfo, error)` |
| internal/store | `Store.Restore` | `(*Store) Restore(ctx context.Context, backupPath string) error` |
| internal/store | `Store.IntegrityCheck` | `(*Store) IntegrityCheck(ctx context.Context) error` |
| internal/store | `Store.StartBackupTimer` | `(*Store) StartBackupTimer(ctx context.Context, interval time.Duration) error` |
| internal/store | `Store.Recover` | `(*Store) Recover(ctx context.Context) (RecoveryReport, error)` |
| internal/store | `BackupInfo` | `type BackupInfo struct{ Path string; CreatedAt time.Time; SHA256 string; IntegrityOK bool }` |
| internal/store | `SQLiteDSN` | `SQLiteDSN(dbPath string) string` (built with `net/url`, never string concatenation) |
| internal/daemon/auth | `HashToken` | `HashToken(token string) string` |
| internal/daemon/auth | `Authenticator.Verify` | `(*Authenticator) Verify(token string) (Credential, error)` |
| internal/daemon/auth | `Credential` | `type Credential struct{ ID, Class string; AllowBuild bool }` |
| internal/daemon/auth | `Principal` | `type Principal struct{ CredentialID, Class string; AllowBuild bool; SessionID string; Internal bool }` |
| internal/daemon/auth | `WithPrincipal` | `WithPrincipal(ctx context.Context, p Principal) context.Context` |
| internal/daemon/auth | `PrincipalFrom` | `PrincipalFrom(ctx context.Context) (Principal, bool)` |
| internal/daemon/auth | `WithInternalPrincipal` | `WithInternalPrincipal(ctx context.Context, reason string) context.Context` |
| internal/daemon/auth | `AuthorizeAdmin` | `AuthorizeAdmin(p Principal) error` |
| internal/daemon/sessions | `SessionManager.Register` | `(*SessionManager) Register(cred Credential, externalID string) (Session, error)` |
| internal/daemon/sessions | `SessionManager.Touch` | `(*SessionManager) Touch(sessionID string) error` |
| internal/daemon/sessions | `SessionManager.Close` | `(*SessionManager) Close(sessionID string) error` |
| internal/daemon/sessions | `SessionManager.ExpireSweep` | `(*SessionManager) ExpireSweep(ctx context.Context) ([]Session, error)` |
| internal/daemon/sessions | `Session` | `type Session struct{ ID, CredentialID, ExternalID, Owner string; LeaseExpiry time.Time }` |
| internal/instance | `NewPorts` | `NewPorts(size int) (*PortManager, error)` (size = total slots including slot 0) |
| internal/instance | `PortManager.AllocateTx` | `(*PortManager) AllocateTx(ctx context.Context, tx *sql.Tx, instanceID string) (Slot, error)` |
| internal/instance | `PortManager.ReleaseTx` | `(*PortManager) ReleaseTx(ctx context.Context, tx *sql.Tx, instanceID string) error` |
| internal/instance | `PortManager.ReassignGlobalTx` | `(*PortManager) ReassignGlobalTx(ctx context.Context, tx *sql.Tx, instanceID string) (Slot, error)` (all three ports) |
| internal/instance | `PortManager.OccupyStart` | `(*PortManager) OccupyStart(ctx context.Context, instanceID string) error` |
| internal/instance | `BindTest` | `BindTest(port int) error` (advisory only) |
| internal/instance | `Slot` | `type Slot struct{ Index, Game, DevMCP, PaperWS int }` |
| internal/instance/winproc | `Launch` | `Launch(opts LaunchOpts) (*Proc, error)` |
| internal/instance/winproc | `LaunchOpts` | `type LaunchOpts struct{ Cmdline string; Env []string; Dir string; Stdin io.Reader; Stdout, Stderr io.Writer }` |
| internal/instance/winproc | `Proc` | `type Proc struct{ PID int; Process windows.Handle; Job windows.Handle; ExePath string; CreatedAt time.Time }` |
| internal/instance/winproc | `Proc.ConsoleWrite` | `(*Proc) ConsoleWrite(line string) error` |
| internal/instance/winproc | `Proc.WaitExit` | `(*Proc) WaitExit(timeout time.Duration) error` |
| internal/instance/winproc | `Proc.KillJob` | `(*Proc) KillJob() error` |
| internal/instance/winproc | `Proc.JobPIDs` | `(*Proc) JobPIDs() ([]uint32, error)` |
| internal/instance/winproc | `Proc.Close` | `(*Proc) Close() error` (closes retained process + job handles) |
| internal/instance | `Supervisor.Start` | `(*Supervisor) Start(ctx context.Context, inst Instance) (*winproc.Proc, error)` |
| internal/instance | `Supervisor.StopGraceful` | `(*Supervisor) StopGraceful(ctx context.Context, p *winproc.Proc, timeout time.Duration) error` |
| internal/instance | `Supervisor.CheckOrphan` | `CheckOrphan(rec OrphanRecord) (OrphanVerdict, error)` |
| internal/instance | `Lifecycle.Create` | `(*Lifecycle) Create(ctx context.Context, req CreateRequest) (Operation, error)` |
| internal/instance | `Lifecycle.Start` | `(*Lifecycle) Start(ctx context.Context, instanceID string) (Operation, error)` |
| internal/instance | `Lifecycle.Stop` | `(*Lifecycle) Stop(ctx context.Context, instanceID string) (Operation, error)` |
| internal/instance | `Lifecycle.Restart` | `(*Lifecycle) Restart(ctx context.Context, instanceID string) (Operation, error)` |
| internal/instance | `Lifecycle.Destroy` | `(*Lifecycle) Destroy(ctx context.Context, instanceID string) (Operation, error)` |
| internal/instance | `Lifecycle.Poll` | `(*Lifecycle) Poll(ctx context.Context, opID string) (Operation, error)` |
| internal/instance | `Lifecycle.ReserveCreateTx` | `(*Lifecycle) ReserveCreateTx(ctx context.Context, tx *sql.Tx, req CreateRequest, p Principal) (Reservation, error)` |
| internal/instance | `Lifecycle.ReleaseReservationTx` | `(*Lifecycle) ReleaseReservationTx(ctx context.Context, tx *sql.Tx, reservationID string) error` (idempotent) |
| internal/instance | `Lifecycle.RecheckStartTx` | `(*Lifecycle) RecheckStartTx(ctx context.Context, tx *sql.Tx, instanceID string) error` |
| internal/instance | `Lifecycle.ResumeDestroy` | `(*Lifecycle) ResumeDestroy(ctx context.Context, instanceID string) (Operation, error)` |
| internal/instance | `Next` | `Next(from State, ev Event) (State, error)` |
| internal/instance | `Instance` | `type Instance struct{ ID string; State State; Category Category; Owner string; CleanupPolicy Policy; TTLHours int; ExpiresAt, LastActivity time.Time; Dir string; HeapMB int; Slot Slot; CredentialID, SessionID string; ProtectedPersistent bool }` |
| internal/instance | `CreateRequest` | `type CreateRequest struct{ Software, Version, Build, Channel string; HeapMB int; Autostart bool; Category Category; CleanupPolicy Policy; TTLHours int; PluginSets, ExplicitPlugins, ExcludePlugins []string; WorldSource WorldSource; CustomJarPath string; Owner, CredentialID, SessionID string; Migration bool }` (Owner/CredentialID/SessionID/Migration are admin/internal-only; an agent supplying them is rejected) |
| internal/instance | `Category` | `type Category string` (`persistent`, `temporary`) |
| internal/instance | `Policy` | `type Policy string` (`immediate`, `timeout`, `preserve-on-failure`, `preserve-manual`) |
| internal/instance | `State` | `type State string` (CREATED, PROVISIONING, STARTING, READY, STOPPING, STOPPED, CLEANUP, CLEANUP_FAILED, FAILED, DELETED) |
| internal/instance | `Readiness.Assess` | `(*Readiness) Assess(ctx context.Context, inst Instance, spawnOffset int64) ([]Outcome, error)` |
| internal/instance | `Outcome` | `type Outcome struct{ Plugin, Category string; OK bool; Evidence string }` |
| internal/instance | `Cleanup.ApplyForSession` | `(*Cleanup) ApplyForSession(ctx context.Context, sess Session) error` |
| internal/instance | `Cleanup.ObservePlayers` | `(*Cleanup) ObservePlayers(ctx context.Context, instanceID string) (int, error)` (error = unknown, never zero) |
| internal/instance | `Sweeper.RunOnce` | `(*Sweeper) RunOnce(ctx context.Context) error` |
| internal/daemon/ops | `Operation` | `type Operation struct{ ID, Kind, InstanceID, State string; TerminalIntent string; Error *OpError }` |
| internal/provision | `FillV3.ListVersions` | `(*FillV3) ListVersions(ctx context.Context) ([]Version, error)` |
| internal/provision | `FillV3.ListBuilds` | `(*FillV3) ListBuilds(ctx context.Context, version string) ([]Build, error)` |
| internal/provision | `FillV3.LatestStable` | `(*FillV3) LatestStable(ctx context.Context, version string) (Build, error)` |
| internal/provision | `FillV3.Download` | `(*FillV3) Download(ctx context.Context, b Build, cacheDir string) (string, error)` |
| internal/provision | `DownloadFile` | `DownloadFile(ctx context.Context, client *http.Client, srcURL, dstPath string, opts DownloadOpts) error` |
| internal/provision | `DownloadOpts` | `type DownloadOpts struct{ MaxBytes int64; AllowedHosts []string; Timeout time.Duration; MaxRetries int }` |
| internal/fsutil | `ExtractZip` | `ExtractZip(dstDir, zipPath string, limits ExtractLimits) error` |
| internal/fsutil | `ExtractLimits` | `type ExtractLimits struct{ MaxEntries int; MaxExpandedBytes int64; MaxEntryBytes int64 }` |
| internal/provision | `JavaMgr.Detect` | `(*JavaMgr) Detect(dir string) ([]Runtime, error)` |
| internal/provision | `JavaMgr.Resolve` | `(*JavaMgr) Resolve(minMajor int) (Runtime, error)` |
| internal/provision | `JavaMgr.InstallAdoptium` | `(*JavaMgr) InstallAdoptium(ctx context.Context, major int) (Runtime, error)` |
| internal/provision | `MaxClassMajor` | `MaxClassMajor(jarPath string) (int, error)` |
| internal/provision | `EffectiveMaxClassMajor` | `EffectiveMaxClassMajor(jarPath string, runtimeMajor int) (int, error)` (multi-release aware) |
| internal/provision | `Compatible` | `Compatible(classMajor, runtimeMajor int) bool` |
| internal/provision | `Catalog.ResolveSet` | `(*Catalog) ResolveSet(mcVersion string, setIDs, include, exclude []string) (ResolvedSet, error)` |
| internal/provision | `Catalog.ValidateSeed` | `(*Catalog) ValidateSeed(ctx context.Context) error` (duplicates/conflicts/missing metadata) |
| internal/baseline | `Baselines.CaptureStopped` | `(*Baselines) CaptureStopped(ctx context.Context, instanceID string, kind Kind) (Baseline, error)` |
| internal/baseline | `Baselines.CaptureExternalStopped` | `(*Baselines) CaptureExternalStopped(root string, profile CaptureProfile) (BaselineID, error)` (migration-only source; never a fake instance id) |
| internal/baseline | `Baselines.RestoreTo` | `(*Baselines) RestoreTo(ctx context.Context, baselineID, instanceID string) error` (stage + verify + swap) |
| internal/baseline | `ArtifactRefs.Add` | `(*ArtifactRefs) Add(tx *sql.Tx, sha256, refType, refID string) error` |
| internal/baseline | `ArtifactRefs.GC` | `(*ArtifactRefs) GC(ctx context.Context) ([]string, error)` (single authority, serialized) |
| internal/baseline | `SanitizeServer` | `SanitizeServer(serverRoot string, worldDirs, pluginDataDirs []string, allowed []Identity, usercache UsercacheReader) (SanitizeReport, error)` |
| internal/baseline | `Identity` | `type Identity struct{ Name, UUID string }` (values come from config, not code) |
| internal/baseline | `UsercacheReader` | `type UsercacheReader interface{ Resolve(name string) (uuid string, err error) }` |
| internal/project | `Projects.Build` | `(*Projects) Build(ctx context.Context, id string) (BuildArtifact, error)` (principal from ctx) |
| internal/project | `Projects.Deploy` | `(*Projects) Deploy(ctx context.Context, instanceID, jarPath string) error` (principal + ownership) |
| internal/project | `BuildArtifact` | `type BuildArtifact struct{ ProjectID, Path, SHA256 string }` |
| internal/daemon/hub | `Hub.Status` | `(*Hub) Status(ctx context.Context) (HubStatus, error)` |
| internal/daemon/hub | `Hub.Ensure` | `(*Hub) Ensure(ctx context.Context) (HubStatus, error)` |
| internal/daemon/hub | `AgentHubTokens.Issue` | `(*AgentHubTokens) Issue(credentialID string) (tokenFile string, err error)` |
| internal/daemon/hub | `AgentHubTokens.Rotate` | `(*AgentHubTokens) Rotate(credentialID string) (tokenFile string, err error)` |
| internal/daemon/hub | `AgentHubTokens.Revoke` | `(*AgentHubTokens) Revoke(credentialID string) error` |
| internal/daemon/eula | `Eula.Status` | `(*Eula) Status() (EulaStatus, error)` |
| internal/daemon/eula | `Eula.Accept` | `(*Eula) Accept(cred Credential) (Acceptance, error)` |
| internal/daemon/migration | `Saga.Run` | `(*Saga) Run(ctx context.Context, opts RunOptions) error` |
| internal/daemon/migration | `Saga.Resume` | `(*Saga) Resume(ctx context.Context) error` |
| internal/daemon/migration | `Saga.Rollback` | `(*Saga) Rollback(ctx context.Context) error` |
| internal/daemon/migration | `Saga.Decide` | `(*Saga) Decide(ctx context.Context, d Decision) error` (persisted forward/rollback choice) |
| internal/daemon/migration | `Migrator.ProvisionGlobal` | `(*Migrator) ProvisionGlobal(ctx context.Context) (Instance, error)` |
| internal/daemon/migration | `Migrator.DeleteOld` | `(*Migrator) DeleteOld(ctx context.Context, confirm bool) error` |
| internal/daemon/migration | `Gates.RunAll` | `(*Gates) RunAll(ctx context.Context) ([]GateResult, error)` |
| internal/daemon/migration | `ChatBridge.Switch` | `(*ChatBridge) Switch(ctx context.Context) error` (sole owner of the switch) |
| internal/daemon/migration | `ChatBridge.Rollback` | `(*ChatBridge) Rollback(ctx context.Context) error` |
| internal/fsutil | `SafeDeleteTree` | `SafeDeleteTree(root, target string) error` |

Daemon API additions required beyond Â§6.1's table: `GET /recovery`, `POST /recovery/confirm` (Â§17 RECOVERED gate); `POST /ws-ticket` (browser-compatible WS auth, C5); `GET /instances/{id}/files`, `GET /instances/{id}/files/content` (read-only Files tab, Â§16.1/B12); `GET /instances/{id}/players` (Players tab source, Â§16.1/B12). Each has exactly one owner in the route matrix.

## Route ownership matrix

Every endpoint in design Â§6.1 plus the four API additions above. Shorthand: `A` = admin credential; `OwnTemp` = agent may act only on a temporary instance it owns; `Any` = any authenticated principal; `None` = unauthenticated but Host-checked (health only). Error codes use Â§6.2's envelope; `U` = UNAUTHORIZED, `FS` = FORBIDDEN_SCOPE, `FO` = FORBIDDEN_OWNER, `NF` = NOT_FOUND, `IS` = INVALID_STATE, `QE` = QUOTA_EXCEEDED, `PU` = PORT_UNAVAILABLE, `PF` = PROVISIONING_FAILED, `EN` = EULA_NOT_ACCEPTED, `BY` = BYTECODE_INCOMPATIBLE, `IP` = INCOMPATIBLE_PLUGIN, `RF` = RESTORE_FAILED, `AM` = AMBIGUOUS_INSTANCE, `RU` = RECOVERY_UNCONFIRMED.

| Route | Task | Source file | Req â†’ Resp | Policy | Sync/Op | Errors | Tests |
|---|---|---|---|---|---|---|---|
| GET /health | P1.7 | api/server.go | â€“ â†’ HealthResp | None | sync | â€“ | T11 |
| GET /system/info | P1.7 | api/system.go | â€“ â†’ SystemInfo | Any | sync | U | api_test |
| POST /ws-ticket | P1.7 | ws/ticket.go | `{scope}` â†’ `{ticket, scope, expires_at}` | Any | sync | U, FS(scope) | IMPL-09/10 |
| WS /events | P1.7 | ws/events.go | `?cursor=N` â†’ event frames | Any (ticket) | stream | U, INVALID_CURSORâ†’resync | IMPL-10 |
| WS /instances/{id}/console/stream | P1.7 | ws/console.go | `?cursor=` â†’ frames | A/OwnTemp (ticket scope) | stream | U, FO, NF | P3.4 UI |
| POST /instances/{id}/console | P1.7 | api/console.go | `{command}` â†’ `{output}` | A/OwnTemp | sync | U, FO, NF, IS | RF3 |
| GET /instances/{id}/logs | P1.7 | api/logs.go | `?cursor=&limit=` â†’ LogChunk | A/OwnTemp | sync | U, FO, NF | RF3 (oversized line) |
| GET /instances/{id}/files | P1.7 | api/files.go | `?path=&limit=` â†’ FileList | A/OwnTemp | sync | U, FO, PATH_ESCAPE | P3.4 UI |
| GET /instances/{id}/files/content | P1.7 | api/files.go | `?path=&max_bytes=` â†’ FileContent | A/OwnTemp | sync | U, FO, TOO_LARGE | P3.4 UI |
| GET /activity | P1.7 | api/activity.go | `?cursor=&limit=` â†’ ActivityPage | A (agent: own rows) | sync | U, FS | H14 |
| GET /settings | P1.7 | api/settings.go | â€“ â†’ Settings (secrets redacted) | A | sync | U, FS | P3.8 |
| PATCH /settings | P1.7 | api/settings.go | SettingsPatch â†’ Settings | A | sync | U, FS, VALIDATION | P3.8 |
| GET /auth/credentials | P1.2 | api/auth.go | â€“ â†’ []CredentialMeta | A | sync | U, FS | H4 |
| POST /auth/agents | P1.2 | api/auth.go | `{name, allow_build}` â†’ CredentialMinted | A | sync | U, FS, CONFLICT | H4 |
| DELETE /auth/credentials/{id} | P1.2 | api/auth.go | â€“ â†’ 204 | A | sync | U, FS, NF | IMPL-08 |
| POST /auth/credentials/{id}/rotate | P1.2 | api/auth.go | â€“ â†’ CredentialMinted | A | sync | U, FS, NF | H4 |
| GET /sessions | P1.2 | api/sessions.go | â€“ â†’ []Session | A (agent: own) | sync | U, FS | R4 |
| POST /sessions | P1.2 | api/sessions.go | `{external_id}` â†’ Session | Agent (own credential) | sync | U, FS | P4.1 |
| POST /sessions/{id}/close | P1.2 | api/sessions.go | â€“ â†’ 204 | Owner/A | sync | U, FO, NF | P4.1 |
| GET /instances | P1.5 | api/instances.go | `?filter=` â†’ []Instance | A/OwnTemp | sync | U, FS | C3 |
| POST /instances | P1.5 | api/instances.go | CreateRequest â†’ 202 Operation | A/OwnTemp (constrained) | op | U, FS, QE, EN, IS | IMPL-05/06 |
| GET /instances/{id} | P1.5 | api/instances.go | â€“ â†’ Instance | Owner/A | sync | U, FO (blended with NF) | IMPL-07 |
| DELETE /instances/{id} | P1.5 | api/instances.go | â€“ â†’ 202 Operation | Owner(temp)/A | op | U, FO, IS | IMPL-14 |
| POST /instances/{id}/start | P1.5 | api/lifecycle.go | â€“ â†’ 202 Operation | A/OwnTemp | op | U, FO, PU, QE, RU | C4, T13 |
| POST /instances/{id}/stop | P1.5 | api/lifecycle.go | â€“ â†’ 202 Operation | A/OwnTemp | op | U, FO, IS | T13 |
| POST /instances/{id}/restart | P1.5 | api/lifecycle.go | â€“ â†’ 202 Operation | A/OwnTemp | op | U, FO, IS | IMPL-15 |
| GET /operations/{id} | P1.5 | api/operations.go | â€“ â†’ Operation | Owner/A | sync | U, FO | IMPL-07 |
| POST /operations/{id}/wait | P1.5 | api/operations.go | `{timeout_ms}` â†’ Operation | Owner/A | sync (bounded) | U, FO, TIMEOUT | P4.1 |
| GET /instances/{id}/plugins | P2.5 | api/plugins.go | â€“ â†’ PluginState | A/OwnTemp | sync | U, FO | H13 |
| GET /instances/{id}/players | P2.5 | api/players.go | â€“ â†’ Players | A/OwnTemp | sync | U, FO, IS | H13 |
| POST /instances/{id}/snapshot | P5.1 | api/snapshots.go | `{kind}` â†’ 202 Operation | A/OwnTemp | op | U, FO, IS | T12 |
| POST /instances/{id}/reset | P5.4 | api/snapshots.go | `{mode, clear_plugin_data, confirm_paths}` â†’ 202 Operation | A/OwnTemp | op | U, FO, IS, PATH_ESCAPE | IMPL-23 |
| GET /provisioning/providers | P2.5 | api/provisioning.go | â€“ â†’ []Provider | Any | sync | U | P3.5 |
| GET /provisioning/{provider}/versions | P2.5 | api/provisioning.go | â€“ â†’ []Version | Any | sync | U, PF | RF5 |
| GET /provisioning/{provider}/versions/{v}/builds | P2.5 | api/provisioning.go | `?channel=` â†’ []Build | Any | sync | U, PF | A10 |
| GET /java | P2.2 | api/java.go | â€“ â†’ []Runtime | Any | sync | U | P3.8 |
| POST /java/install | P2.2 | api/java.go | `{major}` â†’ 202 Operation | A | op | U, FS, JAVA_MISSING | H23 |
| GET /baselines | P5.1 | api/baselines.go | `?instance=` â†’ []Baseline | A/OwnTemp | sync | U, FO | IMPL-07 |
| POST /baselines | P5.1 | api/baselines.go | `{instance_id, kind}` â†’ 202 Operation | A/OwnTemp | op | U, FO, IS | T12 |
| GET /baselines/{id} | P5.1 | api/baselines.go | â€“ â†’ Baseline | Owner/A | sync | U, FO, NF | IMPL-07 |
| POST /baselines/{id}/restore | P5.2 | api/baselines.go | `{instance_id}` â†’ 202 Operation | A/OwnTemp | op | U, FO, RF | T16, IMPL-21 |
| GET /projects | P5.5 | api/projects.go | â€“ â†’ []Project | Any (build flag shown) | sync | U | P3.7 |
| POST /projects/{id}/build | P5.5 | api/projects.go | â€“ â†’ 202 Operation | A/agent with allow_build | op | U, FS, BUILD_FAILED, AMBIGUOUS | T10, IMPL-24 |
| POST /instances/{id}/deploy | P5.5 | api/projects.go | `{jar_path}` â†’ 202 Operation | A/OwnTemp | op | U, FO, BY, IS | T5, IMPL-25 |
| GET /hub | P4.3 | api/hub.go | â€“ â†’ HubStatus | Any | sync | U | P4.3 |
| POST /hub/ensure | P4.3 | api/hub.go | â€“ â†’ HubStatus | A | sync | U, FS | IMPL-26 |
| GET /eula | P2.4 | api/eula.go | â€“ â†’ EulaStatus | Any | sync | U | T3 |
| POST /eula/accept | P2.4 | api/eula.go | â€“ â†’ Acceptance | A | sync | U, FS | T3 |
| GET /recovery | P1.8 | api/recovery.go | â€“ â†’ RecoveryReport | A | sync | U, FS | IMPL-11/12/13 |
| POST /recovery/confirm | P1.8 | api/recovery.go | `{report_id}` â†’ RecoveryReport | A | sync | U, FS, RU (blockers) | IMPL-13 |

No endpoint exists only because a consumer assumes it: each row above names the implementing task and its test; P3 screens consume only matrix rows.

## Service authorization matrix

Every service method receives identity from `PrincipalFrom(ctx)` (never a body field). "Missing principal â†’ `FORBIDDEN`" applies to every row. "Agent" means a non-internal principal of class `agent`.

| Service method | Principal source | Admin | Agent (own temp) | Agent (other/invalid) | Notes |
|---|---|---|---|---|---|
| Lifecycle.Create | ctx | any category, any owner it sets explicitly | forced `temporary`, owner = own `agent:<cred>:<session>`, no `Migration` | rejected | IMPL-05/06 |
| Lifecycle.Start/Stop/Restart | ctx + owner check | all | own temp only | `FORBIDDEN_OWNER` (same shape as NF) | persistent stop/delete denied to agents (Â§10.3) |
| Lifecycle.Destroy | ctx + owner check | all | own temp only | rejected | durable destroy intent |
| Projects.Build | ctx | allowed | only `AllowBuild=true` | `FORBIDDEN_SCOPE` | no `BuildAs` escape hatch |
| Projects.Deploy | ctx + instance owner | all | own temp, registered build output only | rejected | H20 |
| Baselines.CaptureStopped/List/Get | ctx + instance owner | all | own temp only | rejected | IMPL-07 |
| Baselines.RestoreTo | ctx + target owner | all | own temp target, own-temp source | rejected | T16 |
| Snapshot / Reset | ctx + owner | all | own temp | rejected | reset preflight |
| Console / Logs / Files / Players | ctx + owner | all | own temp | rejected | audit on console exec |
| Credential mint/revoke/rotate | ctx | allowed | denied | denied | IMPL-08 |
| Session register/close | ctx | all | own credential only | rejected | R4 |
| Java install | ctx | allowed | denied (create-time install is internal) | denied | R12 |
| Hub.Ensure | ctx | allowed | denied (`hub_status` readable) | denied | R12 |
| EULA.Accept | ctx | allowed | denied | denied | R6 |
| Migration Saga/DeleteOld | internal migration principal only (CLI admin triggers the internal principal with `--confirm`) | via CLI | denied | denied | A3 confirm semantics |
| Recovery.Confirm | ctx | allowed | denied | denied | admin gate |
| Settings.Patch | ctx | allowed | denied | denied | config `Patch` |

## Persistent and temporary instance model

Concepts live in the DB and Go type, not only in config or UI (Â§7.3 deliverable).

| Column/field | Type | Meaning |
|---|---|---|
| `instances.category` | `persistent` \| `temporary` | Persistent = admin-managed, never auto-deleted; temporary = session/TTL-governed |
| `instances.owner` | `user` \| `agent:<credential>:<session-internal-id>` | From the authenticated principal, never the body |
| `instances.credential_id` / `session_id` | FK | Creator attribution for agents; NULL for user-owned |
| `instances.cleanup_policy` | `immediate` \| `timeout` \| `preserve-on-failure` \| `preserve-manual` | Enforced by the sweeper; persistent rows carry no automatic policy |
| `instances.ttl_hours` / `expires_at` | int / timestamp | TTL for temporary instances; expiry triggers policy |
| `instances.last_activity_at` | timestamp | Reset only by console exec or player presence (never log reads or lease activity) |
| `instances.cleanup_requested_at` / `terminal_intent` | timestamp / `none`\|`destroy` | Durable destroy-after-stop intent |
| `instances.protected_persistent` | bool | Blocks every automatic cleanup path |
| `instances.slot` + `ports(slot, game, devmcp, paperws)` | ints, all UNIQUE | Slot and port ownership |
| `reservations(id, instance_id, operation_id, heap_mb, non_heap_mb, disk_estimate_bytes, slot, state, released_at)` | rows | Atomic create reservation; counted by later creates until released |
| `operations.desired_terminal_action` | `none`\|`destroy` | Restart-safe destroy intent |
| `artifact_refs(sha256, ref_type, ref_id)` | rows | Single authority for artifact references |
| `migration(step, status, decision, journal, old_stopped_at, delete_committed_at)` | row | Cutover saga state |

## Acceptance test registry

One stable registry; an ID is never reused for another scenario. Design v3 Â§24 defines T1â€“T23 as canonical; IMPL-01..30 are the guide's new IDs; RF1â€“RF5 are the plan's review-focus tests. Oldâ†’new mapping for the previous plan's labels: T13â€“T23 are identity-mapped to design v3 (the earlier draft's T13â€“T23 proposal was superseded by v3); no plan-local T label remains that is not a v3 T. T24 is the revision-4 design reconciliation test.

| ID | Scenario | Owning task | Expected result |
|---|---|---|---|
| T1 | Provision a Paper instance and inspect its dir | P2.5 | cwd = `instances\<id>\server\`; jar/properties/eula/plugins/world/logs inside `server\`; `instance.json` at instance root |
| T2 | Migration dry run with old server holding 25566 | P6.4 | Migration slot used; gates pass on it; after slot-0 reassignment new global serves 25566, old slot free; no deletion before final smoke |
| T3 | Create with no EULA acceptance | P2.4 | `EULA_NOT_ACCEPTED`; agent accept = `FORBIDDEN_SCOPE`; after admin accept `eula.txt` is true |
| T4 | Let an agent session expire | P1.6 | immediate-policy temp destroyed (deferred while players online, T14); preserve-on-failure kept FAILED; authenticated activity renews lease |
| T5 | Deploy Java-25-bytecode jar to a Java-21 runtime | P5.5 | `BYTECODE_INCOMPATIBLE`; accepted after selecting Java 25 |
| T6 | Create where Craftwire is UNVERIFIED | P2.3 | Excluded from default set; explicit include allowed with recorded warning; explicit INCOMPATIBLE errors |
| T7 | `daemon stop`, simulated crash + restart | P1.8 | Graceful stop console-stops servers; dead READY becomes FAILED `daemon_restarted` |
| T8 | Prune the jar cache | P5.2 | Referenced sha256 (baseline/instance/`.bak`) survives; unreferenced entry deleted |
| T9 | `world-reset` with escaping `level-name` | P5.4 | Refused before any delete; a normal run deletes resolved world+dims+logs, keeps plugins/config/properties/ops |
| T10 | Build as agent without/with `allow_build` | P5.5 | `FORBIDDEN_SCOPE` without; build runs with the flag; no persistent stop/Java install/EULA accept; hub status allowed, ensure denied |
| T11 | Start a second daemon | P1.7 | "Already running", pointing at `GET /health` |
| T12 | Capture a baseline with plugin data present | P5.1 | Labeled PARTIALLY_SANITIZED with `unsanitized_categories` listed |
| T13 | Stop an immediate-policy temp instance, inspect, start again | P1.6 | Files remain after stop; start succeeds; stop never deletes |
| T14 | Session expires while a player is online | P1.6 | Destroy deferred; fires after the player leaves and the re-check sees 0 |
| T15 | Corrupt `db.sqlite`, restart daemon | P1.8 | Latest backup passing integrity restored; sessions invalidated; `RECOVERED` blocks start until admin confirms |
| T16 | Purge cache concurrently with restore of a referenced baseline | P5.2 | Restore-first-wins (artifact survives, restore succeeds) or clean `RESTORE_FAILED` listing the sha; never a partial instance |
| T17 | Agent Craftwire token tries stop global / stop another agent's / deploy | P4.4 | All three denied by real Craftwire 0.11.2 |
| T18 | Fail a migration step before the commit point (stop old) | P6.4 | Migration aborted, slot freed, old server still running and untouched |
| T19 | `daemon stop` with a process tree that has a child | P1.4 | Diagnostics show `QueryInformationJobObject` pid list empty after `TerminateJobObject`; no java processes remain |
| T20 | Fabricated orphan record: PID exists, creation time differs | P1.4 | Not adopted, not killed; ORPHANED only when PID+exe+creation time+cmdline match |
| T21 | `world-reset` with junction inside `world\` pointing outside | P5.4 | Reset succeeds; junction removed; target intact |
| T22 | Previous run's log already has `Done (`; start a slow instance | P2.5 | Not READY on the stale line; READY only after a new `Done (` past the spawn offset |
| T23 | Mint agent credential, dump `db.sqlite` | P1.2 | Token absent from every DB surface (hash+metadata only); token file still authenticates |
| T24 | Agent temp instance with default policy idles out; another expires while a player is online; a third has an unreadable player count | P1.6 | Timeout policy applies at TTL/idle; the player-online one defers until `left the game` + `list` = 0; unknown count defers, never deletes |
| IMPL-01 | Launch a process suspended that immediately spawns a child | P0.5 | Parent and child in the Job Object before user code executes |
| IMPL-02 | Daemon shutdown during a Gradle build | P5.5 | Build process tree terminated; no descendant survives |
| IMPL-03 | Two simultaneous creates each fit alone but exceed total RAM together | P1.5 | One reservation fails; configured global RAM limit never exceeded |
| IMPL-04 | Two simultaneous creates compete for final disk/slot | P1.5 | At most one reservation; no leaked slot/resource |
| IMPL-05 | Agent invokes the service layer directly with persistent category | P1.5 | Rejected even when bypassing HTTP/MCP |
| IMPL-06 | Agent sets `Migration=true` or another owner/session | P1.5 | Rejected by daemon service authorization |
| IMPL-07 | Agent polls another owner's operation or reads another owner's baseline | P1.5 (baseline half re-checked P5.1) | Denied without leaking object existence or metadata |
| IMPL-08 | Revoke an agent credential with a live MCP session; explicit close vs lease expiry | P1.6 (MCP half P4.1) | Subsequent calls fail; session closes; expiry cleanup runs exactly once per temp instance |
| IMPL-09 | Browser WebSocket connects from the Wails UI | P3.1 | Auth succeeds without a long-lived bearer token in the URL |
| IMPL-10 | WS disconnects and reconnects after missed events | P1.7 | Cursor replay or full-state resync returns authoritative state |
| IMPL-11 | Backup timer runs, then DB is corrupted | P1.8 | Verified backup restores; RECOVERED gate blocks start |
| IMPL-12 | Existing DB is missing and no valid backup exists | P1.8 | Recovery mode reported; no silent empty first-run DB |
| IMPL-13 | Recovered instance port is occupied | P1.8 | Instance cannot start; exact conflict in the recovery report |
| IMPL-14 | Destroy a READY instance and crash during STOPPING | P1.5 | Durable destroy intent resumes to cleanup or a reported failure |
| IMPL-15 | Restart an immediate-cleanup temp instance | P1.5 | Stops and restarts without session cleanup in between |
| IMPL-16 | Session expires under timeout / preserve-manual / preserve-on-failure | P1.6 | Each policy produces the exact documented outcome |
| IMPL-17 | Multi-release jar: Java 21 base, Java 25 versioned class | P2.3 | Java 21 remains eligible when its effective class set is compatible |
| IMPL-18 | Catalog entry checksum changes | P2.3 | Old VERIFIED state invalidated; untrusted content never installed |
| IMPL-19 | Required plugin enables then disables during startup | P2.5 | Readiness fails or stays non-READY |
| IMPL-20 | Snapshot includes plugin user data | P5.1 | Manifest lists every unsanitized plugin-data category |
| IMPL-21 | GC races with restore before/after reference commit | P5.2 | Referenced artifact survives; target complete or unchanged |
| IMPL-22 | Disk fills during snapshot/restore/deploy staging | P5.2 | Existing baseline/target intact; partial staging cleaned or reported |
| IMPL-23 | World reset with multiple candidate dirs and one escaping path | P5.4 | Entire preflight fails before any path is deleted |
| IMPL-24 | Build output matches stale and newly produced jars | P5.5 | Exactly one current artifact selected, else the build fails as ambiguous |
| IMPL-25 | First deployment fails plugin enable with no prior `.bak` | P5.5 | New jar removed; instance returns to a defined state |
| IMPL-26 | Hub `Ensure` called concurrently while another process races to bind | P4.3 | Exactly one mctest hub starts; the foreign listener is never killed |
| IMPL-27 | Real Craftwire agent token attempts lifecycle/deploy against global | P4.4 | Actual Craftwire 0.11.2 denies the call |
| IMPL-28 | Migration fails after old stop, after snapshot, after slot reassignment, after new start | P6.4 | Every point has deterministic, tested resume/rollback before deletion |
| IMPL-29 | Chat-bridge new process fails verification | P6.5 | Old bridge restored; both never running simultaneously |
| IMPL-30 | Wails fallback condition triggered | P3.9 | Supported browser UI performs the documented MVP admin operations |
| RF1 | Corrupt/partial on-disk state | P1.8 | Recovery paths behave (see Review Focus) |
| RF2 | Concurrent agents racing | P1.5 | No double reservation, no partial restore (see Review Focus) |
| RF3 | Hostile/weird inputs | P2.3 | Malformed jars/log lines/paths rejected safely |
| RF4 | Processes that refuse to die | P0.5 | Job tree is empty after stop; no survivor |
| RF5 | External world changes mid-flight | P1.3 | Port/hub/Fill races produce clean errors |

---

## Phase P0 â€” Proofs and audit

Exit: proofs pass, legacy audit reviewed, Wails go/no-go recorded, Windows launch proof passed, toolchain pinned.

### Task 1: P0.1 Repo init + toolchain pins

**Spec:** Â§5, Â§17, Â§20; B25. **Sanctioned VERIFY-AT-P0:** exact Go toolchain version.

**Files**
- Create: `go.mod`, `.gitignore`, `README.md` (minimal repository README; P6.7 expands it), `internal/buildinfo/buildinfo.go`
- Test: `internal/buildinfo/pins_test.go`

**Interfaces**
- Produces: `buildinfo.Version string`, `buildinfo.Commit string`, `buildinfo.PinnedToolchain string` (e.g. `go1.26.1`, set from the P0 probe).
- Pins go.mod: `github.com/modelcontextprotocol/go-sdk v1.9.1`, Wails `v3.1.0`, exact `go`/`toolchain` directives.

**Steps**
- [ ] Init: `git init`; `go mod init mctest`; `.gitignore` covers `.mctest-data/`, `app/frontend/node_modules/`, `app/frontend/dist/`, `app/build/` and must NOT ignore `app/frontend/package-lock.json`.
- [ ] Probe the toolchain (VERIFY-AT-P0): `go version`; confirm the latest stable Go on go.dev/dl is â‰¥ 1.26; record the exact full version in `README.md` and `buildinfo.PinnedToolchain`.
- [ ] Failing test `internal/buildinfo/pins_test.go` (asserts the exact directive, not a `go1.` prefix):
  ```go
  func TestGoModPins(t *testing.T) {
      b, err := os.ReadFile("../../go.mod")
      if err != nil { t.Fatal(err) }
      mod := string(b)
      for _, want := range []string{
          "github.com/modelcontextprotocol/go-sdk v1.9.1",
          "v3.1.0", // Wails; exact pin, never @latest
      } {
          if !strings.Contains(mod, want) { t.Errorf("go.mod missing pin %q", want) }
      }
      exact := `(?m)^toolchain ` + regexp.QuoteMeta(buildinfo.PinnedToolchain) + `$`
      if !regexp.MustCompile(exact).MatchString(mod) {
          t.Errorf("go.mod must pin exactly %q", "toolchain "+buildinfo.PinnedToolchain)
      }
  }
  ```
- [ ] Run, expect fail: `go test ./internal/buildinfo -run TestGoModPins`
- [ ] Implement: `buildinfo.go` with `Version = "dev"`, `Commit = "none"`, `PinnedToolchain` from the probe; `go get` the exact pins; `go mod edit -toolchain=go<probed>`.
- [ ] Run, expect pass: `go test ./internal/buildinfo -run TestGoModPins`
- [ ] Commit: `chore: init Go module with exact toolchain and dependency pins`

### Task 2: P0.2 Legacy audit against Â§19

**Spec:** Â§19, Â§20 P0, B25. Prior survey numbers are re-verified here (11.5 GB / 12 jars).

**Files**
- Create: `docs/legacy-audit.md`, `tools/check-legacy-audit.ps1`
- Read: `C:\Tools\global-test-server-26.3\TestServer.ps1` and the launcher family

**Interfaces**
- Produces: audit document consumed by P1 task scoping and P6, **including an explicit migration edit checklist** (one row per old-path reference class) consumed by P6.1/P6.7.

**Steps**
- [ ] Write the repeatable check `tools/check-legacy-audit.ps1` first: every Â§19 row has a section, AND the document contains a `## Migration edit checklist` section naming at least: scheduled tasks, `restart-opencode.ps1`, OpenCode MCP configs, `GLOBAL_TEST_SERVER.md`, `AGENTS.md`, other launchers (`start-*.cmd`, `TestServerWorktree.ps1`, chat-bridge), historical docs.
  ```powershell
  $rows = 'setup','deploy','restart','snapshot','stop','cleanlogs','cleanbaselines','cleanpluginbackups',
          'oshi','start-server.cmd','TestServerWorktree.ps1','restart-opencode.ps1','qcart-chat-bridge',
          'Migration edit checklist','scheduled tasks','OpenCode MCP','GLOBAL_TEST_SERVER.md','AGENTS.md'
  foreach ($r in $rows) { if (-not (Select-String -Quiet -Path docs/legacy-audit.md -Pattern $r)) { throw "missing: $r" } }
  ```
- [ ] Run, expect fail: `powershell -File tools/check-legacy-audit.ps1` (doc missing).
- [ ] Inventory `TestServer.ps1`: one section per Â§19 row with function name + line reference; re-measure the old folder (`Get-ChildItem C:\Tools\global-test-server-26.3 -Recurse | Measure-Object Length -Sum`; jar count in `plugins\`) against 11.5 GB / 12 jars.
- [ ] Write `docs/legacy-audit.md` (verdict + new home per row; any row without a Â§19 verdict flagged for the approver; migration edit checklist filled from the audit).
- [ ] Run, expect pass: `powershell -File tools/check-legacy-audit.ps1`
- [ ] Commit: `docs: add legacy server audit and migration edit checklist`

### Task 3: P0.3 Fill v3 live proof

**Spec:** Â§9.1, Â§20 P0; B25. **Sanctioned VERIFY-AT-P0:** Fill v3 shapes/channels on both hosts, `/builds/latest` channel behaviour, Wails/MCP pin availability.

**Files**
- Create: `docs/probes/fillv3/main_test.go` (`//go:build probe`), `docs/probes/fillv3/RESULTS.md`

**Interfaces**
- Produces: recorded API shapes (version/build JSON) reused by P2.1's httptest fixtures; `RESULTS.md` consumed by P2.1/P6.
- Consumes: none from code (standalone probe).

**Steps**
- [ ] Write the probe as a real Go test with real assertions:
  ```go
  //go:build probe

  func TestFillV3Proof(t *testing.T) {
      paper := latestStable(t, "https://fill.papermc.io/v3", "paper", "26.3", ua)
      got := downloadAndVerify(t, paper, ua) // asserts sha256 AND size
      if !strings.HasSuffix(got, paper.SHA256+".jar") { t.Fatalf("cache name %s", got) }
      leaf := latestStable(t, "https://dl.leafmc.one/v3", "leaf", "1.21.11", ua)
      downloadAndVerify(t, leaf, ua)
      // channel probe: record, never assert equality
      t.Logf("latest?channel=STABLE -> %s", probeLatestChannel(t, "https://fill.papermc.io/v3", "paper"))
      // version gaps: ids returned as-is, never synthesised
      t.Logf("paper 26.3 builds: %v", buildIDs(t, "https://fill.papermc.io/v3", "paper", "26.3"))
  }
  ```
- [ ] Run, expect fail: `go test -tags=probe -v ./docs/probes/fillv3` (helpers missing).
- [ ] Implement helpers: GET with non-generic UA, parse `downloads."server:default"`, sha256+size verify, cache-style filename.
- [ ] Run, expect pass: `go test -tags=probe -v ./docs/probes/fillv3` (network required; a documented 404 for a version that does not exist is recorded, not treated as a failure).
- [ ] Record `RESULTS.md` per probe: **PASS**, **documented 404**, or **NOT RUN** (with reason). A 404 is not evidence that the provider works for an available version. Include: Paper 26.3 STABLE build + sha, Leaf 1.21.11/26.3 channels, `/builds/latest` channel behaviour, build-id gaps, `go list -m -versions github.com/modelcontextprotocol/go-sdk` contains v1.9.1, Wails v3.1.0 available.
- [ ] Commit: `chore(provision): prove Fill v3 downloads and channel behaviour`

### Task 4: P0.4 Wails v3 spike

**Spec:** Â§5, Â§20 P0, Â§22; B24. Go/no-go recorded; fallback decision point.

**Files**
- Create: `docs/probes/wails-spike/` (throwaway Wails v3 app), `docs/probes/wails-spike/NOTES.md`

**Interfaces**
- Produces: go/no-go note + confirmed `wails3` CLI/build command used by P3.1.

**Steps**
- [ ] Scaffold `wails3 init -n wails-spike -t react-ts` (VERIFY-AT-P0: v3 CLI name/flags) in `docs/probes/wails-spike/`.
- [ ] Add: tray icon with Show/Quit menu, single-instance lock, one Go binding `Greet(name string) string` rendered by React.
- [ ] Focused behavior tests (not "build must fail"): unit-test the single-instance helper (second launch returns a focus request for the first window) and the tray menu model (Quit closes the UI only); the scaffold must build before and after.
- [ ] Build and launch: `wails3 build`, run the exe on Win11.
- [ ] Manual checklist recorded in `NOTES.md`: tray appears; second launch focuses the first window; binding round-trip shows in the React view; close minimises to tray; tray Quit closes UI only; WebView2-missing behavior (NSIS bootstrapper fallback).
- [ ] Go/no-go recorded in `NOTES.md`: if marginal â†’ proceed with Wails v3 AND P3.9 (browser UI fallback) becomes an executed deliverable (B24), not a note.
- [ ] Commit: `chore(app): record Wails v3.1.0 spike results`

### Task 5: P0.5 Windows suspended-launch proof (real Windows test)

**Spec:** Â§8, R8/R23; C1; **owns:** IMPL-01; **Review Focus:** RF4.

**Files**
- Create: `docs/probes/winlaunch/main.go` (`//go:build windows`), `docs/probes/winlaunch/main_test.go`, `docs/probes/winlaunch/helper/` (a child program that spawns a descendant immediately), `docs/probes/winlaunch/RESULTS.md`

**Interfaces**
- Produces: the proven sequence and helper code reused by P1.4's `winproc.Launch`; documented in `RESULTS.md`.
- `// pseudocode` of the sequence proof (the real code uses `x/sys/windows`):
  ```go
  // si := windows.StartupInfoEx{ /* PROC_THREAD_ATTRIBUTE_HANDLE_LIST: stdin, stdout, stderr only */ }
  // pi := windows.ProcessInformation{}
  // windows.CreateProcess(nil, cmdline, nil, nil, true, windows.CREATE_SUSPENDED|windows.CREATE_UNICODE_ENVIRONMENT, env, dir, &si.StartupInfo, &pi)
  // job := windows.CreateJobObject(nil, nil)
  // windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation, ... KILL_ON_JOB_CLOSE, no BREAKAWAY_OK ...)
  // windows.AssignProcessToJobObject(job, pi.Process)
  // windows.ResumeThread(pi.Thread)
  // windows.CloseHandle(pi.Thread) // process + job handles retained
  ```

**Steps**
- [ ] Build the helper child: on startup it spawns a descendant (which blocks), then writes a `user-code-ran` marker, then blocks.
- [ ] Failing test `TestSuspendedAssignResume`: launching via `exec.Cmd` + `CREATE_SUSPENDED` cannot resume the initial thread (no thread handle) - record this as the documented reason for the abstraction (a compile/assert note, not a flaky timing test).
- [ ] Write `TestImmediateDescendantInJobBeforeResume` (IMPL-01): launch the helper SUSPENDED with `CreateProcessW` (STARTUPINFOEX explicit handle list), create the job, assign, resume, close the thread handle; after `Start` returns: marker exists AND `QueryInformationJobObject` lists both parent and descendant. A post-start assignment cannot produce both pids.
- [ ] Write `TestTreeKill`: `TerminateJobObject` then assert neither pid exists (`WaitForSingleObject` on the process handle + `OpenProcess` checks).
- [ ] Write `TestStdioInheritance`: helper reads a line from stdin and echoes to stdout/stderr; assert round trip; assert the helper cannot inherit unrelated parent handles (handle list is explicit).
- [ ] Run, expect pass: `go test -v ./docs/probes/winlaunch` (record the exact command in RESULTS.md).
- [ ] Record `RESULTS.md`: sequence, pids observed, kill evidence, stdio evidence.
- [ ] Commit: `chore(probe): prove suspended CreateProcessW launch into a Job Object`

---

## Phase P1 â€” Core daemon + CLI

Exit: a custom-JAR instance can be created and driven from the CLI (T1/T22-adjacent); principal, reservation, supervision, recovery and safety-delete foundations are tested.

### Task 6: P1.1 Config + store skeleton (WAL, migrations, real backup timer)

**Spec:** Â§17, R10/R20; B23; C6/H3.

**Files**
- Create: `internal/config/config.go`, `internal/store/store.go`, `internal/store/migrate.go`, `internal/store/backup.go`, `internal/store/migrations/0001_init.sql`
- Test: `internal/config/config_test.go`, `internal/store/store_test.go`, `internal/store/backup_test.go`

**Interfaces**
- Produces: `Load`, `Default`, `Save`, `Patch`, `Open`, `Store.Close`, `Store.IntegrityCheck`, `Store.Backup`, `Store.Restore`, `Store.StartBackupTimer`, `Store.Recover`, `BackupInfo`, `SQLiteDSN`
- Consumes: nothing.

**Steps**
- [ ] Failing test `TestDSNEscapesWindowsPaths`: open a DB at a path containing a space, `#` and `?`; `Open` must succeed and `SQLiteDSN` must be URI-escaped (built from `net/url`, never `"file:"+path+"?..."` concatenation).
  ```go
  func TestDSNEscapesWindowsPaths(t *testing.T) {
      db := filepath.Join(t.TempDir(), "data root #1", "db ?x.sqlite")
      os.MkdirAll(filepath.Dir(db), 0o755)
      s, err := Open(db)
      if err != nil { t.Fatalf("Open: %v", err) }
      defer s.Close()
      dsn := SQLiteDSN(db)
      if strings.Contains(dsn, "#1") || strings.Contains(dsn, "?x") { t.Fatalf("unescaped DSN %q", dsn) }
      if !strings.HasPrefix(dsn, "file:") || !strings.Contains(dsn, "_pragma=journal_mode(WAL)") { t.Fatalf("dsn %q", dsn) }
  }
  ```
- [ ] Failing test `TestWALAndMigrations`: `PRAGMA journal_mode` = `wal`; `schema_migrations` max version = 1.
- [ ] Implement `Open` with `SQLiteDSN` (`file:` URI + `_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)`), embedded migrations in a transaction; `Close` closes the pool.
- [ ] Failing test `TestBackupVerifiesAndRetains`: 12 backups into a temp dir â†’ each `BackupInfo` has `IntegrityOK`, a SHA-256 and a timestamp; retention keeps exactly `db_backup_retention` (10) newest; no `.tmp` leftovers; a read-only destination leaves no partial file.
- [ ] Implement `Backup`: `VACUUM INTO` a unique `.tmp` name `db-<UTC yyyymmddThhmmss>-<6hex>.sqlite`, run `PRAGMA integrity_check` on the copy, write a `.sha256` sidecar, then atomic rename into `destDir` (outside the DB files being replaced); prune oldest beyond retention.
- [ ] Failing test `TestBackupTimerFires`: inject a backup hook, `StartBackupTimer(ctx, 20ms)`, observe â‰¥ 2 firings, cancel stops further firings. The timer is real functionality, not a stub.
- [ ] Failing test `TestRestoreDropsSidecarsAndReopens`: corrupt `db.sqlite`, leave a stale `-wal`/`-shm` pair, restore a verified backup â†’ sidecars removed, reopen, `IntegrityCheck` passes before any query is served; `Restore` errors unless the store is closed (quiesce contract documented on the method).
- [ ] Failing test `TestMissingExistingDBRequiresRecovery` (IMPL-12 unit half): first `Open` creates the DB and a `db.initialized` marker; delete `db.sqlite` with the marker present â†’ the next `Open` returns a needs-recovery error instead of silently creating an empty DB.
- [ ] Implement `Recover` priority: verified backup first, mirror salvage second (full behavior tested in P1.8).
- [ ] Config: `Load` parses TOML (`github.com/BurntSushi/toml`, pinned at P1) with Â§17 defaults, unknown keys rejected; `TestConfigDefaults` asserts `DaemonPort == 24817`, `MaxConcurrentInstances == 3`, `DiskBudgetGB == 20`.
- [ ] Failing test `TestPatchIsAtomicUnderConcurrentWriters`: two goroutines each `Patch` `MaxConcurrentInstances += 1` â†’ final value 5, file always parseable. Implement `Save` (validate â†’ write temp â†’ fsync â†’ rename) and `Patch` (file lock via `LockFileEx` on a lock file â†’ read â†’ mutate â†’ validate â†’ atomic write â†’ unlock).
- [ ] Run, expect pass: `go test ./internal/store ./internal/config`
- [ ] Commit: `feat(store): add config patching and WAL SQLite store with verified backups`

### Task 7: P1.2 Credentials, sessions, Principal contract and auth middleware

**Spec:** Â§7, R4, R24; A5/A6/A7; C3/H4; **owns:** T23; supports IMPL-08 (credential half).

**Files**
- Create: `internal/daemon/auth/auth.go`, `internal/daemon/auth/principal.go`, `internal/daemon/auth/middleware.go`, `internal/daemon/sessions/sessions.go`, `internal/daemon/api/auth.go`, `internal/daemon/api/sessions.go`
- Create: `internal/store/migrations/0002_auth_sessions.sql`
- Test: `internal/daemon/auth/auth_test.go`, `internal/daemon/auth/principal_test.go`, `internal/daemon/auth/middleware_test.go`, `internal/daemon/sessions/sessions_test.go`

**Interfaces**
- Produces: `HashToken`, `(*Authenticator) Verify`, `Credential`, `Principal`, `WithPrincipal`, `PrincipalFrom`, `WithInternalPrincipal`, `AuthorizeAdmin`, `(*SessionManager) Register/Touch/Close/ExpireSweep`, `Session`
- Consumes: `Open`, `Load`.

**Steps**
- [ ] Failing test (T23, H4) `TestAgentTokenHashedAtRest`:
  ```go
  func TestAgentTokenHashedAtRest(t *testing.T) {
      d := newTestDaemon(t)
      tok := d.MintAgent(t, "opencode", false) // writes credentials\agents\opencode.token
      var stored string
      // query through SQLite so WAL-resident rows are visible
      if err := d.DB().QueryRow(`SELECT token_sha256 FROM credentials WHERE class='agent'`).Scan(&stored); err != nil { t.Fatal(err) }
      if stored != HashToken(tok) { t.Fatalf("stored=%q, want the sha256 hash", stored) }
      for _, surface := range d.StorageSurfaces() { // db.sqlite, db.sqlite-wal, db.sqlite-shm, backups\*
          if bytes.Contains(readFile(t, surface), []byte(tok)) { t.Fatalf("plaintext token in %s", surface) }
      }
      if _, err := d.Auth.Verify(tok); err != nil { t.Fatalf("token file must authenticate: %v", err) }
      if _, err := d.Auth.Verify(tok + "x"); err == nil { t.Fatal("wrong token accepted") }
  }
  ```
- [ ] Run, expect fail: `go test ./internal/daemon/auth -run TestAgentTokenHashedAtRest`
- [ ] Implement: credentials table `{id, class, allow_build, token_sha256, created_at, expires_at}`; token files written with the current-user ACL; first run creates `ui.token`/`cli.token` admin credentials.
- [ ] Failing test `TestRevokeAndRotateInvalidateSessions`: register a session, revoke the credential â†’ the session's next authenticated call fails and the session row is closed; rotate â†’ old token fails, new token works, the registered session is closed. (IMPL-08 credential half.)
- [ ] Failing test `TestPrincipalContract`:
  ```go
  func TestPrincipalContract(t *testing.T) {
      p := Principal{CredentialID: "c1", Class: "agent", SessionID: "s1"}
      ctx := WithPrincipal(context.Background(), p)
      if got, ok := PrincipalFrom(ctx); !ok || got != p { t.Fatalf("round trip %+v %v", got, ok) }
      if _, ok := PrincipalFrom(context.Background()); ok { t.Fatal("missing principal must be reported") }
      if err := AuthorizeAdmin(Principal{Class: "agent"}); CodeOf(err) != "FORBIDDEN_SCOPE" { t.Fatalf("got %v", err) }
      if err := AuthorizeAdmin(mustInternal(t)); err != nil { t.Fatalf("internal principal must pass admin gates: %v", err) }
  }
  ```
- [ ] Implement `principal.go`: the single type and the single trusted setter/getter; `WithInternalPrincipal` is the only constructor of `Internal:true` and records a reason; nothing fabricates an admin `Credential`.
- [ ] Middleware tests: `Host: evil.com` â†’ 403; `Origin: http://evil.com` â†’ 403; no bearer â†’ 401 `UNAUTHORIZED`; agent on admin route â†’ `FORBIDDEN_SCOPE`; the middleware puts the `Principal` into the request context and never accepts identity headers from the client.
- [ ] Sessions tests: `Register` lease = `session_lease_minutes` (10 default); `Touch` extends; `ExpireSweep` returns only expired; `Close` sets `closed_at`; owner = `agent:<credential>:<session-internal-id>`.
- [ ] Document the security boundary in `auth.go` and the plan's Remaining risks: ACL-protected files protect against other OS users, not same-user processes; the MCP proxy receives only its own token file, never the admin token or data-root secrets.
- [ ] Run, expect pass: `go test ./internal/daemon/auth ./internal/daemon/sessions`
- [ ] Commit: `feat(daemon): add hashed credentials, authoritative sessions and the principal contract`

### Task 8: P1.3 Ports and slot allocation

**Spec:** Â§10.5, R9/R14; H5; **owns:** RF5 (port claimed after bind test); contributes to RF2 (allocation race).

**Files**
- Create: `internal/instance/ports.go`, `internal/instance/bind.go`, `internal/store/migrations/0003_ports.sql`
- Test: `internal/instance/ports_test.go`

**Interfaces**
- Produces: `NewPorts(size int) (*PortManager, error)`, `(*PortManager) AllocateTx(ctx, tx, instanceID) (Slot, error)`, `(*PortManager) ReleaseTx(ctx, tx, instanceID) error`, `BindTest(port int) error`, `(*PortManager) OccupyStart(ctx, instanceID) error`, `(*PortManager) ReassignGlobalTx(ctx, tx, instanceID) (Slot, error)`, `Slot`
- Consumes: `Open`.

**Steps**
- [ ] Failing test `TestSlotLayoutAndBounds` (compilable Go; pool size is the total slot count including slot 0):
  ```go
  func TestSlotLayoutAndBounds(t *testing.T) {
      pm, err := NewPorts(8)
      if err != nil { t.Fatal(err) }
      tx := beginTx(t, pm)
      s0, _ := pm.AllocateTx(ctx, tx, "global")
      if s0.Game != 25566 || s0.DevMCP != 25374 || s0.PaperWS != 25575 { t.Fatalf("slot0=%+v", s0) }
      s1, _ := pm.AllocateTx(ctx, tx, "temp-1")
      if s1.Index != 1 || s1.Game != 25567 || s1.DevMCP != 25375 || s1.PaperWS != 25576 { t.Fatalf("slot1=%+v", s1) }
      if _, err := NewPorts(10); err == nil { t.Fatal("pool 10 must be rejected: 25566+10-1 >= 25575") }
  }
  ```
- [ ] Run, expect fail: `go test ./internal/instance -run TestSlotLayoutAndBounds`
- [ ] Implement schema with a uniqueness constraint on **every** allocated port column: `ports(instance_id PRIMARY KEY, slot, game, devmcp, paperws, UNIQUE(slot), UNIQUE(game), UNIQUE(devmcp), UNIQUE(paperws))`; allocation inside the caller's transaction takes the lowest free slot 1..N-1; pool size documented as 8 total slots including slot 0 = 7 ephemeral (also surfaced in config and the UI).
- [ ] Failing test `TestAllocateTxConcurrentConnections` (RF2): 8 goroutines, each with its **own** `sql.Open` connection and `BEGIN IMMEDIATE`, allocate a slot â†’ exactly 7 succeed, 1 fails `PORT_UNAVAILABLE`, the ports table has 7 rows, no duplicate port values.
- [ ] Failing test `TestReservationPersistsAcrossReopen`: allocate, close store, reopen â†’ slot still reserved; only `ReleaseTx` (called on confirmed instance deletion) frees it.
- [ ] Failing test `TestForeignClaimPerPort` (RF5): for each of game/devmcp/paperws, a foreign listener binds the allocated port after allocation â†’ `OccupyStart` returns `PORT_UNAVAILABLE` naming that exact port; when Windows process info is available the error names the owner, otherwise it falls back to "port held by an unidentified process".
- [ ] Implement `BindTest` as an exclusive loopback listen-then-close (advisory only; TOCTOU documented); `OccupyStart` re-bind-tests all three ports.
- [ ] Failing test `TestReassignMovesAllThreePorts`: `ReassignGlobalTx` writes game, devmcp and paperws for slot 0 in one tx and frees the old slot.
- [ ] Run, expect pass: `go test ./internal/instance -run 'TestSlot|TestAllocate|TestReservation|TestForeign|TestReassign'`
- [ ] Commit: `feat(instance): add unique slot/port reservations with advisory bind tests`

### Task 9: P1.4 Supervisor on the winproc abstraction (Job Object, console, stop, orphan check)

**Spec:** Â§8, R8/R23; C1; **owns:** T19, T20; **Review Focus:** RF4.

**Files**
- Create: `internal/instance/winproc/proc.go`, `internal/instance/winproc/launch_windows.go`, `internal/instance/winproc/job_windows.go`, `internal/instance/supervisor.go`, `internal/instance/orphan.go`
- Test: `internal/instance/supervisor_test.go`, `internal/instance/orphan_test.go`, `internal/instance/winproc/launch_test.go` (all `//go:build windows` where they launch processes)

**Interfaces**
- Produces: `Launch(opts LaunchOpts) (*Proc, error)`, `LaunchOpts`, `Proc` (+ `ConsoleWrite`, `WaitExit`, `KillJob`, `JobPIDs`, `Close`), `(*Supervisor) Start(ctx, inst) (*winproc.Proc, error)`, `(*Supervisor) StopGraceful(ctx, p, timeout) error`, `CheckOrphan(rec) (OrphanVerdict, error)`
- Consumes: the P0.5 proven sequence.

**Steps**
- [ ] Failing test `TestImmediateDescendantIsInJob` (IMPL-01 in the real supervisor; reuses the P0.5 helper):
  ```go
  func TestImmediateDescendantIsInJob(t *testing.T) {
      sup := newSupervisor(t)
      p, err := sup.Start(ctx, fakeInstanceRunning(spawnDescendantImmediatelyScript))
      if err != nil { t.Fatal(err) }
      defer p.Close()
      pids, _ := p.JobPIDs()
      if len(pids) != 2 { t.Fatalf("parent+descendant must both be in the job, got %v", pids) }
      if _, err := os.Stat(descendantMarker); err != nil { t.Fatal("helper must have spawned its descendant before this check") }
  }
  ```
- [ ] Failing test (T19) `TestDaemonStopLeavesEmptyJob`: start a tree with a child, `StopGraceful` â†’ `JobPIDs` empty after `TerminateJobObject`, no descendant survives.
- [ ] Failing test `TestConsoleRoundTrip`: `ConsoleWrite` sends `stop` to a fake server that echoes to stdout; the line appears in the captured stream.
- [ ] Failing test `TestBreakawayCannotEscape`: helper calls `CreateProcess` with `CREATE_BREAKAWAY_FROM_JOB` â†’ the job has no `JOB_OBJECT_LIMIT_BREAKAWAY_OK`, the spawn fails `ERROR_ACCESS_DENIED`, and no process from the tree is outside `JobPIDs`.
- [ ] Implement `winproc.Launch`: `CreateProcessW` with `CREATE_SUSPENDED|CREATE_UNICODE_ENVIRONMENT`, `STARTUPINFOEX` with an explicit `PROC_THREAD_ATTRIBUTE_HANDLE_LIST` (only stdin/stdout/stderr inherited), job with `KILL_ON_JOB_CLOSE` and without `BREAKAWAY_OK`, `AssignProcessToJobObject`, `ResumeThread(pi.Thread)`, `CloseHandle(pi.Thread)`, retain process + job handles. Any failure: terminate the child, close handles, return an error (fail closed).
- [ ] Implement `Supervisor.StopGraceful`: console `stop` â†’ `WaitExit(timeout)` â†’ `TerminateJobObject` â†’ verify empty via `QueryInformationJobObject(JobObjectBasicProcessIdList)`.
- [ ] Failing test (T20) `orphan_test.go`: PID exists but creation time differs â†’ not ORPHANED; full evidence (PID + exe + creation time + cmdline containing the instance jar) â†’ ORPHANED; never auto-killed/adopted.
- [ ] Run, expect pass: `go test ./internal/instance/... -run 'TestImmediate|TestDaemonStop|TestConsole|TestBreakaway|TestOrphan'`
- [ ] Commit: `feat(instance): supervise processes through suspended Job Object launches`

### Task 10: P1.5 Lifecycle, operations, atomic create reservation, destroy intent

**Spec:** Â§10.2, Â§6.2, R8/R14; B5; C3/C4/H6; **owns:** IMPL-03, IMPL-04, IMPL-05, IMPL-06, IMPL-07, IMPL-14, IMPL-15.

**Files**
- Create: `internal/instance/state.go`, `internal/instance/lifecycle.go`, `internal/instance/reservation.go`, `internal/daemon/ops/operations.go`, `internal/daemon/api/instances.go`, `internal/daemon/api/lifecycle.go`, `internal/daemon/api/operations.go`
- Create: `internal/store/migrations/0004_operations.sql`
- Test: `internal/instance/lifecycle_test.go`, `internal/instance/authz_test.go`, `internal/instance/reservation_test.go`

**Interfaces**
- Produces: `(*Lifecycle) Create/Start/Stop/Restart/Destroy/Poll`, `(*Lifecycle) ReserveCreateTx`, `(*Lifecycle) ReleaseReservationTx`, `(*Lifecycle) RecheckStartTx`, `(*Lifecycle) ResumeDestroy`, `Next`, `Instance`, `CreateRequest` (with `Category`, `CleanupPolicy`, `TTLHours`, `Owner`, `PluginSets`, `ExplicitPlugins`, `ExcludePlugins`, `Migration`), `Category`, `Policy`, `State`, `Operation`
- Consumes: `Open`, `AllocateTx`, `OccupyStart`, `Supervisor.Start`, `PrincipalFrom`.

**Steps**
- [ ] Failing test `TestTransitionTable` incl. destroy intent (a destroy from READY must stop the process first; there is no READY â†’ CLEANUP shortcut):
  ```go
  cases := []struct{ from State; ev Event; to State; ok bool }{
      {STOPPED, EvStart, STARTING, true},
      {READY, EvStopReq, STOPPING, true},
      {READY, EvDestroy, STOPPING, true},        // durable intent: stop first
      {READY, EvCleanup, CLEANUP, false},        // no shortcut from READY
      {STOPPING, EvExited, STOPPED, true},
      {STOPPED, EvDestroyIntent, CLEANUP, true}, // intent applied after exit
      {CLEANUP, EvCleanupErr, CLEANUP_FAILED, true},
      {CLEANUP_FAILED, EvRetryCleanup, CLEANUP, true},
      {STARTING, EvReadinessOK, READY, true},
      {READY, EvCrash, FAILED, true},
      {FAILED, EvRetryStart, STARTING, true},
  }
  ```
- [ ] Implement `operations` table `{id, kind, instance_id, state, progress, error_json, desired_terminal_action}`; one mutating op per instance via a partial unique index; `Poll` returns the persisted row.
- [ ] Failing test (IMPL-14) `TestDestroyIntentSurvivesCrash`: destroy a READY instance, simulate a daemon crash during STOPPING, restart â†’ the persisted intent resumes STOPPED â†’ CLEANUP â†’ DELETED; a cleanup error ends in CLEANUP_FAILED with a report, never a silent STOPPED orphan.
- [ ] Failing test (IMPL-15) `TestRestartNeverRunsSessionCleanup`: restart an immediate-policy temp instance â†’ exactly one operation, zero cleanup rows, world files still present.
- [ ] Failing test (IMPL-03) `TestReserveCreateTxEnforcesGlobalRAM`: RAM budget 2048 MB (one instance = 1024 heap + 512 non-heap + 256 daemon = 1792) â†’ two concurrent creates: exactly one succeeds, the other `QUOTA_EXCEEDED`; Î£(heap+nonheap)+reserve never exceeds the budget.
- [ ] Failing test (IMPL-04) `TestReserveCreateTxEnforcesDiskAndSlots`: disk budget fits one instance â†’ two concurrent creates: at most one; the loser leaves no reservation and no port row.
- [ ] Implement `ReserveCreateTx`: inside one `BEGIN IMMEDIATE` it counts active instances, queued/running create operations, held reservations, requested heap + non-heap, disk estimates, `max_concurrent_instances`, and the RAM/disk thresholds; then inserts the instance row, the slot via `AllocateTx` (same tx), the operation row and the reservation row together. `autostart=false` reserves slot+disk but not running-process RAM; `RecheckStartTx` re-checks RAM and ports inside the start operation.
- [ ] Failing test `TestReleaseReservationIdempotent`: release after a failed create, then release again â†’ nil error, no double free, the slot is reusable.
- [ ] Failing test `TestServiceAuthorization` (admin, agent-own, agent-other, revoked, missing): agent-other gets `FORBIDDEN_OWNER` shaped exactly like `NOT_FOUND` (no existence leak); missing principal `FORBIDDEN`; revoked `UNAUTHORIZED`.
- [ ] Failing test (IMPL-05, IMPL-06) `TestAgentCannotEscalateAtServiceLayer`: direct service calls with `Category: persistent`, `Migration: true`, `Owner: "user"`, or a foreign credential/session are rejected `FORBIDDEN_SCOPE` (never silently ignored).
- [ ] Failing test (IMPL-07) `TestAgentCannotReadOthersOperation`: polling another owner's operation returns `FORBIDDEN_OWNER` with no `Operation` payload.
- [ ] Run, expect pass: `go test ./internal/instance -run 'TestTransition|TestOneMutating|TestDestroyIntent|TestRestartNever|TestReserve|TestRelease|TestServiceAuth|TestAgentCannot'`
- [ ] Commit: `feat(instance): add lifecycle with atomic reservations and durable destroy intent`

### Task 11: P1.6 Session sweeper + cleanup policies (stop â‰  cleanup)

**Spec:** Â§10.6, R19/R27, design R29 (revision-4 reconciliation); **owns:** T4, T13, T14, T24, IMPL-08 (cleanup half), IMPL-16.

**Files**
- Create: `internal/daemon/sessions/sweeper.go`, `internal/instance/cleanup.go`
- Test: `internal/instance/cleanup_test.go`, `internal/daemon/sessions/sweeper_test.go`

**Interfaces**
- Produces: `(*Sweeper) RunOnce(ctx) error`, `(*Cleanup) ApplyForSession(ctx, sess) error`, `(*Cleanup) ObservePlayers(ctx, instanceID) (int, error)`
- Consumes: `ExpireSweep`, `Lifecycle.Stop/Destroy/ResumeDestroy`, `Session`.

**Steps**
- [ ] Failing test `TestDefaultPoliciesByCategory` (design R29): agent temp default `timeout` (TTL 8 h / idle 30 min), admin temp default `preserve-manual`, persistent carries no automatic policy.
- [ ] Failing test (T13) `TestStopNeverDeletes`: stop an immediate-policy temp instance â†’ world files remain; start again succeeds; files remain.
- [ ] Failing test (T4, T14) `TestSessionExpiryAppliesPolicy` / `TestSessionEndDefersWhilePlayersOnline`: player count via an injected `Players func(instanceID string) (int, error)`; destroy deferred until 0.
- [ ] Failing test (IMPL-16) `TestEveryPolicyHasAnExactOutcome`: with an injected clock, session expiry for `immediate` (destroy), `timeout` (destroy at idle/TTL), `preserve-on-failure` (keep FAILED), `preserve-manual` (keep) â†’ exact documented outcome per policy.
- [ ] Failing test (IMPL-08) `TestCloseExpiryAndRevocationDestroyOnce`: three immediate-policy temp instances ended by explicit close, lease expiry and credential revocation â†’ each destroyed exactly once (cleanup count 1), never twice.
- [ ] Failing test (T24) `TestPlayersUnknownDefersCleanup`: `ObservePlayers` returns an error when the count cannot be determined; `ApplyForSession` must defer, never treat it as 0.
- [ ] Failing test (T24) `TestJoinLeaveLogLinesDrivePresence`: append `Steve joined the game` / `Steve left the game` to the instance log; the log signal plus the periodic `list` cross-check decide presence; disagreement or unreadable `list` defers.
- [ ] Failing test `TestServerCrashedWhileWaitingForPlayers`: process confirmed dead â†’ count is 0 and cleanup proceeds; if the process is alive but the count query errors â†’ defer.
- [ ] Failing test `TestCleanupIdempotentAcrossRestart`: crash during CLEANUP, restart â†’ resumes once, files deleted once, retry after CLEANUP_FAILED succeeds.
- [ ] Implement: sweeper expiry â†’ policy; `ObservePlayers` = log join/leave lines for RUNNING instances cross-checked with the console `list` poll (`idle_player_poll_seconds`); recheck every `cleanup_player_recheck_seconds`; idle resets only on console exec or player presence, never log reads or lease activity.
- [ ] Run, expect pass: `go test ./internal/instance -run 'TestDefaultPolicies|TestStopNever|TestSession|TestEveryPolicy|TestCloseExpiry|TestPlayersUnknown|TestJoinLeave|TestServerCrashed|TestCleanupIdempotent' ; go test ./internal/daemon/sessions`
- [ ] Commit: `feat(daemon): apply every cleanup policy on session end with player-safe deferral`

### Task 12: P1.7 Daemon HTTP API (all owned routes), WS ticket auth, events, bounded limits, CLI modes

**Spec:** Â§6.1, Â§16.2, Â§7, R9; C5/H23; **owns:** T11, IMPL-10; RF3 (oversized log line).

**Files**
- Create: `internal/daemon/api/server.go`, `routes.go`, `system.go`, `console.go`, `logs.go`, `activity.go`, `settings.go`, `files.go`, `internal/daemon/ws/console.go`, `ws/events.go`, `ws/ticket.go`
- Create: `cmd/mctest/main.go`, `daemon.go`, `server.go`, `eula.go`, `auth.go`
- Test: `internal/daemon/api/api_test.go`, `internal/daemon/api/ws_test.go`, `cmd/mctest/main_test.go`

**Interfaces**
- Produces: `(*api.Server) ListenAndServe(ctx) error` on `127.0.0.1:<daemon_port>`; `(*TicketIssuer) Issue(p Principal, scope string) (Ticket, error)`, `(*TicketIssuer) Redeem(ticket, scope string) (Principal, error)`; `(*EventBus) Publish(ev Event) (seq int64, err error)`.
- Consumes: `Load`, `Open`, `Verify`, `Register`, `Lifecycle.*`, `PrincipalFrom`.

**Steps**
- [ ] Failing test (T11) `TestSecondDaemonAlreadyRunning`: second bind reports "already running" and points at `GET /health`.
- [ ] Implement the routes owned by P1.7 in the matrix (health, system/info, ws-ticket, events, console, logs, files, activity, settings, operations wiring); later tasks register their own groups. Nothing outside the matrix exists.
- [ ] Failing test `TestWSTicketSingleUseExpiringScoped`:
  ```go
  func TestWSTicketSingleUseExpiringScoped(t *testing.T) {
      d := newAPIDaemon(t)
      tk, _ := d.PostTicket(t, "events")
      if err := d.WSDialWithTicket(t, tk, "events"); err != nil { t.Fatal(err) }
      if err := d.WSDialWithTicket(t, tk, "events"); err == nil { t.Fatal("ticket must be single use") }
      tk2, _ := d.PostTicket(t, "events")
      d.AdvanceClock(61 * time.Second)
      if err := d.WSDialWithTicket(t, tk2, "events"); err == nil { t.Fatal("ticket must expire after 60s") }
      tk3, _ := d.PostTicket(t, "events")
      if err := d.WSDialWithTicket(t, tk3, "console:other"); err == nil { t.Fatal("ticket scope must be enforced") }
      if strings.Contains(d.LastWSURL(), "token") { t.Fatal("credentials must never be in the URL") }
  }
  ```
- [ ] Implement WS auth: `POST /ws-ticket {scope}` over authenticated HTTP â†’ `{ticket, scope, expires_at}` (60 s, one-time); the client connects and sends `{"type":"auth","ticket":"..."}` as the first frame within 5 s or the server closes; no bearer token or ticket in the query string.
- [ ] Failing test `TestOriginPolicyPerRuntime`:
  ```go
  cases := []struct{ origin string; ok bool }{
      {"", true},                        // CLI/MCP: no Origin
      {"http://127.0.0.1:24817", true},   // browser fallback
      {"http://localhost:34115", true},   // Wails dev (VERIFY-AT-P3)
      {"wails://wails", true},            // Wails production (VERIFY-AT-P3)
      {"http://evil.com", false}, {"null", false},
  }
  ```
  Host must always be `127.0.0.1:<daemon_port>` (or `localhost:<daemon_port>`); implement the table with the Wails runtime values marked VERIFY-AT-P3.
- [ ] Failing test (IMPL-10) `TestEventsCursorReplayAndResync`: reconnect with `?cursor=` replays missed events; a cursor older than retention yields one `{type:"resync"}` frame and requires a full state fetch.
- [ ] Failing test `TestSlowConsumerDroppedNotBuffered`: a non-reading consumer is disconnected with `resync_required` after the bounded buffer fills; daemon memory stays bounded for `/events` and console streams.
- [ ] Failing test `TestRequestLimits`: request body over the max â†’ 413; console command over 4 KiB â†’ 400; WS frame over the max â†’ closed; log reads bounded (`limit` default 200, max 2000).
- [ ] Failing test (RF3) `TestOversizedLogLineBounded`: one 10 MB line in `latest.log` â†’ `GET /logs?limit=200` returns < 1 MB with a truncation marker without allocating the full line.
- [ ] HTTP-layer permission tests for every P1.7 route class: admin, agent-own, agent-other, revoked, missing principal (mirrors the service matrix).
- [ ] CLI modes: `daemon run|start|stop|status`; `server create|list|start|stop|restart|logs|console|destroy`; `auth create-agent|revoke|rotate`; `eula show` (`accept` wired in P2.4). Test each against a test daemon.
- [ ] Run, expect pass: `go test ./internal/daemon/api ./cmd/mctest`
- [ ] Commit: `feat(daemon): serve the v1 loopback API with ticket-based WS auth and bounded streams`

### Task 13: P1.8 Startup reconciliation, backup-based recovery and the RECOVERED gate

**Spec:** Â§8 crash recovery, Â§17 recovery, R20; C6; **owns:** T7, T15, IMPL-11, IMPL-12, IMPL-13; **Review Focus:** RF1.

**Files**
- Create: `internal/daemon/recovery.go`, `internal/daemon/api/recovery.go`
- Test: `internal/daemon/recovery_test.go`

**Interfaces**
- Produces: `(*Recovery) Reconcile(ctx) (RecoveryResult, error)`, `(*Recovery) Confirm(ctx, cred Credential) error`; `RecoveryResult{Mode, ReportPath, Conflicts, BlockedInstances}`; API `GET /recovery`, `POST /recovery/confirm` (admin only).
- Consumes: `Store.IntegrityCheck`, `Store.Restore`, `Store.Recover`, `winproc.Proc.JobPIDs`, `ExpireSweep`.

**Steps**
- [ ] Failing test (T15, IMPL-11) `TestCorruptDBRestoresBackupAndBlocksStart`: the backup comes from the **timer path** (`RunBackupTimerOnce`), then the DB is corrupted; restart restores the verified backup, invalidates all sessions, and blocks `start` with `RECOVERY_UNCONFIRMED` until admin confirmation.
- [ ] Failing test (IMPL-12) `TestMissingExistingDBDoesNotBecomeFirstRun`: DB deleted with the initialized marker present and no valid backup â†’ `RECOVERED_REBUILD` (from mirrors), never a silent empty DB.
- [ ] Failing test (IMPL-13) `TestRecoveredOccupiedPortBlocksStart`: after recovery, a foreign listener holds the instance port â†’ start returns `PORT_UNAVAILABLE`, and the exact port+instance appear in the recovery report; `POST /recovery/confirm` refuses (or leaves the instance blocked) while a conflict is unresolved.
- [ ] Failing test `TestRecoveryMatrix`: no backup at all â†’ RECOVERED_REBUILD; invalid backup (fails integrity) â†’ next valid or rebuild; stale mirror (DB wins for agreeing rows, mirror-only re-added); missing instance directory reported; stale `-wal`/`-shm` removed during restore; incomplete WAL state does not serve queries before the integrity check.
- [ ] Salvage semantics: instances from mirrors + dir scan; ports re-derived and re-bind-tested with collisions reported per instance; missing baseline/artifact references listed; lost sessions are invalidated and each agent temp instance's cleanup policy is applied (player-deferred).
- [ ] Implement a durable recovery report (`recovery-report-<timestamp>.json` in the data root + a DB row) and expose `Mode` (`RECOVERED` vs `RECOVERED_REBUILD`) through `GET /recovery`; the UI dialog shows the difference.
- [ ] Failing test (T7) `TestDeadReadyBecomesFailed`: dead READY instance â†’ FAILED with reason `daemon_restarted`.
- [ ] Also RF1: interrupted operation â†’ failed with diagnostics; interrupted PROVISIONING dir flagged; interrupted CLEANUP â†’ CLEANUP_FAILED; interrupted destroy intent resumes (P1.5).
- [ ] Run, expect pass: `go test ./internal/daemon -run 'TestCorruptDB|TestMissingExisting|TestRecovered|TestRecoveryMatrix|TestDeadReady'`
- [ ] Commit: `feat(daemon): reconcile state at startup with verified backups and a RECOVERED gate`

### Task 14: P1.9 Windows-safe recursive deletion

**Spec:** Â§17 destructive FS safety, R28; H19.

**Files**
- Create: `internal/fsutil/safedelete.go`
- Test: `internal/fsutil/safedelete_test.go`

**Interfaces**
- Produces: `SafeDeleteTree(root, target string) error`
- Consumes: nothing.

**Steps**
- [ ] Failing tests (all named in H19):
  - `TestRefusesTargetEqualsRoot` â†’ `PATH_ESCAPE`.
  - `TestSiblingPrefixRefused`: root `â€¦\server`, target `â€¦\server-old` â†’ refused.
  - `TestDriveMismatchRefused`: root `C:\Tools`, target `D:\â€¦` â†’ refused.
  - `TestUNCPaths`: `\\host\share\root` vs a target outside/inside; component-aware, not string prefix.
  - `TestParentJunctionResolved`: root reached through a junction â†’ canonical comparison.
  - `TestNestedJunctionNotTraversed`: junction inside the target is unlinked, its target intact.
  - `TestJunctionSwappedBetweenCheckAndDelete`: a hook swaps a child dir for a junction after the preflight; the junction target must survive and the operation must error or skip safely (never follow).
  - `TestInaccessibleChildFails`: error reported, no silent skip.
  - `TestPartialFailureReportsProgress`: error lists what was deleted and what remains.
  - `TestOldServerDeletionUnderTrustedParent`: `SafeDeleteTree(C:\Tools, C:\Tools\global-test-server-26.3)` (run against a temp mirror) deletes the target and leaves a sibling `â€¦-old` prefix dir.
- [ ] Run, expect fail: `go test ./internal/fsutil -run TestRefusesTargetEqualsRoot`
- [ ] Implement: canonicalize and compare by path components (case-insensitive on Windows, volume-aware); reject target == root; traverse without following reparse points (`Lstat` + open with `FILE_FLAG_OPEN_REPARSE_POINT`), **revalidate each entry immediately before deleting it** (no preflight-then-blind-recursive-delete); delete children bottom-up; unlink reparse entries themselves; return a structured error on partial failure.
- [ ] Run, expect pass: `go test ./internal/fsutil`
- [ ] Commit: `feat(fsutil): add component-aware, reparse-safe recursive delete`

---

## Phase P2 â€” Provisioning

Exit: Paper and Leaf instances created end-to-end.

### Task 15: P2.1 FillV3 provider, hardened downloads, sha256 cache, channel policy

**Spec:** Â§9.1, Â§17; A10; H8; RF5 (Fill 404).

**Files**
- Create: `internal/provision/fillv3.go`, `internal/provision/channel.go`, `internal/provision/cache.go`, `internal/provision/download.go`, `internal/fsutil/zip.go`
- Test: `internal/provision/fillv3_test.go`, `internal/provision/download_test.go`, `internal/fsutil/zip_test.go`

**Interfaces**
- Produces: `(*FillV3) ListVersions/ListBuilds/LatestStable/Download`, `DownloadFile`, `DownloadOpts`, `ExtractZip`, `ExtractLimits`
- Consumes: `Config` (base URLs, user agent contact).

**Steps**
- [ ] Failing test (httptest fake from P0.3 shapes) `TestDownloadVerifiesSHA256AndSize`: wrong sha â†’ `CHECKSUM_MISMATCH`; correct â†’ cache path `cache\jars\<sha256>.jar`.
- [ ] Failing test `TestDownloadIsAtomic`: wrong checksum leaves **no** final file and removes the `.part`; a successful verify is the only path that renames.
- [ ] Failing test `TestHTTPSOnlyAndRedirectPolicy`: `http://` source rejected; a redirect to a non-allowlisted host rejected; same-host redirect allowed; `AllowedHosts` from config.
- [ ] Failing test `TestDownloadTimeoutsAndMaxBytes`: slow server â†’ context deadline, partial cleaned; oversized stream â†’ error at `MaxBytes`, partial cleaned.
- [ ] Failing test `TestRetriesBounded`: 429 twice then 200 â†’ success with bounded backoff; 404 â†’ no retry; attempts never exceed `MaxRetries`.
- [ ] Failing test `TestDiskPreflightBeforeWrite`: destination volume below the expected size â†’ fail before creating the `.part`.
- [ ] Failing test `TestExtractZipRejectsUnsafeEntries`: `../escape` rejected; absolute path rejected; symlink entry rejected; expanded size over `MaxExpandedBytes` rejected; entry over `MaxEntryBytes` rejected; encrypted entry â†’ explicit error; nested jar extracted as a plain file, never recursed into.
- [ ] Implement `DownloadFile`: HTTPS-only, host allowlist + redirect callback, timeouts (connect/header/overall), streamed `.part`, sha256+size check by the caller, atomic rename, bounded retries with backoff, cleanup on every error path; `ExtractZip` with traversal/link/limit checks.
- [ ] Failing test `TestChannelPolicy`: stable present â†’ chosen; only alpha â†’ latest + warning; explicit alpha allowed with warning; the fake server receives **no** request to `/builds/latest`.
- [ ] Failing test `TestFill404IsCleanError` (RF5): a version that does not exist â†’ `PROVISIONING_FAILED`, no panic, recorded as a 404 in diagnostics.
- [ ] Implement the provider: configured UA, parse `downloads."server:default".{name,url,checksums.sha256,size}`, URL verbatim, build ids never synthesised.
- [ ] Run, expect pass: `go test ./internal/provision -run 'TestDownload|TestHTTPS|TestRetries|TestDisk|TestChannel|TestFill404' ; go test ./internal/fsutil -run TestExtractZip`
- [ ] Commit: `feat(provision): add Fill v3 provider with hardened verified downloads`

### Task 16: P2.2 Java manager

**Spec:** Â§9.3; B11; H8; H23 (`java` CLI).

**Files**
- Create: `internal/provision/java.go`, `internal/daemon/api/java.go`, `cmd/mctest/java.go`
- Test: `internal/provision/java_test.go`

**Interfaces**
- Produces: `(*JavaMgr) Detect/Resolve/InstallAdoptium`
- Consumes: `Config.JavaSearchPaths`, `DownloadFile`, `ExtractZip`.

**Steps**
- [ ] Failing test `TestDetectToolsJavaNeverRedownloads`: fake `zulu25` and `jdk-21` under a temp dir â†’ two runtimes detected, installer never called.
- [ ] Failing test `TestResolvePrefersHighestGE`: 21+25 registered â†’ `Resolve(21)` = 25, `Resolve(25)` = 25, `Resolve(26)` = `JAVA_MISSING`.
- [ ] Failing test `TestInstallUsesVerifiedArchive`: Adoptium API checksum mismatch â†’ nothing extracted into `cache\java\`; success extracts under a temp dir and renames atomically.
- [ ] Implement: read the `release` file (`JAVA_VERSION`, `IMPLEMENTOR`); Adoptium `GET /v3/assets/latest/{major}/hotspot?architecture=x64&image_type=jdk&os=windows&vendor=eclipse`; verify the API checksum via `DownloadFile`; disk budget preflight.
- [ ] Real-host detect test (`//go:build windows`, skip if `C:\Tools\Java` missing): expects Zulu 25 and Temurin 21 registered.
- [ ] Wire CLI `java list|install` and `GET /java`, `POST /java/install` (admin only).
- [ ] Run, expect pass: `go test ./internal/provision -run 'TestDetectToolsJava|TestResolve|TestInstallUses'`
- [ ] Commit: `feat(provision): detect local JDKs and install verified Adoptium runtimes`

### Task 17: P2.3 Plugin catalog seed, named-set resolution, multi-release bytecode check

**Spec:** Â§12.1, Â§9.3 bytecode floor, R5/R15; H9/H10; **owns:** T6, IMPL-17, IMPL-18; RF3 (jars).

**Files**
- Create: `internal/provision/catalog.go`, `internal/provision/bytecode.go`, `internal/store/migrations/0005_catalog.sql`
- Test: `internal/provision/catalog_test.go`, `internal/provision/bytecode_test.go`

**Interfaces**
- Produces: `(*Catalog) ResolveSet(mcVersion string, setIDs, include, exclude []string) (ResolvedSet, error)`, `(*Catalog) ValidateSeed(ctx) error`, `MaxClassMajor(jarPath string) (int, error)`, `EffectiveMaxClassMajor(jarPath string, runtimeMajor int) (int, error)`, `Compatible(classMajor, runtimeMajor int) bool`
- Consumes: `Open`, `FillV3.Download` (verify-on-first-use).

**Steps**
- [ ] Seed the complete initial catalog (`0005_catalog.sql`): every bridge/utility/project jar named in Â§12.1 with `{name, version, source_url, sha256, plugin_set, compatibility evidence}`. Upstream URL/sha256 unknown entries are inserted as UNVERIFIED with an explicit `VERIFY-IN-P2` note and are never enabled by default; P2 verifies each URL and fills the sha256 before any set includes it. Entries with evidence (Craftwire 26.2/26.3) are VERIFIED with source+date.
- [ ] Failing test `TestResolveSetCompatibility` (T6): UNVERIFIED excluded from defaults; explicit include allowed with a warning; explicit INCOMPATIBLE â†’ `INCOMPATIBLE_PLUGIN`; VERIFIED included.
- [ ] Failing test `TestNamedSetsAreActuallyPassed` (H9): `ResolveSet("26.4", []string{"bridges"}, nil, nil)` resolves only bridge-set entries; `include` adds and `exclude` removes; an explicit INCOMPATIBLE via `include` errors.
- [ ] Failing test `TestChecksumChangeInvalidatesVerification` (IMPL-18): change an entry's sha256 â†’ `verified_at` cleared and compatibility reset to UNVERIFIED; install of the old content is refused.
- [ ] Failing test `TestDuplicateAndConflictRejected`: duplicate plugin names or two default versions of the same plugin â†’ `ValidateSeed` fails with the entries named.
- [ ] Failing test `TestDependRequiredSoftdependOptional`: resolution pulls `depend` transitively and never auto-includes a `softdepend`.
- [ ] Failing test `TestMetadataErrorsAreExplicit`: missing `plugin.yml` name/version â†’ `INCOMPATIBLE_PLUGIN` with the reason, never skipped silently.
- [ ] Failing test (IMPL-17, H10) `TestMultiReleaseEffectiveMajor`: a jar with base class major 65 and `META-INF/versions/25/X.class` major 69 â†’ `EffectiveMaxClassMajor(jar, 21) == 65` (eligible) and `(jar, 25) == 69`; a manifest without `Multi-Release: true` treats versioned entries as plain resources.
- [ ] Failing bytecode edge tests (RF3): jar with no `.class` files â†’ error (not 0); truncated jar â†’ error; bad class header (not `CAFEBABE`) â†’ error; encrypted entry â†’ explicit error; oversized entry â†’ error; nested jar is not scanned as classes (documented behavior).
- [ ] Implement `EffectiveMaxClassMajor`: parse `META-INF/MANIFEST.MF` (`Multi-Release: true`), for a candidate runtime N take base entries overridden by `META-INF/versions/M/` where M â‰¤ N, and compute the max over the effective set.
- [ ] Final artifact recheck: `Projects.Deploy` (P5.5) calls `EffectiveMaxClassMajor` on the built jar before copying (not only catalog metadata).
- [ ] Run, expect pass: `go test ./internal/provision -run 'TestResolveSet|TestNamedSets|TestChecksum|TestDuplicate|TestDepend|TestMetadata|TestMultiRelease|TestBytecode'`
- [ ] Commit: `feat(provision): seed the catalog, resolve named sets and inspect multi-release jars`

### Task 18: P2.4 Config generation + EULA gate wiring

**Spec:** Â§11, R6/R7; A9; **owns:** T3.

**Files**
- Create: `internal/instance/configgen.go`, `internal/daemon/eula/eula.go`, `internal/daemon/api/eula.go`
- Modify: `cmd/mctest/eula.go` (accept)
- Test: `internal/instance/configgen_test.go`, `internal/daemon/eula/eula_test.go`

**Interfaces**
- Produces: `(*Eula) Status() (EulaStatus, error)`, `(*Eula) Accept(cred Credential) (Acceptance, error)`, `GenerateServerProperties(Profile) string`, `GenerateOpsJSON(profile []string, src []byte) ([]byte, error)`
- Consumes: `Credential`, `Instance`.

**Steps**
- [ ] Failing test (T3) `TestCreateBlockedWithoutEULA`: create â†’ `EULA_NOT_ACCEPTED`; agent accept â†’ `FORBIDDEN_SCOPE`; admin accept â†’ create succeeds and `eula.txt` contains `eula=true`.
- [ ] Failing test `TestEulaHashComparison`: acceptance records `eula_text_sha256`; a changed EULA text â†’ status not accepted with reason `EULA_TEXT_CHANGED`; unchanged text â†’ accepted.
- [ ] Implement `Accept` (admin only) writing `eula-acceptance.json {accepted_at, accepted_by, eula_text_sha256}`; provisioning checks the record first; `eula=true` is generated only from it.
- [ ] Failing test `TestServerPropertiesDefaults`: contains `online-mode=false`, `enable-rcon=false`, `enable-query=false`, `view-distance=12`, `simulation-distance=5`, `max-players=20`, `gamemode=creative`, `difficulty=easy`; no `management-server` or `rcon.password` leftovers.
- [ ] Failing test `TestOpsJSONTrimmed`: 30-entry source trimmed to the 2 configured identities.
- [ ] Failing test `TestConfigGenerationIsIdempotentAndSecretFree`: same profile â†’ identical bytes; generated secrets never appear in logs or in `server.properties`.
- [ ] Implement profile-driven properties (old values preserved as an editable template), explicit RCON/query off, no management server, ops trimmed; profile edits refused while READY (restart required).
- [ ] Wire `mctest eula accept` and `POST /eula/accept`.
- [ ] Run, expect pass: `go test ./internal/instance -run 'TestServerProperties|TestOpsJSON|TestConfigGeneration' ; go test ./internal/daemon/eula`
- [ ] Commit: `feat(instance): generate server configs from profiles behind the EULA gate`

### Task 19: P2.5 Create flow + readiness (Paper and Leaf), plugin/player read endpoints

**Spec:** Â§10.7, Â§15, Â§9.3; B2/B7/B9/R11/R26; H11; **owns:** T1, T22, IMPL-19.

**Files**
- Create: `internal/instance/create.go`, `internal/instance/readiness.go`, `internal/daemon/api/provisioning.go`, `internal/daemon/api/plugins.go`, `internal/daemon/api/players.go`
- Test: `internal/instance/create_test.go`, `internal/instance/readiness_test.go`

**Interfaces**
- Produces: `(*Readiness) Assess(ctx, inst, spawnOffset) ([]Outcome, error)`, `Outcome`, `(*PlayerSource) List(ctx, instanceID) ([]Player, error)`
- Consumes: `FillV3.Download`, `JavaMgr.Resolve`, `Catalog.ResolveSet`, `ReserveCreateTx`, `RecheckStartTx`, `Supervisor.Start`, `Eula.Status`.

**Steps**
- [ ] Failing test (T1) `TestCreatePaperLayout`: `server.jar`, `server.properties`, `eula.txt`, `plugins`, `world`, `logs` under `server\`; `instance.json` at the instance root; process cwd recorded as `server\`.
- [ ] Failing test `TestCreateUsesReservationAndAutostartFalse`: create goes through `ReserveCreateTx` (no check-then-reserve gap) and `autostart=false` â†’ STOPPED with slot+disk reserved, no running RAM; `start` re-checks inside the start op.
- [ ] Failing test (T22) `TestStaleDoneNeverCounts`: an old `Done (` before the spawn offset is ignored; a fresh one past the offset counts.
- [ ] Failing test (IMPL-19) `TestEnableThenDisableIsNotReady`: required plugin enables then disables/errors before the stabilization window ends â†’ not READY.
- [ ] Failing test `TestStartupDeadline`: no `Done (` within `startup_timeout_seconds` â†’ FAILED with diagnostics.
- [ ] Failing test `TestRotatedTruncatedMalformedLogs`: rotation (`latest.log` â†’ `.1`) mid-start, truncated lines and junk lines â†’ per-run filename+offset stays correct; no false READY, no panic.
- [ ] Failing test `TestPluginNameNormalization`: `[Essentials]`, `Essentials` and `essentials-2.19` attribute to one plugin; unattributed SEVEREs go to diagnostics only.
- [ ] Failing test `TestDependVsSoftdepend`: a required `depend` must be enabled first; a missing `softdepend` does not block.
- [ ] Failing test `TestBridgeHealthRequiresProtocol`: a TCP listener that accepts but never responds â†’ bridge not healthy (protocol-level check where the bridge has one, else TCP connect + explicit timeout + response validation, not a bare connect).
- [ ] Failing test `TestCraftwireUnsupportedIsWarning`: hub disabled/unsupported â†’ Integration warning, READY still reached.
- [ ] Failing test `TestExitDuringReadiness`: process exits during readiness â†’ FAILED with the exit code and log tail.
- [ ] Failing test `TestAmbiguityIsConservative`: ambiguous evidence â†’ not READY.
- [ ] Implement the create operation: validate (authz, EULA, memory, reservation, plugin set, world source, jar path, bytecode floor) â†’ reserve â†’ PROVISIONING (download, layout, configs, secrets, Craftwire name `<slot>-<shortid>`, plugins) â†’ STARTING (supervised spawn, log stream, readiness) â†’ READY event; failures leave FAILED with diagnostics.
- [ ] Phase exit: add a Leaf end-to-end fixture (`TestCreateLeafEndToEnd` with fake Fill/Leaf host + Java 21 fixture) and prove it reaches READY, so Paper **and** Leaf are proven end-to-end.
- [ ] Implement `GET /instances/{id}/plugins` (configured vs enabled + readiness evidence) and `GET /instances/{id}/players` (source: parsed console `list`, cached with an explicit max age; `INVALID_STATE` when the server is not running).
- [ ] Run, expect pass: `go test ./internal/instance -run 'TestCreate|TestStaleDone|TestReadiness|TestEnableThen|TestStartupDeadline|TestRotated|TestPluginName|TestDepend|TestBridgeHealth|TestCraftwireUnsupported|TestExitDuring|TestAmbiguity'`
- [ ] Commit: `feat(instance): create Paper and Leaf instances with categorized readiness`

### Task 20: P2.6 Custom JAR path

**Spec:** Â§9.2, B10.

**Files**
- Modify: `internal/instance/create.go`
- Create: `internal/provision/customjar.go`
- Test: `internal/provision/customjar_test.go`

**Interfaces**
- Produces: `ResolveCustomJar(path string, approvedRoots []string, cacheDir string) (string, error)`
- Consumes: `CreateRequest.CustomJarPath`, `MaxClassMajor`.

**Steps**
- [ ] Failing test `TestCustomJarOnlyFromApprovedRoots`: outside path â†’ `FORBIDDEN_PATH`; approved root â†’ copied into the cache and returned from the cache; an existing cache path is accepted.
- [ ] Failing test `TestCustomJarRejectsReparseEscape`: an approved root reached through a junction to outside â†’ rejected.
- [ ] Implement: accept only cache or canonical approved-root paths; copy into `cache\jars\<sha256>.jar`; run the bytecode floor before install; agents get no arbitrary filesystem path (the desktop picker copies into the cache first).
- [ ] Run, expect pass: `go test ./internal/provision -run TestCustomJar`
- [ ] Commit: `feat(provision): accept custom server jars only from cache or approved roots`

---

## Phase P3 â€” Desktop UI

Exit: UI parity with the CLI for core operations, including Projects/Builds and System views; browser fallback delivered when the Wails spike was marginal.

### Task 21: P3.1 Wails shell: tray, single instance, daemon location/bootstrap, WS auth in WebView2

**Spec:** Â§16.1, Â§6; L2/L3; B4/B13; Â§4 item 9; **owns:** IMPL-09.

**Files**
- Create: `app/main.go`, `app/wails.json`, `app/tray.go`, `app/singleinstance.go`, `app/bootstrap.go`
- Test: `app/bootstrap_test.go`

**Interfaces**
- Produces: `(*Bootstrapper) EnsureDaemon(ctx) error`, `(*Bootstrapper) Credential() (auth.Credential, error)`, `LocateDaemon() (string, error)`
- Consumes: daemon `GET /health`.

**Steps**
- [ ] Failing test `TestAutoStartsDaemonWhenUnreachable`: unreachable â†’ exactly one `daemon start`; healthy â†’ no second start.
- [ ] Failing test `TestLocateDaemonOrder`: explicit config path â†’ exe directory â†’ `PATH`; error names every location tried.
- [ ] Implement the documented installation layout: the daemon exe is located in that order; the first run (no `credentials\ui.token`) runs `mctest daemon start`, waits for `/health` with a bounded retry, then reads the token the daemon generated.
- [ ] Implement stale-daemon behavior: `/health` version/API mismatch â†’ blocking prompt to restart (`daemon stop` then `start`); never silently talk to a stale daemon.
- [ ] Tray: Show/Quit, quit closes the UI only; single-instance focuses the first window (verified in P0.4).
- [ ] Failing test `TestSingleInstanceFocusRequest`: second launch returns a focus request for the first window (helper unit test).
- [ ] IMPL-09 in the real WebView2: open the console/events WS from the Wails UI using the ticket flow; record evidence that auth succeeds and no token appears in the URL.
- [ ] Manual check recorded: `wails3 dev` â†’ tray works, second launch focuses, daemon stays after Quit.
- [ ] Run, expect pass: `go test ./app -run 'TestAutoStarts|TestLocateDaemon|TestSingleInstance'`
- [ ] Commit: `feat(app): add Wails shell with daemon bootstrap and WebView2 WS auth`

### Task 22: P3.2 React app skeleton + full typed API client (lockfile committed)

**Spec:** Â§16.1; R4 (polling MVP); H12/H13; Â§4 item 10.

**Files**
- Create: `app/frontend/package.json`, `app/frontend/package-lock.json` (**committed**), `vite.config.ts`, `tailwind.config.ts`, `src/main.tsx`, `src/App.tsx`, `src/api/client.ts`, `src/api/types.ts`, `src/api/ws.ts`
- Test: `src/api/client.test.ts`, `src/api/ws.test.ts` (vitest)

**Interfaces**
- Produces: `createClient(baseURL, token)` with one method per route in the ownership matrix (health, systemInfo, wsTicket, events, console, logs, files, activity, settings, auth, sessions, instances, lifecycle, operations, plugins, players, snapshots, provisioning, java, baselines, projects, hub, eula, recovery).
- Consumes: daemon v1 API.

**Steps**
- [ ] Lockfile: commit `package-lock.json`, set `packageManager` in `package.json`, install with `npm ci`; `.gitignore` must not ignore the lockfile.
- [ ] Failing test `client.test.ts`: bearer on every request except `/health`; `pollOperation` until terminal; typed error envelope `{code, message, retryable, diagnostics}`; no credential in any URL.
- [ ] Failing test `ws.test.ts`: obtains a ticket over HTTP and sends it as the first frame; reconnect uses the last event cursor; never appends a token to the URL.
- [ ] Implement the client strictly from the matrix (screens may not invent ad hoc fetches) plus shared UI state helpers for loading/empty/denied/disconnected/stale.
- [ ] Run, expect pass: `npm test -- --run client ws`
- [ ] Commit: `feat(app-ui): add React skeleton, lockfile and typed daemon client`

### Task 23: P3.3 Dashboard, Instances and Agent Activity views

**Spec:** Â§16.1; C5 (events UI half of IMPL-10).

**Files**
- Create: `src/pages/Dashboard.tsx`, `src/pages/Instances.tsx`, `src/pages/AgentActivity.tsx`, `src/components/InstanceCard.tsx`
- Test: `src/pages/instances.test.tsx`, `src/pages/activity.test.tsx`

**Interfaces**
- Consumes: `createClient` (P3.2); `GET /instances`, `GET /activity`, `WS /events`.
- Produces: instance card props `{state, owner, ports, heapMB, uptime}`.

**Steps**
- [ ] Failing test `instances.test.tsx`: an instance card renders state, owner, ports and heap.
- [ ] Failing tests for loading, empty, denied and stale states; events disconnect â†’ stale banner and reconnect with cursor, missed events â†’ resync.
- [ ] Implement: dashboard summary, instance list with filter, activity feed (owner, session, action, state); hidden tabs Templates/Testing/Performance/Tests.
- [ ] Run, expect pass: `npm test -- --run instances activity`
- [ ] Commit: `feat(app-ui): add dashboard, instances and agent activity views`

### Task 24: P3.4 Instance detail: Overview, Console (xterm), Plugins, Files (RO), Players, Logs

**Spec:** Â§16.1, B12; H13.

**Files**
- Create: `src/pages/instance/Overview.tsx`, `Console.tsx`, `Plugins.tsx`, `Files.tsx`, `Players.tsx`, `Logs.tsx`, `src/components/ConsoleXterm.tsx`
- Test: `src/pages/instance/console.test.tsx`, `files.test.tsx`, `players.test.tsx`, `plugins.test.tsx`

**Interfaces**
- Consumes: `WS /instances/{id}/console/stream`, `GET /instances/{id}/logs`, `GET /instances/{id}/plugins`, `GET /instances/{id}/players`, `GET /instances/{id}/files`, `GET /instances/{id}/files/content`.
- Produces: console with search, history and input.

**Steps**
- [ ] Failing test `console.test.tsx`: streamed lines render into xterm; startup authenticates with a ticket; reconnect resumes from the last cursor; resize sends the terminal size; history is bounded.
- [ ] Failing test `files.test.tsx`: directory list and file read render; no destructive controls exist.
- [ ] Failing tests `players.test.tsx` / `plugins.test.tsx`: Players shows the defined source and an error state when offline; Plugins shows configured vs enabled plus readiness evidence.
- [ ] Implement the tabs; Logs paginates by cursor; Overview shows state, ports, java, heap.
- [ ] Run, expect pass: `npm test -- --run console files players plugins`
- [ ] Commit: `feat(app-ui): add instance detail tabs with ticket-authenticated xterm console`

### Task 25: P3.5 Create-instance wizard (full CreateRequest)

**Spec:** Â§16.1, Â§9.3; H13.

**Files**
- Create: `src/pages/CreateWizard.tsx`, `src/components/wizard/Steps.tsx`
- Test: `src/pages/create-wizard.test.tsx`

**Interfaces**
- Consumes: `GET /provisioning/providers`, versions/builds, `GET /java`, `POST /instances`.
- Produces: the full `CreateRequest` payload (never owner/migration fields).

**Steps**
- [ ] Failing test: walks software â†’ version â†’ channel â†’ Java (bytecode floor) â†’ memory â†’ port â†’ plugin sets (named sets + include/exclude) â†’ world source â†’ lifetime policy â†’ review; shows the ALPHA warning; shows `Java 25 required by attached jars`.
- [ ] Implement ordered steps; admin sees category/lifetime policy controls; agent UI always sends temporary; world source `fresh|seed|snapshot|baseline`; review shows the exact request JSON.
- [ ] Run, expect pass: `npm test -- --run create-wizard`
- [ ] Commit: `feat(app-ui): add create wizard with plugin sets and lifetime policy`

### Task 26: P3.6 EULA dialog + RECOVERED confirm dialog

**Spec:** Â§11, Â§17, Â§16.1; C6.

**Files**
- Create: `src/components/EulaDialog.tsx`, `src/components/RecoveredDialog.tsx`
- Test: `src/components/dialogs.test.tsx`

**Interfaces**
- Consumes: `GET /eula`, `POST /eula/accept`, `GET /recovery`, `POST /recovery/confirm` (admin credential only).

**Steps**
- [ ] Failing test: blocks start until RECOVERED is confirmed; accept is hidden for agent credentials; RECOVERED_REBUILD is displayed differently from RECOVERED; unresolved port conflicts are listed and start stays blocked.
- [ ] Implement and pass: `npm test -- --run dialogs`
- [ ] Commit: `feat(app-ui): add EULA and RECOVERED confirmation dialogs`

### Task 27: P3.7 Projects/Builds page + deploy control

**Spec:** Â§16.1, Â§13; H12.

**Files**
- Create: `src/pages/Projects.tsx`, `src/components/DeployControl.tsx`
- Test: `src/pages/projects.test.tsx`

**Interfaces**
- Consumes: `GET /projects`, `POST /projects/{id}/build`, `POST /instances/{id}/deploy`, `GET /operations/{id}`.

**Steps**
- [ ] Failing test: build starts an operation and polls it; a 403 for an agent without `allow_build` renders as denied; deploy control lists only registered build outputs and target instances the principal may deploy to.
- [ ] Implement the page and deploy control (instance + artifact selection, operation progress, failure detail).
- [ ] Run, expect pass: `npm test -- --run projects`
- [ ] Commit: `feat(app-ui): add projects/builds page and deploy control`

### Task 28: P3.8 System view: Java, downloads and settings

**Spec:** Â§16.1, Â§17; H12.

**Files**
- Create: `src/pages/System.tsx`
- Test: `src/pages/system.test.tsx`

**Interfaces**
- Consumes: `GET /java`, `POST /java/install`, `GET /settings`, `PATCH /settings`, `GET /provisioning/providers`.

**Steps**
- [ ] Failing test: Java runtimes list; install is admin-only; settings load with secrets redacted, an invalid patch shows field errors, a valid patch re-renders the saved values; agent sees read-only/denied states.
- [ ] Implement the tabs (Java / Downloads info / Settings).
- [ ] Run, expect pass: `npm test -- --run system`
- [ ] Commit: `feat(app-ui): add system view for Java, downloads and settings`

### Task 29: P3.9 Browser UI fallback (B24, executed when the Wails spike was marginal)

**Spec:** Â§5, Â§22; B24; H2; **owns:** IMPL-30.

**Files**
- Modify: `internal/daemon/api/server.go` (serve the built frontend)
- Create: `docs/browser-ui.md`
- Test: `internal/daemon/api/browser_test.go`

**Interfaces**
- Consumes: the same React build as the Wails app; ticket-based WS auth.
- Produces: `http://127.0.0.1:<daemon_port>/app/` served UI with the MVP admin operations.

**Steps**
- [ ] Gate: executes only when P0.4 recorded the Wails spike as marginal; when it was a clear go, record "not required" and skip.
- [ ] Failing test (IMPL-30) `TestBrowserFallbackServesAppAndCoreOps`: with the fallback enabled, `/app/` serves the bundle; a browser session can perform the documented MVP admin operations (create/start/stop via the API with ticket WS auth) against a test daemon.
- [ ] Implement static serving with the loopback Host/Origin policy and no token in URLs.
- [ ] Run, expect pass: `go test ./internal/daemon/api -run TestBrowserFallback`
- [ ] Commit: `feat(daemon): serve the browser UI fallback when Wails is marginal`

---

## Phase P4 â€” MCP + minimum Craftwire

Exit: an agent drives an instance via MCP; the three Craftwire negative tests pass against the real hub.

### Task 30: P4.1 MCP stdio proxy + owner isolation through the real daemon API

**Spec:** Â§16.3, Â§7 sessions, R4; A7; C3/H14.

**Files**
- Create: `internal/mcp/proxy.go`, `internal/mcp/tools.go`, `cmd/mctest/mcp.go`
- Test: `internal/mcp/proxy_test.go`, `internal/mcp/isolation_test.go`

**Interfaces**
- Produces: `Run(ctx context.Context, in io.Reader, out io.Writer, client DaemonClient, credFile string) error`; the tool set exactly as design Â§16.3 (`mctest_servers_*`, `mctest_server_*`, console/logs, projects, java list, environments, diagnostics, activity, hub status).
- Consumes: `POST /sessions`, `POST /sessions/{id}/close`, daemon v1 API.

**Steps**
- [ ] Failing test `TestProxySessionLifecycle`: startup registers `POST /sessions`; every request carries `X-Mctest-Session`; stdio EOF closes the session.
- [ ] Failing test `TestNoAdminToolsExposed`: no `mctest_java_install`, `mctest_hub_ensure`, `mctest_eula_accept`, `mctest_settings_patch`, `mctest_shell`, and no tool outside the design list.
- [ ] Failing integration tests against a **real test daemon** (H14):
  - agent create persistent/global â†’ `FORBIDDEN_SCOPE`;
  - list/get another agent's instance â†’ denied without leaking existence or metadata;
  - poll another owner's operation â†’ denied;
  - read another owner's console/logs/activity â†’ denied;
  - list/inspect/restore another owner's baselines â†’ denied;
  - revoke the credential while the proxy session is live â†’ next call fails and the session closes;
  - console exec is audited with credential/session/instance/action;
  - tool input cannot override `owner`, `category`, `credential`, `session` or `migration` (extra fields are rejected, and the service sees only authenticated values).
- [ ] Implement with the MCP Go SDK v1.9.1 stdio transport; register the session at startup; pass `X-Mctest-Session`; never accept owner from tool input; bounded log chunks (200 default, 2000 max); bounded operation wait.
- [ ] Run, expect pass: `go test ./internal/mcp -run 'TestProxy|TestNoAdminTools|TestAgentIsolation|TestRevocation|TestAudit|TestNoOverride'`
- [ ] Commit: `feat(mcp): add stdio proxy with sessions and owner-isolated tools`

### Task 31: P4.2 OpenCode MCP config wiring note

**Spec:** Â§16.3, Â§7; A6.

**Files**
- Create: `docs/opencode-mcp-setup.md`
- Test: `docs/mcpdoc_test.go`

**Interfaces**
- Produces: the exact `opencode.json` MCP entry (`command: ["mctest","mcp"]`, `MCTEST_CREDENTIAL_FILE`, `MCTEST_DAEMON_URL`).

**Steps**
- [ ] Failing test `TestDocumentedMCPEntry` parses the JSON block: command is `mctest mcp`; `MCTEST_CREDENTIAL_FILE` points at `credentials\agents\`.
- [ ] Write the doc for `C:\Projects\.opencode\opencode.json` (MC MCPs only load under `C:\Projects`; the daemon is location-independent) and note that the proxy gets only its own token.
- [ ] Run, expect pass: `go test ./docs -run TestDocumentedMCPEntry`
- [ ] Commit: `docs: document the OpenCode MCP proxy entry`

### Task 32: P4.3 Craftwire hub integration, per-agent hub tokens, capability audit

**Spec:** Â§12.2, R16/R21; H15; **owns:** IMPL-26; **Review Focus:** RF5.

**Files**
- Create: `internal/daemon/hub/hub.go`, `internal/daemon/hub/tokens.go`, `internal/instance/craftwire.go`, `docs/craftwire-capability-audit.md`
- Create: `internal/store/migrations/0006_catalog_compat_seed.sql`
- Test: `internal/daemon/hub/hub_test.go`, `internal/daemon/hub/tokens_test.go`, `internal/instance/craftwire_test.go`

**Interfaces**
- Produces: `(*Hub) Status`, `(*Hub) Ensure`, `(*AgentHubTokens) Issue/Rotate/Revoke`, `(*Craftwire) InstanceName() string`, `(*Craftwire) WriteConfig(inst Instance, toggles Toggles) error`
- Consumes: `Config`, `Instance`, `Readiness`, `Credential`.

**Steps**
- [ ] Failing test (IMPL-26) `TestEnsureIsSerialized`: N concurrent `Ensure` calls â†’ exactly one hub spawn; the rest observe it; a mutex plus a port/process re-check under the lock.
- [ ] Failing test (IMPL-26) `TestEnsureHubExitsImmediately`: the spawned hub exits â†’ `Ensure` reports unhealthy with the exit code, bounded, no infinite respawn.
- [ ] Failing test (IMPL-26) `TestIncompatibleVersionOnPort`: a listener answers with a different hub version â†’ `Ensure` refuses to spawn/kill and reports the version.
- [ ] Failing test (IMPL-26) `TestUnownedListenerNeverKilled`: a foreign process on 7777 â†’ `Status` reports not owned; `Ensure` refuses; the process is never killed; ownership uses PID + exe + creation time + a version handshake, never "port accepts TCP".
- [ ] Implement `Hub.Status/Ensure`: detect port/process/version; spawn detached `npx craftwire@0.11.2 serve` only when absent and verified; never embed the hub in the daemon.
- [ ] Failing test `TestAgentHubTokenLifecycle` (H15): `Issue` writes an ACL'd per-agent token file; `Rotate` invalidates the old token; `Revoke` (also called by credential revoke) removes it; the agent's MCP config receives the hub endpoint + its own token file, never the admin hub token.
- [ ] Implement per-agent hub credential issuance/storage/rotation/connection setup (not just per-instance config writing).
- [ ] Craftwire tests: instance name `<slot>-<shortid>` (never folder-derived); ephemeral toggles allow-eval/world-edit/bots OFF and secrets redacted; global follows the old profile; handshake probes `list_instances` and a failure is only a diagnostics warning (READY still reached).
- [ ] Seed compatibility metadata (Craftwire 0.11.2 documents 26.2/26.3 â†’ VERIFIED with evidence; 26.4 UNVERIFIED) and test the rows exist.
- [ ] Write `docs/craftwire-capability-audit.md`: tool groups classified (lifecycle-affecting / deploy-affecting / world-affecting / interaction / read-only), enforcement mechanism per group for agent hub tokens, unknown names marked VERIFY-IN-P4, residual gaps stated.
- [ ] Run, expect pass: `go test ./internal/daemon/hub ./internal/instance -run 'TestEnsure|TestIncompatible|TestUnowned|TestAgentHubToken|TestCraftwire'`
- [ ] Commit: `feat(craftwire): integrate the shared hub with per-agent tokens and an authority audit`

### Task 33: P4.4 Craftwire live negative tests against the real 0.11.2 hub

**Spec:** Â§12.2, R21; H15; **owns:** T17, IMPL-27.

**Files**
- Test: `internal/daemon/hub/craftwire_negative_test.go` (`//go:build live`)
- Create: `docs/probes/craftwire-negative/run.ps1` (live evidence script)
- Modify: `docs/craftwire-capability-audit.md` (recorded results)

**Interfaces**
- Consumes: the real hub 0.11.2, a real restricted agent hub token, per-instance config.
- Produces: recorded evidence that the three attacks fail on the actual product.

**Steps**
- [ ] Live test (IMPL-27, T17): with the real hub and a real restricted agent token, the agent attempts (1) stop the global instance, (2) stop another agent's instance, (3) deploy a jar â†’ all three must be denied by actual Craftwire 0.11.2.
- [ ] Record raw requests/responses in the audit doc; the hermetic fake test is supplementary only and is never cited as proof of the boundary.
- [ ] If the actual role/tool-group model cannot enforce a restriction: mark the unsupported dangerous tool groups unavailable for agent tokens and state in the audit that the boundary cannot be claimed safe from per-instance toggles alone unless those toggles demonstrably disable the exact bypass tools. No broad shared admin token is ever handed to agents.
- [ ] Run: `go test -tags=live ./internal/daemon/hub -run TestRealCraftwireAgentToken` plus `docs/probes/craftwire-negative/run.ps1`; both recorded.
- [ ] Commit: `test(craftwire): prove agent hub tokens cannot stop servers or deploy on the real hub`

---

## Phase P5 â€” Baselines, deploy, diagnostics

Exit: snapshot â†’ reset â†’ deploy cycle verified; artifact authority and build provenance are deterministic.

### Task 34: P5.1 Sanitization + atomic snapshot capture (server-root aware)

**Spec:** Â§14, R13/R28; B15/B16/B17; H16; **owns:** T12, IMPL-20; **Review Focus:** RF1 (half-copied baseline dir).

**Files**
- Create: `internal/baseline/snapshot.go`, `internal/baseline/manifest.go`, `internal/baseline/sanitize.go`, `internal/baseline/capture_external.go`, `internal/daemon/api/snapshots.go`, `internal/daemon/api/baselines.go`
- Create: `internal/store/migrations/0007_baselines.sql`
- Test: `internal/baseline/snapshot_test.go`, `internal/baseline/sanitize_test.go`

**Interfaces**
- Produces: `(*Baselines) CaptureStopped(ctx, instanceID, kind) (Baseline, error)`, `(*Baselines) CaptureExternalStopped(root string, profile CaptureProfile) (BaselineID, error)`, `SanitizeServer(serverRoot string, worldDirs, pluginDataDirs []string, allowed []Identity, usercache UsercacheReader) (SanitizeReport, error)`, `Identity`, `UsercacheReader`
- Consumes: `Instance` (STOPPED), `Open`, `ArtifactRefs.Add`.

**Steps**
- [ ] Failing test (T12, IMPL-20) `TestPluginDataLabelsPartiallySanitized`:
  ```go
  func TestPluginDataLabelsPartiallySanitized(t *testing.T) {
      inst := stoppedInstanceWith(t,
          worldDir("world", uuidsFor("AgentView", "qcart", "stranger")),
          pluginDataDir("plugins/Essentials/userdata/x.yml"))
      rep, err := SanitizeServer(inst.ServerDir(),
          []string{filepath.Join(inst.ServerDir(), "world")},
          []string{filepath.Join(inst.ServerDir(), "plugins", "Essentials")},
          []Identity{{Name: "AgentView"}, {Name: "qcart"}},
          usercacheFor("AgentView", "qcart"))
      if err != nil { t.Fatal(err) }
      if !rep.PartiallySanitized { t.Fatal("plugin data present must label PARTIALLY_SANITIZED") }
      if len(rep.UnsanitizedCategories) != 1 || rep.UnsanitizedCategories[0] != "Essentials:userdata" { t.Fatalf("categories=%v", rep.UnsanitizedCategories) }
      if hasPlayerFile(inst.ServerDir(), "stranger") { t.Fatal("stranger playerdata kept") }
  }
  ```
- [ ] Failing test `TestUnresolvableIdentityFailsClosed`: a requested identity missing from usercache â†’ error, capture aborts.
- [ ] Failing test `TestReportMatchesSnapshotContents` (not the live source): after the staging copy, a plugin dir created only in the live tree must not be reported; a file removed from the staging copy must not be listed. The report is computed from the staged snapshot.
- [ ] Failing test `TestSanitizerEdgeCases`: duplicate UUIDs in usercache, a name that changed UUID, corrupt `usercache.json` (fail closed), player files that map to no allowed identity (removed and counted).
- [ ] Implement `SanitizeServer`: sanitize vanilla `playerdata`, `stats`, `advancements` for allowed UUIDs only; fail closed on unresolvable identities; detect every plugin data dir included in the capture and list it as an unsanitized category; compute the report from the staged copy.
- [ ] Failing test `TestCaptureRequiresStopped`: a READY instance â†’ `INVALID_STATE`.
- [ ] Failing test `TestCaptureContentsAndAtomicity` (RF1): exact include roots copied (resolved world dirs, plugin data dirs, `server.properties`, `config\`, `ops.json`, manifest); jars excluded and recorded by name+sha256; every copied file hash-verified against the source; a killed copier leaves no half-registered row and the staging dir is discarded at startup.
- [ ] Implement capture: staging copy â†’ per-file hash verify â†’ atomic move into `baselines\<id>\` â†’ DB row in one transaction; manifest fields per Â§14.
- [ ] Failing test `TestCaptureExternalStoppedNeverUsesInstanceID`: `CaptureExternalStopped(oldRoot, profile)` works on a non-mctest folder (no instance row), refuses a root with a live lock/listener, and produces a READY baseline with verified hashes; no fake instance id is ever passed to `CaptureStopped`.
- [ ] Implement `CaptureExternalStopped` (migration-only) and wire the API `POST /instances/{id}/snapshot`, `GET/POST /baselines`, `GET /baselines/{id}`.
- [ ] Run, expect pass: `go test ./internal/baseline -run 'TestPluginData|TestUnresolvable|TestReportMatches|TestSanitizerEdge|TestCapture'`
- [ ] Commit: `feat(baseline): capture stopped servers atomically with honest sanitization reports`

### Task 35: P5.2 One artifact-reference authority, serialized GC, staged verify-first restore

**Spec:** Â§14, R13/R25; H17; **owns:** T8, T16, IMPL-21, IMPL-22; **Review Focus:** RF2.

**Files**
- Create: `internal/baseline/refs.go`, `internal/baseline/gc.go`, `internal/baseline/restore.go`, `internal/store/artifactrefs.go`, `internal/store/migrations/0007_baselines.sql` (artifact_refs table)
- Test: `internal/baseline/gc_test.go`, `internal/baseline/restore_test.go`

**Interfaces**
- Produces: `(*ArtifactRefs) Add(tx *sql.Tx, sha256, refType, refID string) error`, `(*ArtifactRefs) GC(ctx) ([]string, error)`, `(*Baselines) RestoreTo(ctx, baselineID, instanceID) error`
- Consumes: `Open`, `SafeDeleteTree`.

**Steps**
- [ ] Implement the single authority: `artifact_refs(sha256, ref_type, ref_id, UNIQUE(sha256, ref_type, ref_id))`. A mutable refcount and a filesystem scan are never two independent authorities; every producer (baseline, instance, `.bak`, staging capture, deploy staging) inserts a ref in a SQLite transaction.
- [ ] Implement GC in one `BEGIN IMMEDIATE` transaction: select unreferenced sha256s â†’ rename each file into `cache\trash\<sha>` inside the transaction scope â†’ commit â†’ delete trash after a grace period; a failed transaction renames back. No file is deleted while a reference transaction can commit.
- [ ] Failing test (T8) `TestCachePruneKeepsReferenced`: referenced sha (baseline + instance + `.bak`) survives; unreferenced deleted.
- [ ] Failing test (IMPL-21) `TestGCVersusRestoreSerialization`: two orders via hooks â€” GC begins before the restore ref commit, and the restore ref commits before GC scans. Result: either the restore wins and the artifact survives, or the restore fails cleanly with `RESTORE_FAILED` listing the sha and the target is byte-identical to before. Never a partially restored instance.
- [ ] Failing test `TestRestoreVerifyFirst`: missing artifact or sha mismatch â†’ `RESTORE_FAILED` with the sha list; the target is untouched.
- [ ] Failing test `TestDeployDuringGC`: a deploy ref committed while GC runs â†’ the artifact is not deleted.
- [ ] Failing test `TestCaptureStagingDuringGC`: refs are inserted when staging starts â†’ GC never deletes staged artifacts.
- [ ] Failing test (IMPL-22) `TestDiskFullDuringStaging`: inject a full disk while staging a snapshot/restore/deploy â†’ the prior baseline/target stays intact and partial staging is cleaned or reported.
- [ ] Failing test `TestInterruptedRestoreKeepsPriorTarget`: kill between staging and swap â†’ prior target intact, staging discarded on restart.
- [ ] Implement restore: stage the complete target in a temp dir â†’ verify every sha256 â†’ swap atomically (rename old aside, rename new in, delete old after) â†’ record refs in the same transaction that marks the baseline READY.
- [ ] Run, expect pass: `go test ./internal/baseline -run 'TestCachePrune|TestGC|TestRestore|TestDeployDuringGC|TestCaptureStaging|TestDiskFull|TestInterrupted'`
- [ ] Commit: `feat(baseline): serialize artifact GC with staged verify-first restores`

### Task 36: P5.3 Retention, purge and baseline metadata honesty

**Spec:** Â§14 retention, R13; B19; C7 (honest partial labels).

**Files**
- Modify: `internal/baseline/retention.go`
- Test: `internal/baseline/retention_test.go`

**Interfaces**
- Produces: `(*Retention) Prune(ctx) ([]string, error)`, `(*Retention) Purge(ctx, opts) error`

**Steps**
- [ ] Failing test `TestRetentionCapsCountAndDisk`: over both caps â†’ oldest first, never running/persistent data.
- [ ] Failing test `TestPreResetSafetySnapshotCountsAgainstCap`: the safety snapshot is counted and may evict the oldest baseline.
- [ ] Failing test `TestPartiallySanitizedIsVisible`: API/UI metadata for a PARTIALLY_SANITIZED baseline includes `unsanitized_categories`.
- [ ] Failing test `TestInterruptedDeletingRecovers`: a `DELETED`-in-progress row is reconciled on startup (refs released once, files deleted once).
- [ ] Implement and run: `go test ./internal/baseline -run 'TestRetention|TestPreReset|TestPartially|TestInterruptedDeleting'`
- [ ] Commit: `feat(baseline): enforce retention caps and expose partial sanitization honestly`

### Task 37: P5.4 Reset with complete preflight and safety snapshot

**Spec:** Â§14 reset, Â§17, R13/R28; H18; **owns:** T9, T21, IMPL-23; **Review Focus:** RF3.

**Files**
- Create: `internal/instance/reset.go`
- Modify: `internal/fsutil/safedelete.go` (only if reset needs a root-relative variant)
- Test: `internal/instance/reset_test.go`

**Interfaces**
- Produces: `(*Reset) WorldReset(ctx context.Context, instanceID string, clearPluginData bool, confirmPaths []string) error`, `(*Reset) PlanWorldDirs(serverDir, levelName string) ([]string, error)`
- Consumes: `SafeDeleteTree`, `Baselines.CaptureStopped`.

**Steps**
- [ ] Failing test (T9) `TestLevelNameEscapeRefusedBeforeDelete`: `withLevelName(`..\..\outside`)` â†’ `PATH_ESCAPE`; the outside marker survives.
- [ ] Failing test (T9) `TestWorldResetKeepsPluginsConfig`: deletes world+dims+logs; keeps `plugins`, `config`, `server.properties`, `ops.json`.
- [ ] Failing test `TestResetPreflight`: refuses when the server is not stopped, when the job membership is non-empty, when any of the three ports is occupied, when a safety snapshot cannot be created/verified, or when `clear_plugin_data` confirmation paths do not exactly match the computed dirs.
- [ ] Failing test (IMPL-23) `TestOneEscapingCandidateAbortsAll`: two candidate world dirs, one valid with a marker, one escaping â†’ preflight fails and the valid dir is untouched (no partial delete).
- [ ] Failing test `TestSafetySnapshotCreatedAndCounted`: the pre-reset snapshot exists, is verified, and counts against retention.
- [ ] Failing test `TestDeleteBoundaryPreservesWorldOnError`: a failure after the boundary reports what was deleted; a failure before it leaves the original world complete.
- [ ] Failing test (T21, RF3) `TestJunctionInsideWorldRemovedTargetIntact`.
- [ ] Implement `PlanWorldDirs`: read `level-name` from `server.properties`; enumerate existing dimension dirs (`<level>`, `<level>_nether`, `<level>_the_end`), every world listed in `bukkit.yml` `worlds:`, and the configured world container; canonicalize and validate each inside `instances\<id>\server\`; no `world*` glob. Document the discovery rules in the method comment.
- [ ] Implement `WorldReset`: preflight (stopped, job empty, ports free, safety snapshot, all paths validated) â†’ delete resolved dirs via `SafeDeleteTree(serverDir, â€¦)` â†’ optional `clear_plugin_data` for the exact confirmed dirs.
- [ ] Run, expect pass: `go test ./internal/instance -run 'TestLevelName|TestWorldReset|TestResetPreflight|TestOneEscaping|TestSafetySnapshot|TestDeleteBoundary|TestJunction'`
- [ ] Commit: `feat(instance): reset worlds behind a full preflight and a safety snapshot`

### Task 38: P5.5 Project build provenance and deploy rollback

**Spec:** Â§13, Â§9.3; R3/R15; B20; H20; **owns:** T5, T10, IMPL-02, IMPL-24, IMPL-25.

**Files**
- Create: `internal/project/registry.go`, `internal/project/build.go`, `internal/project/deploy.go`, `internal/project/artifact.go`, `internal/daemon/api/projects.go`
- Test: `internal/project/build_test.go`, `internal/project/deploy_test.go`

**Interfaces**
- Produces: `(*Projects) Build(ctx, id) (BuildArtifact, error)`, `(*Projects) Deploy(ctx, instanceID, jarPath string) error`, `BuildArtifact`
- Consumes: `Config.ProjectRegistry` (`{dir, task, jar_glob, timeout}`), `EffectiveMaxClassMajor`, `Lifecycle.Start/Stop`, `winproc.Launch`, `ArtifactRefs.Add`, `PrincipalFrom`.

**Steps**
- [ ] Failing test (T10) `TestAgentBuildNeedsAllowBuild`: agent without the flag â†’ `FORBIDDEN_SCOPE`; with it â†’ build runs. There is no `BuildAs`; the principal comes from the context.
- [ ] Failing test (IMPL-24) `TestExactlyOneNewArtifact`: snapshot candidate identities (path+size+mtime+sha256) before the build; after success exactly one candidate must be newly produced or changed, inside the registered project root; 0 or >1 â†’ fail (`AMBIGUOUS_BUILD_OUTPUT`) and never deploy a stale jar.
- [ ] Define and test build mode: registry `task` (default `build`; `clean build` available for stale-output projects), timeout, and ambiguity handling.
- [ ] Failing test (IMPL-02) `TestDaemonShutdownDuringBuildKillsTree`: Gradle (fake long-running wrapper that spawns a child) under the same `winproc` containment â†’ shutdown/timeout terminates the whole tree; no descendant survives.
- [ ] Failing test `TestBuildLogsAreBoundedAndRedacted`: a huge log is capped; token-like values and env secrets are redacted in the operation record.
- [ ] Failing test `TestProjectPathValidation`: a registry dir through a reparse point to outside is rejected.
- [ ] Failing test `TestMaxConcurrentBuildsIsOne`: two concurrent builds â†’ at most one Gradle process; the second waits or is queued.
- [ ] Failing test `TestDeployProvenance`: only a registered build output (recorded sha256) is accepted; an arbitrary path is rejected (unless the separate approved custom-JAR route is used).
- [ ] Failing test `TestDeployReplacesSamePluginAtomically`: copy to a temp name + rename; the previous jar is kept as `.bak` (a ref in artifact_refs); a same-name plugin is replaced, never duplicated.
- [ ] Failing test (IMPL-25) `TestFirstDeployFailsEnableWithoutBak`: no prior `.bak` exists and the plugin fails to enable â†’ the new jar is removed and the instance returns to a defined state (restart back or FAILED with a report; no bogus `.bak` restore).
- [ ] Failing test `TestRollbackFailureIsReported`: restoring `.bak` fails â†’ `DEPLOY_ROLLBACK_FAILED` with exact paths and instance state; the failure is never hidden.
- [ ] Failing test `TestDeployPrincipalAndOwnership`: an agent deploying to another owner's or a persistent instance â†’ `FORBIDDEN_OWNER`/`FORBIDDEN_SCOPE` at the service layer.
- [ ] Failing test (T5) `TestDeployBytecodeFloor`: Java 25 bytecode on a Java 21 runtime â†’ `BYTECODE_INCOMPATIBLE`; accepted after switching to Java 25 (rechecks the final artifact with `EffectiveMaxClassMajor`).
- [ ] Implement: build â†’ provenance selection â†’ bytecode â†’ deploy â†’ full restart â†’ required plugin enable verification; rollback on failure.
- [ ] Run, expect pass: `go test ./internal/project`
- [ ] Commit: `feat(project): build with deterministic provenance and deploy with complete rollback`

### Task 39: P5.6 Diagnostics, doctor, bounded log search, startup timing

**Spec:** Â§15, Â§6.1.

**Files**
- Create: `internal/daemon/diagnostics.go`, `internal/daemon/api/diagnostics.go`
- Create: `internal/store/migrations/0008_startup_runs.sql`
- Test: `internal/daemon/diagnostics_test.go`

**Interfaces**
- Produces: `(*Diagnostics) Doctor(ctx, instanceID) (DoctorReport, error)`, `(*Diagnostics) SearchLogs(ctx, instanceID, query string, cursor int64) (LogChunk, error)`
- Consumes: `Open`, `Hub.Status`, `JavaMgr.Detect`, `PortManager`.

**Steps**
- [ ] Failing test `TestDoctorReportsEachCheck`: checks `db_integrity`, `ports`, `java`, `hub`, `disk_budget` each present with status+detail.
- [ ] Failing test `TestStartupTimingPersisted`: one row per run with millis â‰¥ 0.
- [ ] Implement bounded log search and startup timing (STARTING until all checks pass, persisted per run).
- [ ] Run, expect pass: `go test ./internal/daemon -run 'TestDoctor|TestStartupTiming'`
- [ ] Commit: `feat(daemon): add doctor, bounded log search and startup timing`

---

## Phase P6 â€” Migration

Exit: Â§18 gates green, cutover saga complete, old folder deleted, docs updated. A3 stands: deletion happens immediately after the final smoke; no quarantine.

### Task 40: P6.1 Migration preflight inventory and edit checklist

**Spec:** Â§18 P6 preflight, B21; H21; Â§4 items 1/17.

**Files**
- Create: `docs/migration-preflight.md`, `tools/check-preflight.ps1`
- Test: `tools/check-preflight.ps1`

**Interfaces**
- Produces: one row per hit (file:line, category, action `edit|retire|keep-historical`) consumed by P6.7; the final assertion that no active reference remains.

**Steps**
- [ ] Grep and record every reference to the old paths (`global-test-server-26.3`, `TestServer.ps1`, `start-*.cmd`, `TestServerWorktree.ps1`, the legacy chat-bridge path) in: scheduled tasks; `restart-opencode.ps1`; OpenCode MCP configs (`C:\Projects\.opencode\`, global config); `GLOBAL_TEST_SERVER.md`; `AGENTS.md` (global and project); any other launcher or script.
- [ ] Failing check `tools/check-preflight.ps1`: every hit has a row with an action, and there is no unaccounted reference; `keep-historical` rows must name the document and why it is historical.
- [ ] Run, expect fail: `powershell -File tools/check-preflight.ps1` (doc missing).
- [ ] Write `docs/migration-preflight.md` with the complete inventory (do not stop at the categories listed above).
- [ ] Run, expect pass: `powershell -File tools/check-preflight.ps1`
- [ ] Commit: `docs: record the complete migration preflight and edit checklist`

### Task 41: P6.2 Provision the new global instance on a locked migration slot

**Spec:** Â§18 step 1, Â§10.5; R2; C2.

**Files**
- Create: `cmd/mctest/migrate.go`, `internal/daemon/migration/provision.go`
- Test: `internal/daemon/migration/provision_test.go`

**Interfaces**
- Produces: `(*Migrator) ProvisionGlobal(ctx) (Instance, error)`
- Consumes: `Lifecycle.Create` (internal migration principal), `PortManager.AllocateTx`.

**Steps**
- [ ] Failing test `TestMigrationSlotNeverHardcoded`: old server holds 25566 â†’ the new global gets a normal pool slot with game `25566+slot`, DeveloperMCP `25374+slot`, Paper WS `25575+slot`; plugins and `eula.txt` exist.
- [ ] Failing test `TestMigrationSlotIsLockedAgainstCreates`: while the migration reservation exists, concurrent ordinary creates are allocated around it and can never take the migration slot; after abort or completion the slot is released exactly once.
- [ ] Implement the persisted migration reservation row (excluded by `ReserveCreateTx`) and `ProvisionGlobal`: Paper 26.3 latest-stable, Zulu 25, bridges+utility sets, old `server.properties` profile, whitelist off, ops trimmed. `Migration` is set only through `WithInternalPrincipal`, never by an agent.
- [ ] Run, expect pass: `go test ./internal/daemon/migration -run 'TestMigrationSlot'`
- [ ] Commit: `feat(migration): provision the new global on a locked migration slot`

### Task 42: P6.3 Verification gates (jar-load gate, Craftwire, DeveloperMCP, deploys A/B/C, capability enumeration)

**Spec:** Â§18 step 2; A1; R17.

**Files**
- Create: `internal/daemon/migration/gates.go`
- Modify: `cmd/mctest/migrate.go` (`migrate gates`)
- Test: `internal/daemon/migration/gates_test.go`

**Interfaces**
- Produces: `(*Gates) RunAll(ctx) ([]GateResult, error)`; each result records evidence (log lines, ports, hashes).
- Consumes: `Readiness.Assess`, `Hub.Status`, `Projects.Build/Deploy`, `JavaMgr`.

**Steps**
- [ ] Failing test `TestFailingJarBlocksCutover`: a failing jar â†’ `AllGreen()` false and the jar named in the report (never silently dropped).
- [ ] Failing test `TestMinecraftMCPInspectionEnumeration`: each remaining inspection capability is proven by test, else the jar is dropped from the default bridge set.
- [ ] Implement the gate runner: clean boot; every bridged/utility/project jar loads+enables (Craftwire, DeveloperMCP, minecraft-mcp-paper, packetevents, WorldEdit, WorldGuard, Multiverse, Citizens, BetterModel, pvp-core, login-core, battlegrounds-core); Craftwire `list_instances` + `server_info`; DeveloperMCP port reachable; deploy A/B/C; qcart join (operator-confirmed and recorded with the exact evidence).
- [ ] Run, expect pass: `go test ./internal/daemon/migration -run 'TestFailingJar|TestMinecraftMCP'`
- [ ] Commit: `feat(migration): add the gate runner with recorded evidence`

### Task 43: P6.4 Cutover saga as a durable state machine with tested recovery at every step

**Spec:** Â§18 step 3, R22; A3; C2/H6; **owns:** T2, T18, IMPL-28.

**Files**
- Create: `internal/daemon/migration/saga.go`, `internal/daemon/migration/journal.go`
- Create: `internal/store/migrations/0009_migration.sql`
- Test: `internal/daemon/migration/saga_test.go`

**Interfaces**
- Produces: `(*Saga) Run(ctx, opts RunOptions) error`, `(*Saga) Resume(ctx) error`, `(*Saga) Rollback(ctx) error`, `(*Saga) Decide(ctx, d Decision) error`
- Consumes: `ProvisionGlobal`, `ReassignGlobalTx`, `CaptureExternalStopped`, `RestoreTo`, `Lifecycle.Stop/Start`, `BridgeSwitcher` (implemented by P6.5), `OldFolderDeleter` (implemented by P6.6).

**Durable steps (each row is a persisted record with pre/postconditions and a journal entry before and after every external side effect):**

| # | Step | Precondition | Postcondition / verify | Failure branch |
|---|---|---|---|---|
| S0 | `preflight` | gates green, migration slot held, old root + new instance present | all references recorded | abort; slot freed |
| S1 | `stop_old` | S0 | old process exited, 25566 free; `old_stopped_at` persisted (**commit point**) | restart old if it did not stop cleanly, verify, then abort |
| S2 | `capture_old` | S1 | `CaptureExternalStopped(oldRoot, profile)` â†’ baseline READY, all hashes verified | rollback (restart old) or forward per persisted decision |
| S3 | `restore_new` | S2 | staged restore verified into the new global | same |
| S4 | `reassign_slot0` | S3 | DB ports row = slot 0 (game/devmcp/paperws); migration slot freed | reconcile DB, `server.properties`, DeveloperMCP config, Paper WS config, Craftwire instance name; then retry or rollback |
| S5 | `update_server_properties` | S4 | `server-port=25566` in the file | same |
| S6 | `update_bridge_configs` | S5 | DeveloperMCP port 25374; Paper WS 25575; Craftwire instance name rewritten and old name deregistered | same |
| S7 | `start_new` | S6 | process READY on 25566 | restore old service or finish forward per persisted decision |
| S8 | `final_smoke` | S7 | boot + join on 25566 | same |
| S9 | `chat_bridge` | S8 | **P6.5's** `ChatBridge.Switch` verified (inbox append); the saga records the verified result only | rollback the bridge (P6.5), then rollback the saga or forward |
| S10 | `delete_old` | S9, `--confirm` given | **P6.6's** `DeleteOld` executed; `delete_committed_at` persisted (**irreversible boundary**) | after this, rollback is refused and the report says the irreversible boundary has passed |

**Steps**
- [ ] Failing test (T18) `TestAbortBeforeCommitLeavesOldRunning`: fail at S0/S2-before-S1 â†’ old server untouched, migration slot freed.
- [ ] Failing test `TestJournalResumeInspectsActualState`: kill the daemon between the journal-before and journal-after of S4 â†’ on restart the saga inspects actual files/processes/ports/DB and either resumes forward or rolls back; it never assumes the old process is still running.
- [ ] Failing test (IMPL-28) `TestRecoveryAfterOldStop`: fail after S1 â†’ the persisted decision drives either restart-old (verified running) or resume-forward; both deterministic.
- [ ] Failing test (IMPL-28) `TestRecoveryAfterSnapshot`: fail after S2 â†’ baseline is either reused idempotently or discarded, never duplicated.
- [ ] Failing test (IMPL-28) `TestRecoveryAfterSlotReassignment`: fail after S4 â†’ DB slot, `server.properties`, DeveloperMCP config, Paper WS config and Craftwire instance name are reconciled to one consistent state before any retry.
- [ ] Failing test (IMPL-28) `TestRecoveryAfterNewStart`: fail after S7 â†’ either the old service is restored or forward recovery completes; the decision is persisted.
- [ ] Failing test `TestRollbackRefusedAfterDeletion`: after S10 â†’ `Rollback` returns an irreversible-boundary error.
- [ ] Failing test (T2) `TestCutoverDryRun`: full run against fakes â†’ global serves 25566, migration slot freed, deletion only after the final smoke.
- [ ] Implement `RunOptions{ConfirmDelete bool}`: the confirmation is consumed up front (or once at the S8â†’S9 gate). After the smoke the saga proceeds immediately; it may not park indefinitely between smoke and deletion. An operator abort at the gate is an explicit rollback decision, persisted.
- [ ] Implement `Resume` (journal + real-state inspection), `Rollback` (reverse S9 bridge â†’ S7 stop new â†’ reverse S4: old returns to slot 0 and the new global is reallocated an ephemeral slot by the normal pool allocator, never hardcoded â†’ restart old), and `Decide` (one persisted choice).
- [ ] Run, expect pass: `go test ./internal/daemon/migration -run 'TestAbort|TestJournal|TestRecoveryAfter|TestRollbackRefused|TestCutoverDryRun'`
- [ ] Commit: `feat(migration): run cutover as a journaled saga with tested recovery branches`

### Task 44: P6.5 Chat-bridge switch and rollback (sole owner)

**Spec:** Â§18 step 8/9, Â§19, A8; H22; **owns:** IMPL-29.

**Files**
- Create: `internal/daemon/migration/bridge.go`, `docs/migration-chat-bridge.md`, `tools/check-chat-bridge.ps1`
- Test: `internal/daemon/migration/bridge_test.go`

**Interfaces**
- Produces: `(*ChatBridge) Switch(ctx) error`, `(*ChatBridge) Rollback(ctx) error` (the saga's S9 calls these; no other task owns the switch)
- Consumes: process identity of the legacy bridge and `C:\Projects\chat-bridge\launch.ps1`.

**Steps**
- [ ] Failing check `tools/check-chat-bridge.ps1`: at most one bridge runs and `qcart-inbox.jsonl` was appended after the switch.
- [ ] Failing test `TestSwitchPersistsRecordAndIdentity`: a persisted switch record `{oldIdentity, newIdentity, phase}`; the old process is stopped only when its PID+exe+creation time match; the new one is started and verified.
- [ ] Failing test `TestSwitchProvesInboxAppend`: a test message must appear in `qcart-inbox.jsonl`; "process started" is not success.
- [ ] Failing test (IMPL-29) `TestNewBridgeFailureRestoresOld`: new process fails verification before deletion â†’ old bridge is restarted and verified; both are never running at any instant (asserted at each stage).
- [ ] Implement switch/rollback with a mutex + process checks; the saga records only the verified result and cannot mark S9 complete otherwise.
- [ ] Run, expect pass: `go test ./internal/daemon/migration -run 'TestSwitch|TestNewBridge' ; powershell -File tools/check-chat-bridge.ps1`
- [ ] Commit: `feat(migration): switch the chat bridge with a tested rollback path`

### Task 45: P6.6 Delete the old folder (exact trusted parent, manual confirm)

**Spec:** Â§18 step 9, A3/L4; H19; Â§4 item 16.

**Files**
- Create: `internal/daemon/migration/delete.go`
- Modify: `cmd/mctest/migrate.go` (`migrate delete-old --confirm`)
- Test: `internal/daemon/migration/delete_test.go`

**Interfaces**
- Produces: `(*Migrator) DeleteOld(ctx, confirm bool) error`
- Consumes: saga state (S9 complete), `SafeDeleteTree`.

**Steps**
- [ ] Exact paths: trusted parent `C:\Tools`, target `C:\Tools\global-test-server-26.3` (Â§17/Â§18). The call is `SafeDeleteTree("C:\\Tools", "C:\\Tools\\global-test-server-26.3")`.
- [ ] Failing test `TestDeleteRequiresConfirmAndGates`: refuses before S9; refuses without `--confirm`; after both, the target is gone and a sibling `C:\Tools\global-test-server-26.3-old` (test fixture) is untouched.
- [ ] Failing test `TestDeleteReportsRetiredLaunchers`: `TestServer.ps1`, `start-*.cmd`, `TestServerWorktree.ps1` are reported (not silently skipped) as part of the step.
- [ ] Implement: the confirmation is the saga's recorded `--confirm` (A3: immediately after the smoke), never an indefinite holding state; deletion uses `SafeDeleteTree` with the parent above.
- [ ] Run, expect pass: `go test ./internal/daemon/migration -run TestDelete`
- [ ] Commit: `feat(migration): delete the old server folder only after confirmed gates`

### Task 46: P6.7 Docs update and final reference assertion

**Spec:** Â§18 step 4; H21; Â§4 items 1/17.

**Files**
- Modify: `README.md` (created in P0.1), `C:\Projects\GLOBAL_TEST_SERVER.md`, `C:\Projects\AGENTS.md`, every active reference row from P6.1
- Test: `tools/check-docs.ps1`

**Interfaces**
- Produces: updated docs referencing mctest ports/ownership; `TestServer.ps1` â†’ mctest daemon; no active old-path reference remains.

**Steps**
- [ ] Failing check `tools/check-docs.ps1`: no active launcher/config/task reference points at the retired folder; historical-doc references are allowed only when explicitly marked historical; the required mctest facts (`24817`, `25566`, `mctest daemon`) are present in `GLOBAL_TEST_SERVER.md`/`AGENTS.md`.
- [ ] Run, expect fail: `powershell -File tools/check-docs.ps1`
- [ ] Edit every active reference from the P6.1 checklist (scheduled tasks, `restart-opencode.ps1`, OpenCode MCP configs, `GLOBAL_TEST_SERVER.md`, `AGENTS.md`, other launchers) and mark intentionally kept historical docs.
- [ ] Expand the repository `README.md` (build, run, data root, migration note).
- [ ] Run, expect pass: `powershell -File tools/check-docs.ps1`
- [ ] Commit: `docs: update all active references and the repo README for mctest`

---

## Out of Scope

P7 (advanced Craftwire polish: hub role/tool-group restrictions from the P4 audit, scenario reuse, eval toggles) and P8+ (other providers after endpoint verification, scenario engine/reports, performance baselines, Docker backend, CI headless) are not in this plan (design Â§20, Â§3).

## Implementation-readiness gates

The plan is approved for implementation only when all of these hold:

1. **All C1â€“C7 resolved:** C1 â†’ P0.5 proof + P1.4 winproc; C2 â†’ P6.4 saga state machine + P5.1 external capture + P6.2 slot lock + P6.5 bridge owner; C3 â†’ P1.2 principal + P1.5 service authz; C4 â†’ P1.5 `ReserveCreateTx` + P5.5 build semaphore; C5 â†’ route matrix + P1.7 WS ticket; C6 â†’ P1.1 backup + P1.8 recovery; C7 â†’ design reconciliation (R29/T24) + P1.6.
2. **All H1â€“H23 have explicit tasks/tests:** see the Revision summary; every row names a task and the named test lives in the Acceptance test registry or the task.
3. **Every API route has an owner:** all 50 rows of the Route ownership matrix name one task, one source file and at least one test; no consumer assumes an unowned route.
4. **Every migration failure branch has a tested recovery outcome:** S0â€“S10 in P6.4 each have a failure branch and a named test (T18, IMPL-28, plus the journal resume test).
5. **No task consumes an API/schema/route/service with no earlier owner:** see the Dependency note.

## Revision summary

| Finding | What changed | Task(s) |
|---|---|---|
| C1 | `winproc.Launch` abstraction (CreateProcessW suspended, explicit stdio handle list, job assign, resume, close thread, retain process+job); the same abstraction for Gradle; a real Windows proof before P1 | P0.5, P1.4, P5.5 |
| C2 | Migration saga as a durable named-step state machine with pre/postconditions and journaling; `CaptureExternalStopped` for the legacy source; failure branches incl. all-port/config/Craftwire-name reconciliation; migration slot locked; chat bridge owned by P6.5; A3 confirm reconciled with immediate deletion | P5.1, P6.2, P6.4, P6.5 |
| C3 | Single `Principal` type + ctx setter/getter; all authorization in service methods; category/policy/TTL/owner/session in DB and type; agent cannot set persistent/Migration/owner; admin temp semantics; service-level principal tests; `BuildAs` removed | P1.2, P1.5, P4.1, P5.5 |
| C4 | `ReserveCreateTx` in one SQLite transaction considering active instances, pending creates, reservations, heap+non-heap, disk, instance cap and RAM/disk thresholds; autostart semantics; start recheck; idempotent release; `max_concurrent_builds=1` enforced; global-limit concurrency tests | P1.5, P2.5, P5.5 |
| C5 | Route ownership matrix for every Â§6.1 endpoint plus additions; WS ticket auth (no query token); Host/Origin policy per runtime; event cursors/replay/resync/backpressure; size limits; HTTP+service permission tests | P1.7, P3.1, P3.2, P3.3, P3.4, and every route owner |
| C6 | Real backup policy (unique naming, integrity gate, retention, timer test, restore quiesce/sidecars/reopen); first-run vs missing-existing DB; recovery priority; salvage semantics; durable report; RECOVERED vs RECOVERED_REBUILD; start gating | P1.1, P1.8 |
| C7 | Design reconciliation section; v3 R19 already covers stop semantics; design amended with R29/T24 for per-category defaults and log-based player presence; all four policies tested | P1.6 + design amendment |
| H1 | P0.3 is a real `_test.go` file run with `go test -tags=probe`; per-probe PASS/404/NOT RUN recorded; a 404 is not proof | P0.3 |
| H2 | P0.4 tests actual tray/single-instance/binding behavior plus a manual checklist (no "expect fail" build); the B24 browser fallback is a real deliverable | P0.4, P3.9 |
| H3 | Backup naming, URI/DSN escaping, failure cleanup, integrity verification, retention, restore semantics, Close/quiesce contract | P1.1 |
| H4 | Credential row queried through SQLite (WAL), db+wal+backup scanned, revoke/rotate incl. a registered session, boundary documented, MCP gets only its own token | P1.2, P4.1 |
| H5 | 8 total slots incl. slot 0 stated; UNIQUE on every port column; independent connections; persistence; release after deletion; foreign claim per port; owner fallback; GOPL syntax fixed | P1.3 |
| H6 | Durable destroy-after-stop intent, idempotent resume, CLEANUP_FAILED, restart as one operation | P1.5 |
| H7 | Full cleanup model tests incl. `Players (int, error)` | P1.6 |
| H8 | HTTPS-only + host/redirect policy, timeouts, max sizes, `.part` + atomic rename, retries, cleanup, safe ZIP extraction, disk preflight | P2.1, P2.2 |
| H9 | Complete pinned seed, checksum invalidation, duplicate/conflict rejection, depend/softdepend, explicit metadata errors, named-set resolver | P2.3 |
| H10 | Multi-release effective class set, malformed/encrypted/oversized/nested behavior, final artifact recheck | P2.3, P5.5 |
| H11 | Startup deadline, stabilization window, enable-then-disable, rotation-aware offsets, name normalization, depend semantics, protocol health, Craftwire disabled, exit during readiness, conservative ambiguity | P2.5 |
| H12 | Projects/Builds page, System view, deploy control; frontend lockfile committed | P3.7, P3.8, P3.2 |
| H13 | Full endpoint schemas in the matrix; bounded Files/Players/Plugins/Console contracts; wizard CreateRequest; UI loading/empty/denied/disconnected/stale tests | P1.7, P2.5, P3.2â€“P3.5 |
| H14 | Real-daemon MCP owner-isolation, revocation and audit tests; no tool input overrides identity | P4.1 |
| H15 | Real Craftwire negative tests; per-agent hub token lifecycle; hub Ensure concurrency/exit/version/unowned-listener tests | P4.3, P4.4 |
| H16 | `SanitizeServer` server-root API, vanilla dirs, fail closed, plugin-data categories, staged report, usercache edge cases | P5.1 |
| H17 | Single `artifact_refs` authority + serialized GC + trash rename + staged restore; race/disk/interruption tests | P5.2 |
| H18 | Reset preflight (job, ports, safety snapshot, all paths) and no-partial-delete; `PlanWorldDirs` discovery documented | P5.4 |
| H19 | Component-aware, reparse-safe Windows deletion with immediate revalidation and the full test list | P1.9 |
| H20 | Deterministic build artifact provenance; full build/deploy failure matrix; service-level principal+ownership | P5.5 |
| H21 | Preflight produces an edit checklist; P6.7 edits every active reference and asserts none remain (historical kept with markers) | P6.1, P6.7 |
| H22 | Persisted bridge switch record, identity checks, inbox proof, rollback branch, never both running | P6.5 |
| H23 | CLI command ownership table (below) and atomic locked config `Save`/`Patch` | whole plan, P1.1, P1.7 |

Â§4 inconsistencies 1â€“18 are folded into the rows above: 1â†’P0.1/P6.7 (H21), 2â†’H1, 3â†’H2, 4â†’the test registry (T identity mapping), 5â†’H5, 6â†’H6, 7â†’H9, 8â†’P2.5 (H11), 9â†’P3.1 (H12), 10â†’H13, 11â†’H15, 12â†’H16, 13â†’H17, 14â†’H18, 15â†’H22, 16â†’H19, 17â†’H21, 18â†’the test registry (traceability).

### CLI command ownership (Â§16.2)

| Command | Service owner | CLI wired in |
|---|---|---|
| `mctest daemon run\|start\|stop\|status` | P1.7 | P1.7 |
| `mctest app` (launch desktop) | P3.1 | P3.1 |
| `mctest mcp` | P4.1 | P4.1 |
| `mctest server create\|list\|start\|stop\|restart\|logs\|console\|destroy` | P1.5/P1.7 | P1.7 |
| `mctest server deploy` | P5.5 | P5.5 |
| `mctest server snapshot\|reset` | P5.1/P5.4 | P5.1/P5.4 |
| `mctest java list\|install` | P2.2 | P2.2 |
| `mctest baseline create\|list\|get\|restore` | P5.1/P5.2 | P5.1/P5.2 |
| `mctest auth create-agent\|revoke\|rotate` | P1.2 | P1.7 |
| `mctest eula show\|accept` | P2.4 | P1.7 show / P2.4 accept |
| `mctest hub status\|ensure` | P4.3 | P4.3 |
| `mctest migrate` (provision/gates/cutover/delete-old) | P6.2â€“P6.6 | P6.2â€“P6.6 |

## Remaining risks

Only plan-stage-unresolvable ones:

- **Wails runtime origin values:** Wails v3 is pinned, but the exact production/development origin strings are runtime facts; P3.1 verifies them and updates the Origin policy table (marked VERIFY-AT-P3).
- **Craftwire 0.11.2 role model:** it may not be able to restrict lifecycle/deploy tools for agent hub tokens; P4.4 documents any residual gap and marks unsafe tool groups unavailable. Per-instance toggles are not assumed to be enforcement.
- **Live external APIs:** Fill hosts, Adoptium shapes and Craftwire versions can change; hosts live in config and P0 probes pin the observed shapes (a 404 is recorded, not treated as proof).
- **Exact Go toolchain:** probed at P0 and pinned.
- **Trusted project builds:** registered Gradle builds execute trusted project code with no sandbox claim (design R3); Docker isolation is P8+.
- **Same-user processes:** credentials are not a security boundary against hostile code running as the same Windows user (design R24); they scope honest agents and give audit attribution.
- **SQLite recovery is point-in-time:** events history is truncated and all sessions are invalidated after a backup restore (design Â§17).
- **Unusual JARs:** encrypted/oversized/nested/malformed entries get conservative, documented behavior; the final artifact is rechecked before deploy.

## Dependency note

No task consumes an API, schema, route or service with no earlier owner in execution order. Key orderings: `winproc` proof (P0.5) before supervisor (P1.4) and Gradle containment (P5.5); `Principal` (P1.2) before lifecycle services (P1.5); port/slot schema (P1.3) before `ReserveCreateTx` (P1.5); `ReserveCreateTx` before create flow (P2.5); `DownloadFile`/`ExtractZip` (P2.1) before Java (P2.2) and plugin verification (P2.3); route matrix before every API consumer; `SanitizeServer`/`CaptureStopped` (P5.1) before snapshot consumers; `artifact_refs` (P5.2) before `.bak`/deploy refs (P5.5); `CaptureExternalStopped` (P5.1) before saga S2 (P6.4). Two deliberate seams keep P6.4 ahead of its implementers: the saga declares `BridgeSwitcher` (real implementation and IMPL-29 in P6.5) and `OldFolderDeleter` (real implementation in P6.6); the saga cannot mark S9/S10 complete on an unverified result, and its unit tests use fakes until those tasks run.

## Self-review

1. **Spec coverage:** design Â§1â€“Â§24 mapped to tasks; the full API surface is owned by the route matrix; the design's T1â€“T23 and the guide's IMPL-01â€“30 are in the registry with one owner each.
2. **No decide-later lines:** open items are only the ones the design itself sanctions (VERIFY-AT-P0: Go toolchain, Fill shapes, Wails CLI/runtime origins; VERIFY-IN-P2: utility jar URLs; VERIFY-IN-P4: Craftwire role names; P8 providers out of scope).
3. **Type consistency:** every task Interfaces block reuses the Interface Contracts table names (`Launch`, `Proc`, `ReserveCreateTx`, `PrincipalFrom`, `ResolveSet`, `SanitizeServer`, `EffectiveMaxClassMajor`, `ArtifactRefs`, `CaptureExternalStopped`, `SafeDeleteTree`, â€¦); no aliases.
4. **Review Focus:** RF1â†’P1.8/P5.1/P5.2, RF2â†’P1.5/P1.3/P5.2, RF3â†’P2.3/P5.4/P1.7, RF4â†’P0.5/P1.4, RF5â†’P1.3/P2.1/P4.3; each has a named test.
5. **Proportion:** no full function bodies; every implement step is a signature plus a one-line approach. Largest tasks are P1.4 (supervisor), P1.5 (lifecycle+reservation) and P6.4 (saga); each is one cohesive unit with a durable seam.


