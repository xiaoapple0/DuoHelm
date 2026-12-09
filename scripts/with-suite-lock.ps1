<#
.SYNOPSIS
仓库级全量测试互斥锁（suite.lock）：同一仓库的所有 worktree 共享一把锁，确保同一时刻只运行一套全量测试。

.DESCRIPTION
可选环境变量：
  DUOHELM_SUITE_LOCK        自定义锁文件路径（默认 <git-common-dir>/duohelm-suite.lock）
  DUOHELM_SUITE_LOCK_WAIT   等待秒数上限（默认 1800）
  DUOHELM_SUITE_LOCK_LABEL  写入诊断信息的任务标签（可选，不要放敏感信息）
  DUOHELM_SUITE_LOCK_HELD   内部变量：当前进程树已持有的锁令牌（逗号分隔）。由本脚本与 with-suite-lock.sh
                            设置并经环境继承给被包装命令的子孙进程，请勿手动设置或清除。
退出码：被包装命令的退出码；用法错误 2；等锁超时或无法打开锁文件 1；无法生成锁令牌 1。

锁由操作系统持有，而不是由文件是否存在、或 owner 记录里的 PID 判断：
- Windows：以独占写（只共享读）、可继承的句柄打开锁文件。被包装的命令及其全部子进程继承这个句柄，
  所以只杀掉本脚本、测试仍在运行时锁仍被持有；持有它的进程全部退出（包括崩溃）后，系统自动释放锁。
  Git Bash 版 with-suite-lock.sh 在 Windows 上也经由本脚本加锁，两种入口互斥。
- 其他系统：转交 with-suite-lock.sh（flock），命令仍由 PowerShell 执行。
锁文件内容只是诊断信息（最后一个持有者的 kind/pid/host/started/exe 与可选 label；不记命令参数），
不参与是否持有的判断，是否持有只看系统锁；锁文件在运行结束后保留，无需也不应手动删除。
其中 token=<32 位小写十六进制随机令牌> 是例外地参与“嵌套可重入”判定：拿到锁的进程把令牌写入锁文件，
并追加到 DUOHELM_SUITE_LOCK_HELD。被包装命令的子孙进程里再次调用本脚本时，若拿不到锁，则当
HELD 的某一项与锁文件里的 token 精确相等（两者都必须是 32 位小写十六进制，否则一律视为不匹配）才判定为
嵌套，直接执行命令并透传退出码，不再等待；令牌对不上（别的会话持锁、伪造、过期）仍按原逻辑排队。
令牌只用于这个判定，超时时打印持有者信息会过滤掉 token= 行。

.EXAMPLE
.\scripts\with-suite-lock.ps1 -- node --test scripts/check-repo-guards.test.mjs
#>
$ErrorActionPreference = 'Stop'

function Write-Stderr([string]$Message) {
    [Console]::Error.WriteLine($Message)
}

# 不要写成 $x = if (...) { @(...) } else { @() }：数组经语句输出会被展开，空数组变成 $null
# （cmdlet 收到一个 $null 位置参数，如 Get-Date 报 "Cannot convert null"），单元素数组变成
# 字符串（splat 字符串会按字符拆开，Write-Output hello 输出 h e l l o）。
# 先清零 LASTEXITCODE：被包装的是 cmdlet/函数时它不会更新，否则会读到前面 git 调用留下的值。
# 返回值经 $script:wrappedExit 传出：函数里命令自身的输出也会进入返回值，不能用 return。
function Invoke-Wrapped([object[]]$Command) {
    $global:LASTEXITCODE = 0
    $exe = $Command[0]
    if ($Command.Count -gt 1) {
        $exeArgs = @($Command[1..($Command.Count - 1)])
        & $exe @exeArgs
    } else {
        & $exe
    }
    $script:wrappedExit = 0
    if ($null -ne $global:LASTEXITCODE) { $script:wrappedExit = [int]$global:LASTEXITCODE }
}

