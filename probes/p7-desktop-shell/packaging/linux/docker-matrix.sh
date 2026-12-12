#!/usr/bin/env bash
# Linux 方案乙的实产与多发行版验证（在 ubuntu 主机的 CI 里运行；需要 docker）：
#   ① 在 Ubuntu 22.04 容器里构建外壳（glibc 取三个目标里最老的 2.35，产物才能在 24.04 与 Debian 12 上运行）并打 deb / AppImage；
#   ② 在 Ubuntu 22.04 / 24.04 与 Debian 12 容器里安装、运行（xvfb-run 显窗）、卸载。
# 用法：docker-matrix.sh <探针目录> <Go 的 GOROOT> <输出目录>
set -euo pipefail
probe="$(realpath "$1")" goroot="$(realpath "$2")" out="$(realpath "$3")"
mkdir -p "$out"
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

echo "### 7.3 Linux：在 ubuntu:22.04 容器里构建并打包"
docker run --rm -v "$probe:/src:ro" -v "$goroot:/goroot:ro" -v "$out:/out" -w /src \
  -e GOFLAGS=-tags=gtk3 -e GOTOOLCHAIN=local -e GOCACHE=/tmp/gocache -e GOPATH=/tmp/gopath -e PATH=/goroot/bin:/usr/sbin:/usr/bin:/sbin:/bin \
  ubuntu:22.04 bash -c '
    set -euo pipefail
    export DEBIAN_FRONTEND=noninteractive
    apt-get update -qq >/dev/null
    apt-get install -y -qq gcc pkg-config libwebkit2gtk-4.1-dev libgtk-3-dev libayatana-appindicator3-dev ca-certificates curl dpkg-dev coreutils file desktop-file-utils >/dev/null
    CGO_ENABLED=1 go build -o /out/shell ./cmd/shell
    CGO_ENABLED=0 go build -o /out/mock-daemon ./cmd/mock-daemon
    ls -l /out/shell /out/mock-daemon
    packaging/linux/build-deb.sh /out/shell /out/mock-daemon /out
    # AppImage 构建失败不能让 deb 的安装验证也跳过：记一行 FAIL，继续。
    packaging/linux/build-appimage.sh /out/shell /out/mock-daemon /out || echo "| AppImage 构建 | **FAIL** | build-appimage.sh 失败，见日志 |" >> /out/summary.md
  '

# 容器自己的退出码也要算：镜像拉取失败、容器起不来、in-container.sh 在写出 FAIL 之前中止，summary.md 里都没有 FAIL 字样。
rc=0
for image in ubuntu:22.04 ubuntu:24.04 debian:12; do
  echo "### 7.3 Linux：$image 安装与运行"
  docker run --rm -v "$probe:/src:ro" -v "$out:/out" -e GITHUB_STEP_SUMMARY=/out/summary.md -e "P7_DISTRO=$image" \
    "$image" bash /src/packaging/linux/in-container.sh /out/duohelm-probe-p7_0.0.1_amd64.deb /out/DuoHelmProbeP7-x86_64.AppImage || { echo "$image 有失败项（容器退出码非 0）" >&2; rc=1; }
done
if [ "$rc" != 0 ] || grep -q 'FAIL' "$out/summary.md" 2>/dev/null; then exit 1; fi
