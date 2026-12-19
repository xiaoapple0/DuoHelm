#!/usr/bin/env bash
# 验证 Linux 安装包（Issue #87 P8.3a-2；由 P8.3b 的发布流水线在 Ubuntu 22.04 / 24.04 与 Debian 12 容器里调用）。
#
#   verify-linux.sh <deb|appimage> <文件> <desktop|cli> <SemVer>
#
# deb（需要 root 与 apt）：校验包元数据（包名、版本、架构、Depends）→ apt-get install（依赖由 apt 自动装上）→ dpkg -V 干净、文件与渠道标记（deb）→
#   duohelm --version → 用随附 uv 与内置 Python 离线准备插件环境（不依赖系统 Python）→ apt-get remove → 安装目录与 /usr/bin 里没有残留。
# appimage（桌面版；系统需自带 libwebkit2gtk-4.1-0、libgtk-3-0 与 libayatana-appindicator3-1）：在临时 HOME / XDG_DATA_HOME 里运行（容器没有 FUSE，
#   用 APPIMAGE_EXTRACT_AND_RUN=1）→ 校验常驻部分已落地到固定数据目录而不在挂载点、渠道标记为 archive、版本戳匹配 → 再运行一次不重装 → 离线准备插件环境。
# 任何一步失败都以非零退出码结束，不吞退出码；退出码 2 表示参数不合法（不会因为缺参数而“空跑通过”）。
set -uo pipefail

if [ "$#" -ne 4 ]; then
  echo "用法: $0 <deb|appimage> <文件> <desktop|cli> <SemVer>" >&2
  exit 2
fi
kind="$1" file="$2" product="$3" version="$4"
case "${kind}" in deb | appimage) ;; *) echo "kind 只能是 deb 或 appimage: ${kind}" >&2; exit 2 ;; esac
case "${product}" in desktop | cli) ;; *) echo "product 只能是 desktop 或 cli: ${product}" >&2; exit 2 ;; esac
if [ "${kind}" = appimage ] && [ "${product}" != desktop ]; then echo "AppImage 只有桌面版" >&2; exit 2; fi
[ -f "${file}" ] || { echo "文件不存在: ${file}" >&2; exit 2; }
case "${version}" in *$'\n'* | *$'\r'*) echo "版本号含换行或回车" >&2; exit 2 ;; esac
[[ "${version}" =~ ^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?$ ]] || { echo "版本号不是 SemVer: ${version}" >&2; exit 2; }
file="$(cd "$(dirname "${file}")" && pwd)/$(basename "${file}")"

rc=0
fail() { echo "FAIL: $*" >&2; rc=1; }
lib=/usr/lib/duohelm

setup_plugins() { # setup_plugins <duohelm> <插件根> <wheel 目录> <python 目录> <数据目录>
  "$1" plugin setup --all --plugins-dir "$2" --wheel-dir "$3" --python-dir "$4" --offline --data-dir "$5" > "$5.setup.log" 2>&1 \
    || fail "离线准备插件环境失败: $(tail -n 5 "$5.setup.log" | tr '\n' ' ')"
}

