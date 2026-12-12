#!/usr/bin/env bash
# 产出 deb：build-deb.sh <shell> <mock-daemon> <输出目录>。布局：/opt/duohelm-probe-p7/{shell,mock-daemon}、
# /usr/bin/duohelm-probe-p7（指向 shell 的符号链接）、.desktop 与图标。运行时依赖只写 WebKitGTK 4.1 / GTK3 / AppIndicator，
# 不捆绑任何库——是否装得上、跑得起来由 verify 在各发行版容器里实测，不靠推断。
set -euo pipefail
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=../common.sh
source "$here/../common.sh"
shell_bin="$(realpath "$1")" daemon_bin="$(realpath "$2")" out="$3"
version="0.0.1"
root="$(mktemp -d)"
trap 'rm -rf "$root"' EXIT
install -Dm755 "$shell_bin" "$root/opt/duohelm-probe-p7/shell"
install -Dm755 "$daemon_bin" "$root/opt/duohelm-probe-p7/mock-daemon"
install -d "$root/usr/bin" "$root/usr/share/applications" "$root/usr/share/icons/hicolor/64x64/apps" "$root/DEBIAN"
ln -s /opt/duohelm-probe-p7/shell "$root/usr/bin/duohelm-probe-p7"
write_icon "$root/usr/share/icons/hicolor/64x64/apps/duohelm-probe-p7.png"
cat > "$root/usr/share/applications/duohelm-probe-p7.desktop" <<'DESK'
[Desktop Entry]
Type=Application
Name=DuoHelm Probe P7
Exec=sh -c 'exec /opt/duohelm-probe-p7/shell --state-dir "${XDG_DATA_HOME:-$HOME/.local/share}/duohelm-probe-p7"'
Icon=duohelm-probe-p7
Categories=Utility;
Terminal=false
DESK
cat > "$root/DEBIAN/control" <<CTRL
Package: duohelm-probe-p7
Version: $version
Section: utils
Priority: optional
Architecture: amd64
Maintainer: DuoHelm probe <noreply@example.invalid>
Installed-Size: $(du -sk "$root/opt" | cut -f1)
Depends: libwebkit2gtk-4.1-0, libgtk-3-0 | libgtk-3-0t64, libayatana-appindicator3-1
Description: DuoHelm P7 desktop shell probe
 探针 P7：Wails v3 桌面外壳的打包形态验证，不是产品。
CTRL
mkdir -p "$out"
dpkg-deb --root-owner-group --build "$root" "$out/duohelm-probe-p7_${version}_amd64.deb" >/dev/null
ls -l "$out/duohelm-probe-p7_${version}_amd64.deb"
