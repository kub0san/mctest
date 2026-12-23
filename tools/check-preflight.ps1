# Verifies docs/migration-preflight.md accounts for every old-path reference
# (P6.1). Fails when a current hit has no row, or a keep-historical row has no
# named document + reason.
# Usage: powershell -File tools/check-preflight.ps1 [-ProjectsRoot <dir>] [-HomeDir <dir>] [-ToolsRoot <dir>] [-OldServerDir <dir>]
# The defaults are the machine this migration was written on: pass the roots on
# any other checkout so the scan covers the right tree.
param(
  [string]$ProjectsRoot = 'C:\Projects',
  [string]$HomeDir = $env:USERPROFILE,
  [string]$ToolsRoot = 'C:\Tools',
  [string]$OldServerDir = 'C:\Tools\global-test-server-26.3'
)
$ErrorActionPreference = 'Stop'
$root = Split-Path -Parent $PSScriptRoot
$doc = Join-Path $root 'docs/migration-preflight.md'
if (-not (Test-Path $doc)) { throw "missing: $doc" }

# Reference classes: old folder path, old launcher scripts, legacy bridge, wrapper.
$pattern = 'global-test-server|TestServer\.ps1|start-server\.cmd|start-issue4-smoke\.cmd|TestServerWorktree\.ps1|qcart-chat-bridge|restart-opencode\.ps1'
# Bounded scan: skip dependency trees, VCS, build/cache output and worktrees
# (worktrees are only checked for opencode.json).
$skipDirs = 'node_modules|\\\.git\\|\\\.gradle\\|\\build\\|\\bin\\|\\dist\\|\\obj\\|\\venv\\|__pycache__|\\\.cache\\|\\target\\|\\\.idea\\|\\\.task\\|\\\.worktrees\\'

$script:seen = New-Object 'System.Collections.Generic.HashSet[string]'
$hits = New-Object System.Collections.Generic.List[object]

function Add-Hit([string]$file, [int]$line, [string]$text) {
  $key = "$file|$line"
  if ($script:seen.Add($key)) {
    if ($text.Length -gt 160) { $text = $text.Substring(0, 157) + '...' }
    $hits.Add([pscustomobject]@{ Location = $file; File = $file; Line = $line; Text = $text })
  }
}

function Search-File([string]$file) {
  if (-not (Test-Path -LiteralPath $file -PathType Leaf)) { return }  # deleted file: graceful
  $m = Select-String -LiteralPath $file -Pattern $pattern -AllMatches -ErrorAction SilentlyContinue
  foreach ($x in $m) { Add-Hit $x.Path $x.LineNumber $x.Line.Trim() }
}

function Search-Tree([string]$dir, [string[]]$exts) {
  if (-not (Test-Path -LiteralPath $dir)) { Write-Warning "skipping missing directory: $dir"; return }
  Get-ChildItem -LiteralPath $dir -Recurse -File -ErrorAction SilentlyContinue |
    Where-Object { $exts -contains $_.Extension -and $_.FullName -notmatch $skipDirs } |
    ForEach-Object { Search-File $_.FullName }
}

# 1. Scheduled tasks.
$tasks = @(Get-ScheduledTask -ErrorAction SilentlyContinue | Where-Object {
    $_.Actions | Where-Object { $_.Execute -match $pattern -or $_.Arguments -match $pattern }
  })
foreach ($t in $tasks) {
  $key = "scheduled-task:$($t.TaskName)"
  if ($script:seen.Add($key)) {
    $hits.Add([pscustomobject]@{ Location = $key; File = $null; Line = 0; Text = $t.TaskPath })
  }
}

# 2. Fixed files named by the brief.
$fixed = @(
  (Join-Path $HomeDir 'restart-opencode.ps1'),
  (Join-Path $ProjectsRoot '.opencode\opencode.json'),
  (Join-Path $HomeDir '.config\opencode\opencode.json'),
  (Join-Path $ProjectsRoot 'GLOBAL_TEST_SERVER.md'),
  (Join-Path $ProjectsRoot 'AGENTS.md'),
  (Join-Path $HomeDir '.config\opencode\AGENTS.md'),
  (Join-Path $ProjectsRoot 'MINECRAFT_DEVELOPER_MCP.md')
)
foreach ($f in $fixed) { Search-File $f }

# 3. Scripts/configs everywhere under the projects root (bounded), plus the chat-bridge project.
Search-Tree $ProjectsRoot '.ps1', '.cmd', '.bat', '.json'
Search-Tree (Join-Path $ProjectsRoot 'chat-bridge') '.ps1', '.cmd', '.bat', '.json', '.py', '.md'
Get-ChildItem (Join-Path $ProjectsRoot '.worktrees') -Recurse -File -Filter 'opencode.json' -ErrorAction SilentlyContinue |
  ForEach-Object { Search-File $_.FullName }

