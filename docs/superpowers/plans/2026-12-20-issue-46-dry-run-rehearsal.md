# Plan: #46 migration dry-run is not dry (rehearsal documentation)

## Problem
`migrate cutover --dry-run` is advertised as "S1 is a no-op and S10 deletion is skipped" but actually runs S2-S9 (baseline capture/restore, slot-0 reassignment, config rewrites, starting the new global, smoke, chat-bridge switch) for real against the live server and bridge, then rolls them back. Only S10 deletion is skipped. The plan text undersells what a dry run does to the live server and bridge (issue #46).

## Fix (issue-sanctioned option: document as a rehearsal with rollback)
- `cmd/mctest/cutover.go`:
  - Dry-run header: call it a "rehearsal" and state S2-S9 run for real against the live server/bridge then roll back; S1 is skipped (old server already stopped) and S10 deletion is skipped.
  - S10 note: "skipped: deletion only after the final smoke".
  - Completion message: "rehearsal complete: ...".
- `cmd/mctest/cutover_test.go`:
  - `TestCutoverDryRunCLI`: assert output describes itself as a rehearsal (already asserts S2-S9 ran for real and deletion skipped).
- Verification: `go build ./...`, `go vet ./...`, `go test ./...` green; PR/merge/close #46.

## Scope (deliberately NOT changing)
- No behavior change to the dry run itself (production cannot fake real baselines/configs/smoke/bridge; the sanctioned fix is accurate documentation).
- #38 (`--gates-ok` fabrication) is a separate issue, left for its own turn.