# 另一种 shell 的入口拿到锁之后，经由环境变量把原始参数交回给本脚本执行（避免命令行转义问题）。
# 只清理 ARGC / ARG_* / KIND；DUOHELM_SUITE_LOCK_HELD 必须原样保留给被包装命令的子孙进程。
function Get-ArgsFromEnv {
    $count = [int][Environment]::GetEnvironmentVariable('DUOHELM_SUITE_LOCK_ARGC')
    $list = New-Object System.Collections.Generic.List[object]
    for ($i = 0; $i -lt $count; $i++) {
        $list.Add([Environment]::GetEnvironmentVariable("DUOHELM_SUITE_LOCK_ARG_$i"))
        [Environment]::SetEnvironmentVariable("DUOHELM_SUITE_LOCK_ARG_$i", $null)
    }
    [Environment]::SetEnvironmentVariable('DUOHELM_SUITE_LOCK_ARGC', $null)
    [Environment]::SetEnvironmentVariable('DUOHELM_SUITE_LOCK_KIND', $null)
    return , $list.ToArray()
}

function Set-ArgsInEnv([object[]]$Command) {
    [Environment]::SetEnvironmentVariable('DUOHELM_SUITE_LOCK_ARGC', [string]$Command.Count)
    for ($i = 0; $i -lt $Command.Count; $i++) {
        [Environment]::SetEnvironmentVariable("DUOHELM_SUITE_LOCK_ARG_$i", [string]$Command[$i])
    }
}

$cmdArgs = @($args)

if ($cmdArgs.Count -gt 0 -and $cmdArgs[0] -eq '--exec-from-env') {
    $fromEnv = Get-ArgsFromEnv
    Invoke-Wrapped $fromEnv
    exit $script:wrappedExit
}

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

$onWindows = ($PSVersionTable.PSEdition -eq 'Desktop') -or $IsWindows
if (-not $onWindows) {
    # 非 Windows：flock 由 bash 版持有；锁内再回到 PowerShell 执行原命令，保留 cmdlet 语义
    Set-ArgsInEnv $cmdArgs
    $env:DUOHELM_SUITE_LOCK_KIND = 'powershell'
    $pwshPath = (Get-Process -Id $PID).Path
    $global:LASTEXITCODE = 0
    & bash (Join-Path $PSScriptRoot 'with-suite-lock.sh') -- $pwshPath -NoProfile -File $PSCommandPath --exec-from-env
    exit $global:LASTEXITCODE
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
    $lockFile = $env:DUOHELM_SUITE_LOCK
} else {
    $commonDir = Get-GitCommonDir
    if ($commonDir) {
        $lockFile = Join-Path $commonDir 'duohelm-suite.lock'
    } else {
        $lockFile = Join-Path (Get-Location).Path 'duohelm-suite.lock'
    }
}
# 相对路径按 PowerShell 当前位置解析（.NET 的当前目录不一定与之相同）
if (-not [System.IO.Path]::IsPathRooted($lockFile)) {
    $lockFile = Join-Path (Get-Location).Path $lockFile
}
$lockFile = [System.IO.Path]::GetFullPath($lockFile)

$maxWait = 1800
if ($env:DUOHELM_SUITE_LOCK_WAIT) {
    $maxWait = [int]$env:DUOHELM_SUITE_LOCK_WAIT
}

# 0x80070020 ERROR_SHARING_VIOLATION / 0x80070021 ERROR_LOCK_VIOLATION：别人持有锁
function Test-LockedByOther([System.Exception]$Err) {
    $code = $Err.HResult -band 0xFFFF
    return ($Err -is [System.IO.IOException]) -and ($code -eq 32 -or $code -eq 33)
}

