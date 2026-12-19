# Plan: #1 Server stalls at spawn-point selection during startup

## Problem
`drainProcess` in `internal/instance/create.go` drains `proc.Stdout()` in a
goroutine but drains `proc.Stderr()` **synchronously**, blocking `launch()`
until the JVM exits — so `r.Assess()` (readiness) never runs on Windows. On
top of that, if either pipe is not drained, the JVM blocks on a full 64KB
anonymous-pipe buffer once plugin logging floods stdout/stderr at spawn-point
selection. Port binds (network init precedes logging), but the JVM is deadlocked
and protocol-779 ping gets EOF. No-plugin boots because less logging keeps the
pipe below the buffer limit.

## Fix
`drainProcess`: run BOTH `drain(proc.Stdout())` and `drain(proc.Stderr())` as
goroutines. `launch()` then proceeds to `r.Assess()` (server becomes READY),
and both pipes are continuously drained so the JVM can never block on a full
pipe buffer.

## Tests
- `TestDrainProcessCapturesStreams` already covers content capture; with both
  drains as goroutines it still passes (waits for log content).
- Add `TestDrainProcessDoesNotBlock` proving `drainProcess` returns without
  waiting for the process to exit (both drains are backgrounded).

## Verification
- `go build ./...`, `go vet ./internal/instance/...` clean
- `go test ./internal/instance/... -run TestDrain` green
- `go test ./...` green (except pre-existing TestStopFailureSurfacesError race)
- PR/merge/close #1.

## Out of scope
- #2-#5, #9, #17: separate issues, left for their own turns.