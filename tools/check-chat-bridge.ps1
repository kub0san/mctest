# Read-only post-switch check (P6.5, H22): at most one chat bridge runs and
# qcart-inbox.jsonl was appended after the switch record began. It never
# starts, stops or writes anything - it only inspects the process table, the
# switch record and the inbox.
# Usage: powershell -File tools/check-chat-bridge.ps1 [-RecordPath <json>] [-InboxPath <jsonl>]
param(
    [string]$RecordPath = (Join-Path $env:TEMP 'opencode\qcart-bridge-switch.json'),
    [string]$InboxPath = (Join-Path $env:TEMP 'opencode\qcart-inbox.jsonl')
)
$ErrorActionPreference = 'Stop'
$problems = New-Object System.Collections.Generic.List[string]

# 1. At most one bridge process (legacy and canonical both run watch_chat.py).
$bridges = @(Get-CimInstance Win32_Process -ErrorAction SilentlyContinue |
    Where-Object { $_.CommandLine -and $_.CommandLine -match 'watch_chat\.py' })
if ($bridges.Count -gt 1) {
    $pids = ($bridges | ForEach-Object { $_.ProcessId }) -join ', '
    $problems.Add("$($bridges.Count) chat-bridge processes are running (pids $pids); never run both")
}

# 2. The switch record is verified and the inbox moved after it began.
if (-not (Test-Path -LiteralPath $RecordPath)) {
    $problems.Add("no bridge switch record at $RecordPath - run the migration chat-bridge switch first")
} else {
    $rec = Get-Content -LiteralPath $RecordPath -Raw | ConvertFrom-Json
    if ($rec.phase -ne 'verified') {
        $problems.Add("switch record phase is '$($rec.phase)', want 'verified'")
    }
    $raw = $rec.startedAt
    $started = $null
    if ($raw -is [DateTimeOffset]) { $started = $raw }
    elseif ($raw -is [datetime]) { $started = [DateTimeOffset]$raw }
    elseif ($raw) {
        $started = [DateTimeOffset]::Parse([string]$raw, [Globalization.CultureInfo]::InvariantCulture, [Globalization.DateTimeStyles]::RoundtripKind)
    }
    if (-not $started) {
        $problems.Add("switch record has no startedAt timestamp")
    } elseif (-not (Test-Path -LiteralPath $InboxPath)) {
        $problems.Add("inbox $InboxPath does not exist")
    } else {
        $written = (Get-Item -LiteralPath $InboxPath).LastWriteTimeUtc
        if ($written -le $started.UtcDateTime) {
            $problems.Add("qcart-inbox.jsonl was not appended after the switch began ($($started.ToString('o'))); last write $($written.ToString('o'))")
        }
    }
}

if ($problems.Count -gt 0) {
    foreach ($p in $problems) { Write-Host "FAIL: $p" }
    exit 1
}
Write-Host "chat bridge OK: $($bridges.Count) bridge process(es), inbox appended after the switch record"
exit 0
