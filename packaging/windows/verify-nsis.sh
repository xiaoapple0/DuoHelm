#!/usr/bin/env bash
# 验证 Windows NSIS 安装包（Git Bash，需要管理员权限：安装包要求 admin，且写 HKLM）。
#
#   verify-nsis.sh <desktop|gateway> <安装包.exe> <安装目录> <SemVer>
#
# 步骤：静默安装（/S /D=，/D= 必须是最后一个参数且不带引号）→ 校验文件、渠道标记、64 位视图下的卸载项与每个随包可执行文件的 --version →
# 在安装目录里放一个“别人的文件” → 静默卸载（uninstall.exe /S _?=<目录>，同步等待）→ 校验自有文件与注册表项都已清理、
# “别人的文件”还在（卸载绝不整体删除安装目录）。任何一步失败都以非零退出码结束，不吞退出码。
#
# 这个脚本由 P8.3b 的发布流水线在 windows 原生 runner 上调用；它没有随 P8.3a-1 在本地实跑过（本机没有 makensis）。
set -uo pipefail

if [ "$#" -ne 4 ]; then
  echo "用法: $0 <desktop|gateway> <安装包.exe> <安装目录> <SemVer>" >&2
  exit 2
fi
product="$1" setup="$2" inst="$3" version="$4"
case "$product" in
  desktop) uninst_key='Software\Microsoft\Windows\CurrentVersion\Uninstall\DuoHelm'; reg_key='Software\DuoHelm'
    root_files=(duohelm-desktop.exe duohelm.exe uv.exe .duohelm-install-channel LICENSE README.txt uninstall.exe); version_exes=(duohelm.exe duohelm-desktop.exe) ;;
  gateway) uninst_key='Software\Microsoft\Windows\CurrentVersion\Uninstall\DuoHelmGateway'; reg_key='Software\DuoHelmGateway'
    root_files=(duohelm-gateway.exe setup-plugin.cmd uv.exe .duohelm-install-channel LICENSE README.txt uninstall.exe); version_exes=(duohelm-gateway.exe) ;;
  *) echo "product 只能是 desktop 或 gateway: $product" >&2; exit 2 ;;
esac
[ -f "$setup" ] || { echo "安装包不存在: $setup" >&2; exit 2; }
# 防御性：不依赖各平台正则库对结尾换行的处理（本机 bash 5.3 的正则本来就拒绝），换行与回车单独拒绝。
case "$version" in *$'\n'* | *$'\r'*) echo "版本号含换行或回车" >&2; exit 2 ;; esac
[[ "$version" =~ ^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$ ]] || { echo "版本号不是 SemVer: $version" >&2; exit 2; }
# NSIS 要求 /D= 与 _?= 的路径不带引号；Git Bash 把含空白的参数传给 Windows 程序时会自动补双引号，NSIS 会静默忽略 /D=
# 而装进宿主机默认的 Program Files 目录（污染真实目录、后续校验与卸载全部失真），因此含空白或引号的安装目录一律拒绝。
case "$inst" in
  *[[:space:]]* | *'"'*) echo "安装目录不得含空白或引号（NSIS 的 /D= 与 _?= 不接受带引号的路径）: $inst" >&2; exit 2 ;;
esac
if [ -e "$inst" ] &&[ -n "$(ls -A "$inst" 2>/dev/null)" ]; then echo "安装目录必须不存在或为空: $inst" >&2; exit 2; fi

# Git Bash 会改写形如 /S、/D= 的参数；整个脚本里对传给 Windows 程序的参数一律关闭路径转换。
export MSYS2_ARG_CONV_EXCL='*'
winpath() { cygpath -w "$1"; }
rc=0
fail() { echo "FAIL: $*" >&2; rc=1; }
# 64 位视图查询：安装包与卸载程序都 SetRegView 64，验证也必须读 64 位视图。
reg_has() { reg query "HKLM\\$1" /reg:64 >/dev/null 2>&1; }

mkdir -p "$inst"
"$setup" /S "/D=$(winpath "$inst")"
setup_rc=$?
[ "$setup_rc" -eq 0 ] || fail "静默安装退出码 $setup_rc"
# NSIS 的 /S 安装在返回前已同步完成；仍保留短等待以兼容个别杀软延迟落盘。
for _ in $(seq 1 30); do [ -f "$inst/uninstall.exe" ] && break; sleep 1; done

for f in "${root_files[@]}"; do [ -f "$inst/$f" ] || fail "安装后缺少文件 $f"; done
for d in plugins/sim-echo wheels python; do [ -d "$inst/$d" ] || fail "安装后缺少目录 $d"; done
[ -f "$inst/plugins/sim-echo/uv.lock" ] || fail "插件缺少 uv.lock"
marker="$(tr -d '\r\n' < "$inst/.duohelm-install-channel" 2>/dev/null || true)"
[ "$marker" = nsis ] || fail "安装渠道标记应为 nsis，实际 '$marker'"
reg_has "$uninst_key" || fail "64 位视图里没有卸载项 $uninst_key"
reg_has "$reg_key" || fail "64 位视图里没有 $reg_key"
# 随包的每个可执行文件都要自报安装的版本（发布构建经 -ldflags 注入，缺注入的二进制会报 dev）：desktop 含内核 duohelm.exe 与桌面外壳 duohelm-desktop.exe，gateway 是网关宿主。
for exe in "${version_exes[@]}"; do
  got="$("$inst/$exe" --version 2>&1 || true)"
  case "$got" in *"$version"*) ;; *) fail "$exe --version 输出里没有 $version: $got" ;; esac
done
if [ "$product" = gateway ]; then
  [ -x "$inst/plugins/sim-echo/.venv/Scripts/python.exe" ] || fail "网关安装后插件环境 .venv 没有建好"
fi

# 卸载绝不整体删除安装目录：放一个不属于安装包的文件，卸载后它必须还在。
echo keep > "$inst/keep-me.txt"
# _?= 让卸载程序原地同步运行（否则它把自己拷到临时目录后立即返回）；该目录因此不会被卸载程序自己删掉，下面补删。
"$inst/uninstall.exe" /S "_?=$(winpath "$inst")"
un_rc=$?
[ "$un_rc" -eq 0 ] || fail "静默卸载退出码 $un_rc"
for f in "${root_files[@]}"; do
  [ "$f" = uninstall.exe ] && continue
  [ ! -e "$inst/$f" ] || fail "卸载后仍残留 $f"
done
for d in plugins wheels python; do [ ! -e "$inst/$d" ] || fail "卸载后仍残留目录 $d"; done
[ -f "$inst/keep-me.txt" ] || fail "卸载删除了不属于安装包的文件 keep-me.txt（不得整体删除安装目录）"
! reg_has "$uninst_key" || fail "卸载后 64 位视图里的卸载项仍在"
! reg_has "$reg_key" || fail "卸载后 64 位视图里的 $reg_key 仍在"

rm -rf "$inst"
if [ "$rc" -eq 0 ]; then echo "PASS: $product NSIS 静默安装 / 卸载（$version）"; fi
exit "$rc"
