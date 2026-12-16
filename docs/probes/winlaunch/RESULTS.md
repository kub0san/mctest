# Windows suspended-launch proof (P0.5, IMPL-01)

Run: `go test -v ./docs/probes/winlaunch` · 2026-12-16 · PASS (2.1s)

## Why the abstraction exists (documented limitation)

`os/exec` does not expose the primary thread handle returned by `CreateProcess`, so a `CREATE_SUSPENDED` child started via `exec.Cmd` cannot be resumed after Job Object assignment. Assigning after `cmd.Start()` instead is racy: the child may already have spawned descendants. The probe therefore calls `CreateProcessW` directly via `x/sys/windows`.

## Proven sequence (`docs/probes/winlaunch/main.go`)

1. `CreateProcessW` with `CREATE_SUSPENDED | CREATE_UNICODE_ENVIRONMENT | EXTENDED_STARTUPINFO_PRESENT`, `STARTUPINFOEX` carrying an explicit `PROC_THREAD_ATTRIBUTE_HANDLE_LIST` (stdin/stdout/stderr only).
2. `CreateJobObject` + `SetInformationJobObject` (`KILL_ON_JOB_CLOSE`, no breakaway).
3. `AssignProcessToJobObject` while the child is still suspended.
4. `ResumeThread(pi.Thread)` → `CloseHandle(pi.Thread)`; process + job handles retained.

## Evidence

| Test | Result | Evidence |
|---|---|---|
| `TestImmediateDescendantInJobBeforeResume` (IMPL-01) | **PASS** | Helper spawns a descendant immediately at startup (before writing its `user-code-ran` marker). After launch, `QueryInformationJobObject(JobObjectBasicProcessIdList)` lists BOTH parent and descendant pids. A post-start assignment could not produce both. |
| `TestStdioInheritanceAndHandleList` | **PASS** | `ping` round-trips through stdin→stdout (`echo:ping`) and stdin→stderr (`err:ping`). An inheritable event handle NOT in the attribute list reports `handle-not-inherited` in the child. |
| `TestTreeKill` | **PASS** | `TerminateJobObject` → parent wait handle signals → descendant pid no longer openable. |

## Reused by

P1.4's `winproc.Launch` (process supervisor) and P5.5 (Gradle builds use the same containment abstraction).
