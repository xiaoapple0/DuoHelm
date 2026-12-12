#!/usr/bin/env bash
# 验证 NSIS 安装包（Git Bash）：verify-nsis.sh <安装包.exe> <安装目录>。静默安装 → 校验文件与卸载项 → 运行安装后的外壳（首屏就绪 +
# 强杀后内核存活）→ 静默卸载 → 校验文件与卸载项都已清理。
set -uo pipefail
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=../common.sh
source "$here/../common.sh"
setup="$1" inst="$2"
winpath() { cygpath -w "$1"; }
rc=0
# /S 静默；/D= 必须是最后一个参数且不带引号（NSIS 的约定），路径用 Windows 形式。
MSYS2_ARG_CONV_EXCL="/S;/D=" "$setup" /S "/D=$(winpath "$inst")" || true
for i in $(seq 1 60); do [ -f "$inst/shell.exe" ] && [ -f "$inst/mock-daemon.exe" ] && [ -f "$inst/uninstall.exe" ] && break; sleep 1; done
if [ -f "$inst/shell.exe" ] && [ -f "$inst/mock-daemon.exe" ] && [ -f "$inst/uninstall.exe" ]; then
  note "| Windows NSIS 静默安装 | PASS | 安装到 $(winpath "$inst")：shell.exe、mock-daemon.exe、uninstall.exe 都在 |"
else
  note "| Windows NSIS 静默安装 | **FAIL** | 60 秒内文件没有出现 |"; exit 1
fi
if reg query 'HKLM\Software\Microsoft\Windows\CurrentVersion\Uninstall\DuoHelmProbeP7' >/dev/null 2>&1; then
  note "| Windows 卸载项（应用和功能） | PASS | 注册表里有 DuoHelmProbeP7 卸载项 |"
else note "| Windows 卸载项（应用和功能） | **FAIL** | 注册表里没有卸载项 |"; rc=1; fi
verify_launch "$inst/shell.exe" "Windows NSIS 安装后运行" || rc=1
# 静默卸载：NSIS 的卸载程序会把自己拷到临时目录再运行，原进程立刻返回；加 _?=<目录> 让它原地同步运行（该目录因此不会被卸载程序自己删掉，下面补删）。
MSYS2_ARG_CONV_EXCL="/S;_?=" "$inst/uninstall.exe" /S "_?=$(winpath "$inst")" || true
for i in $(seq 1 30); do [ ! -f "$inst/shell.exe" ] && break; sleep 1; done
rm -f "$inst/uninstall.exe"; rmdir "$inst" 2>/dev/null || true
if [ -e "$inst/shell.exe" ] || [ -e "$inst/mock-daemon.exe" ]; then note "| Windows NSIS 静默卸载 | **FAIL** | 程序文件仍在 |"; rc=1
elif reg query 'HKLM\Software\Microsoft\Windows\CurrentVersion\Uninstall\DuoHelmProbeP7' >/dev/null 2>&1; then note "| Windows NSIS 静默卸载 | **FAIL** | 卸载项仍在注册表里 |"; rc=1
else note "| Windows NSIS 静默卸载 | PASS | 程序文件与卸载项都已清理 |"; fi
exit "$rc"
