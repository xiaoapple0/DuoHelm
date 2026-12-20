#!/bin/bash
# 验证 macOS DMG（Issue #87 P8.3a-2，只能在 macOS 上运行；由 P8.3b 的发布流水线调用）。
#
#   verify-dmg.sh <DuoHelm.dmg> <安装目录> <SemVer> <signed|unsigned>
#
# 步骤：挂载（只读、不进访达）→ 把 .app 拷到安装目录（模拟拖进“应用程序”）→ 卸载镜像 → 校验 Info.plist、布局、渠道标记（macos-app，
# 在 Contents/Resources）、随附 uv 与 duohelm 的版本、launcher → 签名模式下校验 codesign 与 stapler → 删除 .app。
# unsigned 模式只记录签名状态（CI 没有苹果证书时的验包结果），不判失败；signed 模式要求 codesign --verify --deep --strict 与 stapler 通过。
# 任何一步失败都以非零退出码结束，不吞退出码。退出码 2 表示参数不合法（不会因为缺参数而“空跑通过”）。
set -uo pipefail

if [ "$#" -ne 4 ]; then
  echo "用法: $0 <DuoHelm.dmg> <安装目录> <SemVer> <signed|unsigned>" >&2
  exit 2
fi
dmg="$1"
dest="$2"
version="$3"
mode="$4"

[ -f "${dmg}" ] || { echo "DMG 不存在: ${dmg}" >&2; exit 2; }
case "${mode}" in signed | unsigned) ;; *) echo "mode 只能是 signed 或 unsigned: ${mode}" >&2; exit 2 ;; esac
case "${version}" in *$'\n'* | *$'\r'*) echo "版本号含换行或回车" >&2; exit 2 ;; esac
[[ "${version}" =~ ^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?$ ]] || { echo "版本号不是 SemVer: ${version}" >&2; exit 2; }
if [ -e "${dest}" ] && [ -n "$(ls -A "${dest}" 2> /dev/null)" ]; then echo "安装目录必须不存在或为空: ${dest}" >&2; exit 2; fi
command -v hdiutil > /dev/null 2>&1 || { echo "没有 hdiutil：只能在 macOS 上验证 DMG" >&2; exit 2; }

rc=0
fail() { echo "FAIL: $*" >&2; rc=1; }

mnt="$(mktemp -d)"
cleanup() { hdiutil detach -quiet "${mnt}" > /dev/null 2>&1 || true; rmdir "${mnt}" 2> /dev/null || true; }
trap cleanup EXIT
hdiutil attach -nobrowse -readonly -noautoopen -mountpoint "${mnt}" "${dmg}" || { echo "FAIL: 挂载 DMG 失败" >&2; exit 1; }
[ -d "${mnt}/DuoHelm.app" ] || fail "镜像里没有 DuoHelm.app"
[ -L "${mnt}/Applications" ] || fail "镜像里没有指向 /Applications 的链接"
mkdir -p "${dest}"
ditto "${mnt}/DuoHelm.app" "${dest}/DuoHelm.app" || fail "拷出 .app 失败"
hdiutil detach "${mnt}" || fail "卸载镜像失败"

app="${dest}/DuoHelm.app"
macos="${app}/Contents/MacOS"
res="${app}/Contents/Resources"
for f in DuoHelmLauncher duohelm-desktop duohelm uv; do [ -x "${macos}/${f}" ] || fail "缺少可执行文件 Contents/MacOS/${f}"; done
for d in plugins/sim-echo wheels python; do [ -d "${res}/${d}" ] || fail "缺少目录 Contents/Resources/${d}"; done
[ -f "${res}/plugins/sim-echo/uv.lock" ] || fail "插件缺少 uv.lock"
marker="$(tr -d '\r\n' < "${res}/.duohelm-install-channel" 2> /dev/null || true)"
[ "${marker}" = "macos-app" ] || fail "渠道标记应为 macos-app（位于 Contents/Resources），实际 '${marker}'"
[ ! -e "${macos}/.duohelm-install-channel" ] || fail "Contents/MacOS 里不应放渠道标记（非代码文件会被签名当成未封存内容）"
plutil -lint "${app}/Contents/Info.plist" > /dev/null || fail "Info.plist 不合法"
got_ver="$(/usr/libexec/PlistBuddy -c 'Print :DuoHelmFullVersion' "${app}/Contents/Info.plist" 2> /dev/null || true)"
[ "${got_ver}" = "${version}" ] || fail "Info.plist 的 DuoHelmFullVersion 是 '${got_ver}'，期望 ${version}"
exe_key="$(/usr/libexec/PlistBuddy -c 'Print :CFBundleExecutable' "${app}/Contents/Info.plist" 2> /dev/null || true)"
[ "${exe_key}" = "DuoHelmLauncher" ] || fail "CFBundleExecutable 应为 DuoHelmLauncher，实际 '${exe_key}'"

out="$("${macos}/duohelm" --version 2>&1 || true)"
case "${out}" in *"${version}"*) ;; *) fail "duohelm --version 输出里没有 ${version}: ${out}" ;; esac
out="$("${macos}/duohelm-desktop" --version 2>&1 || true)"
case "${out}" in *"${version}"*) ;; *) fail "duohelm-desktop --version 输出里没有 ${version}: ${out}" ;; esac
out="$("${macos}/DuoHelmLauncher" --version 2>&1 || true)"
case "${out}" in *"${version}"*) ;; *) fail "launcher（DuoHelmLauncher --version）输出里没有 ${version}: ${out}" ;; esac
"${macos}/uv" --version > /dev/null 2>&1 || fail "随附 uv 无法运行"

if [ "${mode}" = signed ]; then
  codesign --verify --deep --strict --verbose=2 "${app}" || fail "codesign 验签 .app 失败"
  codesign --verify --strict "${dmg}" || fail "codesign 验签 DMG 失败"
  xcrun stapler validate "${app}" || fail "stapler validate .app 失败"
  xcrun stapler validate "${dmg}" || fail "stapler validate DMG 失败"
  spctl --assess --type execute --verbose "${app}" || fail "Gatekeeper（spctl）评估 .app 失败"
else
  echo "INFO: 未签名构建，codesign: $(codesign -dv "${app}" 2>&1 | tr '\n' ' ' | cut -c1-200)"
fi

rm -rf "${app}"
[ ! -e "${app}" ] || fail "删除 .app 失败"
rmdir "${dest}" 2> /dev/null || true
if [ "${rc}" -eq 0 ]; then echo "PASS: macOS DMG 安装 / 校验 / 卸载（${version}，${mode}）"; fi
exit "${rc}"
