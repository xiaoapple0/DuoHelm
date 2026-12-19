#!/bin/bash
# 把 .app 封成 DMG（Issue #87 P8.3a-2，只能在 macOS 上运行：依赖 hdiutil 与 ditto）。
#
#   make-dmg.sh <.app 目录> <输出 .dmg> <卷名>
#
# 镜像里只有 .app 与指向 /Applications 的链接（拖拽安装）。用 ditto 复制 .app 以保留扩展属性与已有的代码签名 / 公证票据。
# 退出码：0 成功；2 参数不合法或不在 macOS 上；其他为 hdiutil / ditto 的失败。
set -euo pipefail

fail() { echo "make-dmg.sh: $*" >&2; exit 2; }

[ "$#" -eq 3 ] || fail "用法: make-dmg.sh <.app 目录> <输出 .dmg> <卷名>"
app="$1"
dmg="$2"
vol="$3"

case "${app}" in
  *.app) ;;
  *) fail "第一个参数必须是 .app 目录: ${app}" ;;
esac
case "${dmg}" in
  *.dmg) ;;
  *) fail "输出必须以 .dmg 结尾: ${dmg}" ;;
esac
[ -d "${app}" ] || fail ".app 不存在: ${app}"
[ ! -e "${dmg}" ] || fail "输出已存在，拒绝覆盖: ${dmg}"
# 卷名进入 hdiutil 与挂载点路径：只接受字母数字、空格、点、下划线与连字符，且不以连字符开头（防被当成选项）。
case "${vol}" in
  "" | -* | *[!A-Za-z0-9\ ._-]*) fail "卷名不合法: ${vol}" ;;
esac
command -v hdiutil > /dev/null 2>&1 || fail "没有 hdiutil：DMG 只能在 macOS 上构建"
command -v ditto > /dev/null 2>&1 || fail "没有 ditto：DMG 只能在 macOS 上构建"

work="$(mktemp -d)"
trap 'rm -rf "${work}"' EXIT
ditto "${app}" "${work}/$(basename "${app}")"
ln -s /Applications "${work}/Applications"
mkdir -p "$(dirname "${dmg}")"
hdiutil create -quiet -volname "${vol}" -srcfolder "${work}" -format UDZO "${dmg}"
echo "make-dmg.sh: 已生成 ${dmg}"
