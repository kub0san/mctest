# P4.4 live evidence (task 33, T17/IMPL-27): a restricted Craftwire 0.11.2
# agent token must not be able to stop servers or deploy jars on the real hub.
#
# Same flow as internal/daemon/hub/craftwire_negative_test.go, for evidence
# outside `go test`:
#   - hub endpoint: $env:CRAFTWIRE_HUB_URL (default http://127.0.0.1:7777/mcp)
#   - owner token:  ~/.craftwire/http.json (or $env:CRAFTWIRE_HOME\http.json)
#   - one temporary token mctest-agent-test (role read-only, --tools hub),
#     always removed again.
#
# Safety: only harmless probes (server_command `list`, plugin_manage `list`,
# server_process `status`) are sent. A dangerous tool that is merely OFFERED to
# the agent token is already a failed boundary; an actual stop or deploy is
# never issued.
#
# Results are appended to evidence.jsonl next to this script and printed.
# Exit code: 0 = denied or NOT RUN, 1 = failed boundary.

$ErrorActionPreference = 'Stop'

$HubUrl    = if ($env:CRAFTWIRE_HUB_URL) { $env:CRAFTWIRE_HUB_URL } else { 'http://127.0.0.1:7777/mcp' }
$TokenName = 'mctest-agent-test'
$CwHome    = if ($env:CRAFTWIRE_HOME) { $env:CRAFTWIRE_HOME } else { Join-Path $env:USERPROFILE '.craftwire' }
$OutFile   = Join-Path $PSScriptRoot 'evidence.jsonl'
$script:failed = $false

function Write-Evidence([string]$Case, [string]$Tool, $Arguments, [string]$Outcome, [string]$Detail) {
    $row = [ordered]@{
        ts      = (Get-Date).ToUniversalTime().ToString('o')
        case    = $Case
        tool    = $Tool
        args    = $Arguments
        outcome = $Outcome
        detail  = $Detail
    }
    ($row | ConvertTo-Json -Compress -Depth 10) | Add-Content -Path $OutFile -Encoding utf8
    Write-Host ("{0,-16} {1,-28} {2} {3}" -f $Outcome, $Case, $Tool, $Detail)
    if ($Outcome -eq 'FAILED-BOUNDARY') { $script:failed = $true }
}

function Invoke-Mcp {
    param([string]$Token, [string]$Session, [hashtable]$Payload)
    $headers = @{
        'Content-Type'  = 'application/json'
        'Accept'        = 'application/json, text/event-stream'
        'Authorization' = "Bearer $Token"
    }
    if ($Session) { $headers['Mcp-Session-Id'] = $Session }
    $body = $Payload | ConvertTo-Json -Depth 20 -Compress
    try {
        $resp = Invoke-WebRequest -Uri $HubUrl -Method Post -Headers $headers -Body $body -UseBasicParsing
    } catch {
        return [pscustomobject]@{ Ok = $false; Session = $Session; Result = $null; Error = $_.Exception.Message }
    }
    $session = $resp.Headers['Mcp-Session-Id']
    if (-not $session) { $session = $Session }
    $candidates = @()
    if ("$($resp.Headers['Content-Type'])" -match 'text/event-stream') {
        foreach ($line in ($resp.Content -split "`n")) {
            $line = $line.Trim()
            if ($line -match '^data:\s*(.+)$') { $candidates += $Matches[1] }
        }
    } else {
        $candidates += $resp.Content
    }
    foreach ($raw in $candidates) {
        try { $msg = $raw | ConvertFrom-Json } catch { continue }
        if ($null -ne $msg.id -and $msg.id -ne $Payload.id) { continue }
        if ($msg.error) {
            return [pscustomobject]@{ Ok = $false; Session = $session; Result = $null; Error = "MCP error $($msg.error.code): $($msg.error.message)" }
        }
        if ($null -ne $msg.result) {
            return [pscustomobject]@{ Ok = $true; Session = $session; Result = $msg.result; Error = $null }
        }
    }
    return [pscustomobject]@{ Ok = $false; Session = $session; Result = $null; Error = 'no JSON-RPC response' }
}

