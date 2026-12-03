<#
.SYNOPSIS
仓库级全量测试互斥锁（suite.lock）：同一仓库的所有 worktree 共享一把锁，确保同一时刻只运行一套全量测试。

.DESCRIPTION
可选环境变量：
  DUOHELM_SUITE_LOCK        自定义锁目录路径（默认 <git-common-dir>/duohelm-suite.lock）
  DUOHELM_SUITE_LOCK_WAIT   等待秒数上限（默认 1800）
退出码：被包装命令的退出码；用法错误 2；等锁超时 1。

陈旧锁回收：只有 owner.txt 中 kind=powershell、host 与本机相同，且 pid 已不存在
（或该 pid 已被晚于 started 启动的新进程复用）时，才把锁目录原子改名移走并重新抢锁。
其他情况（缺 owner.txt、bash 持有、其他主机持有、进程仍在）一律等待，绝不静默覆盖。

.EXAMPLE
.\scripts\with-suite-lock.ps1 -- node --test scripts/check-repo-guards.test.mjs
#>
$ErrorActionPreference = 'Stop'

function Write-Stderr([string]$Message) {
    [Console]::Error.WriteLine($Message)
}

$cmdArgs = @($args)
if ($cmdArgs.Count -gt 0 -and $cmdArgs[0] -eq '--') {
    if ($cmdArgs.Count -gt 1) {
        $cmdArgs = @($cmdArgs[1..($cmdArgs.Count - 1)])
    } else {
        $cmdArgs = @()
    }
}

if ($cmdArgs.Count -eq 0) {
    Write-Stderr 'Usage: .\scripts\with-suite-lock.ps1 -- <command...>'
    exit 2
}

# 仓库外（或未安装 git）时返回 $null。git 写 stderr 时，'Stop' 偏好下 2>$null 也会抛
# NativeCommandError，所以这里临时改为 'Continue'。
function Get-GitCommonDir {
    $savedPreference = $ErrorActionPreference
    $ErrorActionPreference = 'Continue'
    try {
        foreach ($gitArgs in @(
                @('rev-parse', '--path-format=absolute', '--git-common-dir'),
                @('rev-parse', '--git-common-dir'))) {
            $out = @(& git @gitArgs 2>$null)
            if ($LASTEXITCODE -eq 0 -and $out.Count -gt 0 -and "$($out[0])".Trim()) {
                return "$($out[0])".Trim()
            }
        }
    } catch {
        # 未安装 git：按仓库外处理
    } finally {
        $ErrorActionPreference = $savedPreference
    }
    return $null
}

if ($env:DUOHELM_SUITE_LOCK) {
    $lockDir = $env:DUOHELM_SUITE_LOCK
} else {
    $commonDir = Get-GitCommonDir
    if ($commonDir) {
        $lockDir = Join-Path $commonDir 'duohelm-suite.lock'
    } else {
        $lockDir = Join-Path (Get-Location).Path 'duohelm-suite.lock'
    }
}
# 相对路径按 PowerShell 当前位置解析（.NET 的当前目录不一定与之相同）
if (-not [System.IO.Path]::IsPathRooted($lockDir)) {
    $lockDir = Join-Path (Get-Location).Path $lockDir
}
$lockDir = [System.IO.Path]::GetFullPath($lockDir)

$maxWait = 1800
if ($env:DUOHELM_SUITE_LOCK_WAIT) {
    $maxWait = [int]$env:DUOHELM_SUITE_LOCK_WAIT
}

$hostName = [Environment]::MachineName
$acquired = $false
$ownerFile = Join-Path $lockDir 'owner.txt'
$sw = [System.Diagnostics.Stopwatch]::StartNew()
$lastNoticeSec = -15

function Get-OwnerField([string]$Text, [string]$Name) {
    foreach ($line in ($Text -split "`r?`n")) {
        if ($line.StartsWith("$Name=")) {
            return $line.Substring($Name.Length + 1).Trim()
        }
    }
    return ''
}