# 拿到锁时把句柄放进 $script:lock 并返回 $true；别人持有时返回 $false；其他错误直接退出 1
function Open-SuiteLock {
    # 只共享读：等待者能读诊断信息，但谁也不能再以写方式打开；Inheritable 让子进程继承句柄
    $share = [System.IO.FileShare]::Read -bor [System.IO.FileShare]::Inheritable
    try {
        $script:lock = New-Object System.IO.FileStream($lockFile, [System.IO.FileMode]::OpenOrCreate, [System.IO.FileAccess]::ReadWrite, $share)
        return $true
    } catch {
        $err = $_.Exception
        while ($err.InnerException -and -not ($err -is [System.IO.IOException])) { $err = $err.InnerException }
        if (Test-LockedByOther $err) { return $false }
        Write-Stderr "Cannot open suite lock file ${lockFile}: $($err.Message)"
        exit 1
    }
}

function Read-LockOwner {
    try {
        $fs = New-Object System.IO.FileStream($lockFile, [System.IO.FileMode]::Open, [System.IO.FileAccess]::Read, [System.IO.FileShare]::ReadWrite)
        try {
            $reader = New-Object System.IO.StreamReader($fs)
            return $reader.ReadToEnd().TrimEnd()
        } finally {
            $fs.Dispose()
        }
    } catch {
        return ''
    }
}

# 令牌格式：32 位小写十六进制。-cmatch 区分大小写（-match 不区分），\A...\z 不接受结尾换行
function Test-LockToken([string]$Value) {
    return $Value -cmatch '\A[0-9a-f]{32}\z'
}

# 令牌是绕过互斥的凭证，必须不可预测：生成失败就退出，绝不退化为 PID / 时间戳等可预测值。
# 在进入加锁流程之前生成，此时尚未碰过锁文件。
function New-LockToken {
    $value = ''
    try {
        $value = [Guid]::NewGuid().ToString('N').ToLowerInvariant()
    } catch {
        $value = ''
    }
    if (-not (Test-LockToken $value)) {
        Write-Stderr 'Cannot generate suite lock token'
        exit 1
    }
    return $value
}

# 锁文件里恰好一行 token= 且格式合法时返回令牌；缺失、重复、格式不合法一律返回 $null（视为不匹配）
function Get-LockFileToken {
    $found = @()
    foreach ($line in ((Read-LockOwner) -split "`n")) {
        $line = $line.TrimEnd("`r")
        if ($line.StartsWith('token=', [System.StringComparison]::Ordinal)) {
            $found += $line.Substring('token='.Length).Trim()
        }
    }
    if ($found.Count -ne 1 -or -not (Test-LockToken $found[0])) { return $null }
    return $found[0]
}

# 嵌套判定：HELD 非空，且锁文件里的令牌（合法）精确等于 HELD 逗号分隔列表中的某一（合法）项。
# 比较用 -ceq，两侧都已按固定格式校验，不存在通配符或大小写绕过。
function Test-HeldByAncestor {
    $held = [Environment]::GetEnvironmentVariable('DUOHELM_SUITE_LOCK_HELD')
    if (-not $held) { return $false }
    $fileToken = Get-LockFileToken
    if ($null -eq $fileToken) { return $false }
    foreach ($item in ($held -split ',')) {
        $item = $item.Trim()
        if ((Test-LockToken $item) -and ($item -ceq $fileToken)) { return $true }
    }
    return $false
}

$lockToken = New-LockToken

