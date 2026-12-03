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

$repoRoot = (git rev-parse --show-toplevel).Trim()
if ($LASTEXITCODE -ne 0 -or -not $repoRoot) {
    throw 'Failed to determine git repository root.'
}

$repoName = Split-Path -Leaf $repoRoot
$parentDir = Split-Path -Parent $repoRoot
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
