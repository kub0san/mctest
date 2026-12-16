# Verifies docs/legacy-audit.md covers every design §19 row and the migration edit checklist.
# Usage: powershell -File tools/check-legacy-audit.ps1
$ErrorActionPreference = 'Stop'
$root = Split-Path -Parent $PSScriptRoot
$doc = Join-Path $root 'docs/legacy-audit.md'
if (-not (Test-Path $doc)) { throw "missing: $doc" }

$rows = 'setup','deploy','restart','snapshot','stop','cleanlogs','cleanbaselines','cleanpluginbackups',
        'oshi','start-server.cmd','TestServerWorktree.ps1','restart-opencode.ps1','qcart-chat-bridge',
        'Migration edit checklist','scheduled tasks','OpenCode MCP','GLOBAL_TEST_SERVER.md','AGENTS.md'
foreach ($r in $rows) { if (-not (Select-String -Quiet -Path $doc -Pattern $r)) { throw "missing: $r" } }
Write-Host "legacy audit OK: all $($rows.Count) required entries present"
