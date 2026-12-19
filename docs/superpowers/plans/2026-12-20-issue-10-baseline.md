# Plan: #10 baseline restore destroys uncaptured files

## Problem
`RestoreTo` renames the whole server tree aside and swaps in the staged subset, but `capture` only saves world dirs, plugin data dirs, server.properties, ops.json and config/. Files present at capture time but not in that subset (eula.txt, whitelist.json, banned-players.json, top-level plugin files, logs, ...) are silently destroyed. A restored instance can then fail to start (missing eula.txt).

## Fix (issue-sanctioned: capture the full server root)
`snapshot.go` `capture()`:
- Replace the selective copy (worlds/plugins/config/server.properties/ops.json) with a full-tree `copyTree("")` of the server root, so the manifest records every file.
- Keep `session.lock` skipped (copyTree already does); keep `server.jar` and `plugins/*.jar` content-addressed (skip them in `copyOne`, they're recorded in `Jars`).
- `worldRels`/`pluginRels` still computed for `Manifest.WorldDirs`/`PluginDataDirs` and `SanitizeServer`.
- `restore.go` unchanged: whole-tree swap restores the now-complete baseline.

## Tests
- `snapshot_test.go` `TestCaptureContentsAndAtomicity`: `logs/latest.log` is now captured (move from "must not be copied" to "must be captured"); `server.jar`/`plugins/Foo.jar` remain not copied as files (content-addressed).
- Add `TestCaptureCapturesUncapturedFiles` proving eula.txt/whitelist.json/banned-players.json/logs are captured and restored (capture then restore → target contains them).

## Verification
- `go build ./...`, `go vet ./internal/baseline/...`, `go test ./internal/baseline/...` green; `go test ./...` green (except pre-existing instance race).
- PR/merge/close #10.

## Out of scope
- #18 (MCP admin credential) is a separate issue, left for its own turn.
