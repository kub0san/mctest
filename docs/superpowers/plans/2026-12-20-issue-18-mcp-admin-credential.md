# Plan: #18 MCP silently runs as admin credential

## Problem
`mctest mcp` must run with agent credentials only (design §16.3, auth.go:8-9).
The `--credential-file` "use exactly that token, never fall back" behavior is
already correct in `runMCP` (when `--credential-file` is given, `mcp.Run` reads
exactly that file; no MCTEST_TOKEN/--token/cli.token fallback). What remains:
an admin-class credential (e.g. cli.token) can register an MCP session via
`POST /api/v1/sessions`, and an admin principal bypasses ownership, so MCP
tools can list/destroy every owner instance.

## Fix (issue-sanctioned: reject admin-class credentials in MCP proxy path)
`internal/daemon/api/sessions.go` `register`: reject `p.Class == "admin"` with
`FORBIDDEN_SCOPE` (403) before registering a session. `SessionsAPI` serves only
MCP proxies, so this is exactly the MCP proxy path and is server-side (cannot be
bypassed by the client).

## Tests
- `internal/daemon/api/api_test.go`: `TestMCPRejectsAdminCredential` — admin
  token POST /sessions → 403 FORBIDDEN_SCOPE; agent token POST /sessions → 201
  (agent session still works).

## Verification
- `go build ./...`, `go vet ./...` clean
- `go test ./internal/daemon/api/... ./internal/mcp/...` green; `go test ./...` green
  (except pre-existing internal/instance TestStopFailureSurfacesError race)
- PR/merge/close #18.

## Out of scope
- #1-#5, #9, #17: separate issues, left for their own turns.