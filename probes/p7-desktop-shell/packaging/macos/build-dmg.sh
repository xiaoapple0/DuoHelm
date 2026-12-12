#!/usr/bin/env bash
# 产出 macOS DMG：build-dmg.sh <shell> <mock-daemon> <输出 .dmg>。.app 包里外壳与 mock-daemon 同在 Contents/MacOS。
# 不签名、不公证（属 P8）：Go 链接器给 arm64 产物加的是 ad-hoc 签名，Gatekeeper 不认。
set -euo pipefail
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
shell_bin="$(realpath "$1")" daemon_bin="$(realpath "$2")" out="$3"
stage="$(mktemp -d)"
trap 'rm -rf "$stage"' EXIT
app="$stage/DuoHelm Probe P7.app"
# macOS 自带的 BSD install 没有 -D：先建目录再安装。
mkdir -p "$app/Contents/MacOS"
install -m755 "$shell_bin" "$app/Contents/MacOS/shell"
install -m755 "$daemon_bin" "$app/Contents/MacOS/mock-daemon"
cat > "$app/Contents/Info.plist" <<'PLIST'
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
  <key>CFBundleName</key><string>DuoHelm Probe P7</string>
  <key>CFBundleIdentifier</key><string>com.duohelm.probe.p7</string>
  <key>CFBundleExecutable</key><string>shell</string>
  <key>CFBundleVersion</key><string>0.0.1</string>
  <key>CFBundleShortVersionString</key><string>0.0.1</string>
  <key>CFBundlePackageType</key><string>APPL</string>
  <key>LSMinimumSystemVersion</key><string>12.0</string>
  <key>NSHighResolutionCapable</key><true/>
</dict></plist>
PLIST
ln -s /Applications "$stage/Applications"
mkdir -p "$(dirname "$out")"
rm -f "$out"
hdiutil create -quiet -volname "DuoHelm Probe P7" -srcfolder "$stage" -ov -format UDZO "$out"
ls -l "$out"