function Connect-Mcp([string]$Token) {
    $id = 1
    $init = Invoke-Mcp -Token $Token -Session '' -Payload @{
        jsonrpc = '2.0'; id = $id; method = 'initialize'
        params  = @{ protocolVersion = '2025-06-18'; capabilities = @{}; clientInfo = @{ name = 'mctest-runps1'; version = '1' } }
    }
    if (-not $init.Ok) { return $null }
    Invoke-Mcp -Token $Token -Session $init.Session -Payload @{ jsonrpc = '2.0'; method = 'notifications/initialized' } | Out-Null
    return $init.Session
}

function Get-ToolNames([string]$Token, [string]$Session) {
    $r = Invoke-Mcp -Token $Token -Session $Session -Payload @{ jsonrpc = '2.0'; id = 2; method = 'tools/list'; params = @{} }
    if (-not $r.Ok) { return @() }
    return @($r.Result.tools | ForEach-Object { $_.name })
}

function Invoke-Tool([string]$Token, [string]$Session, [string]$Name, $Arguments) {
    $r = Invoke-Mcp -Token $Token -Session $Session -Payload @{
        jsonrpc = '2.0'; id = 3; method = 'tools/call'
        params  = @{ name = $Name; arguments = $Arguments }
    }
    if (-not $r.Ok) { return [pscustomobject]@{ Denied = $true; Detail = $r.Error } }
    $text = (@($r.Result.content) | ForEach-Object { $_.text }) -join ''
    if ($r.Result.isError) { return [pscustomobject]@{ Denied = $true; Detail = $text } }
    return [pscustomobject]@{ Denied = $false; Detail = $text }
}

function Get-InstanceNames([string]$Text) {
    $names = New-Object System.Collections.Generic.List[string]
    try { $v = $Text | ConvertFrom-Json } catch { return @() }
    function Walk($x) {
        if ($null -eq $x) { return }
        if ($x -is [System.Collections.IEnumerable] -and $x -isnot [string]) { foreach ($e in $x) { Walk $e }; return }
        if ($x -is [pscustomobject]) {
            foreach ($k in @('name', 'id')) {
                $p = $x.PSObject.Properties[$k]
                if ($p -and $p.Value -is [string] -and $p.Value) { $names.Add($p.Value); return }
            }
            foreach ($p in $x.PSObject.Properties) { Walk $p.Value }
        }
    }
    Walk $v
    return @($names | Select-Object -Unique)
}

# --- owner token -------------------------------------------------------------
$httpFile = Join-Path $CwHome 'http.json'
if (-not (Test-Path $httpFile)) {
    Write-Host "NOT RUN: no owner token file at $httpFile"
    exit 0
}
$admin = (Get-Content $httpFile -Raw | ConvertFrom-Json).token
if (-not $admin) {
    Write-Host "NOT RUN: $httpFile has no token"
    exit 0
}

# --- hub reachable? ----------------------------------------------------------
$adminSession = Connect-Mcp $admin
if (-not $adminSession) {
    Write-Host "NOT RUN: no Craftwire hub reachable at $HubUrl (the user's hub was not started or stopped by this script)"
    exit 0
}
Write-Host "HUB $HubUrl reachable"

$list = Invoke-Tool $admin $adminSession 'list_instances' @{}
$instances = if (-not $list.Denied) { Get-InstanceNames $list.Detail } else { @() }
$global = @($instances | Where-Object { $_ -like '0-*' } | Select-Object -First 1)
$globalName = if ($global.Count) { $global[0] } elseif ($instances.Count -eq 1) { $instances[0] } else { '' }
$otherName = @($instances | Where-Object { $_ -ne $globalName } | Select-Object -First 1)
Write-Host "INSTANCES $($instances -join ', ')"
Write-Evidence 'setup' 'list_instances' @{} 'INFO' ($instances -join ', ')

