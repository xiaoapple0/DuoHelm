<#
.SYNOPSIS
为单次 Agent 会话创建隔离的 git worktree，避免多会话共用同一工作目录互相污染。

.EXAMPLE
.\scripts\new-worktree.ps1 -Name fix-parser
.\scripts\new-worktree.ps1 -Name audit-20261203 -Detach
#>
[CmdletBinding()]
param(
    [Parameter(Mandatory = $true)]
    [ValidatePattern('^[A-Za-z0-9._-]+$')]
    [string]$Name,

    [string]$BaseRef = 'origin/main',

    [switch]$Detach
)

$ErrorActionPreference = 'Stop'

# 以主仓库（git-common-dir 所在位置）命名，而不是当前 worktree：
# 在 DuoHelm-first-pr 里运行也应创建 DuoHelm-<slug>，而不是 DuoHelm-first-pr-<slug>。
$commonDir = (git rev-parse --path-format=absolute --git-common-dir)
if ($LASTEXITCODE -ne 0 -or -not $commonDir) {
    throw 'Failed to determine git common directory (requires git >= 2.31).'
}
$commonDir = [System.IO.Path]::GetFullPath($commonDir.Trim())

if ((Split-Path -Leaf $commonDir) -eq '.git') {
    $mainRoot = Split-Path -Parent $commonDir
    $repoName = Split-Path -Leaf $mainRoot
} else {
    # 裸仓库：foo.git -> foo
    $mainRoot = $commonDir
    $repoName = (Split-Path -Leaf $mainRoot) -replace '\.git$', ''
}
$parentDir = Split-Path -Parent $mainRoot
$targetDir = Join-Path $parentDir "$repoName-$Name"

if (Test-Path -LiteralPath $targetDir) {
    throw "Target worktree path already exists: $targetDir"
}

# 基于远端引用时先刷新，否则 origin/main 可能是很久以前 fetch 的陈旧树。
if ($BaseRef -like 'origin/*') {
    git fetch origin $BaseRef.Substring('origin/'.Length)
    if ($LASTEXITCODE -ne 0) {
        exit $LASTEXITCODE
    }
}

if ($Detach) {
    git worktree add --detach $targetDir $BaseRef
} else {
    git worktree add -b $Name $targetDir $BaseRef
}

if ($LASTEXITCODE -ne 0) {
    exit $LASTEXITCODE
}

Write-Host ""
Write-Host "Created isolated worktree: $targetDir"
Write-Host "Reminder: after committing, run 'git -C `"$targetDir`" show --stat HEAD' to verify only your files changed."
