# Migration preflight: old-path reference inventory (P6.1)

**Date:** 2026-12-17 · **Repo:** `C:\Tools\mctest` (`master`) · **Owner of the next step:** P6.7 (edits the active rows), P6 saga step 9 (deletes the old folder).

**Reference classes searched:** `global-test-server` (the `global-test-server-26.3` folder and anything named after it), `TestServer.ps1`, `start-server.cmd`, `start-issue4-smoke.cmd`, `TestServerWorktree.ps1`, `qcart-chat-bridge`, `restart-opencode.ps1`.

**Where:** scheduled tasks; `restart-opencode.ps1`; OpenCode MCP configs (`C:\Projects\.opencode\`, global config); `GLOBAL_TEST_SERVER.md`; `AGENTS.md` (global and project); `MINECRAFT_DEVELOPER_MCP.md`; scripts/configs under `C:\Projects`; the chat-bridge project; top-level launchers in the home dir and `C:\Tools`; the old folder itself (top level + bridge tools); this repo's `docs`.

**Bounded exclusions:** dependency trees, VCS, build/cache output, virtualenvs (`.worktrees\` is checked for `opencode.json` only), and transient `.superpowers\` SDD artifacts. Generated evidence/scratch JSON is still listed below as historical when it matches.

**Row conventions** (parsed by `tools/check-preflight.ps1`):

- Location is `C:\absolute\path:LINE`, `:START-END` for a range, or `:*` for every line of a file that is retired or historical as a whole. `scheduled-task:<name>` for a Task Scheduler entry.
- Action is one of `edit` (must change at P6.7), `retire` (deleted at cutover), `keep-historical` (immutable record, never acted on).
- `keep-historical` notes start with `historical: <document> - <why>`.
- Rows for files that no longer exist are fine: the check only fails on current hits that no row covers.

## Scheduled tasks

none found - `Get-ScheduledTask | Where-Object { $_.Actions | Where-Object { $_.Execute -match 'global-test-server|TestServer' } }` returned nothing on 2026-12-17.

## Active references (edit or retire at cutover)

| file:line | category | action | note |
|---|---|---|---|
| C:\Users\marcus panget\restart-opencode.ps1:4 | wrapper | edit | header delegates server lifecycle to the old folder's TestServer.ps1 |
| C:\Users\marcus panget\restart-opencode.ps1:12-21 | wrapper | edit | usage examples plus the hidden self-relaunch command line |
| C:\Users\marcus panget\restart-opencode.ps1:31-32 | wrapper | edit | $srvDir and $testServer still point at the old folder |
| C:\Users\marcus panget\restart-opencode.ps1:44 | wrapper | edit | comment describing TestServer.ps1's root-marked scoped stop |
| C:\Users\marcus panget\restart-opencode.ps1:50 | wrapper | edit | error message naming TestServer.ps1 |
| C:\Users\marcus panget\restart-opencode.ps1:54-56 | wrapper | edit | failure message, success message and the port 25566 note |
| C:\Users\marcus panget\restart-opencode.ps1:72 | wrapper | edit | comment about TestServer.ps1 log-readiness output |
| C:\Projects\GLOBAL_TEST_SERVER.md:6-9 | docs | edit | canonical guide points at the old folder README and TestServer.ps1 |
| C:\Projects\GLOBAL_TEST_SERVER.md:13 | docs | edit | reset narrative invoking TestServer.ps1 |
| C:\Projects\GLOBAL_TEST_SERVER.md:21 | docs | edit | location table lists the old folder |
| C:\Projects\GLOBAL_TEST_SERVER.md:29-31 | docs | edit | promoted-path section for TestServer.ps1 |
| C:\Projects\GLOBAL_TEST_SERVER.md:51-60 | docs | edit | command block: cd old folder, TestServer.ps1 verbs |
| C:\Projects\GLOBAL_TEST_SERVER.md:92 | docs | edit | deploy example |
| C:\Projects\GLOBAL_TEST_SERVER.md:100 | docs | edit | Craftwire instance named global-test-server-26.3 |
| C:\Projects\GLOBAL_TEST_SERVER.md:104 | docs | edit | earlier verification note naming the instance |
| C:\Projects\GLOBAL_TEST_SERVER.md:112 | bridge | edit | legacy bridge is the configured default with a live pid |
| C:\Projects\GLOBAL_TEST_SERVER.md:129-157 | bridge | edit | bridge launch/read/stop commands and old log paths |
| C:\Projects\GLOBAL_TEST_SERVER.md:176 | docs | edit | MCP map rule "TestServer.ps1 owns files/processes" |
| C:\Projects\GLOBAL_TEST_SERVER.md:187 | docs | edit | snapshot/reset advice naming TestServer.ps1 |
| C:\Projects\AGENTS.md:9 | docs | edit | only-local-server ownership line |
| C:\Projects\AGENTS.md:26 | docs | edit | canonical locations |
| C:\Projects\AGENTS.md:28 | docs | edit | lifecycle and file-ops rule |
| C:\Projects\AGENTS.md:30 | docs | edit | MCP ownership rule |
| C:\Projects\AGENTS.md:32 | bridge | edit | legacy bridge stays live until the parent agent migrates |
| C:\Projects\MINECRAFT_DEVELOPER_MCP.md:7 | docs | edit | managed by TestServer.ps1; names start-server.cmd and the desktop shortcut |
| C:\Projects\MINECRAFT_DEVELOPER_MCP.md:11-13 | docs | edit | promoted-path section |
| C:\Projects\MINECRAFT_DEVELOPER_MCP.md:42 | docs | edit | folder tree lists the old server folder |
| C:\Projects\MINECRAFT_DEVELOPER_MCP.md:47 | docs | edit | restart prerequisite |
| C:\Projects\MINECRAFT_DEVELOPER_MCP.md:69 | docs | edit | DeveloperMCP config path inside the old folder |
| C:\Projects\MINECRAFT_DEVELOPER_MCP.md:118-120 | docs | edit | console cautions using TestServer.ps1 stop/restart/deploy |
| C:\Projects\MINECRAFT_DEVELOPER_MCP.md:128-138 | docs | edit | cd old folder plus status/verify commands |
| C:\Projects\MINECRAFT_DEVELOPER_MCP.md:156 | docs | edit | restart/status prerequisite |
| C:\Projects\MINECRAFT_DEVELOPER_MCP.md:174-178 | docs | edit | troubleshooting table rows |
| C:\Projects\MINECRAFT_DEVELOPER_MCP.md:195 | docs | edit | verbatim ownership rule from TestServer.ps1 -Help |
| C:\Projects\MINECRAFT_DEVELOPER_MCP.md:204-206 | docs | edit | restart/status command block |
| C:\Projects\chat-bridge\AGENTS.md:15 | bridge | edit | read-only log path points at the old folder |
| C:\Projects\chat-bridge\AGENTS.md:28 | bridge | edit | legacy bridge still described as the configured default |
| C:\Projects\chat-bridge\README.md:142 | bridge | edit | live log location row |
| C:\Projects\chat-bridge\README.md:187-194 | bridge | edit | legacy daemon notes and its stop command |
| C:\Projects\chat-bridge\config.example.json:11 | bridge | edit | default log path |
| C:\Projects\chat-bridge\src\chat_bridge\config.py:23 | bridge | edit | default log path constant |
| C:\Tools\global-test-server-26.3\README.md:* | path+script | retire | deleted with the folder (A3) |
| C:\Tools\global-test-server-26.3\TestServer.ps1:* | script | retire | deleted with the folder after the saga's stop step |
| C:\Tools\global-test-server-26.3\TestServerWorktree.ps1:* | script | retire | stale fork, deleted with the folder |
| C:\Tools\global-test-server-26.3\start-server.cmd:* | script | retire | legacy launcher, deleted with the folder |
| C:\Tools\global-test-server-26.3\start-issue4-smoke.cmd:* | script | retire | legacy launcher, deleted with the folder |
| C:\Tools\global-test-server-26.3\tools\qcart-chat-bridge\README.md:* | bridge | retire | deleted with the folder; the live bridge moves to C:\Projects\chat-bridge |
| C:\Tools\global-test-server-26.3\tools\qcart-chat-bridge\watch_chat.py:29 | bridge | retire | default log path inside the folder being deleted |

## Historical documents (keep-historical)

| file:line | category | action | note |
|---|---|---|---|
| C:\Tools\mctest\docs\legacy-audit.md:* | historical | keep-historical | historical: docs/legacy-audit.md - P0 audit evidence of the old folder; superseded after deletion, kept as the §19 parity record |
| C:\Tools\mctest\docs\craftwire-capability-audit.md:103 | historical | keep-historical | historical: docs/craftwire-capability-audit.md - P4 probe evidence quoting the old instance name; immutable measurement |
| C:\Tools\mctest\docs\superpowers\specs\2026-12-16-mctest-design.md:* | historical | keep-historical | historical: docs/superpowers/specs/2026-12-16-mctest-design.md - approved design record; §18 and §19 intentionally describe the old server |
| C:\Tools\mctest\docs\superpowers\plans\2026-12-16-mctest-implementation-plan.md:* | historical | keep-historical | historical: docs/superpowers/plans/2026-12-16-mctest-implementation-plan.md - implementation plan; task text quotes the old paths by design |
| C:\Projects\login-core\docs\evidence\standalone-e2e\list-instances-1.json:* | historical | keep-historical | historical: login-core standalone-e2e evidence - captured MCP output from a past run, never executed |
| C:\Projects\login-core\docs\evidence\standalone-e2e\preflight.result.json:* | historical | keep-historical | historical: login-core standalone-e2e evidence - captured MCP preflight output, never executed |
| C:\Projects\pvp-core\.planning\audit-issues-all.json:* | historical | keep-historical | historical: pvp-core audit issue export - GitHub issue bodies mentioning the server, not runtime config |
| C:\Projects\pvp-core\.scratch\audits\prep\all-issues.json:* | historical | keep-historical | historical: pvp-core audit prep export - GitHub issue bodies mentioning the server, not runtime config |
| C:\Projects\pvp-core\.scratch\audits\prep\all-prs.json:* | historical | keep-historical | historical: pvp-core audit prep export - GitHub pull-request bodies mentioning the server, not runtime config |
| C:\Projects\pvp-core\.scratch\audits\work\all-issues-utf8.json:* | historical | keep-historical | historical: pvp-core audit work export - GitHub issue bodies mentioning the server, not runtime config |
| C:\Projects\pvp-core\.scratch\live-qa-campaign\evidence\final-state.json:* | historical | keep-historical | historical: pvp-core live-QA evidence - captured TestServer.ps1 commands and instance state from a finished campaign |
| C:\Projects\pvp-core\.scratch\live-qa-campaign\evidence\issue30-gui-reads.json:* | historical | keep-historical | historical: pvp-core live-QA evidence - captured plugin config path from a finished campaign |
| C:\Projects\pvp-core\.scratch\live-qa-campaign\evidence\phase1-baseline-server-info.json:* | historical | keep-historical | historical: pvp-core live-QA evidence - captured server_info from a finished campaign |

## Searched, no old-path hits

| location | result |
|---|---|
| C:\Projects\.opencode\opencode.json | no hits (MCP entries carry no old path) |
| C:\Users\marcus panget\.config\opencode\opencode.json | no hits |
| C:\Users\marcus panget\.config\opencode\AGENTS.md | no hits |
| C:\Projects top-level | only AGENTS.md, GLOBAL_TEST_SERVER.md and MINECRAFT_DEVELOPER_MCP.md matched (listed above) |
| C:\Tools top-level | no hits besides the old folder |
| every opencode.json under C:\Projects (incl. .worktrees) | only C:\Projects\.opencode\opencode.json exists, no hits |

## Notes

- The desktop shortcut "MC 26.3 Test Server" (named as a legacy launcher in `MINECRAFT_DEVELOPER_MCP.md:7`) is no longer on the user or public Desktop (checked 2026-12-17). Nothing to repoint; it retires with the folder.
- The saga itself still calls `TestServer.ps1 stop` (step 1) and the bridge switch (step 8) before deletion - those rows are `retire`, not `edit`.
- Re-run `powershell -File tools/check-preflight.ps1` after P6.7 edits. A hit whose line moved must get a new row; a hit that was removed needs no row cleanup.
