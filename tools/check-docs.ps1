# Verifies the mctest documentation update (P6.7).
# Docs mode (default): the repo README is expanded, GLOBAL_TEST_SERVER.md and
# AGENTS.md carry the required mctest facts, kept historical docs are marked,
# and every reference that still flips at cutover is printed explicitly.
# -Cutover: requires ZERO active references to the retired folder; it passes
# only after the real migration.
# Usage: powershell -File tools/check-docs.ps1 [-Cutover] [-GlobalDoc <path>] [-AgentsDoc <path>]
# The two canonical docs live outside this repo; the defaults are the machine
# this migration was written on, so pass them on any other checkout.
param(
  [switch]$Cutover,
  [string]$GlobalDoc = 'C:\Projects\GLOBAL_TEST_SERVER.md',
  [string]$AgentsDoc = 'C:\Projects\AGENTS.md'
)
$ErrorActionPreference = 'Stop'
$root = Split-Path -Parent $PSScriptRoot
$inventory = Join-Path $root 'docs/migration-preflight.md'
$readme = Join-Path $root 'README.md'
$globalDoc = $GlobalDoc
$agentsDoc = $AgentsDoc
$ownedDocs = @($readme, $globalDoc, $agentsDoc)
$pattern = 'global-test-server|TestServer\.ps1|start-server\.cmd|start-issue4-smoke\.cmd|TestServerWorktree\.ps1|qcart-chat-bridge|restart-opencode\.ps1'
$marker = '(?i)historical'

if (-not (Test-Path -LiteralPath $inventory)) { throw "missing: $inventory" }

# --- Parse the preflight inventory (same row format as check-preflight) ------
$rows = New-Object System.Collections.Generic.List[object]
$lineNo = 0
foreach ($line in Get-Content -LiteralPath $inventory) {
  $lineNo++
  if ($line -notmatch '^\|') { continue }
  $cells = $line.Trim().Trim('|') -split '\|' | ForEach-Object { $_.Trim() }
  if ($cells.Count -lt 4) { continue }
  $loc, $category, $action, $note = $cells[0], $cells[1], $cells[2].ToLowerInvariant(), ($cells[3..($cells.Count - 1)] -join ' | ')
  if ($loc -match '^scheduled-task:(?<task>.+)$') {
    $rows.Add([pscustomobject]@{ Kind = 'task'; Task = $Matches.task; File = $null; Spec = $null; Category = $category; Action = $action; Note = $note; DocLine = $lineNo })
    continue
  }
  if ($loc -match '^(?<file>[A-Za-z]:\\.+?):(?<spec>\*|\d+(?:-\d+)?)$') {
    $rows.Add([pscustomobject]@{ Kind = 'file'; Task = $null; File = $Matches.file; Spec = $Matches.spec; Category = $category; Action = $action; Note = $note; DocLine = $lineNo })
  }
}
if ($rows.Count -eq 0) { throw "no rows parsed from $inventory" }

function Get-Hits([string]$file) {
  if (-not (Test-Path -LiteralPath $file -PathType Leaf)) { Write-Warning "skipping missing file: $file"; return @() }
  $leaf = Split-Path $file -Leaf
  @(Select-String -LiteralPath $file -Pattern $pattern -AllMatches -ErrorAction SilentlyContinue) |
    Where-Object {
      # A file referencing its OWN name (usage examples) is not an old-path
      # reference: keep the line only when some match is not the file's leaf.
      @($_.Matches | Where-Object { $_.Value -ne $leaf }).Count -gt 0
    }
}

function Test-HistoricalLine($line) { return ($line -match $marker) }

