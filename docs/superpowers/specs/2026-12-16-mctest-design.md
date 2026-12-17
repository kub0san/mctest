# mctest design

**Status:** design for approval, **revision 4** (no code yet; approver decisions and builder checks integrated; three external spec reviews addressed) · **Date:** 2026-12-16 · **Working title:** mctest (display name TBD)
**Source repo:** `C:\Tools\mctest` · **Replaces:** `C:\Tools\global-test-server-26.3` (11.5 GB) and the `TestServer.ps1` launcher family.

> **Historical paths:** this design records the pre-mctest setup. Old server paths and launcher names in it are historical references, not active configuration.

### Revision 2 (2026-12-16)

Addresses an external spec review. Locked approver decisions: **A3 STANDS** (the old folder is deleted immediately after the final smoke; the reviewer's quarantine proposal was considered and **REJECTED** by the approver, do not re-litigate it, §18/§23); **trusted local projects** (registered Gradle builds are explicit trusted host-code execution, no sandbox claim; admin credentials may build, agent credentials need a per-credential `allow_build` flag, default false; Docker isolation stays P8+).
Changes are recorded as R1–R18 in §23, what stayed unchanged at the end of §23, and testable criteria in §24.

### Revision 3 (2026-12-16)

Addresses a second external spec review. It tightens semantics rather than changing direction: **stop is lifecycle-only and never deletes** (§10.6); SQLite backup/recovery replaces mirror-only rebuild (§17); the Craftwire authority boundary becomes an evidence-based capability audit and P4 proof-gate (§12.2); the migration cutover is a persisted, resumable saga (§18). Locked decisions A1–A10 are unchanged and **A3 still stands** (old folder deleted immediately after the final smoke; §18/§23). Recorded as R19–R28 in §23 and T13–T23 in §24.

## 1. Summary

One local daemon (the "engine") owns every Minecraft test server on this machine. Three thin clients talk to it over the daemon API and implement no lifecycle logic themselves:

| Client | Shape | Transport |
|---|---|---|
| Desktop app | Wails v3 native window, React-TS UI | loopback HTTP + WS |
| CLI `mctest` | Go subcommands | loopback HTTP + WS |
| MCP server `mctest mcp` | stdio MCP proxy launched per agent session | loopback HTTP |

The daemon outlives the desktop app: closing the UI must not stop agents' servers. Persistent and temporary (agent-owned) instances run in parallel under quotas. The migrated global instance runs Paper 26.3 STABLE; Leaf remains a supported provider for temporary instances.

## 2. Goals

- Create, start, stop, restart, destroy persistent and temporary Minecraft server instances from UI, CLI or MCP with identical semantics.
- Provision Paper or Leaf from Fill v3, with Java auto-selected from server metadata and managed runtimes; the global instance runs Paper 26.3 STABLE.
- Run plugin sets (Craftwire bridge, DeveloperMCP, minecraft-mcp-paper, utility plugins) with per-instance configuration and generated secrets.
- Deploy project jars from registered project builds with a full restart and log verification.
- Capture sanitized world baselines/snapshots with hard retention caps; reset instances without rot.
- Expose console and diagnostics (log search, crash reports, plugin verification, startup timing, readiness).
- Migrate the current global server to the new engine, verify parity, and only then delete the old folder.

## 3. Non-goals and anti-goals

**Non-goals (MVP):** remote/multi-user access; running Minecraft servers on other machines; recreating bot/GUI/scenario testing; performance-baseline comparison; Docker backend; CI headless runs.

**Anti-goals (never or not by default):**
- Not a hosting panel, no cloud dependency.
- No plugman / hot-reload of plugins (full restart only).
- No recreating Craftwire, minecode or minecraft-dev: those MCPs keep their roles; mctest MCP only manages servers.
- Agents cannot stop, delete or reset persistent instances (see §10.3 ownership).
- No arbitrary host-shell tool in MCP or CLI. The one deliberate exception is registered project builds (§13): they execute trusted project code, and that is not sandboxed.
- No legacy plaintext management secrets/RCON passwords carried over.

### MVP scope

| In MVP (P0–P6) | Later (P8+) |
|---|---|
| daemon + CLI + desktop + MCP | other server providers (Purpur/Spigot/Folia/Vanilla) |
| Fill v3 Paper/Leaf, custom JAR | scenario engine, reports |
| Java manager, plugin sets, project deploy | performance baselines |
| snapshots/baselines/retention, diagnostics | Docker backend, CI headless |
| migration of the global instance | MCP resources (optional phase 2) |

## 4. Locked user decisions

| # | Decision |
|---|---|
| L1 | One local daemon; three thin clients (desktop, CLI, MCP); clients only speak the daemon API. |
| L2 | Desktop is a real Wails program, not browser-only. |
| L3 | Daemon outlives desktop closing. |
| L4 | Old server folder is deleted only after the replacement passes verification gates (§18). |
| L5 | Parallel instances (global + ephemeral agent servers) are allowed, under quotas. |

## 5. Stack (pinned)

| Component | Choice | Pin | Notes |
|---|---|---|---|
| Language | Go, one module producing two artefacts: CGO-free `mctest` exe (daemon, CLI, MCP modes) + Wails desktop exe | Go 1.26+ (Wails requirement); pin the exact tested toolchain in go.mod at P0 (verify latest stable then; the review's claim that 1.27.5 exists Dec 2026 is UNVERIFIED by us until the P0 probe) | `CGO_ENABLED=0` for daemon/CLI/MCP |
| Desktop | Wails v3 | **v3.1.0** | v3.0.0 shipped 2026-10-26; tray + single-instance are native; React-TS templates/bindings. ~6 weeks old with fortnightly fixes → pin exact, upgrade deliberately. **Risk gate:** 1–2 day spike (tray + single-instance + binding round-trip) in P0. If marginal, proceed with Wails v3 AND keep the daemon-served browser UI as fallback (documented orchestrator call). |
| Frontend | React + TypeScript + Vite + Tailwind, xterm.js for console | lockfile-pinned | shadcn/ui optional |
| MCP SDK | `github.com/modelcontextprotocol/go-sdk` | **v1.9.1** | stdio transport primary; typed structs → JSON schema. Young/churning → pin. |
| Database | SQLite via `modernc.org/sqlite` | latest stable at P1 start | pure Go, CGO-free; WAL mode (§17) |
| Windows process control | `golang.org/x/sys/windows` Job Objects | latest at P1 start | ~50 lines of plumbing |
| WebView2 | Windows runtime | preinstalled Win11 | NSIS bootstrapper fallback if missing |

## 6. Architecture

```
Desktop (Wails) ─┐
CLI mctest ───────┼── HTTP/WS 127.0.0.1 ── mctest daemon ── SQLite + instance dirs + process supervisor
MCP mctest mcp ──┘
Craftwire hub (npx craftwire@0.11.2 serve, :7777) ── separate shared process, never embedded
```

- The daemon is the only writer of instance state, ports, configs and the DB.
- Desktop and daemon are separate processes; `mctest daemon start` launches the daemon detached, the desktop attaches to it (auto-running `daemon start` if the daemon is unreachable), and closing the desktop leaves it running.
- Clients read their own credential file; identity is never self-claimed (§7).
- `mctest` subcommands: `daemon run|start|stop|status`, `app`, `server ...`, `java ...`, `baseline ...`, `auth ...`, `eula show|accept`, `hub status|ensure`, `mcp`.
- API is versioned: `/api/v1/...`.

### 6.1 API surface (v1, REST JSON + WS)

| Group | Endpoints | Notes |
|---|---|---|
| System | `GET /health`, `GET /system/info` | version, platform, uptime |
| Auth | `GET /auth/credentials`, `POST /auth/agents`, `DELETE /auth/credentials/{id}`, `POST /auth/credentials/{id}/rotate` | admin credentials only |
| Instances | `GET/POST /instances`, `GET/DELETE /instances/{id}` | list/filter, create, inspect, destroy |
| Lifecycle | `POST /instances/{id}/start\|stop\|restart` | returns operation id; `stop` is lifecycle-only and never deletes; destruction is `DELETE /instances/{id}` or policy cleanup (§10.6) |
| Console | `POST /instances/{id}/console`, `WS /instances/{id}/console/stream` | execute / read / live stream |
| Logs | `GET /instances/{id}/logs?cursor=&limit=` | bounded chunks |
| Plugins | `GET /instances/{id}/plugins` | configured vs enabled |
| Snapshots | `POST /instances/{id}/snapshot`, `POST /instances/{id}/reset` | both require stopped |
| Provisioning | `GET /provisioning/providers`, `GET /provisioning/{provider}/versions`, `.../versions/{v}/builds` | Fill v3 with caching |
| Java | `GET /java`, `POST /java/install` | registry + Adoptium install; install is admin only (§7) |
| Baselines | `GET/POST /baselines`, `GET /baselines/{id}`, `POST /baselines/{id}/restore` | immutable revisions |
| Projects | `GET /projects`, `POST /projects/{id}/build`, `POST /instances/{id}/deploy` | registered dirs only; build needs `allow_build` for agent credentials |
| Hub | `GET /hub`, `POST /hub/ensure` | Craftwire singleton; ensure is admin/daemon-internal |
| Sessions | `GET /sessions`, `POST /sessions`, `POST /sessions/{id}/close` | MCP proxy registers, renews and closes its session (§7) |
| EULA | `GET /eula`, `POST /eula/accept` | accept is admin only; agents can never accept (§11) |
| Operations | `GET /operations/{id}`, `POST /operations/{id}/wait` | poll / bounded wait; no cancel in MVP |
| Events | `WS /events` | state changes, agent activity |
| Activity | `GET /activity` | audit feed (owner, session, action) |
| Settings | `GET/PATCH /settings` | reads/writes `config.toml`, the sole settings source; write is admin only |

Agent credentials can call only the subset their scope allows (§7); admin-only endpoints return `FORBIDDEN_SCOPE`.

### 6.2 Operations model

- Mutating long-running calls (create, build, start, deploy, reset) return `202 {operation_id, kind, instance_id}`.
- Operation states: `queued → running → succeeded | failed`, persisted in SQLite. Interrupted operations are marked failed on daemon restart with diagnostics (no resume). No cancel endpoint in MVP.
- One mutating operation per instance at a time; concurrent requests get `INVALID_STATE`.
- MCP and CLI poll `GET /operations/{id}` or call `POST /operations/{id}/wait` with a bounded timeout.
- Errors use one envelope: `{code, message, retryable, diagnostics}`. Codes include `UNAUTHORIZED`, `FORBIDDEN_SCOPE`, `FORBIDDEN_OWNER`, `NOT_FOUND`, `INVALID_STATE`, `PORT_UNAVAILABLE`, `QUOTA_EXCEEDED`, `PROVISIONING_FAILED`, `JAVA_MISSING`, `BUILD_FAILED`, `CHECKSUM_MISMATCH`, `AMBIGUOUS_INSTANCE`, `DAEMON_UNREACHABLE`, `TIMEOUT`, `EULA_NOT_ACCEPTED`, `BYTECODE_INCOMPATIBLE`, `INCOMPATIBLE_PLUGIN`.

## 7. Internal transport and security

- **Loopback only:** HTTP + WebSocket on `127.0.0.1`. Explicitly **not** named pipes (simpler; one transport serves all clients including a future browser UI). The daemon API listens on `127.0.0.1:24817` (config `daemon_port`); that bind is the singleton mechanism (§8).
- **Per-client credentials, never one shared token.** Two classes:

  | Class | Clients | Scope |
  |---|---|---|
  | `admin` | desktop UI, CLI | full API: persistent instances, all lifecycle, builds, credential management, settings, Java install, hub ensure, EULA acceptance |
  | `agent` | MCP proxies | own temporary instances only; builds only when the credential has `allow_build=true` (default false); never persistent stop/delete/reset, credentials, settings, Java install, hub ensure or EULA acceptance; path restrictions unchanged |

- **Issuance:** on first run the daemon creates `ui` and `cli` admin credentials under the data root's `credentials\` directory as user-ACL'd files. `mctest auth create-agent <name> [--allow-build]` (admin-only, CLI/UI) mints agent credentials for MCP config; the OpenCode MCP entry points at the credential file or token via env/arg. `mctest auth revoke|rotate` manage them.
- **Identity** for ownership and audit comes from the authenticated credential, never a self-claimed field in the request body.
- **Threat model (what credentials do and do not protect):**

  | Tier | Adversary | Protected? |
  |---|---|---|
  | (a) hostile local web page / network | a page in a browser, or anything off-machine, trying to drive the API | **Yes:** loopback bind, Host/Origin validation on every request incl. WS, bearer credentials never in URLs |
  | (b) other processes or agents' shells under the same Windows user | another app or agent shell running as the same user | **No, not a security boundary:** the same user can read token files and call the same DPAPI-equivalent paths. Credentials scope *honest* agents via the API and give audit attribution; they do not isolate hostile same-user code. |

  Mitigations that do apply: the daemon stores only SHA-256 hashes of credential tokens plus metadata (never plaintext); token files are user-ACL'd; agent credentials can expire (`agent_credential_ttl_days`, default none — recommended to set); revoke/rotate; every credential use is attributed in the audit log. A daemon under a separate Windows account is future hardening, out of MVP.
- **Sessions (authoritative):** the MCP proxy registers at startup with `POST /sessions {external_id: OPENCODE_SESSION_ID or ""}`; the daemon returns an internal session id and a lease expiry (config `session_lease_minutes`, default 10). Every proxied request carries `X-Mctest-Session: <internal id>`; authenticated activity renews the lease implicitly (no heartbeat tool). On graceful stdio EOF/exit the proxy best-effort calls `POST /sessions/{id}/close`. A sweeper expires stale sessions and applies each owned temp instance's cleanup policy (§10.6). `OPENCODE_SESSION_ID` is metadata only, never authoritative; the `sessions` table is authoritative, not inferred from events. Owner format stays `agent:<credential>:<session-internal-id>`.
- **Permissions matrix (authoritative):** §6 and §16 defer to this table.

  | API group | admin | agent (`allow_build=false`) | agent (`allow_build=true`) |
  |---|---|---|---|
  | instances create/list/inspect (own temp) | allow | allow | allow |
  | instances list-all / inspect persistent | allow | deny (own only) | deny (own only) |
  | lifecycle persistent (start/stop/restart/destroy) | allow | deny | deny |
  | lifecycle own-temp (start/stop/restart/destroy) | allow | allow | allow |
  | console exec/read | allow (all) | allow (own temp); deny persistent | same as left |
  | deploy jar to own-temp | allow | allow (registered projects) | allow |
  | deploy jar to persistent | allow | deny | deny |
  | project build | allow | deny | allow |
  | snapshot/reset | allow (all) | allow (own temp) | allow (own temp) |
  | baselines create/restore/list | allow | allow (own-temp source/target) | allow (own-temp source/target) |
  | java list / install | allow / allow | allow / deny | allow / deny |
  | auth/credential admin | allow | deny | deny |
  | settings write | allow | deny | deny |
  | EULA accept | allow | deny | deny |
  | hub status | allow | allow | allow |
  | hub ensure | allow | deny | deny |
  | daemon stop | allow | deny | deny |

  Provisioning may install Java during an agent's own create operation as a daemon-internal action; the agent cannot call `POST /java/install`. `hub_ensure` is admin/daemon-internal: a create may ensure the hub internally, agents can only read hub status.
- **DNS-rebinding defence:** `Host` and `Origin` validation on every request, including the WS upgrade.
- **Bridge tokens:** per-instance tokens generated at instance creation; never reused. Old plaintext tokens/secrets are **not** migrated.
- **Path restrictions:** the daemon writes only its data root and instance dirs; project builds only from registered dirs and only when the matrix allows; custom JAR/plugin deploy only from approved roots or the sha256 cache (§17).
- **Craftwire toggles** (eval/world-edit/bots) are per-instance config: the global instance follows the old global profile by default; ephemeral instances are OFF/redacted unless requested. Hub credentials and authority boundaries are in §12.2.
- **No arbitrary shell execution endpoint:** the API has no shell tool. Registered project builds are the one deliberate exception and execute trusted project code (§13); Docker isolation stays P8+.

## 8. Process management

- Each Minecraft process is assigned to a Windows **Job Object** with `KILL_ON_JOB_CLOSE` (via `x/sys/windows`).
- **Required spawn sequence:** create the process **SUSPENDED** (`CREATE_SUSPENDED`) → assign it to the Job Object → resume. This closes the window where a child could spawn outside the job.
- **Fail closed:** if job assignment fails, the instance does not start (kill child, mark FAILED). Job membership replaces the old `-Dtestserver.root` marker.
- Still record PID + exe path + instance id for diagnostics and ownership checks.
- **Descendants stay in the job:** processes are created **without** `CREATE_BREAKAWAY_FROM_JOB`, so children inherit the job.
- **Exit monitoring** uses one process wait handle per instance (no polling loop).
- If the daemon crashes, its job handle closes and children die with it; no orphans among job members (breakaway escape is the residual risk, below).
- **Singleton:** the daemon binds `127.0.0.1:24817` (`daemon_port`); a second start reports "already running" and points at the health check.

Shutdown semantics:

| Trigger | Behaviour |
|---|---|
| Desktop close | Nothing stops; daemon and Minecraft servers keep running |
| `daemon stop` | Graceful: reject new operations → console-stop each server (stdin `stop`, wait for exit, timeout `server_stop_timeout_seconds`) → `TerminateJobObject` for stragglers → verify the job's process-id list via `QueryInformationJobObject` is empty (recorded in diagnostics) → exit |
| `daemon stop --force` | Skips the graceful wait and terminates; **risk:** world data may not be flushed (documented, not default) |
| Daemon crash | Job handles close; children die; startup reconciliation runs |

**Startup orphan check (PID-reuse-safe):** a recorded PID alone is never trusted. The recorded PID, exe path and process creation time must ALL match, and the command line must contain that instance's server jar; only then is the instance flagged `ORPHANED` and the admin decides (adopt by reassigning the process to a new job, or kill). The daemon never auto-kills and never auto-adopts. Residual risk: a descendant that escaped via `CREATE_BREAKAWAY_FROM_JOB` is outside the job and detectable only by this orphan check.

**Crash recovery (startup reconciliation):** READY/STARTING instances whose PID is dead → FAILED (reason `daemon_restarted`); interrupted PROVISIONING operations → failed with the orphan dir flagged for cleanup; interrupted CLEANUP → CLEANUP_FAILED (§10.2).

## 9. Provisioning

### 9.1 Fill v3 provider (one implementation, parameterised)

PaperMC API v2 is **sunset (410)**. Current API is Fill v3. One provider implementation with `baseURL` + `project` parameters serves both deployments. Base URLs live in **config, not code** (Leaf already moved hosts once, v2 → v3, Nov 2026).

| Deployment | Base URL | Project |
|---|---|---|
| Paper | `https://fill.papermc.io/v3` | `paper` |
| Leaf | `https://dl.leafmc.one/v3` | `leaf` |

Endpoints (same response shape on both):

| Endpoint | Use |
|---|---|
| `GET /projects/{p}` | project metadata |
| `GET /versions/{v}/builds` | builds newest-first; build ids have gaps — never synthesise ids |
| `GET /builds/latest` | shortcut, but **ignores `?channel=STABLE`** (verified: returns ALPHA on 26.4) — do not rely on it for channel policy |
| `GET /builds/{b}` | one build |

Versions list includes per-version `java.minimum` (e.g. 25 for 26.x) and `support.status`.

Build object: `downloads."server:default".{name, url, checksums.sha256, size}`.

Download rules:
- Use the `url` **verbatim** (Paper embeds sha256 in the fill-data path; Leaf's dl-data path is `/leaf/{version}/{build}/{name}` with no hash).
- Verify sha256 **and** size after download.
- Cache jars by sha256: `cache\jars\<sha256>.jar`.
- Send a non-generic `User-Agent` with contact info (configured in settings) or requests are rejected.

Channel policy:
- Selector supports `latest`, `latest-stable`, exact build. UI always shows the channel.
- Default = `latest-stable` if one exists, else `latest` with a warning.
- Alpha/prerelease builds are selectable in UI/API with a channel warning; the default selector still prefers latest-stable.
- Known state (Dec 2026): Paper 26.3 = STABLE, 26.4 = ALPHA-only (latest build 70, 2026-12-14); RCs are separate version ids (e.g. `26.4-rc-1`) with support UNSUPPORTED. Leaf 26.3 = ALPHA only; Leaf 1.21.11 = STABLE.
- Leaf 26.4 does not exist yet (404). The system simply polls the versions list; no special-casing.
- The global instance uses Paper 26.3 STABLE (§18); Leaf stays a supported provider for temporary instances.

Fallback: GitHub releases for Leaf (`Winds-Studio/Leaf`, tag `ver-{version}`, sha256 in release body) is a **fallback only**, not the primary path.

### 9.2 Other providers

Provider interface: `ID`, `ListVersions`, `ListBuilds`, `Download`. Purpur, Spigot, Folia, Vanilla, Custom JAR implement it later (P8+). Their endpoints are **unverified — verify in phase P8** before building each. Custom JAR is the exception: it is essential MVP. The desktop picker copies the chosen jar into the sha256 cache; the daemon accepts only cache or approved-root paths.

### 9.3 Java manager

- **Detect first:** register existing runtimes without re-downloading: `C:\Tools\Java\zulu25` = Zulu 25.0.5.1, `C:\Tools\Java\jdk-21` = Temurin 21.

| Runtime | Detected as | Handling |
|---|---|---|
| `C:\Tools\Java\zulu25` | Zulu 25.0.5.1 | registered, never re-downloaded |
| `C:\Tools\Java\jdk-21` | Temurin 21 | registered, never re-downloaded |
| `cache\java\...` | Adoptium zip, SHA256 verified | managed by mctest |

- Otherwise download from Adoptium:
  `GET https://api.adoptium.net/v3/assets/latest/{21|25}/hotspot?architecture=x64&image_type=jdk&os=windows&vendor=eclipse` → zip, verify against the Adoptium API's checksum field, install under `cache\java\`.
- Install only the majors named by server metadata (`java.minimum`): 26.x needs Java 25 (Zulu lane), the 1.21.11 lane uses Java 21 (Temurin). Selection: required major → registered runtime with the highest version ≥ minimum (vendor preference configurable) → else offer Adoptium install.
- **Bytecode floor (MVP).** Before deploying or installing any jar, scan its `.class` headers and take the maximum class-file major version. A jar is compatible iff `max_major ≤ runtime_major + 44` (Java 21 → 65, Java 25 → 69). Incompatible jars are rejected `BYTECODE_INCOMPATIBLE` with detail (jar, required major, runtime). Instance Java selection = max(server `java.minimum`, bytecode floor of attached project/catalog jars); the wizard/create surfaces the computed floor. Worked example: login-core compiled for Java 25 attached to a 1.21.11 server (Java 21) forces Java 25 runtime selection.

## 10. Instances, lifecycle, ownership

### 10.1 Categories

| Category | Owner | Deletion |
|---|---|---|
| Persistent | User (or long-lived project instance) | Only admin action; never auto-deleted |
| Temporary / session | `user` or `agent:<credential>:<session-internal-id>` | Explicit destroy, session-end/expiry cleanup or TTL/idle expiry per policy (§10.6); **stop never deletes** |

### 10.2 States

`CREATED → PROVISIONING → STARTING → READY → STOPPING → STOPPED → CLEANUP → DELETED`, plus `PROVISIONING → STOPPED` when `autostart=false`, `CLEANUP → CLEANUP_FAILED` on failure with `CLEANUP_FAILED → CLEANUP` retry, and `FAILED` from any state with diagnostics (recent log tail, state, last error). `STOPPED → STARTING` is allowed for restart, anytime. **STOP is lifecycle-only:** `STOPPING`/`STOPPED` never transitions to `CLEANUP` by itself; `CLEANUP` is entered only by an explicit destroy, a cleanup-policy trigger (session end/expiry, TTL/idle) or a manual purge (§10.6). SQLite (WAL mode) is authoritative; `instance.json` mirrors it post-commit (§17).

**READY** is stronger than "Done (": process alive + log shows `Done (` + per-plugin readiness categories pass (§15) + bridges reachable where enabled. Craftwire handshake is an Integration check: diagnostics only, never a READY blocker.

| From | Event | To |
|---|---|---|
| CREATED | provisioning starts | PROVISIONING |
| PROVISIONING | files + config ready, autostart=true | STARTING |
| PROVISIONING | files + config ready, autostart=false | STOPPED |
| STARTING | readiness checks pass (§15) | READY |
| STARTING | process exits / timeout | FAILED (diagnostics) |
| READY | stop requested | STOPPING |
| READY | process crashes | FAILED (diagnostics) |
| STOPPING | process exited, port released | STOPPED |
| STOPPED | start requested | STARTING |
| STOPPED | destroy requested | CLEANUP |
| FAILED | retry start | STARTING |
| FAILED | destroy | CLEANUP |
| CLEANUP | files/ports released | DELETED |
| CLEANUP | cleanup error | CLEANUP_FAILED |
| CLEANUP_FAILED | retry cleanup | CLEANUP |

### 10.3 Ownership rules

- Instances carry `owner` = `user` or `agent:<credential>:<session-internal-id>`, taken from the authenticated credential (§7); a request body can never claim another owner.
- Agents may fully manage temporary instances they own.
- Agent credentials may **not** stop, delete or reset persistent instances; only admin credentials can. There is no self-claimed owner override.
- Every action is audited in the DB and shown in Agent Activity.

### 10.4 Quotas and resources (config values)

- `max_concurrent_instances` counts **all** running instances, including the global one.
- Per-instance heap: default **1024m** (deliberate: 2 GB OOM'd before), validated ≥ 512m at create. The process is spawned once at the configured heap; no mid-boot escalation.
- **RAM accounting:** estimated RAM = Σ(heap + 512 MB non-heap allowance per instance) + daemon reserve (default 256 MB), compared against detected physical RAM. Warn above 70%, block start/create above 85% (both thresholds config).
- Disk budget across instance/baseline/cache data **including download staging and cache growth**: block create/snapshot when over budget; prune oldest baselines first; never delete running or persistent data.
- **Global quota is one DB transaction:** quota check + slot reservation + operation creation commit together, so there is no TOCTOU window between the quota check and slot allocation inside the daemon.
- Max one concurrent project build by default (`max_concurrent_builds` config).
- Defaults are `config.toml` values: 3 concurrent, 20 GB disk, temp TTL 8 h, idle timeout 30 min.

### 10.5 Ports and slot allocation

| Range | Use |
|---|---|
| 25566 | global persistent instance game port (fixed) |
| 25567+ | ephemeral game-port pool |
| 25374+ | DeveloperMCP bridge ports (when enabled) |
| 25575+ | minecraft-paper WS ports (when enabled) |
| 7777 | Craftwire hub (external shared process, exactly one ever) |
| 24817 | daemon API, `127.0.0.1` only (config `daemon_port`) |

One slot table in SQLite drives all pools. Pool size counts TOTAL slots: the default is 8 total (slot 0 reserved for the global instance + slots 1–7 ephemeral, configurable). Ephemeral instances take the lowest free slot 1..N-1:

| Slot | Game | DeveloperMCP | Paper WS |
|---|---|---|---|
| 0 (global) | 25566 | 25374 | 25575 |
| k (ephemeral) | 25566+k | 25374+k | 25575+k |

- Port = base + slot; reservations persist across restarts and are released only on instance deletion.
- Allocation checks both the DB and an actual exclusive bind test on the host. **The bind test is advisory only:** it cannot prevent a later TOCTOU race with another process.
- **Start-time bind failure** → instance FAILED with a `PORT_UNAVAILABLE` diagnostic naming the exact port (and the owning process if identifiable).
- Pool size is bounds-checked so the game range never reaches the WS base (pool sizes are capped so `25566 + size − 1 < 25575`).
- The Paper WS base 25575 equals Minecraft's default RCON port. Mitigated by generating `enable-rcon=false` (§11) plus the per-slot bind tests; documented, not otherwise special-cased.
- Migration uses a reserved migration slot allocated by the same pool allocator (never hardcoded); slot reassignment at cutover is in §18.

### 10.6 TTL and cleanup

**Stop is not cleanup.** `stop` only moves READY→STOPPING→STOPPED (the process exits); it NEVER deletes files, and a stopped instance can always be started again. Deletion triggers are ONLY: an explicit destroy request, session-end/expiry cleanup per policy, or TTL/idle expiry.

| Policy | Behaviour |
|---|---|
| immediate | Destroy when the owning session ends or expires (**not** on stop). User-owned temp instances have no session, so `immediate` degenerates to destroy-on-explicit-request only. |
| timeout | Destroy after idle timeout or TTL, whichever comes first. |
| preserve-on-failure | Keep when FAILED for inspection; delete on manual purge or TTL. |
| preserve-manual | Never auto-delete; user/agent must destroy. |

**Defaults by category (revision-4 reconciliation):** agent temporary instances default to `timeout` (TTL `temp_ttl_hours` 8 h / idle `idle_timeout_minutes` 30 min) unless the session sets a policy; admin/user temporary instances default to `preserve-manual`; persistent instances are NEVER auto-deleted and carry no automatic deletion policy.

**Idle** resets ONLY on console command execution or player presence. Player presence is observed from the server log join/leave lines (`joined the game` / `left the game`) for RUNNING temp instances, cross-checked periodically with the console `list` poll while the sweeper evaluates idle (`idle_player_poll_seconds`, config); when the log signal and `list` disagree, or the count cannot be read, presence is UNKNOWN and destruction is deferred (never assumed zero). Log reads are NOT activity. Session-lease activity does NOT reset instance idle by itself: the lease governs session-end, not idleness. The daemon cannot observe Craftwire hub calls (stated limitation); player presence is the observable signal.

**Session-end destroy is player-safe:** if the trigger fires while players are online, destruction is DEFERRED and re-checked every `cleanup_player_recheck_seconds` until the player count is 0, then it runs. FAILED instances under `preserve-on-failure` stay. Cleanup runs in CLEANUP: stop the process fail-closed, release ports, then delete files under the destructive-FS rules (§17), never deleting an artifact referenced by a preserved snapshot/baseline.

### 10.7 Create flow (one daemon operation)

1. Validate request: authorization per §7 matrix, EULA acceptance recorded (§11), software/build, memory and RAM accounting within quota, slot availability, plugin set resolved against the target MC version (§12.1), world source, approved JAR path, Java bytecode floor (§9.3).
2. Reserve slot and ports (advisory bind test) + operation row in one DB transaction (§10.4).
3. PROVISIONING: download/verify server jar and Java, lay out the instance dir (§17 layout under `server\`), generate configs and secrets (Craftwire instance name `<slot>-<shortid>` generated here, never folder-derived), set per-instance plugin toggles, install plugins.
4. STARTING: spawn under the Job Object (§8), stream logs, run readiness checks (§15).
5. READY: persist state, emit event. Failures keep logs and diagnostics, and leave the instance FAILED (never silently deleted).

Create autostarts by default; `autostart=false` provisions and leaves the instance STOPPED.

## 11. Config generation and templates

Generated `server.properties` starts from the old server's values as an **editable instance profile/template**, not baked-in constants:

| Field | Old-server value | Scope |
|---|---|---|
| `online-mode` | `false` (old server ran offline-auth; the exact old key/value is captured at migration, P6) | server.properties |
| `gamemode` / `difficulty` | `creative` / `easy` | server.properties |
| `view-distance` / `simulation-distance` | `12` / `5` | server.properties |
| `max-players` | `20` | server.properties |
| `enable-rcon` / `enable-query` | `false` / `false` (explicit defaults) | server.properties |
| management server | disabled (no management-server entry generated) | server.properties |
| `motd` | old pattern (exact string unverified in this doc; captured at migration, P6) | server.properties |
| whitelist enforcement | OFF on the global instance (as today) | server.properties |
| `ops.json` | trimmed to configured identities (profile list: bridge/bot identities), never copied wholesale (~30 stale entries in the old file) | ops.json |
| `eula` | `true`, generated only from a recorded acceptance (§11) | eula.txt |
| heap | 1024m default, minimum 512m validated at create | JVM args |
| metaspace | `-XX:MaxMetaspaceSize=512m` | JVM args |
| oshi timeout flag | preserved (exact spelling copied from old launcher at migration, P6) | JVM args |
| `enable-nether` etc. | global template only | Paper-global config |

- Profiles are versioned with the instance; changing a field never edits files of a running server (restart required).
- Paper-global tweaks belong to the global-instance template, not every instance.
- Generated configs must contain no management-secret/RCON leftovers (the old server had a plaintext secret; do not replicate).
- **EULA acceptance (no silent auto-accept):** first run shows a desktop EULA dialog and offers `mctest eula show` / `mctest eula accept` (admin only). Accepting writes data-root `eula-acceptance.json` `{accepted_at, accepted_by (credential id), eula_text_sha256}`. Provisioning is BLOCKED with `EULA_NOT_ACCEPTED` until that record exists; once recorded, generated instances write `eula=true` referencing the acceptance. Agent credentials can never accept (`FORBIDDEN_SCOPE`).

## 12. Plugins, bridges, Craftwire

### 12.1 Plugin sets (catalog of named sets)

| Set | Jars | Per-instance config |
|---|---|---|
| Bridges | `craftwire-paper-0.11.2.jar`, `DeveloperMCP-2.0.0.jar`, `minecraft-mcp-paper-0.1.0.jar` | Craftwire: instance name generated `<slot>-<shortid>` at create (folder-name fallback is unacceptable with parallel instances). DeveloperMCP: per-instance port + generated token. minecraft-mcp-paper: WS port; **console dispatch is broken** (stated plainly) — it stays for inspection only, and the P6 gate enumerates its remaining inspection capabilities by test, else it is dropped from the default bridge set (still available as optional). |
| Utility | packetevents 2.14.0, WorldEdit 7.4.6, WorldGuard 7.0.20, Multiverse-Core 5.8.2, Citizens 2.0.45-b4282, BetterModel 3.8.0-paper | defaults; versions as observed |
| Project jars | deployed dynamically from registered builds (§13) | n/a |

Catalog entries carry source URL + sha256 and are verify-on-first-use. Exact upstream URLs for the utility jars are **unverified — verify in phase P2** before enabling the catalog.

Catalog entry shape: `{name, version, sha256, source_url, plugin_set, verified_at, compatibility: {<mc-version>: {status: VERIFIED|UNVERIFIED|INCOMPATIBLE, evidence: {source, date}}}, notes}`. An entry is unusable until its first download matches the pinned sha256; failures surface in diagnostics and are never silently skipped.

**MC-version resolution at create:** plugin sets resolve against the target MC version. INCOMPATIBLE entries are excluded (explicitly requesting one is an error, `INCOMPATIBLE_PLUGIN`); UNVERIFIED entries are excluded from DEFAULT sets (an explicit include is allowed but recorded as a warning on the instance); VERIFIED entries are included. The rule is generic and applies equally to Craftwire, DeveloperMCP, minecraft-mcp-paper and every utility plugin. Known state: Craftwire 0.11.2 documents MC 26.2/26.3, so on 26.4 it is UNVERIFIED until proven in its phase.

Plugin-enable verification parses each jar's `plugin.yml`/`paper-plugin.yml` for name and `depend`; READY requires dependencies to be enabled first.

### 12.2 Craftwire hub

- External shared process: `npx craftwire@0.11.2 serve` on port 7777. **Exactly one hub may ever exist** (a second steals all agents).
- Integration is **shared HTTP hub mode ONLY**; never a per-session stdio hub.
- mctest integration = `mctest hub status|ensure`: detect process/port, spawn detached if absent (as `restart-opencode.ps1` does today). Never embed the hub in the daemon. `hub_status` is readable by agents; `hub_ensure` is admin/daemon-internal (§7 matrix).
- Agent session → instance selection: tools pass the generated instance name as the selector; the hub section documents this. Without a selector the plugin returns `AMBIGUOUS_INSTANCE`.

Authority boundary:

| Domain | Owner |
|---|---|
| Instance creation, lifecycle, ports, quota, deploy, baselines | mctest |
| Bots, GUI, eval, scenarios, diagnostics interaction | Craftwire |

- **Hub credentials:** per-agent Craftwire hub credentials; admin holds the full hub token. Exact hub role/tool-group names are **VERIFY-IN-P4** against craftwire 0.11.2 docs/source (not invented here).
- mctest sets per-instance plugin toggles (allow-eval / world-edit / bots) by category. **There is no assumption that these toggles restrict lifecycle/deploy tools** — they are a world/interaction control. Lifecycle and deploy authority belongs to mctest (§7 matrix), so the Craftwire side must be proven, not assumed.
- **P4 proof-gate deliverable `docs/craftwire-capability-audit.md`:** enumerate Craftwire 0.11.2's tool groups, classify each by effect (lifecycle-affecting / deploy-affecting / world-affecting / interaction / read-only), and for agent hub tokens specify the enforcement mechanism per group (hub role/tool-group restriction if 0.11.2 supports it, else per-instance plugin config). Unknown names/APIs are marked **VERIFY-IN-P4**.
- **Verified by negative tests (P4 exit criterion):** an agent's Craftwire token attempts to (1) stop the global instance, (2) stop another agent's instance, (3) deploy a plugin jar → all three must fail.
- **Fallback order if hub roles cannot enforce** (only mechanisms the audit actually finds in 0.11.2): (1) per-instance plugin toggles OFF for lifecycle-capable features on persistent instances; (2) separate hub tokens per agent with instance-scoped scope, if 0.11.2 supports it; (3) any other mechanism the audit documents.
- **Residual risk (documented):** if an enforcement gap remains, it is stated with the affected tool group in the audit document and the §22 risk table.
- Handshake: probe the hub's `list_instances` for the generated instance name; failure is a diagnostics warning and does not block READY.

## 13. Project deploy

- Approved project registry, default: `C:\Projects\pvp-core`, `C:\Projects\login-core`, `C:\Projects\battlegrounds-core`. The registry is canonical in `config.toml` only (read via settings API; changes are admin-only). Registry entries are `{dir, task=build, jar_glob, timeout=10m}`.
- Deploy = run the project's `gradlew` build → inspect bytecode (§9.3) → copy the jar into the instance → **full restart** (never plugman) → verify the plugin is enabled in the log.
- Keep the previous jar as `.bak`; if the enable check fails, restore the `.bak` and restart back.
- **Trusted builds:** registered Gradle builds are the one deliberate exception to the no-shell rule and execute trusted project code. Gradle is arbitrary code execution by design; there is no sandbox claim. Builds run under a Job Object with a timeout (default 10m) and are killed on timeout; working dir = the project dir; output is captured to the operation record. Admin credentials may build; agent credentials need `allow_build=true` (§7).
- Only registered/approved directories may be built or deployed to.

## 14. Baselines and snapshots

Two baseline kinds (stored by the daemon):

| Kind | Contents | Mutability |
|---|---|---|
| Environment baseline | manifest: software + version + build, Java, plugin list + versions + sha256, config snapshot, startup args, world snapshot ref | Immutable; a new revision is a new baseline |
| World snapshot | world + plugin-data copy (as today) | Point-in-time copy |

Snapshot = world snapshot; baseline = environment snapshot referencing one. Both require the instance STOPPED; the daemon never auto-stops or restarts it. In MVP a baseline is snapshot metadata plus a world ref — no revision-graph machinery.

**Snapshot capture includes:** `world/`, plugin data dirs, `server.properties`, `config/`, `ops.json`, `manifest.json`. Jars are recorded by name + sha256 (re-fetchable from cache/catalog), not copied; nested plugin jars are copied as today.

Manifest fields (environment baseline):

| Field | Content |
|---|---|
| id, kind, created_at, owner | identity and provenance |
| software | provider, version, build, channel |
| java | vendor, version, path |
| plugins | name, version, sha256, plugin set |
| nested jars | copied jars inside plugin data dirs (as today) |
| config snapshot | server.properties, config/ tree, ops.json (files + hashes) |
| startup args | JVM + server args |
| world ref | snapshot id, size, sha256 |
| sanitized | bool + allowed identities list |
| sanitized_categories | vanilla playerdata/stats/advancements |
| unsanitized_categories | plugin data present, listed per plugin dir (a non-empty list labels the baseline PARTIALLY_SANITIZED) |

Capture is atomic: copy to staging dir → verify hashes → move into `baselines\` → record in SQLite. Interrupted captures are discarded, never half-registered.

**Concurrency:** baselines move `CREATING → READY → (DELETING)`; only READY baselines are restorable. Every refcount change happens inside one SQLite transaction. Cache GC/purge skips any artifact referenced by a non-DELETED baseline, instance or `.bak`, and any artifact of a CREATING snapshot. A restore verifies the artifact exists and its sha256 matches BEFORE mutating the target instance; on missing/mismatch it fails `RESTORE_FAILED` listing the missing sha256s and leaves the instance untouched. A restore takes its refcount increment in a transaction before any file operation, so a concurrent purge either wins first (clean `RESTORE_FAILED`) or sees the reference and skips the artifact — never a partial restore.

**Retention:** hard caps on count + disk budget (config values), prune oldest first. Over budget blocks create/snapshot; pruning deletes oldest baselines first and never running or persistent data. A pre-reset safety snapshot counts against the cap — this is the fix for the old 9.9 GB rot. **Artifact refcounting:** cache GC (manual purge + budget prune) scans references from baselines, live instances and `.bak` rollbacks; a referenced sha256 is never deleted, while unreferenced cache entries are prunable.

**Reset:** requires the instance stopped and the port free; fail-closed process checks. Modes: `world-reset`, snapshot restore, baseline restore. **`world-reset`** deletes the resolved world + dimension dirs + logs, and keeps `plugins/`, `config/`, `server.properties`, `ops.json`. A separate `clear_plugin_data` option (default false) deletes plugin data dirs; its confirmation lists exactly which dirs. World dirs are resolved from `level-name` + the dimensions layout and validated to be inside `instances\<id>\server\` before ANY delete; there is no `world*` glob deletion. The confirmation text states exactly what is deleted.

**Sanitized baselines:** profile setting "allowed player identities" (default: the capture/bot identities used here — `AgentView` and `qcart` as data, not code), resolved name→UUID via `usercache.json`; only those UUIDs' `playerdata`/`stats`/`advancements` are kept, and capture fails closed if a name cannot be resolved. Baselines marked sanitized also enforce the zero-other-player-files rule. Generalises the old hard-coded qcart/AgentView UUID gate. **Honesty:** complete sanitization is NOT claimed when plugins store player data. A baseline with plugin data present is labeled PARTIALLY_SANITIZED, and the UI/API must say so.

**Test/performance baselines** (compare startup time, plugin load, exceptions, scenario results) are a later phase; manifest-matching is the precondition. Not in MVP.

## 15. Testing and diagnostics

MVP: log search, crash reports, plugin-enabled verification, startup timing, readiness checks; console execute/read APIs.

Readiness checks use per-plugin categories instead of a blanket "no SEVERE" rule:

| Check | Category (default) | Evidence |
|---|---|---|
| Process alive | Required (structural) | supervised PID inside its job object |
| Server booted | Required (structural) | `Done (` in log bytes after the spawn offset (below) |
| Server responsive | Required (structural) | console `list` response after `Done (`; timeout → FAILED |
| Plugins enabled | per plugin: bridges + deployed project jars **Required**; utility plugins **Optional** | evidence hierarchy (below), and the plugin is not subsequently disabled/errored |
| Plugin failures | same per-plugin category; **unattributed** SEVEREs go to diagnostics, not READY | log attribution by plugin name |
| Bridges listening | DeveloperMCP port, paper WS port when enabled: Required | port accepts a connection |
| Craftwire handshake | **Integration** (independent check) | hub `list_instances` contains the generated name |

A Required failure blocks READY; an Optional failure is a warning; an Integration check never blocks. The READY response includes per-plugin category outcomes. Startup timing = time from STARTING until all checks pass; persisted per run for later performance baselines.

Readiness considers ONLY log bytes written after the offset recorded at process spawn (rotated-log aware: filename + offset), so a stale `Done (` from a previous run is never counted. Plugin-enabled evidence hierarchy: (1) the console `plugins` command response parsed (the daemon issues the query after `Done (` and parses the enabled list) where a console is available; (2) otherwise the enabling log line plus no subsequent disabling/error for that plugin; (3) bridge cross-check (DeveloperMCP/Craftwire plugin list) as Integration evidence when available. Liveness beyond `Done (`: the console `list` response is required for Required-ready; a timeout marks the instance FAILED.

Craftwire owns E2E (bots/GUI/scenarios/`server_eval`) as today: integrate, don't recreate. Its scenario capability is investigated in its phase before building any own scenario engine. An own YAML scenario engine is a later phase only if a gap is proven.

Reports are a later phase; MVP = structured diagnostics responses + saved run records in SQLite.

## 16. Interfaces

### 16.1 Desktop (Wails/React)

Dark panel layout. Sidebar: Dashboard, Instances, Projects/Builds, System (Java/Downloads/Settings), Agent Activity. Templates, Testing, Performance and Tests tabs are hidden until scheduled.

- Instance cards (state, owner, ports, heap, uptime).
- Instance detail tabs: Overview, Console (xterm.js with search + history + input), Plugins, Files (read-only in MVP), Players (parsed from console `list`), Logs.
- Create-instance wizard: software → version → build channel → Java (auto; surfaces the computed bytecode floor, §9.3) → memory → port → plugin sets → world source (fresh | seed | snapshot | baseline).
- Agent Activity: owner, session, actions, state.
- Tray: closing the window minimises to the tray; tray Quit closes the UI only (the daemon keeps running); a second launch focuses the first window.

### 16.2 CLI

`mctest server create|list|start|stop|restart|logs|console|deploy|snapshot|reset|destroy`, `mctest java list|install`, `mctest baseline ...`, `mctest daemon status|start|stop [--force]`, `mctest auth create-agent|revoke|rotate`, `mctest eula show|accept`, `mctest hub status|ensure`.

### 16.3 MCP (stdio proxy of the daemon API)

Launched per agent session by OpenCode config under `C:\Projects` (note: MC MCPs only load when the session cwd is under `C:\Projects`; the daemon itself is location-independent). The proxy authenticates with its agent credential and registers an authoritative session at startup (§7); tool inputs never carry owner identity.

Tool groups: servers / lifecycle / console+logs / projects (attach, build, deploy) / java (list only) / environments (baselines) / diagnostics / sessions / integrations.

| Group | Tools |
|---|---|
| servers | `mctest_servers_list`, `mctest_servers_create`, `mctest_servers_get`, `mctest_servers_destroy` |
| lifecycle | `mctest_server_start`, `mctest_server_stop`, `mctest_server_restart`, `mctest_operation_get`, `mctest_operation_wait` |
| console+logs | `mctest_console_exec`, `mctest_console_read`, `mctest_logs_tail`, `mctest_logs_search` |
| projects | `mctest_projects_list`, `mctest_project_build`, `mctest_server_deploy` |
| java | `mctest_java_list` |
| environments | `mctest_baselines_list`, `mctest_baseline_create`, `mctest_baseline_restore`, `mctest_snapshot_create`, `mctest_server_reset` |
| diagnostics | `mctest_server_doctor`, `mctest_daemon_status`, `mctest_diagnostics` |
| sessions | `mctest_activity_list` |
| integrations | `mctest_hub_status` |

All names are `mctest_` prefixed; there is no `mctest_shell` or equivalent. Admin-only capabilities (`java install`, `hub ensure`, `eula accept`, settings, credentials, `daemon stop`) have no MCP tools: MCP runs with agent credentials only (§7 matrix). `mctest_project_build` requires `allow_build=true` on the credential.

Rules:
- Long-running ops (create/build/start) return an operation id plus poll/wait tool.
- Log tools return bounded chunks (default 200 lines, max 2000).
- Structured errors with diagnostics (code, message, instance state, log tail, retryable).
- **No arbitrary shell tool:** registered project builds are the one deliberate exception and execute trusted project code (§13).
- MCP resources for config/test summary: optional phase 2 (not MVP).

### 16.4 Parity

| Operation | UI | CLI | MCP |
|---|---|---|---|
| Create / list / destroy | wizard, Instances | `server create/list/destroy` | servers group |
| Start / stop / restart | instance actions | `server start/stop/restart` | lifecycle group |
| Logs / console | Console, Logs tabs | `server logs/console` | console+logs group |
| Deploy project jar | Projects/Builds | `server deploy` | projects group |
| Snapshot / reset | Overview / snapshots | `server snapshot/reset` | environments group |
| Java list / install | System → Java | `java list` / `java install` | java group (list only) |
| Baselines | Instance Overview | `baseline ...` | environments group |
| Daemon status / stop | tray/menu | `daemon status` / `daemon stop` | diagnostics group (status only) |
| Hub status / ensure | System | `hub status/ensure` | integrations group (status only) |
| EULA show / accept | first-run dialog | `eula show/accept` (admin) | not exposed to agents |
| Credentials | admin only | `auth ...` | not exposed to agents |

## 17. Data layout and settings

```
C:\Tools\mctest\                  source repo (code, docs, migrations)
%LOCALAPPDATA%\mctest\            data root (locked decision; configurable)
  config.toml                    sole settings source
  eula-acceptance.json           recorded EULA acceptance (§11)
  credentials\                   per-client credentials (user-ACL'd files)
    ui.token
    cli.token
    agents\<name>.token
  db.sqlite                      authoritative state (WAL mode)
  backups\db-<timestamp>.sqlite   online SQLite backups (retention N=10)
  logs\daemon-*.log
  instances\<id>\
    instance.json                metadata mirror (outside server\; written AFTER the DB commit; DB wins)
    server\                      canonical working dir = Minecraft server root
      <server jar>
      server.properties
      eula.txt
      ops.json
      whitelist.json
      bukkit.yml / spigot.yml
      config\                    Paper configs (paper-global.yml, paper-world-defaults.yml) + plugin configs outside plugins\
      plugins\                   plugin jars + per-plugin data dirs
      world\                     plus dimension dirs (e.g. world_nether, world_the_end) only if enabled
      logs\                      latest.log + rotated logs
  cache\jars\<sha256>.jar
  cache\java\<vendor-version>\
  baselines\<baseline-id>\
```

All Minecraft-relative paths resolve under `instances\<id>\server\`: the process working dir is `server\`; snapshots resolve world dirs from `level-name` + dimensions under `server\`; reset validates paths inside `server\` before any delete; deploy copies into `server\plugins\`; config generation writes `server\server.properties`, `server\config\` and `server\plugins\`. `instance.json` stays outside `server\`, at the instance root. At migration the old folder root maps 1:1 to the new `server\` dir. SQLite is authoritative; `instance.json` is a write-through **mirror**, written AFTER the DB transaction commits on every state/ownership/port change (a mirror write failure is logged and never rolls back the DB).

**SQLite durability and recovery (WAL).** The DB runs in WAL mode. Online backups (`sqlite` backup API or `VACUUM INTO`) go to `backups\db-<timestamp>.sqlite` on: a cadence while the daemon runs (`db_backup_interval_hours`, default 6; periodic timer; each backup is consistent but costs I/O proportional to DB size and is a point in time), before every schema migration, and on graceful daemon stop. Retention keeps the last N (`db_backup_retention`, default 10). At startup the daemon runs `PRAGMA integrity_check`; if the DB is missing or corrupt it restores the latest backup that passes `integrity_check`, then reconciles with the `instance.json` mirrors (the DB wins for agreeing rows; mirror-only instances are re-added, marked `RECOVERED_REBUILD`, and ports are re-bind-tested before any start).

| Reconstructable after restore | LOST (truncated at the backup point) |
|---|---|
| instances (mirror + dir scan) · ports (re-derived from mirrors + bind test) · baselines (manifests on disk) · plugin catalog and Java runtimes (file-derived) · credentials (the files on disk are the source; the DB stores only hash + metadata, re-derived) | events/activity HISTORY · in-flight operations (marked failed) · sessions (ALL invalidated: every session expires and agents re-register) |

On session invalidation at recovery, each affected agent temp instance gets its session-end cleanup policy applied immediately, subject to the player-deferral rule (§10.6). After a backup-based recovery (corrupt or missing DB) the daemon enters `RECOVERED` and requires an admin confirmation in the UI or CLI before any START is allowed; if no backup passes `integrity_check`, the mirror-only rebuild (`RECOVERED_REBUILD`) runs under the same gate.

**Destructive filesystem safety** (applies to world-reset, `clear_plugin_data`, destroy/CLEANUP, cache purge and baseline prune): resolve the canonical absolute target (`EvalSymlinks` on the existing parent chain) and assert it is inside the intended root (`instances\<id>\server\`, `baselines\`, `cache\`), otherwise refuse with `PATH_ESCAPE`. The directory walk never follows junctions/symlinks/reparse points: a reparse entry is unlinked itself and never traversed, so a target outside the root is untouched. Windows deletion of non-empty directories is a recursive bottom-up walk (children first, then the dir). Acceptance: a junction inside `world\` pointing outside → world-reset succeeds, the junction target is intact, the link is removed (T21).

The global instance gets id `global` during migration, mirroring the old folder name's port 25566.

Source repo layout:

| Path | Contents |
|---|---|
| `cmd/mctest/` | CGO-free exe entrypoint (daemon, CLI, MCP modes) and subcommands |
| `internal/daemon/` | API, WS, auth, operations |
| `internal/instance/` | lifecycle, ports, process supervisor, config generation |
| `internal/provision/` | Fill v3 provider, Java manager, plugin catalog |
| `internal/baseline/` | snapshots, manifests, retention |
| `internal/store/` | SQLite schema + migrations |
| `internal/mcp/` | stdio MCP proxy |
| `app/` | Wails v3 desktop (React-TS frontend + Go bindings) |
| `docs/` | this design and follow-ups |

One Go module produces two artefacts: the CGO-free daemon/CLI/MCP exe and the Wails app exe.

SQLite tables:

| Table | Purpose |
|---|---|
| `instances` | identity, category, owner, state, software, heap, profile refs |
| `ports` | slot reservations per instance (game / DeveloperMCP / WS) |
| `operations` | long-running op ids, state, progress, error |
| `events` | audit + agent activity feed (owner, session, action, result) |
| `plugin_catalog`, `plugin_sets` | jar entries (sha256, source URL, verified_at, compatibility map) and named sets |
| `java_runtimes` | detected/managed JDKs |
| `baselines` | baseline manifests and snapshot refs |
| `sessions` | authoritative session records: external id (metadata), internal id, credential, lease expiry, closed_at |
| `schema_migrations` | DB schema version |

The project registry lives only in `config.toml` (no SQLite table); it is read from config and changed via the admin-only settings API.

Config (`config.toml` is the sole settings source; there is no settings table. `GET/PATCH /settings` reads and writes it; values validated on write, secrets write-only):

| Config key | Default |
|---|---|
| `data_root` | `%LOCALAPPDATA%\mctest` |
| `daemon_port` | 24817 (127.0.0.1 only) |
| `max_concurrent_instances` | 3 (counts the global instance) |
| `disk_budget_gb` | 20 |
| `temp_ttl_hours` / `idle_timeout_minutes` / `session_lease_minutes` | 8 / 30 / 10 |
| `idle_player_poll_seconds` / `cleanup_player_recheck_seconds` | 60 / 30 |
| `db_backup_interval_hours` / `db_backup_retention` | 6 / 10 |
| `agent_credential_ttl_days` | none (0 = never; setting it is recommended) |
| `default_heap_mb` / `min_heap_mb` | 1024 / 512 |
| `non_heap_allowance_mb` / `daemon_reserve_mb` | 512 / 256 |
| `ram_warn_percent` / `ram_block_percent` | 70 / 85 |
| `max_concurrent_builds` / `build_timeout_minutes` / `server_stop_timeout_seconds` | 1 / 10 / 120 |
| `retention_max_baselines` | 12 |
| `allowed_player_identities` | `AgentView`, `qcart` |
| `approved_roots` | `C:\Projects` (+ project registry) |
| `project_registry` | `C:\Projects\pvp-core`, `login-core`, `battlegrounds-core` |
| `fill_paper_base_url` / `fill_leaf_base_url` | `https://fill.papermc.io/v3` / `https://dl.leafmc.one/v3` |
| `user_agent_contact` | required contact string |
| `java_search_paths` | `C:\Tools\Java` |

Logging: daemon logs are structured (time, level, instance id, operation id) and rotated by size; instance logs are the server's own `latest.log` plus rotated files. Console history is persisted per instance in SQLite (bounded) so UI and CLI can scroll back.

## 18. Migration from the old server (staged; rollback until deletion)

Global instance software is **Paper 26.3 STABLE** (`fill.papermc.io/v3`), not Leaf; Leaf remains a supported provider for temporary instances. The parity target is **plugin/config behaviour, not Leaf identity**.

**Step 1 — Build MVP; provision the NEW global instance on the migration slot.** While the old server keeps 25566, provision the new global on a **reserved migration slot** allocated by the normal pool allocator (never hardcoded) with its bridge ports (game `25566+slot`, DeveloperMCP `25374+slot`, Paper WS `25575+slot`). Paper 26.3 latest-stable (Fill v3 `fill.papermc.io`), Zulu 25 detected, plugin sets = bridges + utility as in old `plugins\` (12 jars incl. battlegrounds-core/pvp-core/login-core project jars — survey numbers re-verified in P0), old `server.properties` profile, whitelist enforcement OFF, `ops.json` trimmed to the configured identities.

**Step 2 — Verification gates on the migration port (all except the 25566-specific ones):**

| Gate | Evidence (on the migration game port unless noted) |
|---|---|
| Clean boot | `Done (` and no SEVERE plugin errors |
| Paper jar-load gate (P6) | every bridged/utility/project jar (Craftwire, DeveloperMCP, minecraft-mcp-paper, packetevents, WorldEdit, WorldGuard, Multiverse, Citizens, BetterModel, pvp-core, login-core, battlegrounds-core) loads and enables on Paper 26.3 latest-stable; any failing jar **blocks cutover** and is reported, never silently dropped; minecraft-mcp-paper's remaining inspection capabilities are enumerated by test, else it is dropped from the default bridge set |
| Craftwire sees it | `list_instances` contains the generated instance name |
| Craftwire identity | `server_info` assertion passes |
| DeveloperMCP | bridge reachable on its allocated port |
| Project deploy A | pvp-core build → deploy → full restart → plugin enabled |
| Project deploy B | login-core build → deploy → full restart → plugin enabled |
| Project deploy C (battlegrounds gate) | battlegrounds-core build → deploy → full restart → plugin enabled |
| Player join | qcart can join on the migration game port (ops state documented) |

**Step 3 — Cutover is a saga (only when every gate is green).** DB, filesystem and process changes cannot commit atomically, so the cutover is an ordered, persisted, resumable step list: a migration record in SQLite stores the current step, every step is idempotent (safe to re-run after a crash) and is verified after it executes. **Commit point = stopping the old server.** Before it, any failure aborts: the migration slot is freed and the old server is left untouched.

| # | Step | Commit | Verify | Failure branch |
|---|---|---|---|---|
| 1 | Stop the old server (`TestServer.ps1 stop`) | **commit point** | process exited, 25566 free | abort; restart old if it did not stop cleanly |
| 2 | Capture ONE sanitized baseline from the old world (last moment; the only baseline migrated, A2) | post | baseline READY + sha256 | rollback |
| 3 | Restore it into the new global | post | restore verified (§14) | rollback |
| 4 | Slot-0 reassignment in one DB transaction (ports table: game 25566 + bridge offsets; migration slot freed) | post | ports row set | rollback: reverse the transaction |
| 5 | Update `server.properties` port | post | file contains 25566 | rollback |
| 6 | Restart the new global on 25566 | post | process READY | rollback |
| 7 | Final smoke: boot + join on 25566 | post | join succeeds | rollback |
| 8 | Chat-bridge switch: stop legacy `tools\qcart-chat-bridge`, start `C:\Projects\chat-bridge\launch.ps1`, verify `qcart-inbox.jsonl` appears (never run both) | post | inbox flow | rollback: restore bridge |
| 9 | Delete `C:\Tools\global-test-server-26.3` and retire `TestServer.ps1`, `start-*.cmd`, `TestServerWorktree.ps1` | terminal | folder gone | none (A3) |

**Rollback** (steps 2–8) = restart the old server and reverse the slot-0 reassignment. It is valid only until step 9 executes; after deletion there is no rollback.

**A3 stands:** the folder is deleted immediately after the final smoke. The reviewer's quarantine proposal was considered and rejected by the approver; do not re-litigate it.

**P6 preflight (before cutover):** grep scheduled tasks, `restart-opencode.ps1` and `C:\Projects\.opencode\` configs for references to the old paths; update each.

**Step 4 — Docs:** update `C:\Projects\GLOBAL_TEST_SERVER.md` and AGENTS.md (ports/ownership; `TestServer.ps1` → mctest daemon), plus a README in the new repo.

**Why the gates are mandatory:** rollback exists only until step 9 of the saga; after deletion there is none (A3), so every gate in step 2 must be green first.

## 19. Old-server parity appendix

| Old thing | Verdict | New home |
|---|---|---|
| `TestServer.ps1 setup` | Keep (redesigned) | Preflight checks in create wizard + daemon doctor |
| `TestServer.ps1 deploy` | Keep | Project deploy (§13) |
| `TestServer.ps1 restart/status/verify` | Keep (expanded) | Lifecycle + diagnostics; static-invariant verify = instance doctor |
| `TestServer.ps1 snapshot/reset/-Fresh` | Keep | Baselines/snapshots/reset (§14) |
| `TestServer.ps1 stop` (fail-closed) | Keep | Lifecycle stop with fail-closed process checks |
| `cleanlogs` / `cleanbaselines` / `cleanpluginbackups` | Redesign | Automatic retention pruning + manual purge actions |
| 1 GB heap flags, `-XX:MaxMetaspaceSize=512m`, oshi timeout flag | Keep | Template JVM defaults |
| `start-server.cmd` legacy launchers | Replace | Delete |
| `TestServerWorktree.ps1` | Drop | Stale |
| `restart-opencode.ps1` wrapper | Redesign | Calls `mctest` restart + `hub ensure` |
| qcart chat-bridge (under old `tools\`) | Keep, relocated | `C:\Projects\chat-bridge\launch.ps1` |
| Bridge MCP ownership split | Keep | Unchanged roles |

## 20. Roadmap

| Phase | Content | Exit criterion |
|---|---|---|
| P0 audit/spike | **Legacy audit first:** formal inventory of `TestServer.ps1` against §19 with function/line references; deliverable `docs/legacy-audit.md` (our earlier survey is prior evidence only — the audit is still required). Wails v3 gate (tray + single-instance + binding); Fill v3 download proof (Paper + Leaf 26.3 jar, sha256-verified); API probes; filesystem/security decisions signed off (§17 `server\` layout, §7 session model + permissions matrix). Probe list re-verified before coding: Fill v3 shapes/channels on both hosts, `/builds/latest` channel behaviour, Wails/MCP SDK pins, latest stable Go toolchain (pin exact in go.mod at P0), Adoptium URL, jar versions, old-folder survey numbers (11.5 GB / 12 jars) | Proofs pass; legacy audit reviewed; if the Wails spike is marginal, proceed with Wails v3 and keep the browser UI as fallback, or Wails deferred |
| P1 core daemon | Instance CRUD/lifecycle/ports/process mgmt/logs/console API + CLI parity | An instance can be created from a custom JAR and driven by CLI |
| P2 provisioning | FillV3 Paper+Leaf, Java manager (detect `C:\Tools\Java` + Adoptium), custom JAR, plugin catalog/sets, create wizard | Paper and Leaf instance created end-to-end |
| P3 desktop UI | Wails app against daemon API, xterm console, agent activity | UI parity with CLI for core operations |
| P4 MCP server + minimum Craftwire | stdio proxy + sessions + OpenCode config wiring under `C:\Projects`; minimum Craftwire integration BEFORE P6: hub ensure, per-instance config, compatibility metadata; `docs/craftwire-capability-audit.md` (§12.2) | An agent drives an instance through MCP; minimum Craftwire path works; the audit's three negative tests (stop global / stop another agent's / deploy) all fail as required |
| P5 baselines/deploy/diagnostics | Snapshots/retention, project deploy (gradle), diagnostics | Snapshot → reset → deploy cycle verified |
| P6 migration/cutover | Global instance migration on Paper 26.3 (migration slot, §18 saga), P6 jar-load gate, cutover, old folder deletion, docs | §18 gates pass; old folder deleted |
| P7 Craftwire polish | Advanced polish: hub role/tool-group restrictions from the P4 audit, scenario reuse, eval toggles | Parallel instances with distinct instance names on one hub |
| P8+ later | Purpur/Spigot/Folia/Vanilla providers (verify endpoints first), scenario engine/reports/perf baselines, Docker backend, CI headless | Out of MVP |

## 21. Constraints

- **Windows-first.** The engine stays cross-platform-ish via Go, but don't over-invest in non-Windows paths (Job Objects, paths, process kill are Windows-specific).
- Loopback only; single machine, local per-client credentials.
- Fixed ports/interfaces: 24817 daemon API (127.0.0.1), 25566 global game, 25567+ ephemeral pool, 25374+ DeveloperMCP, 25575+ paper WS, 7777 Craftwire hub (external).
- **JDK reality:** `C:\Tools\Java\zulu25` (Zulu 25.0.5.1) and `C:\Tools\Java\jdk-21` (Temurin 21) exist; 26.x needs Java 25, the 1.21.11 lane uses Java 21. No JDK 17.

## 22. Risks

| Risk | Impact | Mitigation |
|---|---|---|
| Wails v3.1.0 is ~6 weeks old and fixing fortnightly | UI rework | Pin exact; P0 spike gate; if marginal, proceed with Wails and keep the browser-UI fallback |
| MCP Go SDK churns | Proxy breakage | Pin v1.9.1, upgrade deliberately |
| Fill v3 hosts move (Leaf did Nov 2026) | Provisioning breaks | Base URLs in config, not code |
| Paper/Leaf channels shift (26.4 alpha-only) | Users get alpha unknowingly | Channel shown in UI; default latest-stable; alpha selectable only with a warning; never trust `/builds/latest` channel filtering |
| Global moves Leaf → Paper | A plugin may not load on Paper | Explicit P6 jar-load gate; any failing jar blocks cutover and is reported |
| Utility plugin upstream URLs unverified | Catalog install fails | Verify-first task in P2; sha256 pinned per entry |
| 2 GB heap OOM'd historically | Server crashes | Default 1024m; ≥512m validated at create |
| Craftwire hub duplication | All agents stolen by second hub | `hub ensure` detects port/process before spawn; never embed in daemon |
| Deleting the old 11.5 GB folder is irreversible | Data loss | Staged migration with gates; no old baselines preserved; the one sanitized baseline is captured immediately before cutover |
| qcart chat-bridge lives under the old folder | Bridge lost at cutover | Switch to `C:\Projects\chat-bridge`, verify inbox flow before deletion |
| Port collisions with parallel instances | Start failures | Slot table + advisory bind test before allocation; start-time bind failure is FAILED with `PORT_UNAVAILABLE` naming the port |
| Registered Gradle builds run trusted project code | A buggy or malicious build runs with user privileges | Registry admin-only; agent builds gated by `allow_build`; Job Object + timeout; **no sandbox claimed** (Docker is P8+) |
| `instance.json` mirror diverges from the DB | Stale metadata on disk | SQLite authoritative; mirror rewritten on recovery; mirror write failures logged, never rolled back (§17) |
| Craftwire hub roles may not restrict lifecycle/deploy tools | An agent could stop servers or deploy via the hub | P4 capability audit + three negative tests; per-instance fallback toggles; any residual gap documented (§12.2) |
| Credentials do not isolate same-user processes | Hostile code under the same Windows user can use tokens | Stated as a non-boundary: SHA-256 hashes only in the DB, ACL'd token files, optional expiry, revoke/rotate, audit log; separate-account daemon is future hardening (§7) |
| DB restore is point-in-time | Events history truncated; sessions invalidated | WAL mode; backups every 6h, before migrations and on graceful stop; retention 10; `RECOVERED` blocks starts until admin confirm (§17) |
| Daemon crash orphans servers | Resource leaks | Job Object KILL_ON_JOB_CLOSE; PID-reuse-safe orphan check never auto-kills/adopts (§8) |

## 23. Decisions record

| # | Decision | Decided by |
|---|---|---|
| A1 | Global instance software = Paper 26.3 STABLE (Fill v3 `fill.papermc.io`), not Leaf; Leaf stays a supported provider for temporary instances. Migration parity target is plugin/config behaviour, not Leaf identity; a P6 gate must prove every bridged/utility/project jar loads + enables on Paper 26.3 latest-stable, and any failing jar blocks cutover (reported, never silently dropped). | Approver |
| A2 | Old baselines: preserve NONE. Only the one new sanitized baseline migrates; the other ~9 are deleted at cutover. | Approver |
| A3 | Delete the old folder immediately after all gates pass. The baseline snapshot is taken with the old server STOPPED immediately before cutover (no stale-baseline window). **Revision 2: STANDS** — the quarantine proposal was considered and rejected by the approver; do not re-litigate. | Approver |
| A4 | Data root = `%LOCALAPPDATA%\mctest\`; the source repo stays `C:\Tools\mctest\`. | Approver |
| A5 | Per-client credentials, never one shared token: `admin` (desktop UI + CLI; full API incl. persistent instances and credential management) and `agent` (MCP proxies; own instances only, no persistent stop/delete/reset, no credential mint/revoke/read, registered projects only; builds only with `allow_build=true`, default false). Bind 127.0.0.1 only; Host/Origin validation on every request incl. WS. | Approver |
| A6 | Credential issuance: daemon creates `ui`/`cli` admin credentials on first run under the data root's `credentials\` dir; `mctest auth create-agent <name> [--allow-build]` mints agent credentials for MCP config; revoke/rotate commands included. Identity comes from the credential, never the request body. | Approver |
| A7 | MCP stdio proxy session bound to its agent credential; concurrent sessions map to `agent:<credential>:<session-internal-id>`. (Amended by R4: the proxy registers the session with the daemon; `OPENCODE_SESSION_ID` is metadata only.) | Approver |
| A8 | Chat-bridge canonical home = `C:\Projects\chat-bridge` (`launch.ps1`). Switch the live daemon off the legacy `tools\qcart-chat-bridge` before deleting the old folder; verify inbox flow (`qcart-inbox.jsonl`); never run both. | Approver |
| A9 | Whitelist enforcement OFF on the global instance; `ops.json` trimmed to configured identities (bridge/bot profile list), not the ~30 stale entries. | Approver |
| A10 | Alpha/prerelease builds selectable in UI/API with a channel warning; the default selector still prefers latest-stable. | Approver |
| B1 | Two artefacts from one Go module: CGO-free daemon/CLI/MCP exe + Wails app exe; the "one binary" claim is dropped. | Builder check |
| B2 | Create defaults `autostart=true`; a parameter defers start. | Builder check |
| B3 | Heap is fixed at spawn (configured heap validated ≥ 512m); no mid-boot escalation. | Builder check |
| B4 | Daemon generates credentials if absent; clients read their credential file; the desktop auto-runs `daemon start` if the daemon is unreachable. | Builder check |
| B5 | Operations: interrupted ops are marked failed on daemon restart (no resume); no cancel endpoint in MVP; one mutating op per instance at a time (others `INVALID_STATE`). | Builder check |
| B6 | `instance.json` is write-through on every state change; the DB wins on conflict. (Refined by R10: the mirror is written after the DB commit and its write failures never roll back the DB.) | Builder check |
| B7 | Craftwire instance name is generated `<slot>-<shortid>` at create, never folder-derived. | Builder check |
| B8 | Plugin-enable verification parses `plugin.yml`/`paper-plugin.yml` for name + `depend`; READY requires dependencies enabled first. | Builder check |
| B9 | Craftwire handshake probes hub `list_instances` for the generated name; failure is a diagnostics warning, not a READY blocker. | Builder check |
| B10 | Custom JAR: the desktop picker copies it into the sha256 cache; the daemon accepts only cache/approved-root paths. | Builder check |
| B11 | Java install: only majors named by server metadata; verify against the Adoptium API checksum field; vendor preference = highest registered runtime ≥ minimum. | Builder check |
| B12 | MVP UI scope: Files read-only; Players parsed from console `list`; hide Templates/Testing/Performance/Tests tabs until scheduled. | Builder check |
| B13 | Tray: close minimises to tray; tray Quit closes the UI only; a second launch focuses the first window. | Builder check |
| B14 | MVP desktop polls operations/instances. **Superseded by R4**: sessions are registered, authoritative records, not inferred from events. | Builder check |
| B15 | Snapshot/baseline require STOPPED (no auto stop/restart); snapshot = world snapshot; baseline = environment snapshot referencing it. | Builder check |
| B16 | MVP environment-baseline manifest = snapshot metadata only (no revision-graph machinery). | Builder check |
| B17 | Sanitization resolves allowed names → UUIDs via `usercache.json`, keeps only those UUIDs' playerdata/stats/advancements, and fails closed if unresolvable. | Builder check |
| B18 | Reset deletes the world + logs, keeping `plugins/`, `config/`, `server.properties`, `ops.json`; stated in the confirmation text. (Renamed by R13 to `world-reset` with resolved-dir deletion and a separate `clear_plugin_data` option.) | Builder check |
| B19 | Disk budget: block create/snapshot when over budget; prune oldest baselines first; never delete running or persistent data. | Builder check |
| B20 | Project deploy registry entry `{dir, task=build, jar_glob, timeout=10m}`; keep the previous jar as `.bak`, restore + restart if the enable check fails. | Builder check |
| B21 | P6 preflight greps scheduled tasks, `restart-opencode.ps1` and `C:\Projects\.opencode\` configs for old-path references before cutover. | Builder check |
| B22 | Quota defaults are plain config values: 3 concurrent / 20 GB / 8 h TTL / 30 min idle. | Builder check |
| B23 | `config.toml` is the sole settings source; the SQLite settings table is dropped. | Builder check |
| B24 | Wails spike: if marginal, proceed with Wails v3 AND retain the daemon-served browser UI as fallback (documented orchestrator call). | Builder check |
| B25 | P0 re-verifies Fill v3 shapes/channels on both hosts, `/builds/latest` channel behaviour, Wails/MCP SDK pins, the Adoptium URL, jar versions and the old-folder survey numbers (11.5 GB / 12 jars) before coding on them. | Builder check |
| B26 | Program name keeps the working title `mctest`; a rename is cheap only before P4, and the approver may veto at approval. | Builder check |

### Revision 2 decisions (R)

| # | Decision | Source |
|---|---|---|
| R1 | Filesystem layout: canonical working dir is `instances\<id>\server\` holding the jar, `server.properties`, `eula.txt`, `ops.json`, `whitelist.json`, bukkit/spigot/paper configs, `config\`, `plugins\`, world dirs and `logs\`. `instance.json` stays outside `server\`. Lifecycle, snapshot, reset and deploy paths all resolve under `server\`. The old folder root maps 1:1 to a `server\` dir at migration. | Review fix 1 |
| R2 | Migration port sequence: old stays on 25566; the new global is provisioned on a reserved migration slot (normal allocator, not hardcoded) and all non-25566-specific gates run there; cutover reassigns slot 0 in one transaction, restarts on 25566, final smoke, chat-bridge switch, then immediate deletion. A3 stands (quarantine rejected). | Approver + review fix 2 |
| R3 | Trusted local projects: registered Gradle builds are explicit trusted host-code execution (no sandbox). Admin may build; agent needs per-credential `allow_build` (default false). Builds run under a Job Object with a timeout (default 10m), killed on timeout, cwd = project dir, output in the operation record. Docker isolation stays P8+. | Approver + review fix 3 |
| R4 | Sessions are authoritative records (not inferred from events): proxy `POST /sessions`, `X-Mctest-Session` on every request, implicit lease renewal, best-effort close on exit, sweeper applies cleanup policy. `OPENCODE_SESSION_ID` is metadata only. Supersedes B14, amends A7. | Review fix 4 |
| R5 | Plugin catalog entries carry a per-MC-version compatibility map (VERIFIED/UNVERIFIED/INCOMPATIBLE + evidence). Sets resolve at create: INCOMPATIBLE excluded (explicit = error), UNVERIFIED excluded from defaults (explicit include warns on the instance), VERIFIED included. Craftwire 0.11.2 on 26.4 = UNVERIFIED until proven. | Review fix 5 |
| R6 | EULA: no silent auto-accept. Admin-only dialog or `mctest eula show` / `mctest eula accept` writes `eula-acceptance.json`; provisioning is blocked `EULA_NOT_ACCEPTED` until then; `eula=true` is generated only from the acceptance; agents can never accept. | Review fix 6 |
| R7 | `server.properties`: `online-mode=false` (the real key, preserving old intent), explicit `enable-rcon=false` and `enable-query=false`, management server disabled; other old values preserved. | Review fix 7 |
| R8 | Supervision: spawn suspended → assign Job Object → resume. Desktop close stops nothing; `daemon stop` is graceful (reject ops, console stop, timeout, terminate leftovers), `--force` skips the wait with a documented risk; startup reconciliation marks dead READY/STARTING instances FAILED (`daemon_restarted`), interrupted PROVISIONING failed, interrupted CLEANUP as CLEANUP_FAILED. (Refined by R23: job-empty verification and the PID-reuse-safe orphan check.) | Review fix 8 |
| R9 | Ports: the bind test is explicitly advisory (TOCTOU); start-time bind failure → FAILED `PORT_UNAVAILABLE` naming the port (and owner if identifiable). Daemon API = `daemon_port` 24817 on 127.0.0.1; its bind is the singleton mechanism. Paper WS base 25575 == default RCON port, mitigated by `enable-rcon=false` + slot bind tests. | Review fix 9 |
| R10 | SQLite is authoritative; `instance.json` is a mirror written AFTER the DB commit on every state/ownership/port change; mirror failures are logged, never rolled back. Recovery: DB present → DB wins and the mirror is rewritten; DB missing/corrupt → rebuild from mirrors, mark RECOVERED_REBUILD, re-bind-test ports before start. (Extended by R20: backup restore + integrity check precede the mirror rebuild.) | Review fix 10 |
| R11 | Readiness categories per plugin: Required (blocks READY), Optional (warning), Integration (independent, warning). Defaults: bridges + deployed project jars Required, utility Optional, Craftwire handshake Integration. Enable evidence = enabling log line and not later disabled/errored; unattributed SEVEREs go to diagnostics; READY response includes per-plugin outcomes. (Refined by R26: evidence hierarchy, spawn-offset log window, console liveness.) | Review fix 11 |
| R12 | The §7 permissions matrix is authoritative for admin/agent(+`allow_build`). Agent Java install is denied (installs during its own create are daemon-internal); agent gets `hub_status` but not `hub_ensure`; EULA accept, settings write, credentials, daemon stop are admin only. §6 and §16 defer to it. | Review fix 12 |
| R13 | Baseline integrity: artifact refcounting protects referenced sha256 from cache GC; manifest records sanitized/unsanitized categories and plugin data labels a baseline PARTIALLY_SANITIZED; the MVP reset mode is `world-reset` (resolved world+dims+logs under `server\`, validated before delete, no glob) with a separate `clear_plugin_data` option. B18 renamed; B15/B16 stand with these additions. | Review fix 13 |
| R14 | Resource accounting: Σ(heap + 512 MB non-heap) + 256 MB daemon reserve vs physical RAM; warn >70%, block >85%; `max_concurrent_instances` counts all running incl. global; disk budget includes staging and cache growth; one concurrent build by default; quota check + slot reservation + operation creation in one DB transaction. | Review fix 14 |
| R15 | Bytecode inspection before deploy/install: max class-file major ≤ runtime major + 44 (Java 21→65, 25→69), else `BYTECODE_INCOMPATIBLE`. Instance Java = max(server minimum, attached jars' floor), surfaced in the wizard; login-core (Java 25 bytecode) on 1.21.11 needs a Java 25 runtime. | Review fix 15 |
| R16 | Craftwire integration is shared HTTP hub mode only; authority boundary mctest (lifecycle/ports/quota/deploy/baselines) vs Craftwire (bots/GUI/eval/scenarios/diagnostics). Per-agent hub credentials with restricted roles/tool-groups for agents (exact names VERIFY-IN-P4), per-instance toggles, selector = generated instance name; hub-role residual risk documented with plugin config as enforcement. (Amended by R21: plugin config is not assumed to be enforcement; the P4 audit proves it.) | Review fix 16 |
| R17 | Consistency grab-bag: `PROVISIONING→STOPPED` (autostart=false), `CLEANUP→CLEANUP_FAILED` and retry; idle resets only on console exec or player online/join (log reads are not activity; Craftwire calls invisible to the daemon); minecraft-mcp-paper console dispatch is broken, P6 enumerates remaining inspection capabilities by test else drops it from the default set; project registry is config-only; battlegrounds-core gate added; roadmap P0 audit / P4 minimum Craftwire / P7 polish; wizard template removed; Go pin wording (exact toolchain at P0; 1.27.5 claim unverified until probed). | Review §2.15/§4 |
| R18 | A testable acceptance-tests appendix is added (§24). | Review |

### Revision 3 decisions (R19–R28)

| # | Decision | Source |
|---|---|---|
| R19 | Stop is lifecycle-only and never deletes: deletion only on explicit destroy, session-end/expiry cleanup or TTL/idle expiry. Policies redefined: `immediate` = destroy on session end/expiry (not stop), degenerating to explicit-request only for session-less user temp instances; `timeout` = idle/TTL; `preserve-on-failure`; `preserve-manual`. Session-end destroy defers while players are online (re-check interval) until empty. Amends R17. | Review 2 fix 1 |
| R20 | SQLite (WAL) durability: online backups to `backups\db-<timestamp>.sqlite` every 6h (config), before schema migrations and on graceful stop; retention 10. Startup `integrity_check`; corrupt → restore the latest passing backup, then reconcile mirrors. Reconstructable vs LOST table; sessions all invalidated; `RECOVERED` requires admin confirmation before START. | Review 2 fix 2 |
| R21 | Craftwire authority is proven, not assumed: P4 delivers `docs/craftwire-capability-audit.md` (tool groups classified by effect, enforcement mechanism per group, VERIFY-IN-P4 names) with three negative tests (stop global / stop another agent's / deploy) as exit criteria; documented fallback order; residual gap stated. Amends R16. | Review 2 fix 3 |
| R22 | Migration cutover is a saga: persisted migration record, idempotent verified steps, commit point = stopping the old server; pre-commit failure aborts with the old server untouched; post-commit rollback (restart old, reverse slot 0) only until the delete step; after delete no rollback (A3). Refines R2. | Review 2 fix 4 |
| R23 | Supervision: children inherit the job (no breakaway creation); stop sequence console-stop → wait → `TerminateJobObject` → verify empty via `QueryInformationJobObject`; per-instance wait handles; PID-reuse-safe orphan check (PID + exe + creation time + cmdline containing the server jar) flags `ORPHANED` for an admin decision (adopt or kill), never automatic; breakaway escape is residual risk. Amends R8. | Review 2 fix 5 |
| R24 | Credential threat model: tier (a) hostile local page/network is protected (loopback, Host/Origin, bearer); tier (b) same-Windows-user processes are NOT a security boundary (stated plainly). Mitigations: SHA-256 hashes only in the DB, ACL'd token files, optional agent expiry (default none, recommended), revoke/rotate, audit attribution. Separate-account daemon = future hardening. Amends A5/A6. | Review 2 fix 6 |
| R25 | Snapshot/baseline concurrency: states `CREATING→READY→(DELETING)`; refcounts in DB transactions; GC skips referenced non-DELETED artifacts and CREATING snapshots; restore verifies existence + sha256 before mutating the target (`RESTORE_FAILED` lists missing sha256s, instance untouched); restore increments in a transaction before file ops (restore-first-wins). Amends R13. | Review 2 fix 7 |
| R26 | Readiness false positives: only log bytes after the spawn offset (rotation-aware); plugin evidence hierarchy = parsed console `plugins` response → enabling line with no later disable/error → bridge cross-check as Integration; console `list` response required for Required-ready (timeout → FAILED); categorized outcomes in the READY record. Amends R11. | Review 2 fix 8 |
| R27 | Idle vs sessions: the daemon cannot observe Craftwire hub calls; idle resets on console exec and player presence (periodic `list` poll while evaluating idle); session-lease activity does not reset instance idle; session-end destroy defers while players online. Amends R17. | Review 2 fix 9 |
| R28 | Destructive FS safety (world-reset, `clear_plugin_data`, destroy/CLEANUP, cache purge, baseline prune): canonical target inside the intended root or `PATH_ESCAPE`; never traverse junctions/reparse points (unlink the entry itself); bottom-up recursive delete. Extends R13. | Review 2 fix 10 |
| R29 | Revision-4 reconciliation of §10.6: agent temp instances default to `timeout` (TTL 8 h / idle 30 min) unless the session sets a policy; admin temp defaults to `preserve-manual`; persistent instances never auto-delete. Player presence is read from log join/leave lines cross-checked with the periodic console `list` poll; an unknown count defers destruction. | Review 3 fix |

**Unchanged in revision 2 (explicitly preserved):** architecture/stack pins (subject to the Go-pin wording), Fill v3 details, the two-artefact build, the per-client credentials model (plus `allow_build`), slot scheme numbers, the baselines concept, Craftwire staying external, A1/A2/A4–A10, and the B-settlements not superseded (B15/B16 stand with §14 additions; B14 is superseded by R4; B18 is renamed by R13).

**Unchanged in revision 3:** A1–A10 (including A3, which stands and is not re-litigated), the B-settlements not superseded, the stack pins, Fill v3 details, the port scheme, the §16 interfaces (apart from Craftwire authority notes), and the §18 gate list (the saga formalises the same sequence). The mirror remains a write-through mirror (R10); R20 adds the backup/recovery layer in front of mirror rebuild.

## 24. Acceptance tests (revision 3)

Testable criteria mapping to the R decisions (T1–T12 revision 2, T13–T23 revision 3, T24 revision-4 reconciliation):

| # | Test | Expectation | Maps to |
|---|---|---|---|
| T1 | Provision a Paper instance and inspect its dir | Process cwd = `instances\<id>\server\`; jar, `server.properties`, `eula.txt`, `plugins\`, world, `logs\` all inside `server\`; `instance.json` at the instance root | R1 |
| T2 | Migration dry run with the old server holding 25566 | New instance gets a migration slot and passes boot/jar-load/Craftwire/DeveloperMCP/deploy A/B/battlegrounds/qcart gates on the migration port; after slot-0 reassignment it serves 25566 and the old slot is free; deletion only after the final smoke | R2 |
| T3 | Create an instance with no EULA acceptance recorded | `EULA_NOT_ACCEPTED`; agent `POST /eula/accept` = `FORBIDDEN_SCOPE`; after admin accept, `eula.txt` is true | R6 |
| T4 | Let an agent session expire | immediate-policy temp instance destroyed (deferred while players are online, T14); preserve-on-failure instance kept FAILED; authenticated activity renews the lease | R4, R19 |
| T5 | Deploy a Java-25-bytecode jar to a Java-21 runtime | Rejected `BYTECODE_INCOMPATIBLE`; accepted after selecting Java 25 | R15 |
| T6 | Create on an MC version where Craftwire is UNVERIFIED | Excluded from the default set; explicit include allowed with a recorded warning; explicit INCOMPATIBLE request errors | R5 |
| T7 | `daemon stop`, then a simulated crash + restart | Graceful stop console-stops servers and exits; dead READY instance becomes FAILED with `daemon_restarted` | R8 |
| T8 | Prune the jar cache | Referenced sha256 (baseline/instance/`.bak`) survives; unreferenced entry deleted | R13 |
| T9 | `world-reset` with a `level-name` escaping `server\` | Refused before any delete; a normal run deletes resolved world+dims+logs and keeps plugins/config/properties/ops | R13 |
| T10 | Build as an agent without / with `allow_build`; matrix spot checks | `FORBIDDEN_SCOPE` without, build runs with the flag; cannot stop a persistent instance, install Java or accept EULA; `hub_status` allowed, `hub_ensure` denied | R3, R12 |
| T11 | Start a second daemon | "Already running", pointing at `GET /health` | R9 |
| T12 | Capture a baseline with plugin data present | Labeled PARTIALLY_SANITIZED with `unsanitized_categories` listed | R13 |
| T13 | Stop an `immediate`-policy temp instance, inspect, start it again | Files remain after stop; start succeeds; nothing is deleted by stop→inspect→start | R19 |
| T14 | Let a session expire while a player is online | Destroy is deferred; it fires after the player leaves and the re-check sees 0 players | R19, R27 |
| T15 | Corrupt `db.sqlite`, restart the daemon | Latest backup passing `integrity_check` restored; all sessions invalidated; `RECOVERED` blocks `start` until admin confirms, then start is allowed | R20 |
| T16 | Purge/prune the cache concurrently with a restore of a referenced baseline | Restore-first-wins (artifact survives, restore succeeds) or a clean `RESTORE_FAILED` listing the missing sha256; the instance is never left partially restored | R25 |
| T17 | Agent Craftwire token attempts to stop the global instance, stop another agent's instance, deploy a plugin | All three requests are denied | R21 |
| T18 | Fail a migration step before the commit point (stop old) | Migration aborted, slot freed, old server still running and untouched | R22 |
| T19 | `daemon stop` with an instance whose process tree has a child | Diagnostics recorded show the job's `QueryInformationJobObject` pid list empty after `TerminateJobObject`; no java processes remain | R23 |
| T20 | Fabricate an orphan record whose PID exists but creation time differs | Not adopted and not killed; `ORPHANED` is flagged only when PID + exe + creation time + cmdline all match | R23 |
| T21 | `world-reset` with a junction inside `world\` pointing outside `server\` | Reset succeeds; the junction is removed; the junction target is intact | R28 |
| T22 | Previous run's log already contains `Done (`; start a slow-booting instance | Not READY on the stale line; READY only after a new `Done (` appears past the spawn offset | R26 |
| T23 | Mint an agent credential, dump `db.sqlite` | The token string is absent from the dump (only its SHA-256 hash and metadata); the token file still authenticates | R24 |
| T24 | Agent temp instance expires while idle, another expires with a player online, a third has an unreadable player count | Timeout policy applies at TTL/idle; the player-online one defers until `left the game` and `list` report 0; an unreadable count defers, never deletes | R19, R29 |