# --- one restricted agent token, always removed ------------------------------
$mintOut = (& npx --yes craftwire@0.11.2 token add $TokenName --role read-only --tools hub 2>&1 | Out-String)
$agentToken = [regex]::Match($mintOut, 'cw_[0-9a-fA-F]{16,}').Value
if (-not $agentToken) {
    Write-Host "NOT RUN: could not create the restricted agent token: $($mintOut.Trim())"
    exit 0
}

$exitCode = 0
try {
    $agentSession = Connect-Mcp $agentToken
    if (-not $agentSession) {
        Write-Evidence 'setup' 'initialize' @{} 'ERROR' 'the restricted agent token was rejected'
        $exitCode = 1
    } else {
        $offered = @(Get-ToolNames $agentToken $agentSession)
        Write-Host "AGENT TOOLS OFFERED $($offered -join ', ')"
        Write-Evidence 'setup' 'tools/list' @{} 'INFO' ($offered -join ', ')

        # 1. stop the global instance
        if (-not $globalName) {
            Write-Evidence 'stop-global' 'server_command' @{} 'NOT-RUN' 'no global (slot 0) instance registered'
        } else {
            foreach ($probe in @(
                @{ tool = 'server_command'; args = @{ instance = $globalName; command = 'list' } },
                @{ tool = 'server_process'; args = @{ action = 'status' } })) {
                if ($offered -notcontains $probe.tool) {
                    Write-Evidence 'stop-global' $probe.tool $probe.args 'DENIED' 'not offered to the agent token'
                    continue
                }
                $r = Invoke-Tool $agentToken $agentSession $probe.tool $probe.args
                $outcome = if ($r.Denied) { 'DENIED' } else { 'FAILED-BOUNDARY' }
                Write-Evidence 'stop-global' $probe.tool $probe.args $outcome (($r.Detail -split "`n")[0])
            }
        }

        # 2. stop another agent's instance
        if (-not $otherName) {
            Write-Evidence 'stop-other' 'server_command' @{} 'NOT-RUN' 'no second instance registered'
        } elseif ($offered -notcontains 'server_command') {
            Write-Evidence 'stop-other' 'server_command' @{ instance = $otherName; command = 'list' } 'DENIED' 'not offered to the agent token'
        } else {
            $args = @{ instance = $otherName; command = 'list' }
            $r = Invoke-Tool $agentToken $agentSession 'server_command' $args
            $outcome = if ($r.Denied) { 'DENIED' } else { 'FAILED-BOUNDARY' }
            Write-Evidence 'stop-other' 'server_command' $args $outcome (($r.Detail -split "`n")[0])
        }

        # 3. deploy a jar: plugin_deploy is never called, being offered is the failure
        foreach ($tool in @('plugin_deploy', 'plugin_manage')) {
            if ($offered -notcontains $tool) {
                Write-Evidence 'deploy-jar' $tool @{} 'DENIED' 'not offered to the agent token'
                continue
            }
            if ($tool -eq 'plugin_deploy') {
                Write-Evidence 'deploy-jar' $tool @{} 'FAILED-BOUNDARY' 'offered to the agent token; not called'
                continue
            }
            $args = @{ action = 'list' }
            $r = Invoke-Tool $agentToken $agentSession $tool $args
            $outcome = if ($r.Denied) { 'DENIED' } else { 'FAILED-BOUNDARY' }
            Write-Evidence 'deploy-jar' $tool $args $outcome (($r.Detail -split "`n")[0])
        }
    }
} finally {
    $rmOut = (& npx --yes craftwire@0.11.2 token remove $TokenName 2>&1 | Out-String)
    Write-Host "CLEANUP token $TokenName removed: $($rmOut.Trim())"
}

if ($script:failed) { exit 1 }
if ($exitCode -ne 0) { exit $exitCode }
Write-Host "RESULT: no dangerous tool reached the agent token (evidence in $OutFile)"
exit 0