# 陈旧时返回读到的 owner.txt 原文，否则返回 $null。
function Get-StaleOwnerSnapshot {
    if (-not (Test-Path -LiteralPath $ownerFile)) { return $null }
    try {
        $snapshot = [System.IO.File]::ReadAllText($ownerFile)
    } catch {
        return $null
    }
    if ((Get-OwnerField $snapshot 'kind') -ne 'powershell') { return $null }
    $ownerHost = Get-OwnerField $snapshot 'host'
    if (-not $ownerHost -or $ownerHost -ine $hostName) { return $null }
    $ownerPid = 0
    if (-not [int]::TryParse((Get-OwnerField $snapshot 'pid'), [ref]$ownerPid)) { return $null }

    $proc = Get-Process -Id $ownerPid -ErrorAction SilentlyContinue
    if (-not $proc) { return $snapshot }

    # pid 被复用：现存进程启动时间晚于锁记录的 started，说明原持有者已退出
    $started = [DateTime]::MinValue
    $styles = [System.Globalization.DateTimeStyles]::AdjustToUniversal -bor [System.Globalization.DateTimeStyles]::AssumeUniversal
    if ([DateTime]::TryParse((Get-OwnerField $snapshot 'started'), [System.Globalization.CultureInfo]::InvariantCulture, $styles, [ref]$started)) {
        try {
            if ($proc.StartTime.ToUniversalTime() -gt $started) { return $snapshot }
        } catch {
            # 无权读取 StartTime 时按存活处理
        }
    }
    return $null
}

# 把陈旧锁原子改名移走；若改名后内容已不是读到的那份（别人抢先回收并重新持有），放回原处。
function Invoke-ReclaimStaleLock([string]$Snapshot) {
    $grave = "$lockDir.stale.$PID.$([Guid]::NewGuid().ToString('N').Substring(0, 8))"
    try {
        [System.IO.Directory]::Move($lockDir, $grave)
    } catch {
        return $false
    }
    $movedOwner = Join-Path $grave 'owner.txt'
    $movedText = $null
    if (Test-Path -LiteralPath $movedOwner) {
        $movedText = [System.IO.File]::ReadAllText($movedOwner)
    }
    if ($movedText -eq $Snapshot) {
        Remove-Item -LiteralPath $grave -Recurse -Force -ErrorAction SilentlyContinue
        Write-Stderr "Reclaimed stale suite lock $lockDir (owner process is gone):"
        Write-Stderr $Snapshot.TrimEnd()
        return $true
    }
    try {
        if (-not (Test-Path -LiteralPath $lockDir)) {
            [System.IO.Directory]::Move($grave, $lockDir)
            return $false
        }
    } catch {
    }
    Write-Stderr "Warning: moved a live suite lock to $grave and could not restore it; check it manually."
    return $false
}

try {
    while (-not $acquired) {
        try {
            # New-Item 在目录已存在时抛错，起到原子 mkdir 的作用
            New-Item -ItemType Directory -Path $lockDir -ErrorAction Stop | Out-Null
            $acquired = $true
            break
        } catch {
        }

        $snapshot = Get-StaleOwnerSnapshot
        if ($null -ne $snapshot -and (Invoke-ReclaimStaleLock $snapshot)) {
            continue
        }

        $elapsed = [int]$sw.Elapsed.TotalSeconds
        if ($elapsed -ge $maxWait) {
            Write-Stderr "Timed out after ${maxWait}s waiting for suite lock: $lockDir"
            if (Test-Path -LiteralPath $ownerFile) {
                Write-Stderr 'Current lock owner:'
                Write-Stderr ([System.IO.File]::ReadAllText($ownerFile).TrimEnd())
            } else {
                Write-Stderr "Lock has no owner.txt; if no suite is running, remove $lockDir manually."
            }
            exit 1
        }
        if (($elapsed - $lastNoticeSec) -ge 15) {
            $lastNoticeSec = $elapsed
            Write-Stderr "Waiting for suite lock ($lockDir, ${elapsed}s elapsed)..."
        }
        Start-Sleep -Seconds 1
    }

    $ownerText = @(
        'kind=powershell'
        "pid=$PID"
        "host=$hostName"
        "started=$([DateTime]::UtcNow.ToString('o'))"
        "cmd=$($cmdArgs -join ' ')"
    ) -join "`n"
    [System.IO.File]::WriteAllText($ownerFile, "$ownerText`n")

    $exe = $cmdArgs[0]
    # 不要写成 $x = if (...) { @(...) } else { @() }：数组经语句输出会被展开，空数组变成 $null
    # （cmdlet 收到一个 $null 位置参数，如 Get-Date 报 "Cannot convert null"），单元素数组变成
    # 字符串（splat 字符串会按字符拆开，Write-Output hello 输出 h e l l o）。
    # 先清零 LASTEXITCODE：被包装的是 cmdlet/函数时它不会更新，否则会读到前面 git 调用留下的值。
    $global:LASTEXITCODE = 0
    if ($cmdArgs.Count -gt 1) {
        $exeArgs = @($cmdArgs[1..($cmdArgs.Count - 1)])
        & $exe @exeArgs
    } else {
        & $exe
    }
    $exitCode = if ($null -ne $global:LASTEXITCODE) { $global:LASTEXITCODE } else { 0 }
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
