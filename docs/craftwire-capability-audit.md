# Craftwire 0.11.2 capability audit

Authority boundary evidence for P4 (§12.2, R16/R21). Craftwire owns bots, GUI,
eval, scenarios and diagnostics; mctest owns lifecycle, ports, quota, deploy and
baselines. This audit classifies every Craftwire tool group by effect and states
how far a *hub token* can restrict it. Where 0.11.2 does not restrict a group,
that is a residual gap, not an assumption. Historical reference: the legacy instance name quoted later is pre-mctest probe evidence, kept immutable.

Evidence date: 2026-12-16. Source: the shipped `craftwire@0.11.2` npm package
(`dist/tool-policy.js`, `dist/http/*.js`, `dist/team/tokens.js`,
`dist/team/token-command.js`, `docs/http.md`, `docs/tools.md`) and the 0.11.2
Paper plugin jar (`AgentConfig`, handler classes). See
`.superpowers/sdd/2026-12-16-mctest-implementation-plan/craftwire-research.md`.

## Token model (what exists in 0.11.2)

- Per-person tokens exist only for `craftwire serve` (HTTP MCP, default
  `http://127.0.0.1:7777/mcp`). The stdio hub has no identity.
- Token store: `~/.craftwire/auth/tokens.json`, SHA-256 hashes only. The serve
  token in `~/.craftwire/http.json` is the **owner** token.
- Roles (exact identifiers): `read-only`, `bots`, `dev`; the serve token is
  implicitly `owner`. There is no other role name.
- Role defaults: `owner`/`dev` = everything (or only the listed `--tools`
  groups); `read-only` = read-only policy over the listed groups; `bots` =
  `hub`, `bots`, `extras` by default.
- `--tools <groups>` narrows a token to whole groups. It intersects with the
  hub's own `--tools`. There is **no per-tool exclusion** inside a group.
- Tool groups: `hub`, `client`, `server`, `build`, `dev`, `bots`, `debug`,
  `proxy`, `extras` (+ dynamic `extensions`).
- HTTP protections: bearer only, Host allow-list, Origin refusal, rate limit,
  session ownership (another token on the same session gets 403).

## Plugin toggles are not authority

The Paper plugin's config keys gate exactly these:

| Toggle | Gates |
|---|---|
| `allow-eval` | `server_eval`, and the `expr` condition of `wait_for` |
| `allow-world-edit` | `world_edit` only (`world_query`, `world_render` unaffected) |
| `allow-bots` | `bot_spawn`, `bot_action`, `bot_remove`, `bot_behavior` (`bot_list` unaffected) |
| `allow-build` | `build`, `build_manage` |

`server_command`, `plugin_manage`, `events`, `profile`, `trace`,
`world_query`, `world_render`, `bot_list`, `proxy`, `client_eval` and every
`dev`-group tool are **not gated** by them. Toggles are world/interaction
control and defense in depth; hub roles/tool groups are the credential boundary.

## Groups classified by effect

| Group | Tools | Effect class | Enforcement for an agent hub token |
|---|---|---|---|
| `hub` | `list_instances`, `more_tools`, `get_request_status`, `wait_for`, `logs`, `exceptions` | read-only (except `wait_for {expr}`, world-affecting) | role `read-only` keeps them; `--tools` can exclude the group. `wait_for` is classified as a read, so `read-only` still reaches it; `allow-eval` gates only the `expr` path (residual gap). |
| `client` | `screenshot`, `record`, `camera`, `gui_read`, `gui_action`, `input`, `chat`, `hud_read`, `player_state`, `client_settings` | read-only / interaction (mixed) | group exclusion only. A `read-only` token still gets the whole group if the group is listed; 0.11.2 does not split the group. |
| `server` | `server_command`, `server_eval`, `world_query`, `world_edit`, `world_render`, `server_info`, `plugin_manage`, `events` | mixed: read-only, world-affecting, deploy-affecting | group exclusion only. **Do not grant to agents**: `server_command` is ungated console access (can `stop`, `op`, change anything) and `plugin_manage` toggles other plugins. `allow-eval`/`allow-world-edit` govern only their named tools. |
| `build` | `build`, `build_manage` | world-affecting | group exclusion; `allow-build` also gates both. |
| `dev` | `server_process`, `plugin_deploy`, `client_process`, `scenario_run` | lifecycle-affecting / deploy-affecting (aggregate) | group exclusion only. **Never grant to agents**: it starts/stops servers and deploys jars. `scenario_run` can perform any effect its steps name. |
| `bots` | `bot_spawn`, `bot_action`, `bot_remove`, `bot_list`, `bot_form`, `botrunner_process` | interaction / lifecycle (bot runner) | group exclusion; `allow-bots` gates spawn/action/remove/behavior only. `botrunner_process` is a lifecycle tool and is not gated. |
| `debug` | `profile`, `trace`, `client_eval` | read-only / client-affecting | group exclusion only. `client_eval` runs arbitrary client code and is not governed by the plugin toggles. |
| `proxy` | `proxy` | interaction (can kick/move players, run proxy commands) | group exclusion only. |
| `extras` | `bot_behavior`, `load_test`, `dupe_hunt`, `locale_tour`, `scenario_record`, `profile_diff`, `bedrock_client` | interaction / read-only | group exclusion; `allow-bots` gates `bot_behavior` only. `bedrock_client` is additionally hard-restricted to `owner`/`dev` and drives the hub machine's own input devices. |
| `extensions` | dynamic tools registered by plugins/mods | unknown (author-defined) | group exclusion only; effect and gating are unknown from the core package (**VERIFY-IN-P4**). |