if [ "${kind}" = deb ]; then
  [ "$(id -u)" -eq 0 ] || { echo "验证 deb 需要 root（apt-get install / remove）" >&2; exit 2; }
  pkg=duohelm; [ "${product}" = desktop ] && pkg=duohelm-desktop
  # 波浪号经变量传入：替换串里直接写反斜杠加波浪号或裸波浪号，结果随 bash 版本而异（保留反斜杠或展开成 $HOME）。
  tilde='~'; deb_version="${version//-/${tilde}}"
  [ "$(dpkg-deb -f "${file}" Package)" = "${pkg}" ] || fail "包名应为 ${pkg}，实际 $(dpkg-deb -f "${file}" Package)"
  [ "$(dpkg-deb -f "${file}" Version)" = "${deb_version}" ] || fail "包版本应为 ${deb_version}，实际 $(dpkg-deb -f "${file}" Version)"
  depends="$(dpkg-deb -f "${file}" Depends)"
  case "${depends}" in *libc6*) ;; *) fail "Depends 里没有 libc6: ${depends}" ;; esac
  if [ "${product}" = desktop ]; then
    for dep in libwebkit2gtk-4.1-0 libgtk-3-0 libgtk-3-0t64 libayatana-appindicator3-1; do
      case "${depends}" in *"${dep}"*) ;; *) fail "桌面版 Depends 里没有 ${dep}: ${depends}" ;; esac
    done
  else
    case "${depends}" in *webkit* | *gtk*) fail "服务端版不应依赖图形库: ${depends}" ;; esac
  fi
  export DEBIAN_FRONTEND=noninteractive
  apt-get update -qq > /dev/null 2>&1 || true
  if ! apt-get install -y -qq "${file}" > /tmp/duohelm-apt-install.log 2>&1; then
    echo "FAIL: apt-get install 失败: $(tail -n 5 /tmp/duohelm-apt-install.log | tr '\n' ' ')" >&2
    exit 1
  fi
  dpkg -V "${pkg}" || fail "dpkg -V 报告安装后的文件与包不一致"
  for f in duohelm uv .duohelm-install-channel README.txt plugins/sim-echo/uv.lock plugins/sim-echo/duohelm.toml; do [ -f "${lib}/${f}" ] || fail "安装后缺少 ${lib}/${f}"; done
  for d in wheels python; do [ -d "${lib}/${d}" ] || fail "安装后缺少 ${lib}/${d}"; done
  [ "$(tr -d '\r\n' < "${lib}/.duohelm-install-channel")" = deb ] || fail "渠道标记应为 deb"
  [ -f "/usr/share/doc/${pkg}/copyright" ] || fail "缺少 /usr/share/doc/${pkg}/copyright"
  [ -L /usr/bin/duohelm ] && [ "$(readlink /usr/bin/duohelm)" = "${lib}/duohelm" ] || fail "/usr/bin/duohelm 不是指向 ${lib}/duohelm 的符号链接"
  case "$(/usr/bin/duohelm --version 2>&1)" in *"${version}"*) ;; *) fail "duohelm --version 输出里没有 ${version}" ;; esac
  if [ "${product}" = desktop ]; then
    [ -x "${lib}/duohelm-desktop" ] || fail "缺少 ${lib}/duohelm-desktop"
    [ -f /usr/share/applications/duohelm-desktop.desktop ] || fail "缺少 .desktop 条目"
    [ -f /usr/share/icons/hicolor/64x64/apps/duohelm-desktop.png ] || fail "缺少图标"
    case "$(/usr/bin/duohelm-desktop --version 2>&1)" in *"${version}"*) ;; *) fail "duohelm-desktop --version 输出里没有 ${version}" ;; esac
  else
    [ -f /usr/lib/systemd/user/duohelm.service ] || fail "缺少 systemd --user 单元"
    grep -q "^ExecStart=${lib}/duohelm daemon " /usr/lib/systemd/user/duohelm.service || fail "单元的 ExecStart 没有指向 ${lib}/duohelm"
    ! grep -q '@LIBDIR@' /usr/lib/systemd/user/duohelm.service || fail "单元里残留 @LIBDIR@ 占位符"
  fi
  data="$(mktemp -d)"
  HOME="${data}" setup_plugins /usr/bin/duohelm "${lib}/plugins" "${lib}/wheels" "${lib}/python" "${data}/data"
  rm -rf "${data}" "${data}.setup.log"
  apt-get remove -y -qq "${pkg}" > /dev/null 2>&1 || fail "apt-get remove 失败"
  for p in "${lib}" /usr/bin/duohelm /usr/bin/duohelm-desktop /usr/share/applications/duohelm-desktop.desktop /usr/lib/systemd/user/duohelm.service "/usr/share/doc/${pkg}"; do
    [ ! -e "${p}" ] && [ ! -L "${p}" ] || fail "卸载后仍残留 ${p}"
  done
else
  tmp="$(mktemp -d)"
  export HOME="${tmp}/home" XDG_DATA_HOME="${tmp}/data" APPIMAGE_EXTRACT_AND_RUN=1
  mkdir -p "${HOME}" "${XDG_DATA_HOME}"
  chmod +x "${file}"
  dest="${XDG_DATA_HOME}/duohelm/appimage-runtime"
  case "$("${file}" --version 2>&1)" in *"${version}"*) ;; *) fail "AppImage --version 输出里没有 ${version}" ;; esac
  for f in duohelm uv .duohelm-install-channel .duohelm-installed-from plugins/sim-echo/uv.lock; do [ -f "${dest}/${f}" ] || fail "没有落地 ${dest}/${f}"; done
  for d in wheels python; do [ -d "${dest}/${d}" ] || fail "没有落地 ${dest}/${d}"; done
  [ "$(tr -d '\r\n' < "${dest}/.duohelm-install-channel" 2> /dev/null)" = archive ] || fail "落地目录的渠道标记应为 archive"
  [ "$(tr -d '\r\n' < "${dest}/.duohelm-installed-from" 2> /dev/null)" = "${version}" ] || fail "落地目录的版本戳应为 ${version}"
  case "$(readlink -f "${dest}/duohelm")" in */.mount_* | /tmp/appimage_extracted_*) fail "常驻的 duohelm 位于 AppImage 的临时挂载 / 解压目录里: $(readlink -f "${dest}/duohelm")" ;; esac
  case "$("${dest}/duohelm" --version 2>&1)" in *"${version}"*) ;; *) fail "落地的 duohelm --version 输出里没有 ${version}" ;; esac
  # 再运行一次不得重装：落地目录里放一个哨兵文件，必须还在。
  echo keep > "${dest}/sentinel"
  "${file}" --version > /dev/null 2>&1 || fail "第二次运行 AppImage 失败"
  [ -f "${dest}/sentinel" ] || fail "第二次运行重装了落地目录（应只在版本变化时重装）"
  setup_plugins "${dest}/duohelm" "${dest}/plugins" "${dest}/wheels" "${dest}/python" "${tmp}/ddata"
  rm -rf "${tmp}"
fi

if [ "${rc}" -eq 0 ]; then echo "PASS: Linux ${kind} 安装 / 运行 / 清理（${product} ${version}）"; fi
exit "${rc}"
