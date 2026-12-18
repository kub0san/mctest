# Deferred follow-ups

Everything here is real but not load-bearing. Full detail (each item, its
review context and rulings) lives in the execution ledger:
`.superpowers/sdd/2026-12-16-mctest-implementation-plan/progress.md`.

## Before the real cutover

- The migration gates must be green first (clean boot past the 3-min startup
  timeout, Craftwire hub running, deploy verification, player-join evidence
  from the main account). See the ledger's REAL MIGRATION entry.

## Parked from the final whole-branch review

| # | Finding | Notes |
|---|---|---|
| 4 | `daemon stop` is a hard kill; `--force` is a no-op | implement the graceful stop sequence (§8) |
| 7 | Missing routes: `POST /instances/{id}/reset`, `POST /baselines/{id}/restore`, `GET /hub`, `POST /hub/ensure`, `GET /sessions`; MCP/frontend shapes; UI pages not mounted | |
| 15 | Chat-bridge record stays `rolled_back`, wedging a retried cutover | workaround: delete the record file |
| 18 | Startup orphan-check (T20) not wired | low exposure: the job refuses breakaway |

## Renames

- `qcart` is the user's MAIN account, not a bot: rename the `--qcart-*`
  gate flags and `allowed_player_identities` after the cutover.
- `authmePAL` in the global AGENTS.md is the legacy name of `login-core`.

## Deferred minors

~150 Minor findings from per-task reviews, each recorded as
`Task <N>: minor (deferred): ...` in the ledger. The final review triaged
them: none block merge beyond the four parked items above.
