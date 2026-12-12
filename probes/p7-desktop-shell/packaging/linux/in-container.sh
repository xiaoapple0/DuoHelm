#!/usr/bin/env bash
# 在发行版容器里运行（由 docker-matrix.sh 调用）：安装 deb / 运行 AppImage → 验证显窗 → 卸载。
# 用法：in-container.sh <deb 路径> <AppImage 路径>。环境变量 P7_DISTRO 仅用于标签。
set -uo pipefail
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=../common.sh
source "$here/../common.sh"
deb="$1" appimage="$2"
export DEBIAN_FRONTEND=noninteractive
distro="${P7_DISTRO:-$(. /etc/os-release && echo "$PRETTY_NAME")}"
rc=0
apt-get update -qq >/dev/null 2>&1
# 运行环境：虚拟显示、D-Bus 会话（单实例与托盘）、窗口树检查。WebKitGTK 的沙箱在容器里需要用户命名空间，
# 容器默认不给，所以关沙箱（仅限本验证；正式安装不做）；无 GPU 关合成与 dmabuf。
apt-get install -y -qq xvfb dbus dbus-x11 x11-utils >/dev/null 2>&1 || { note "| $distro | **FAIL** | 安装 xvfb/dbus 失败 |"; exit 1; }
export WEBKIT_DISABLE_SANDBOX_THIS_IS_DANGEROUS=1 WEBKIT_DISABLE_COMPOSITING_MODE=1 WEBKIT_DISABLE_DMABUF_RENDERER=1

if ! apt-get install -y -qq "$deb" > /tmp/apt-install.log 2>&1; then
  note "| $distro deb 安装 | **FAIL** | $(tail -n 3 /tmp/apt-install.log | tr '\n|' '  ') |"; exit 1
fi
note "| $distro deb 安装 | PASS | apt-get install 成功，依赖由 apt 自动装上：$(dpkg-query -W -f='${Depends}' duohelm-probe-p7 | tr '|' '/') |"
# 外壳实际链接的系统库 → 所属包：写到单独的文件，不混进结果表（工作流在表之后追加）。
pkgs="$(ldd /opt/duohelm-probe-p7/shell | awk '/=> \//{print $3}' | while read -r lib; do dpkg -S "$lib" 2>/dev/null | head -n 1; done | cut -d: -f1 | sort -u | tr '\n' ' ')"
echo "- ${distro}：${pkgs}" | tee -a /out/deps.md
# 变量一律作为位置参数传给 bash -c，不拼进命令字符串（$distro 来自环境变量 / os-release，含引号会逃逸）。
dbus-run-session -- xvfb-run -a bash -c 'source "$1/../common.sh"; verify_launch "$2" "$3"' _ "$here" /usr/bin/duohelm-probe-p7 "$distro deb 安装后运行" || rc=1

apt-get remove -y -qq duohelm-probe-p7 >/dev/null 2>&1
if [ -e /opt/duohelm-probe-p7/shell ] || [ -e /usr/bin/duohelm-probe-p7 ]; then
  note "| $distro deb 卸载 | **FAIL** | 卸载后文件仍在 |"; rc=1
else
  note "| $distro deb 卸载 | PASS | apt-get remove 后 /opt 与 /usr/bin 里没有残留 |"
fi

# AppImage：容器没有 FUSE，用 --appimage-extract-and-run（APPIMAGE_EXTRACT_AND_RUN=1）。构建失败时没有文件，已在构建阶段记过 FAIL。
if [ -f "$appimage" ]; then
  chmod +x "$appimage"
  export APPIMAGE_EXTRACT_AND_RUN=1
  dbus-run-session -- xvfb-run -a bash -c 'source "$1/../common.sh"; verify_launch "$2" "$3"' _ "$here" "$appimage" "$distro AppImage 运行" || rc=1
fi
exit "$rc"
