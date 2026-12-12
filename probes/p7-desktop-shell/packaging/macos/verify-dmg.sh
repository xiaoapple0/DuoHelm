#!/usr/bin/env bash
# 验证 DMG：verify-dmg.sh <.dmg> <安装目标目录>。挂载 → 把 .app 拷到目标目录（模拟拖进 Applications）→ 卸载镜像 →
# 运行拷出来的 .app 里的外壳（首屏就绪 + 强杀后内核存活）→ 记录签名与 Gatekeeper 评估结果（签名属 P8，这里只记录）。
set -uo pipefail
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=../common.sh
source "$here/../common.sh"
dmg="$1" dest="$2"
mnt="$(mktemp -d)"
trap 'rmdir "$mnt" 2>/dev/null || true' EXIT # 镜像卸载后清掉空的挂载点目录
rc=0
if ! hdiutil attach -quiet -nobrowse -readonly -mountpoint "$mnt" "$dmg"; then note "| macOS DMG 挂载 | **FAIL** | hdiutil attach 失败 |"; exit 1; fi
mkdir -p "$dest"
cp -R "$mnt/DuoHelm Probe P7.app" "$dest/" || rc=1
hdiutil detach -quiet "$mnt" || rc=1
if [ "$rc" = 0 ]; then note "| macOS DMG 挂载与安装 | PASS | 挂载 → 拷出 .app → 卸载镜像成功 |"; else note "| macOS DMG 挂载与安装 | **FAIL** | 拷贝或卸载失败 |"; exit 1; fi
app="$dest/DuoHelm Probe P7.app"
verify_launch "$app/Contents/MacOS/shell" "macOS DMG 安装后运行" || rc=1
note "| macOS 签名（仅记录） | INFO | codesign: $(codesign -dv "$app" 2>&1 | tr '\n|' '  ' | cut -c1-200) |"
note "| macOS Gatekeeper（仅记录） | INFO | spctl --assess: $(spctl --assess --type execute -v "$app" 2>&1 | tr '\n|' '  ' | cut -c1-200)（未签名 / 未公证的预期结果是被拒，属 P8） |"
rm -rf "$app"
if [ -e "$app" ]; then note "| macOS 卸载 | **FAIL** | 删除 .app 失败 |"; rc=1; else note "| macOS 卸载 | PASS | 删除 .app 即卸载，无其他残留（探针不写 LaunchAgent） |"; fi
exit "$rc"
