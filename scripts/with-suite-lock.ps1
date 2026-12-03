<#
.SYNOPSIS
机器级全量测试互斥锁（suite.lock）：确保同一台机器同一时刻只运行一套全量测试。

.EXAMPLE
.\scripts\with-suite-lock.ps1 -- node --test scripts/check-repo-guards.test.mjs
#>
$ErrorActionPreference = 'Stop'

$cmdArgs = @($args)
if ($cmdArgs.Count -gt 0 -and $cmdArgs[0] -eq '--') {
    if ($cmdArgs.Count -gt 1) {
        $cmdArgs = @($cmdArgs[1..($cmdArgs.Count - 1)])
    } else {
        $cmdArgs = @()
    }
}

if ($cmdArgs.Count -eq 0) {
    Write-Error 'Usage: .\scripts\with-suite-lock.ps1 -- <command...>'
    exit 2
}

if ($env:DUOHELM_SUITE_LOCK) {
    $lockDir = $env:DUOHELM_SUITE_LOCK
} else {
    $commonDir = (git rev-parse --git-common-dir 2>$null)
    if ($LASTEXITCODE -eq 0 -and $commonDir) {
        $lockDir = Join-Path $commonDir.Trim() 'duohelm-suite.lock'
    } else {
        $lockDir = Join-Path (Get-Location).Path 'duohelm-suite.lock'
    }
}

$maxWait = 1800
if ($env:DUOHELM_SUITE_LOCK_WAIT) {
    $maxWait = [int]$env:DUOHELM_SUITE_LOCK_WAIT
}

$acquired = $false
$ownerFile = Join-Path $lockDir 'owner.txt'
$sw = [System.Diagnostics.Stopwatch]::StartNew()
$lastNoticeSec = -15

try {
    while (-not $acquired) {
        try {
            New-Item -ItemType Directory -Path $lockDir -ErrorAction Stop | Out-Null
            $acquired = $true
        } catch {
            $elapsed = [int]$sw.Elapsed.TotalSeconds
            if ($elapsed -ge $maxWait) {
                Write-Error "Timed out after ${maxWait}s waiting for suite lock: $lockDir"
                if (Test-Path -LiteralPath $ownerFile) {
                    Write-Host 'Current lock owner:'
                    Get-Content -LiteralPath $ownerFile | Write-Host
                }
                exit 1
            }
            if (($elapsed - $lastNoticeSec) -ge 15) {
                $lastNoticeSec = $elapsed
                Write-Host "Waiting for suite lock ($lockDir, ${elapsed}s elapsed)..."
            }
            Start-Sleep -Seconds 1
        }
    }

    @(
        "pid=$PID"
        "host=$env:COMPUTERNAME"
        "started=$([DateTime]::UtcNow.ToString('yyyy-MM-ddTHH:mm:ssZ'))"
        "cmd=$($cmdArgs -join ' ')"
    ) | Set-Content -LiteralPath $ownerFile -Encoding UTF8

    $exe = $cmdArgs[0]
    $exeArgs = if ($cmdArgs.Count -gt 1) { @($cmdArgs[1..($cmdArgs.Count - 1)]) } else { @() }
    & $exe @exeArgs
    $exitCode = if ($null -ne $LASTEXITCODE) { $LASTEXITCODE } else { 0 }
    exit $exitCode
} finally {
    if ($acquired) {
        if (Test-Path -LiteralPath $ownerFile) {
            Remove-Item -LiteralPath $ownerFile -Force -ErrorAction SilentlyContinue
        }
        if (Test-Path -LiteralPath $lockDir) {
            Remove-Item -LiteralPath $lockDir -Force -ErrorAction SilentlyContinue
        }
    }
}
