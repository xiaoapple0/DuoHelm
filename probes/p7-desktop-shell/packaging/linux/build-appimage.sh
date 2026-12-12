#!/usr/bin/env bash
# 产出 AppImage：build-appimage.sh <shell> <mock-daemon> <输出目录>。不捆绑 WebKitGTK / GTK（依赖系统的 4.1 版本）——
# WebKitGTK 的辅助进程路径在编译期写死，社区的捆绑做法（linuxdeploy-plugin-gtk）体积与维护成本都高，不在探针范围。
# appimagetool 固定到 1.9.1，并校验 SHA-256（与发布页 digest 一致）。
set -euo pipefail
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=../common.sh
source "$here/../common.sh"
shell_bin="$(realpath "$1")" daemon_bin="$(realpath "$2")" out="$3"
tool_url="https://github.com/AppImage/appimagetool/releases/download/1.9.1/appimagetool-x86_64.AppImage"
tool_sha="ed4ce84f0d9caff66f50bcca6ff6f35aae54ce8135408b3fa33abfc3cb384eb0"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
curl -fsSL --retry 3 -o "$work/appimagetool" "$tool_url"
echo "$tool_sha  $work/appimagetool" | sha256sum -c - >/dev/null
chmod +x "$work/appimagetool"
app="$work/DuoHelmProbeP7.AppDir"
install -Dm755 "$shell_bin" "$app/usr/bin/shell"
install -Dm755 "$daemon_bin" "$app/usr/bin/mock-daemon"
write_icon "$app/duohelm-probe-p7.png"
cat > "$app/duohelm-probe-p7.desktop" <<'DESK'
[Desktop Entry]
Type=Application
Name=DuoHelm Probe P7
Exec=shell
Icon=duohelm-probe-p7
Categories=Utility;
Terminal=false
DESK
cat > "$app/AppRun" <<'RUN'
#!/bin/sh
# 探针不使用默认状态目录：没带 --state-dir 时（从桌面图标启动）补上用户数据目录下的专用目录。
case " $* " in *" --state-dir"*) ;; *) set -- --state-dir "${XDG_DATA_HOME:-$HOME/.local/share}/duohelm-probe-p7" "$@" ;; esac
exec "$(dirname "$(readlink -f "$0")")/usr/bin/shell" "$@"
RUN
chmod +x "$app/AppRun"
mkdir -p "$out"
# 容器与 CI 里没有 FUSE：用 --appimage-extract-and-run 运行 appimagetool 自己。
ARCH=x86_64 "$work/appimagetool" --appimage-extract-and-run "$app" "$out/DuoHelmProbeP7-x86_64.AppImage" >/dev/null 2>"$work/tool.err" || { cat "$work/tool.err"; exit 1; }
ls -l "$out/DuoHelmProbeP7-x86_64.AppImage"
