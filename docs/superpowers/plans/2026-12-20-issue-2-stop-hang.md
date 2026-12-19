# Plan: #2 server stop hangs, instance stays STOPPING

## Problem
`Lifecycle.Stop` holds `l.mu` for the entire blocking `StopGraceful` duration
(up to ~2x `ServerStopTimeoutSeconds`, default 240s), during which:
- `StopGraceful` ignores `ctx` (never checks cancellation), so a client timeout
  does not interrupt the server-side stop.
- Every other instance operation (start, stop, list, destroy) blocks on
  `l.mu`, so a retried stop queues behind the first.
- `StopGraceful` waits `timeout` via `WaitExit` AND polls `timeout` more after
  `KillJob()`, so a wedged server blocks for up to 2x the configured stop
  timeout before the job is even terminated.

Result: CLI times out at 30s, instance stays STOPPING, Java process keeps
running until `KillJob()` finally runs (or forever if `l.mu` contention
prevents retries from completing).

## Fix
`internal/instance/winproc/launch_windows.go` + `supervisor.go` (`StopGraceful`):
- Respect `ctx.Done()` in `StopGraceful`: abort the poll loop on cancellation.
- Bound total stop time: don't wait the full `timeout` twice; use `timeout`
  once for the graceful wait, then a bounded poll after `KillJob()`.

`internal/instance/lifecycle.go` (`stopProcessLocked`):
- Do NOT hold `l.mu` during the blocking `StopProcess` call: grab the process
  under the lock, release it, run `StopProcess`, then re-acquire to update
  state/map. This lets retries and other operations proceed while a stop is
  in flight.

## Tests
- `internal/instance/lifecycle_test.go`: `TestStopTransitionsToStopped` —
  READY instance, `StopProcess` that actually exits the process, verify state
  goes STOPPED and proc is removed from `l.procs`.
- `internal/instance/lifecycle_test.go`: `TestStopDoesNotHoldLockDuringStop` —
  verify another operation can proceed while a slow stop is in flight.
- `internal/instance/winproc/launch_test.go` (or supervisor_test.go):
  `TestStopGracefulRespectsContext` — cancelled context aborts the poll loop.

## Verification
- `go build ./...`, `go vet ./internal/instance/...` clean
- `go test ./internal/instance/...` green
- `go test ./...` green (except pre-existing TestStopFailureSurfacesError race)
- PR/merge/close #2.