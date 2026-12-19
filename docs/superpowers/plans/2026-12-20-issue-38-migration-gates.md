# Plan: #38 migration gates --gates-ok fabrication

## Problem
`mctest migrate cutover --gates-ok` fabricates a single green `GateResult` from an operator flag (cutover.go:193-195) and persists nothing. `mctest migrate gates` runs the gates but persists nothing keyed to the instance. So `--gates-ok` is an unverifiable attestation: the old folder can be deleted without any gate ever running against the instance. Design §18 requires every gate green before cutover.

## Fix (sanctioned: require persisted gate results keyed to the instance; refuse --gates-ok)
1. New store migration `internal/store/migrations/0015_migration_gates.sql`:
   table `migration_gates(instance_id TEXT PK, gates_ok INT, ran_at TEXT, evidence TEXT)`.
2. `cmd/mctest/migrate.go runMigrationGates`: after running gates, upsert the outcome into `migration_gates` keyed by `--instance` (gates_ok = all green, evidence = JSON of results). Persist failures too (gates_ok=0).
3. `cmd/mctest/cutover.go`: remove the `--gates-ok` flag and `gatesOK` option. For a new cutover require `--instance` and a persisted green row in `migration_gates` for that instance; otherwise refuse ("run mctest migrate gates --instance <id> first"). Pass a real green gate to the saga (now backed by persistence, not fabrication).
4. Tests (`cmd/mctest/cutover_test.go`): replace `gatesOK: true` with a persisted `migration_gates` row; add `TestCutoverRefusesWithoutPersistedGates` proving cutover refuses without a green persisted row and proceeds with one.
5. Verification: `go build ./...`, `go vet ./...`, `go test ./...` green; PR/merge/close #38.

## Out of scope
- Saga-layer re-check (enforcement lives at the CLI entry point, the only production caller; saga-level tests that pre-insert gates_ok=1 test saga mechanics, unchanged).