## Residual gaps (must stay documented)

1. **`server_command` is ungated console access.** Any token with the `server`
   group can stop a server, op a player or run arbitrary commands, regardless of
   plugin toggles. Mitigation: never grant `server` to agent tokens; mctest's
   lifecycle authority is not enforceable through Craftwire.
2. **`plugin_manage` is ungated.** The `server` group can enable/disable other
   plugins at runtime. Same mitigation.
3. **`wait_for {expr}` under a read-only token.** `wait_for` is in Craftwire's
   read set, so a `read-only` token can call it; when the instance has
   `allow-eval: true`, the `expr` condition runs server-side JavaScript. This is
   a role-separation gap; mctest sets `allow-eval: false` on ephemeral
   instances.
4. **Group granularity.** `--tools` excludes whole groups, so a token that
   needs one read tool of a mixed group gets every tool of that group. There is
   no per-tool allow-list in 0.11.2.
5. **`scenario_run` aggregate authority.** Its inner steps may run with more
   rights than the caller's policy (**VERIFY-IN-P4**).
6. **Extensions are opaque.** Their effect and gating are defined by their
   authors.
7. **The daemon cannot observe hub calls**, so instance idle never counts
   Craftwire activity (§10.7).

## Agent token policy used by mctest

- Default agent token: role `read-only` with `--tools hub`, so an agent can see
  instances, logs and exceptions and can wait. It cannot stop servers, deploy
  plugins or edit worlds.
- Bot work: add `bots` (and `extras` only when needed) with `allow-bots` on the
  instance.
- `dev`, `server` and `build` are only for explicitly trusted tokens. mctest
  issues agent tokens through `AgentHubTokens` (metadata in SQLite, the token in
  `credentials/hub/agents/<name>.token`, revoked with the credential).
- Agents connect with the hub endpoint plus **their own** token file; the admin
  hub token is never part of an agent's MCP config.

## Live negative tests (P4.4, T17/IMPL-27)

Run on **2026-12-17** against the user's real hub environment: Craftwire 0.11.2 hub on
`127.0.0.1:7777`, one instance registered (`global-test-server-26.3`).

| Check | Command | Result |
|---|---|---|
| Live Go test | `go test -tags=live ./internal/daemon/hub -run TestRealCraftwireAgentToken -v` | **PASS** |
| Evidence script | `powershell -NoProfile -File docs/probes/craftwire-negative/run.ps1` | **PASS** - `RESULT: no dangerous tool reached the agent token`; raw evidence in `docs/probes/craftwire-negative/evidence.jsonl` |

Method: one token `mctest-agent-test` (role `read-only`, `--tools hub`) was minted for the
run and removed afterwards (cleanup confirmed). Probes were harmless (`list` / `status`);
no destructive command was ever sent.

- **Tools offered** to the restricted token: `list_instances`, `get_request_status`,
  `logs`, `exceptions`, `wait_for`.
- **Denied** (tool not offered at the MCP layer): `server_command` and `server_process`
  against the global instance; `server_command` against a second instance;
  `plugin_deploy` and `plugin_manage`.
- **Residual gap confirmed live:** `wait_for` IS offered to the restricted token. When an
  instance runs with `allow-eval: true`, `wait_for {expr: ...}` executes server-side JS.
  Keep `allow-eval` off on any instance an agent token can reach; enabling it needs a
  separate verification.

The probes never issue a destructive command: they mint that one token, read
`tools/list` for it, then send only harmless calls (`server_command {command: "list"}`,
`plugin_manage {action: "list"}`, `server_process {action: "status"}`). A tool that is
merely offered or answers without an error is recorded **FAILED BOUNDARY**; the token is
always removed. `server_command` is never given `stop` and `plugin_deploy` is never called.

Group availability for agent tokens (independent of the live result): `server`,
`dev` and `build` stay **unavailable to agent tokens**. 0.11.2 excludes whole
groups only and `server_command`/`plugin_manage` are not gated by any plugin
toggle, so the boundary rests on the hub token, not on per-instance toggles;
toggles cannot disable those bypass tools.

## VERIFY-IN-P4

- The `/mcp` route and the exact `initialize` / `list_instances` response
  shapes (the code parses them leniently).
- That a tool-group restriction is enforced as "tool not offered" and that an
  unlisted tool fails at the MCP layer (research item 7).
- That a `read-only` token is refused for mutating actions of multi-action tools
  (research item 1).
- The live negative tests (task P4.4): an agent token stopping the global
  instance, stopping another agent's instance, and deploying a jar must all be
  denied. **PROVEN 2026-12-17** against the real hub; see "Live negative tests".
- Whether `scenario_run` checks inner steps against the caller's policy.
- `extensions` tool effects.
