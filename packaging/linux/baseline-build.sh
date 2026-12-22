#!/usr/bin/env bash
# 在 Ubuntu 22.04 容器里构建 Linux 发布产物（Issue #87 P8.3a-2）。
#
#   baseline-build.sh --repo <仓库根> --out <输出目录> --version <SemVer> --goroot <Go 安装目录> --node <Node 安装目录> \
#                     --uv-bin <uv 可执行文件> [--print-only]
#
# 为什么用 22.04 容器：桌面外壳要链接系统的 WebKitGTK / GTK（cgo），产物能运行的最老 glibc 就是构建机的 glibc；
# 目标发行版是 Ubuntu 22.04（glibc 2.35）、24.04 与 Debian 12，取最老的 22.04 构建，产物才能在三者上运行（探针 P7c 实测）。
# 产出（都在 --out 下，另有各自的 .sha256）：duohelm-<版本>-linux-<架构>.tar.gz、duohelm-<版本>-linux-<架构>.deb（服务端版）、
# duohelm-desktop-<版本>-linux-<架构>.deb、duohelm-desktop-<版本>-linux-amd64.AppImage（仅 amd64）。架构取容器 / 宿主的原生架构：
# 完整构建要运行目标平台的 uv 与 pip，不能跨架构。
#
# 宿主需要 docker 与已安装的 Go、Node.js（≥ 22）、与 Taskfile.yml 的 UV_VERSION 同版本的 uv（Linux 版）；Go 与 Node 以只读方式挂进容器，
# 仓库也以只读挂载并复制一份（构建不污染工作区）；容器内联网（apt、uv、pip、appimagetool 与 AppImage 运行时都要下载）。
# --print-only 只打印将要执行的 docker 命令（测试与审阅用），不运行。
# 环境变量 SOURCE_DATE_EPOCH（可选，整数秒）非空时校验后传进容器，作为归档条目时间；未设置或为空则不传，沿用 archive.mjs 的默认值。
# 参数值经环境变量传给容器里的脚本，从不拼进脚本文本（路径与版本里的特殊字符不能逃逸成命令）。
set -euo pipefail

fail() { echo "baseline-build.sh: $*" >&2; exit 2; }

repo="" out="" version="" goroot="" node="" uv_bin="" print_only=0
while [ "$#" -gt 0 ]; do
  case "$1" in
    --repo) [ "$#" -ge 2 ] || fail "--repo 缺少值"; repo="$2"; shift 2 ;;
    --out) [ "$#" -ge 2 ] || fail "--out 缺少值"; out="$2"; shift 2 ;;
    --version) [ "$#" -ge 2 ] || fail "--version 缺少值"; version="$2"; shift 2 ;;
    --goroot) [ "$#" -ge 2 ] || fail "--goroot 缺少值"; goroot="$2"; shift 2 ;;
    --node) [ "$#" -ge 2 ] || fail "--node 缺少值"; node="$2"; shift 2 ;;
    --uv-bin) [ "$#" -ge 2 ] || fail "--uv-bin 缺少值"; uv_bin="$2"; shift 2 ;;
    --print-only) print_only=1; shift ;;
    *) fail "未知参数: $1" ;;
  esac
done
for pair in "repo:${repo}" "out:${out}" "version:${version}" "goroot:${goroot}" "node:${node}" "uv-bin:${uv_bin}"; do
  [ -n "${pair#*:}" ] || fail "缺少 --${pair%%:*}"
done
case "${version}" in *$'\n'* | *$'\r'*) fail "版本号含换行或回车" ;; esac
[[ "${version}" =~ ^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?$ ]] || fail "版本号不是严格 SemVer: ${version}"
# 与 archive.mjs 的 entryTime 同一范围（1980–2107）；先限定位数再比较大小，避免前导零被当成八进制或整数溢出。
source_date_epoch="${SOURCE_DATE_EPOCH:-}"
if [ -n "${source_date_epoch}" ]; then
  if ! [[ "${source_date_epoch}" =~ ^[1-9][0-9]{8,9}$ ]] || [ "${source_date_epoch}" -lt 315532800 ] || [ "${source_date_epoch}" -gt 4354819199 ]; then
    fail "SOURCE_DATE_EPOCH 必须是 1980–2107 范围内的整数秒: ${source_date_epoch}"
  fi
