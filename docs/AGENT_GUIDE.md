# mctest agent guide

How agents, sessions, and automation utilize mctest: MCP proxy, scoped credentials, CLI, and the API contract.  
Audience: agent code, session supervisors, automation scripts.  
For human operators see `docs/USER_GUIDE.md`.

## 1. The MCP proxy

`mctest mcp --credential-file <agent token file>` runs a **stdio MCP server**. Agents connect over stdio and call tools. The proxy forwards to the daemon API over loopback (`127.0.0.1:24817`) with the agent's bearer token.

Start it:

```powershell
# Mint an agent token first (admin, one-time)
mctest auth create-agent --ttl-days 30
# -> prints the token once; save it to <data-root>\credentials\agent.token

# Run the proxy
mctest mcp --credential-file %LOCALAPPDATA%\mctest\credentials\agent.token
```

The MCP server exposes tools mirroring the daemon API: instance list/start/stop/restart/destroy, logs, console, operations poll, projects, baselines, settings. Each tool maps to one real API operation; nothing is faked.

## 2. Credentials (agents never hold admin tokens)

| Credential | File | Purpose | Stored where |
|------------|------|---------|--------------|
| ui.token | `<data-root>\credentials\ui.token` | desktop admin | re-derived from file at startup |
| cli.token | `<data-root>\credentials\cli.token` | CLI admin | re-derived from file at startup |
| agent token | minted by `mctest auth create-agent` | scoped agent access | agent holds it; daemon validates |

Rules:
- **Credentials never in browser storage.** The desktop gets its token from the Go binding (`DaemonService.APIConfig()`), holds it in memory only.
- Agent credentials expire after `agent_credential_ttl_days` (default 0 = never). Set a TTL for short-lived automation.
- **Revoking a credential terminates its live WS streams** — not just blocks new tickets. Use `mctest auth revoke <token>` to cut an agent off immediately.
- Rotate with `mctest auth rotate <token>` (new value, same grants).

Token resolution for the CLI: `MCTEST_TOKEN` env → `--token` → `<data-root>\credentials\cli.token`.

## 3. Sessions

Agent sessions live in the daemon's session store. A session has a lease (`session_lease_minutes`, default 10s) renewed by activity. The maintenance loop sweeps expired sessions every 30s. Session end triggers cleanup policy (§10.6): TTL/idle instances are stopped.

Agents should:
- Reuse one session per agent rather than minting per command.
- Treat a 401 as "credential revoked or expired" and re-auth.
- Not assume a session survives daemon restart; the daemon sweeps on startup.

## 4. Operations (async model)

Capture/restore/snapshot and lifecycle mutations return `202 + operation { id, state, instance_id }`. Agents poll `/api/v1/operations/<id>` (desktop follows these automatically) until `state` is `succeeded`/`failed` (the real terminal states emitted by the daemon). Never assume a create/restore finished synchronously.

## 5. What agents can do (MCP tool set)

| Domain | Tools |
|--------|-------|
| Instances | list, create, start, stop, restart, destroy, get |
| Console | send command, read output |
| Logs | read chunk (cursor-paginated) |
| Operations | poll by id |
| Projects | list projects, list builds |
| Baselines | list, capture, restore |
| Settings | read config |
| Sessions | list own session |

Every destructive tool (destroy) requires the caller's credential to have admin scope; non-admin agent tokens are refused.

## 6. API contract (Go ↔ TS)

The daemon API and the desktop TS client share a wire contract enforced by a test: a Go golden fixture (`app/frontend/src/api/__fixtures__/wire.json`) plus TS `satisfies` types (`app/frontend/src/api/types.ts`, `wire.test.ts`). Agents speaking HTTP directly should decode the §6.2 error envelope:

```json
{ "code": "<CODE>", "message": "<human message>", ... }
```

The CLI decodes this and exits non-zero with `code: message`.

## 7. Example agent loop

```
1. read agent token from file
2. mctest mcp --credential-file <file>   # stdio MCP server
3. call mcp tool "instances.list"        # enumerate
4. call "instances.start" for target     # returns operation id
5. poll "operations.get" until succeeded or failed
6. call "console.send" / "logs.read"     # operate
7. on shutdown: session ends; maintenance sweeps
```

## 8. Data root & paths

Default `%LOCALAPPDATA%\mctest\`. Override with `--data-root` or `MCTEST_DATA_ROOT`. The MCP proxy and CLI resolve the same data root so agent and operator see identical state.

## 9. Safety

- No fake stats, no invented functionality: every button/tool maps to a real API operation.
- Destructive actions need explicit confirmation (UI) or `--confirm`/admin scope (CLI/MCP).
- Credentials never in browser storage; never hardcoded; never logged.
- The daemon is a thin client owning every instance; a second daemon cannot bind the port.
