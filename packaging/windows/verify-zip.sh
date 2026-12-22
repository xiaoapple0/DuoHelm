#!/usr/bin/env bash
# 验证 Windows 桌面绿色版压缩包（Git Bash，不需要管理员权限，不写注册表）。
#
#   verify-zip.sh <桌面版.zip> <解压目录> <SemVer>
#
# 步骤：解压到全新目录 → 只有一个与文件名同名的顶层目录 → 校验随包文件、渠道标记（archive）与两个可执行文件的 --version。
# 退出码：0 通过；1 压缩包不合格；2 没能完成检查（参数错误或解压工具缺失）。不启动界面：托管 runner 上没有可用的桌面会话，双击启动由人工实机验证。
set -uo pipefail

if [ "$#" -ne 3 ]; then
  echo "用法: $0 <桌面版.zip> <解压目录> <SemVer>" >&2
  exit 2
fi
zip="$1" dest="$2" version="$3"
[ -f "$zip" ] || { echo "压缩包不存在: $zip" >&2; exit 2; }
case "$version" in *$'\n'* | *$'\r'*) echo "版本号含换行或回车" >&2; exit 2 ;; esac
[[ "$version" =~ ^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$ ]] || { echo "版本号不是 SemVer: $version" >&2; exit 2; }
if [ -e "$dest" ]; then echo "解压目录必须不存在: $dest" >&2; exit 2; fi

# 用 Windows 自带的 bsdtar 解压：托管 runner 的 Git Bash 没有 unzip，PATH 里的 tar 是不支持 zip 的 GNU tar；
# Expand-Archive 不校验 CRC，文件损坏也报成功（#169）。
tar=""
if command -v cygpath > /dev/null && [ -n "${SYSTEMROOT:-}" ]; then tar="$(cygpath -u "$SYSTEMROOT")/System32/tar.exe"; fi
[ -x "$tar" ] || { echo "解压工具缺失: 需要 Git Bash 的 cygpath 与 Windows 的 System32/tar.exe" >&2; exit 2; }

rc=0
fail() { echo "FAIL: $*" >&2; rc=1; }

mkdir -p "$dest" || exit 2
"$tar" -xf "$(cygpath -w "$zip")" -C "$(cygpath -w "$dest")" || { echo "FAIL: 解压失败" >&2; exit 1; }
top="$(basename "$zip" .zip)"
[ "$(ls -A "$dest")" = "$top" ] || fail "应只有一个顶层目录 $top，实际: $(ls -A "$dest" | tr '\n' ' ')"
root="$dest/$top"

for f in duohelm-desktop.exe duohelm.exe uv.exe .duohelm-install-channel LICENSE README.txt plugins/sim-echo/uv.lock plugins/sim-echo/duohelm.toml; do
  [ -f "$root/$f" ] || fail "缺少文件 $f"
done
compgen -G "$root/wheels/*.whl" > /dev/null || fail "wheels 里没有 wheel"
compgen -G "$root/python/cpython-*/python.exe" > /dev/null || fail "没有内置 Python"
marker="$(tr -d '\r\n' < "$root/.duohelm-install-channel" 2>/dev/null || true)"
[ "$marker" = archive ] || fail "安装渠道标记应为 archive，实际 '$marker'"
for exe in duohelm.exe duohelm-desktop.exe; do
  got="$("$root/$exe" --version 2>&1 | tr -d '\r')"
  case " ${got//$'\n'/ } " in *" $version "*) ;; *) fail "$exe --version 输出里没有 $version: $got" ;; esac
done

if [ "$rc" -eq 0 ]; then echo "PASS: 桌面绿色版压缩包（$version）"; fi
exit "$rc"