fi
# docker -v 用冒号分隔，路径里的冒号、逗号、空白与引号会改变挂载语义。
for pair in "repo:${repo}" "out:${out}" "goroot:${goroot}" "node:${node}" "uv-bin:${uv_bin}"; do
  case "${pair#*:}" in *[[:space:]:,\"\'\\]*) fail "--${pair%%:*} 的路径不得含空白、冒号、逗号、引号或反斜杠: ${pair#*:}" ;; esac
done
[ -f "${repo}/packaging/build.mjs" ] || fail "--repo 不是 DuoHelm 仓库根（没有 packaging/build.mjs）: ${repo}"
[ -x "${goroot}/bin/go" ] || fail "--goroot 里没有 bin/go: ${goroot}"
[ -x "${node}/bin/node" ] || fail "--node 里没有 bin/node: ${node}"
[ -f "${uv_bin}" ] || fail "--uv-bin 不是普通文件: ${uv_bin}"
if [ "${print_only}" -eq 0 ]; then command -v docker > /dev/null 2>&1 || fail "没有 docker"; fi
mkdir -p "${out}"
repo="$(cd "${repo}" && pwd)"
out="$(cd "${out}" && pwd)"
goroot="$(cd "${goroot}" && pwd)"
node="$(cd "${node}" && pwd)"
uv_dir="$(cd "$(dirname "${uv_bin}")" && pwd)"
uv_name="$(basename "${uv_bin}")"

# 容器里的脚本：先装构建依赖，再把只读的仓库复制到可写目录，逐个调用共用构建入口。
read -r -d '' inner << 'INNER' || true
set -euo pipefail
export DEBIAN_FRONTEND=noninteractive
apt-get update -qq
apt-get install -y -qq --no-install-recommends gcc libc6-dev pkg-config libwebkit2gtk-4.1-dev libgtk-3-dev libayatana-appindicator3-dev ca-certificates curl dpkg-dev xz-utils desktop-file-utils file
mkdir -p /build /work
tar -C /src --exclude=./.git -cf - . | tar -C /build -xf -
cd /build
export PATH="/goroot/bin:/node/bin:${PATH}" GOTOOLCHAIN=local GOCACHE=/tmp/gocache GOPATH=/tmp/gopath HOME=/tmp/home
mkdir -p "${HOME}"
specs="cli:archive cli:deb desktop:deb"
if [ "$(uname -m)" = x86_64 ]; then specs="${specs} desktop:appimage"; fi
for spec in ${specs}; do
  node packaging/build.mjs --product "${spec%%:*}" --format "${spec##*:}" --version "${DUOHELM_VERSION}" --out /work --uv-bin "/uvbin/${DUOHELM_UV_NAME}"
done
shopt -s nullglob
for f in /work/*.tar.gz /work/*.deb /work/*.AppImage /work/*.sha256; do
  cp "${f}" /out/
  chown "${HOST_UID}:${HOST_GID}" "/out/$(basename "${f}")"
done
INNER

cmd=(docker run --rm
  -v "${repo}:/src:ro" -v "${goroot}:/goroot:ro" -v "${node}:/node:ro" -v "${uv_dir}:/uvbin:ro" -v "${out}:/out"
  -e "DUOHELM_VERSION=${version}" -e "DUOHELM_UV_NAME=${uv_name}" -e "HOST_UID=$(id -u)" -e "HOST_GID=$(id -g)")
if [ -n "${source_date_epoch}" ]; then cmd+=(-e "SOURCE_DATE_EPOCH=${source_date_epoch}"); fi
cmd+=(ubuntu:22.04 bash -c "${inner}")
if [ "${print_only}" -eq 1 ]; then
  printf '%s\n' "${cmd[@]}"
  exit 0
fi
exec "${cmd[@]}"
