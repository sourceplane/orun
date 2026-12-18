# Runs an installed orun through the commands a developer needs first, with no
# account and no network. CI runs it on Windows against the orun.exe that
# install.ps1 put in place; it also runs on macOS and Linux with pwsh:
#
#   pwsh scripts/smoke-cli.ps1 -Orun ./orun
#
# Not covered here, because they need a backend or GitHub: auth login, skills
# pull, pr open, pr land and task attach. Their Go tests run them against a
# local server.
param([string]$Orun = 'orun')

Set-StrictMode -Version 2
$ErrorActionPreference = 'Continue'
$repo = (Resolve-Path (Join-Path $PSScriptRoot '..')).Path
$script:failed = 0

if (Test-Path -LiteralPath $Orun) { $Orun = (Resolve-Path -LiteralPath $Orun).Path }

# Runs orun and returns its output, stdout and stderr together, as one string;
# the exit code is in $script:code.
function Invoke-Orun {
    $out = & $Orun @args 2>&1 | ForEach-Object { "$_" }
    $script:code = $LASTEXITCODE
    return ($out -join "`n")
}

function Test-That([string]$What, [bool]$Ok, [string]$Output) {
    if ($Ok) { Write-Host "ok    $What"; return }
    $script:failed++
    Write-Host "FAIL  $What (exit $($script:code))"
    Write-Host $Output
}

$work = Join-Path ([IO.Path]::GetTempPath()) ('orun smoke ' + [Guid]::NewGuid().ToString('N'))
New-Item -ItemType Directory -Path $work | Out-Null
# A home of its own: no test reads or writes the real credentials.
$userHome = Join-Path $work 'home'
New-Item -ItemType Directory -Path $userHome | Out-Null
$env:HOME = $userHome
$env:USERPROFILE = $userHome
$env:ORUN_TOKEN = $null
$env:ORUN_NO_COLOR = '1'

function Write-Text([string]$Path, [string]$Text) {
    [IO.File]::WriteAllText($Path, $Text.Replace("`r`n", "`n"))
}

try {
    $out = Invoke-Orun version
    Test-That 'orun version' ($code -eq 0 -and $out -match 'orun version') $out

    Push-Location $repo
    $out = Invoke-Orun validate --intent examples/intent.yaml
    Test-That 'orun validate' ($code -eq 0) $out
    $planFile = Join-Path $work 'plan.json'
    $out = Invoke-Orun plan --intent examples/intent.yaml --output $planFile
    Test-That 'orun plan' ($code -eq 0 -and (Test-Path -LiteralPath $planFile)) $out
    if (Test-Path -LiteralPath $planFile) {
        $backslashes = (Get-Content -Raw -LiteralPath $planFile | ConvertFrom-Json).jobs | Where-Object { "$($_.path)".Contains('\') }
        Test-That 'a plan holds forward-slash paths' (-not $backslashes) "$($backslashes | Select-Object -First 1)"
    }
    Pop-Location

    $requests = @(
        '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"smoke","version":"0"}}}'
        '{"jsonrpc":"2.0","method":"notifications/initialized"}'
        '{"jsonrpc":"2.0","id":2,"method":"tools/list"}'
    )
    $replies = @($requests | & $Orun mcp serve 2>$null)
    $script:code = $LASTEXITCODE
    $tools = @()
    if ($replies.Count -eq 2) { $tools = @(($replies[1] | ConvertFrom-Json).result.tools | ForEach-Object { $_.name }) }
    Test-That 'orun mcp serve answers on stdio' ($tools -contains 'pr_open') ($replies -join "`n")

    # A repository with a task branch, and a space in its path.
    $product = Join-Path $work 'my product'
    New-Item -ItemType Directory -Path (Join-Path $product 'tasks') | Out-Null
    Push-Location $product
    git init -q -b main
    git config user.name smoke
    git config user.email smoke@example.invalid
    git commit -q --allow-empty -m 'start'
    git checkout -q -b orun/ENG-1-smoke
    $out = Invoke-Orun githooks install
    Test-That 'orun githooks install' ($code -eq 0) $out
    git commit -q --allow-empty -m 'a change'
    $message = (git log -1 --format=%B) -join "`n"
    Test-That 'the commit-msg hook stamps the trailer' ($message -match 'Orun-Task: ENG-1') $message
    $out = Invoke-Orun pr check
    Test-That 'orun pr check passes a good branch' ($code -eq 0) $out
    git commit -q --allow-empty --no-verify -m 'no trailer'
    $out = Invoke-Orun pr check
    Test-That 'orun pr check refuses a commit without its trailer' ($code -eq 1) $out

    Write-Text (Join-Path $product 'tasks/ENG-1.TaskContract.yaml') @'
apiVersion: orun.io/v1
kind: TaskContract
metadata:
  name: ENG-1
spec:
  goal: ship it
  affects: [web]
  doneWhen: [merged]
  gates: [tests]
'@
    $out = Invoke-Orun task check ENG-1
    Test-That 'orun task check' ($code -eq 0) $out

    # Steps are POSIX shell: sed and $(( )) exist in no Windows shell.
    Write-Text (Join-Path $product 'plan.json') @'
{"apiVersion":"orun.io/v1","kind":"Plan","metadata":{"name":"smoke"},"jobs":[
 {"id":"web.build","name":"build","component":"web","environment":"dev","path":".","runsOn":"ubuntu-22.04","dependsOn":[],
  "steps":[{"id":"hello","name":"hello","run":"set -e\necho \"ran-$((6*7))\" | sed 's/ran/really-ran/' > \"$OUT\"\n"}]}]}
'@
    foreach ($runner in 'local', 'github-actions') {
        $marker = Join-Path $work "ran-$runner"
        $env:OUT = $marker
        $out = Invoke-Orun run --plan plan.json --runner $runner
        $ran = (Test-Path -LiteralPath $marker) -and (Get-Content -Raw -LiteralPath $marker) -match 'really-ran-42'
        Test-That "orun run executes a shell step (--runner $runner)" ($code -eq 0 -and $ran) $out
    }

    if ($env:OS -eq 'Windows_NT') {
        # The same machine without Git for Windows must say what to install.
        $names = 'Path', 'ProgramFiles', 'ProgramW6432', 'ProgramFiles(x86)', 'LOCALAPPDATA'
        $saved = @{}
        foreach ($n in $names) { $saved[$n] = [Environment]::GetEnvironmentVariable($n) }
        try {
            foreach ($n in $names) { [Environment]::SetEnvironmentVariable($n, (Join-Path $work 'empty')) }
            $env:Path = "$env:SystemRoot\System32"
            $out = Invoke-Orun run --plan plan.json --runner local
        } finally {
            foreach ($n in $names) { [Environment]::SetEnvironmentVariable($n, $saved[$n]) }
        }
        Test-That 'orun run without Git Bash fails and says what to install' ($code -ne 0 -and $out -match 'Git for Windows') $out
    }
    Pop-Location
} finally {
    Set-Location $repo
    Remove-Item -LiteralPath $work -Recurse -Force -ErrorAction SilentlyContinue
}

if ($script:failed) { Write-Host "$($script:failed) check(s) failed"; exit 1 }
Write-Host 'all checks passed'
exit 0
