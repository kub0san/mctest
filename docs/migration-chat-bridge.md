# Migrating the qcart chat bridge (P6.5, saga step S9)

**Date:** 2026-12-17 · **Repo:** `C:\Tools\mctest` (`master`) · **Owner:** `internal/daemon/migration/bridge.go` (`ChatBridge`)

The chat bridge tails the Paper log and appends one player's chat lines to `qcart-inbox.jsonl`. It currently lives under the old server folder (`...\global-test-server-26.3\tools\qcart-chat-bridge`); its canonical home is `C:\Projects\chat-bridge` (`launch.ps1`, A8). The cutover switches it exactly once and proves it still works before the old folder is deleted.

## What a switch does

`ChatBridge.Switch(ctx)` implements the saga's `BridgeSwitcher` (S9). It holds a mutex for the whole switch/rollback, so two cutovers can never drive the bridge at once.

1. **Record first.** A switch record `{oldIdentity, newIdentity, phase, probe, startedAt, updatedAt, verifiedAt}` is written atomically (temp + rename) to `RecordPath` *before* anything is stopped. The phase is the resume cursor.
2. **Identity, not PID.** A process identity is PID + exe path + creation time. The legacy process is stopped only on a full match; a reused PID (same number, different exe or creation time) is never killed. If an unidentified process still occupies the legacy home, the switch refuses to start a second bridge instead.
3. **Start and verify.** The canonical `launch.ps1` is started through the injected `Start` seam, and the process table must show it. "The launcher returned" is not success.
4. **Inbox proof.** A test chat line (`mctest bridge probe <n>`) is appended to `LogPath` (the Paper log the bridge tails). The switch then waits, bounded (`Clock`, 30 s, 250 ms poll), until that text appears in `InboxPath`. Only then is the phase `verified`.
5. **Idempotent resume.** Re-driving a `verified` record returns the verified result without touching either process. A crash at any phase continues from that phase; the probe is persisted so a resumed run never sends it twice.

Phases: `planned` → `old_stopped` → `new_started` → `verified`, or `rolled_back`.

## Rollback

`ChatBridge.Rollback(ctx)` reverses a partial or complete switch:

- It stops the canonical bridge first (identity-checked).
- It restarts the legacy `launch.ps1`, verifies the restarted process, and updates the record's old identity.
- Before and after each stage it asserts at most one bridge is running, so the legacy and canonical daemons are never alive together (two tails would duplicate inbox lines).
- With no record, or after a rollback, it is a no-op. Before any switch action it leaves the healthy legacy bridge untouched.

The saga calls `Rollback` for the reverse action R9. The saga records only a verified `BridgeSwitchResult`, so S9 cannot be marked complete on "process started".

## Seams (unit tested, no real bridge touched)

`ChatBridge` takes `RecordPath`, `LegacyRoot`, `CanonicalLaunchPath` (default `C:\Projects\chat-bridge\launch.ps1`), `InboxPath`, `LogPath`, `Clock`, `ProcessLookup`, `Start` and `Stop`. Tests inject the process table, the starter/stopper and a fake clock, and use temp paths for the record, inbox and log; the real bridge on the machine is never started or stopped. `LogPath` is the one seam beyond the initial field list: the test message has to enter the bridge where real chat enters it, through the tailed log.

The switch record default used by the check script is `%TEMP%\opencode\qcart-bridge-switch.json`; the daemon passes `RecordPath` explicitly.

## Post-switch check

`tools/check-chat-bridge.ps1` is **read-only**. It:

- counts running bridge processes (`watch_chat.py` in the command line) and fails above one;
- fails without a switch record, or when its phase is not `verified`;
- fails when `qcart-inbox.jsonl` was last written at or before the record's `startedAt`.

It never starts, stops or writes anything, and exits non-zero with a clear message. Run it after a real switch:

```powershell
powershell -File tools/check-chat-bridge.ps1
```

On a machine where the switch has not run yet it fails with "no bridge switch record" - that is the intended answer, not a bug.