$sw = [System.Diagnostics.Stopwatch]::StartNew()
$lastNoticeSec = -15
$script:lock = $null
if (-not (Open-SuiteLock)) {
    # 首次加锁失败后、进入等待循环前判定嵌套：DUOHELM_SUITE_LOCK_WAIT=0 时嵌套调用也直接通过。
    # 嵌套分支不持有锁（$script:lock 为 $null），也不修改 DUOHELM_SUITE_LOCK_HELD。
    if (Test-HeldByAncestor) {
        Invoke-Wrapped $cmdArgs
        exit $script:wrappedExit
    }
    while ($true) {
        $elapsed = [int]$sw.Elapsed.TotalSeconds
        if ($elapsed -ge $maxWait) {
            Write-Stderr "Timed out after ${maxWait}s waiting for suite lock: $lockFile"
            $owner = Read-LockOwner
            if ($owner) {
                # 令牌是绕过互斥的凭证，不打印
                $shown = @(($owner -split "`n") | Where-Object { -not $_.TrimStart().StartsWith('token=', [System.StringComparison]::Ordinal) })
                if ($shown.Count -gt 0) {
                    Write-Stderr 'Current lock owner:'
                    Write-Stderr (($shown -join "`n").TrimEnd())
                }
            }
            Write-Stderr 'If this is a nested call from a process that already holds the lock, make sure DUOHELM_SUITE_LOCK_HELD has not been cleared.'
            exit 1
        }
        if (($elapsed - $lastNoticeSec) -ge 15) {
            $lastNoticeSec = $elapsed
            Write-Stderr "Waiting for suite lock ($lockFile, ${elapsed}s elapsed)..."
        }
        Start-Sleep -Milliseconds 500
        if (Open-SuiteLock) { break }
    }
}

$previousHeld = [Environment]::GetEnvironmentVariable('DUOHELM_SUITE_LOCK_HELD')
try {
    # 锁文件在释放后保留，超时时还会打印到日志：只记可执行文件名，绝不记参数（可能含令牌或连接串）。
    # 需要区分是哪套测试时，用不含敏感信息的 DUOHELM_SUITE_LOCK_LABEL。
    # Git Bash 入口经由本脚本加锁时，诊断信息记 kind=bash 与它的原始命令名。
    $kind = 'powershell'
    $exeName = [string]$cmdArgs[0]
    if ($env:DUOHELM_SUITE_LOCK_KIND -eq 'bash') {
        $kind = 'bash'
        $exeName = [string]$env:DUOHELM_SUITE_LOCK_ARG_0
    }
    $exeName = ($exeName -split '[\\/]')[-1]
    $exeName = $exeName -replace '[\r\n]', ' '
    $ownerLines = @(
        "kind=$kind"
        "pid=$PID"
        "host=$([Environment]::MachineName)"
        "started=$([DateTime]::UtcNow.ToString('o'))"
        "exe=$exeName"
        "token=$lockToken"
    )
    if ($env:DUOHELM_SUITE_LOCK_LABEL) {
        $ownerLines += "label=$($env:DUOHELM_SUITE_LOCK_LABEL -replace '[\r\n]', ' ')"
    }
    $ownerText = $ownerLines -join "`n"
    $bytes = [System.Text.Encoding]::UTF8.GetBytes("$ownerText`n")
    $script:lock.SetLength(0)
    $script:lock.Write($bytes, 0, $bytes.Length)
    $script:lock.Flush()

    # 令牌已落盘之后再放进环境：被包装命令的子孙进程据此识别自己处在已持锁的进程树里。
    # 逗号分隔的列表，每拿到一把锁追加一项，使 锁 A → 锁 B → 锁 A 的交错嵌套也能判定。
    if ($previousHeld) {
        [Environment]::SetEnvironmentVariable('DUOHELM_SUITE_LOCK_HELD', "$previousHeld,$lockToken")
    } else {
        [Environment]::SetEnvironmentVariable('DUOHELM_SUITE_LOCK_HELD', $lockToken)
    }

    Invoke-Wrapped $cmdArgs
    exit $script:wrappedExit
} finally {
    # 还原进入前的值（原来没有则删除）。锁文件不清空、不删除：外层包装脚本先退出而子进程仍持锁时，
    # 嵌套重入还要读其中的令牌。
    [Environment]::SetEnvironmentVariable('DUOHELM_SUITE_LOCK_HELD', $previousHeld)
    $script:lock.Dispose()
}