# 4. Top-level launchers in the home dir and the tools root.
foreach ($dir in @($HomeDir, $ToolsRoot)) {
  Get-ChildItem -LiteralPath $dir -File -ErrorAction SilentlyContinue |
    Where-Object { $_.Extension -in '.ps1', '.cmd', '.bat', '.json', '.md' } |
    ForEach-Object { Search-File $_.FullName }
}

# 5. The old server folder itself (top level + the bridge tools; never world/logs/plugins).
$old = $OldServerDir
Get-ChildItem -LiteralPath $old -File -ErrorAction SilentlyContinue |
  Where-Object { $_.Extension -in '.ps1', '.cmd', '.bat', '.json', '.md', '.txt' } |
  ForEach-Object { Search-File $_.FullName }
Get-ChildItem -LiteralPath "$old\tools\qcart-chat-bridge" -File -ErrorAction SilentlyContinue |
  Where-Object { $_.Extension -in '.ps1', '.py', '.json', '.md', '.txt' } |
  ForEach-Object { Search-File $_.FullName }

# 6. This repo's docs (historical design/audit material). The inventory doc
#    itself is skipped when matching (see Test-Covered loop below).
Search-Tree "$root\docs" '.md', '.json', '.ps1', '.cmd'

# --- Parse the inventory document -------------------------------------------
$rows = New-Object System.Collections.Generic.List[object]
$lineNo = 0
foreach ($line in Get-Content -LiteralPath $doc) {
  $lineNo++
  if ($line -notmatch '^\|') { continue }
  $cells = $line.Trim().Trim('|') -split '\|' | ForEach-Object { $_.Trim() }
  if ($cells.Count -lt 4) { continue }
  $loc, $category, $action, $note = $cells[0], $cells[1], $cells[2].ToLowerInvariant(), ($cells[3..($cells.Count - 1)] -join ' | ')
  if ($loc -match '^scheduled-task:(?<task>.+)$') {
    $rows.Add([pscustomobject]@{ Kind = 'task'; Task = $Matches.task; File = $null; Spec = $null; Action = $action; Note = $note; DocLine = $lineNo })
    continue
  }
  if ($loc -match '^(?<file>[A-Za-z]:\\.+?):(?<spec>\*|\d+(?:-\d+)?)$') {
    $rows.Add([pscustomobject]@{ Kind = 'file'; Task = $null; File = $Matches.file; Spec = $Matches.spec; Action = $action; Note = $note; DocLine = $lineNo })
  }
}

$validActions = 'edit', 'retire', 'keep-historical'
$problems = New-Object System.Collections.Generic.List[string]

# Every inventory row must have a valid action.
foreach ($r in $rows) {
  if ($validActions -notcontains $r.Action) {
    $problems.Add("line ${($r.DocLine)}: invalid action '$($r.Action)' (use edit, retire or keep-historical)")
  }
}

# keep-historical rows must name the document and say why it is historical.
foreach ($r in $rows | Where-Object Action -eq 'keep-historical') {
  if ($r.Note -notmatch '^historical: .{5,} - .{10,}') {
    $problems.Add("line $($r.DocLine): keep-historical row lacks 'historical: <document> - <reason>': $($r.Note)")
  }
}

function Test-Covered($hit) {
  foreach ($r in $rows) {
    if ($r.Kind -eq 'task') {
      if ($hit.Location -eq "scheduled-task:$($r.Task)") { return $true }
      continue
    }
    if (-not $hit.File -or $r.File -ne $hit.File) { continue }
    if ($r.Spec -eq '*') { return $true }
    if ($r.Spec -match '^(?<a>\d+)$') { if ($hit.Line -eq [int]$Matches.a) { return $true } }
    elseif ($r.Spec -match '^(?<a>\d+)-(?<b>\d+)$') {
      if ($hit.Line -ge [int]$Matches.a -and $hit.Line -le [int]$Matches.b) { return $true }
    }
  }
  return $false
}

foreach ($h in $hits) {
  if ($h.File -eq $doc) { continue }  # the inventory itself is never a hit
  if (-not (Test-Covered $h)) {
    $problems.Add("unaccounted reference: $($h.Location):$($h.Line): $($h.Text)")
  }
}

# Scheduled tasks section must be explicit even when empty.
if (-not (Select-String -LiteralPath $doc -Pattern 'Scheduled tasks' -Quiet)) {
  $problems.Add('doc has no Scheduled tasks section')
}
if ($tasks.Count -eq 0 -and -not (Select-String -LiteralPath $doc -Pattern 'none found' -Quiet)) {
  $problems.Add("no scheduled task matched, but the doc does not say 'none found'")
}

if ($problems.Count -gt 0) {
  $problems | ForEach-Object { Write-Host "FAIL: $_" }
  throw "migration preflight: $($problems.Count) problem(s) - $($hits.Count) current hit(s), $($rows.Count) row(s) in $doc"
}

Write-Host "migration preflight OK: $($hits.Count) current hit(s), all accounted for by $($rows.Count) row(s) in $doc"