if (-not $Cutover) {
  $problems = New-Object System.Collections.Generic.List[string]

  # 1. The repo README covers build, run, data root and migration.
  $readmeText = ''
  if (Test-Path -LiteralPath $readme) { $readmeText = Get-Content -LiteralPath $readme -Raw }
  else { $problems.Add("missing: $readme") }
  foreach ($needle in @('## Build', '## Run', '## Data root', '## Migration')) {
    if ($readmeText -notmatch [regex]::Escape($needle)) { $problems.Add("README is not expanded: missing '$needle'") }
  }
  if ($readmeText -notmatch '%LOCALAPPDATA%\\mctest') { $problems.Add('README does not name the data root %LOCALAPPDATA%\mctest') }

  # 2. Required mctest facts in the two canonical docs.
  foreach ($doc in @($globalDoc, $agentsDoc)) {
    if (-not (Test-Path -LiteralPath $doc)) { $problems.Add("missing: $doc"); continue }
    $text = Get-Content -LiteralPath $doc -Raw
    foreach ($fact in @('24817', '25566', 'mctest daemon')) {
      if ($text -notmatch [regex]::Escape($fact)) { $problems.Add("$doc`: missing required mctest fact '$fact'") }
    }
    if ($text -notmatch '(?i)mctest daemon owns') { $problems.Add("$doc`: does not state that mctest daemon owns files/processes") }
    if ($text -notmatch '(?i)retir|replac') { $problems.Add("$doc`: does not say the old lifecycle is retired/replaced") }
  }

  # 3. The docs edited in this task carry no active old-path reference.
  foreach ($doc in $ownedDocs) {
    foreach ($h in Get-Hits $doc) {
      if (Test-HistoricalLine $h.Line) { continue }
      $problems.Add("active old reference remains in $doc`:$($h.LineNumber): $($h.Line.Trim())")
    }
  }

  # 4. Kept historical docs are explicitly marked in their first 30 lines.
  foreach ($r in $rows | Where-Object Action -eq 'keep-historical') {
    if ($r.Kind -ne 'file') { continue }
    if (-not $r.File.StartsWith($root, [System.StringComparison]::OrdinalIgnoreCase)) { continue }
    if (-not (Test-Path -LiteralPath $r.File)) { continue }
    $head = (Get-Content -LiteralPath $r.File -TotalCount 30) -join "`n"
    if ($head -notmatch $marker) { $problems.Add("$($r.File): kept historical but not marked historical in its first 30 lines") }
  }

  # 5. Everything that still flips at cutover is named, never silently passed.
  $pending = @($rows | Where-Object {
      $_.Action -eq 'retire' -or
      ($_.Action -eq 'edit' -and ($_.Kind -eq 'task' -or $ownedDocs -notcontains $_.File))
    })
  Write-Host "PENDING CUTOVER ($($pending.Count) row(s); flips at the real migration, not a docs failure):"
  foreach ($r in $pending) {
    $loc = if ($r.Kind -eq 'task') { "scheduled-task:$($r.Task)" } else { "$($r.File):$($r.Spec)" }
    Write-Host "  - $loc [$($r.Action)/$($r.Category)]"
  }

  if ($problems.Count -gt 0) {
    $problems | ForEach-Object { Write-Host "FAIL: $_" }
    Write-Host "docs check failed: $($problems.Count) problem(s)"
    exit 1
  }
  Write-Host "docs OK: README expanded, mctest facts present, historical docs marked, $($pending.Count) row(s) pending cutover"
  exit 0
}

# --- -Cutover: zero active references to the retired folder -----------------
$remaining = New-Object System.Collections.Generic.List[string]
$files = @($rows | Where-Object { $_.Action -in 'edit', 'retire' -and $_.Kind -eq 'file' } | ForEach-Object File | Sort-Object -Unique)
foreach ($file in $files) {
  foreach ($h in Get-Hits $file) {
    if (Test-HistoricalLine $h.Line) { continue }
    $text = $h.Line.Trim()
    if ($text.Length -gt 120) { $text = $text.Substring(0, 117) + '...' }
    $remaining.Add("$file`:$($h.LineNumber): $text")
  }
}
$taskRows = @($rows | Where-Object { $_.Action -in 'edit', 'retire' -and $_.Kind -eq 'task' })
if ($taskRows.Count -gt 0) {
  $tasks = @(Get-ScheduledTask -ErrorAction SilentlyContinue | Where-Object { $_.Actions | Where-Object { $_.Execute -match $pattern -or $_.Arguments -match $pattern } })
  foreach ($t in $tasks) { $remaining.Add("scheduled-task:$($t.TaskName): $($t.TaskPath)") }
}
if ($remaining.Count -gt 0) {
  $remaining | ForEach-Object { Write-Host "REMAINING: $_" }
  Write-Host "cutover check failed: $($remaining.Count) active old-path reference(s) remain (expected until the real migration runs)"
  exit 1
}
Write-Host 'cutover OK: no active old-path references remain'
exit 0
