#!/bin/sh
# DuoHelm.app 的主可执行文件（Info.plist 的 CFBundleExecutable）。
#
# 双击 .app 时不会带任何命令行参数，而桌面外壳需要知道插件目录，并让它拉起的 duohelm daemon 带上
# --auto-setup-venv 等参数（首次启动在用户数据目录离线准备插件环境，不需要预装 Python、不联网）。
# 所以这里用 POSIX sh 补齐参数后 exec 真正的外壳；用户自己追加的参数排在后面，同名参数以后者为准。
# 路径一律取自本脚本所在位置（Contents/MacOS），.app 被拖到任意位置都成立；变量都加花括号（macOS 的 bash 3.2 / sh 对其后的非 ASCII 字符敏感）。
self="$0"
case "${self}" in
  /*) ;;
  *) self="$(pwd)/${self}" ;;
esac
macos_dir="$(cd "$(dirname "${self}")" && pwd -P)" || exit 1
res_dir="$(cd "${macos_dir}/../Resources" && pwd -P)" || exit 1
exec "${macos_dir}/duohelm-desktop" \
  --daemon-bin "${macos_dir}/duohelm" \
  --plugins-dir "${res_dir}/plugins" \
  "--daemon-arg=--auto-setup-venv" \
  "--daemon-arg=--offline-venv" \
  "--daemon-arg=--wheel-dir=${res_dir}/wheels" \
  "--daemon-arg=--python-dir=${res_dir}/python" \
  "$@"
