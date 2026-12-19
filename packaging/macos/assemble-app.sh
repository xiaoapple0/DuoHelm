#!/bin/bash
# 把共用暂存目录重排成 DuoHelm.app（Issue #87 P8.3a-2）。
#
#   assemble-app.sh <暂存目录> <输出 .app 目录> <Info.plist> <launcher.sh>
#
# 布局：Contents/MacOS 放 duohelm-desktop、duohelm、uv 与 launcher（DuoHelmLauncher，CFBundleExecutable；不能与 duohelm 仅大小写不同）——uv 必须与 duohelm 同目录，
# pyenv.ResolveUV 据此定位；Contents/Resources 放 plugins、wheels、python、LICENSE、README.txt 与安装渠道标记（macos-app，
# 更新器 DetectChannel 会读 Contents/Resources 里的标记）。
#
# 约束（探针 P7c 实测）：macOS 自带 BSD install 没有 -D，所以先 mkdir -p 再 install；macOS 自带 bash 3.2，
# 不用关联数组、mapfile、${var,,} 等 4.x 特性，变量一律加花括号（${var} 后面紧跟中文标点时 3.2 会把它们并进变量名）。
# 退出码：0 成功；2 参数或输入不合法（不产出任何东西）。
set -euo pipefail

fail() { echo "assemble-app.sh: $*" >&2; exit 2; }

[ "$#" -eq 4 ] || fail "用法: assemble-app.sh <暂存目录> <输出 .app 目录> <Info.plist> <launcher.sh>"
stage="$1"
app="$2"
plist="$3"
launcher="$4"

[ -d "${stage}" ] || fail "暂存目录不存在: ${stage}"
case "${app}" in
  *.app) ;;
  *) fail "输出目录必须以 .app 结尾: ${app}" ;;
esac
[ ! -e "${app}" ] || fail "输出已存在，拒绝覆盖: ${app}"
[ -f "${plist}" ] || fail "Info.plist 不存在: ${plist}"
[ -f "${launcher}" ] || fail "launcher 不存在: ${launcher}"
for f in duohelm-desktop duohelm uv .duohelm-install-channel LICENSE README.txt; do
  [ -f "${stage}/${f}" ] || fail "暂存目录缺少文件 ${f}"
done
for d in plugins wheels python; do
  [ -d "${stage}/${d}" ] || fail "暂存目录缺少目录 ${d}"
done
marker="$(tr -d '\r\n' < "${stage}/.duohelm-install-channel")"
[ "${marker}" = "macos-app" ] || fail "渠道标记应为 macos-app，实际 '${marker}'"
# 归档与代码签名都不接受未经检查的符号链接：暂存阶段已把内置 Python 的链接解引用成普通文件。
if [ -n "$(find "${stage}" -type l | head -n 1)" ]; then fail "暂存目录里有符号链接: $(find "${stage}" -type l | head -n 1)"; fi

mkdir -p "$(dirname "${app}")"
mkdir -p "${app}/Contents/MacOS" "${app}/Contents/Resources"
install -m 755 "${stage}/duohelm-desktop" "${app}/Contents/MacOS/duohelm-desktop"
install -m 755 "${stage}/duohelm" "${app}/Contents/MacOS/duohelm"
install -m 755 "${stage}/uv" "${app}/Contents/MacOS/uv"
install -m 755 "${launcher}" "${app}/Contents/MacOS/DuoHelmLauncher"
install -m 644 "${plist}" "${app}/Contents/Info.plist"
for d in plugins wheels python; do
  cp -R "${stage}/${d}" "${app}/Contents/Resources/${d}"
done
for f in .duohelm-install-channel LICENSE README.txt; do
  install -m 644 "${stage}/${f}" "${app}/Contents/Resources/${f}"
done
printf 'APPL????' > "${app}/Contents/PkgInfo"

# 权限归一化：不受调用者 umask 影响（umask 077 下 cp -R 会复制出 700 / 600 的内容，拖进“应用程序”后其他用户不可用）。
find "${app}" -type d -exec chmod 755 {} +
find "${app}" -type f -perm -100 -exec chmod 755 {} +
find "${app}" -type f ! -perm -100 -exec chmod 644 {} +
echo "assemble-app.sh: 已生成 ${app}"
