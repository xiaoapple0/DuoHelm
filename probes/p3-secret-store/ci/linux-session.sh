#!/usr/bin/env bash
# 探针 P3 的 Linux runner 准备脚本（只给 .github/workflows/probe-p3.yml 用，必须在 dbus-run-session 里运行）：
# 在一次性会话里起一个临时 Secret Service（gnome-keyring），确认默认集合可用，再依次运行探针的 normal 与 locked 模式。
#
# 用法：dbus-run-session -- bash ci/linux-session.sh <探针二进制路径> [汇总文件]
#
# 背景：新版 gnome-keyring 在没有 UI 的会话里创建不了 login 钥匙环（创建它要经 gcr-prompter 弹窗），
# 所以按几种方式依次尝试，哪种先让 login 集合出现就用哪种；全部失败时退回无需弹窗的 session 集合
# （内存集合、同样的 Secret Service API，但不能锁定，locked 场景会如实记为 SKIP）。
set -uo pipefail

P3_BIN="${1:?缺少探针二进制路径}"
SUMMARY="${2:-/dev/null}"

BUS_DEST=org.freedesktop.secrets
BUS_PATH=/org/freedesktop/secrets
PW="$(cat /proc/sys/kernel/random/uuid)" # 一次性、只用于这个临时钥匙环的口令，不是任何真实凭据

wait_service() {
  for _ in $(seq 1 50); do
    if dbus-send --session --print-reply --dest=org.freedesktop.DBus /org/freedesktop/DBus \
        org.freedesktop.DBus.NameHasOwner string:$BUS_DEST 2>/dev/null | grep -q "boolean true"; then
      return 0
    fi
    sleep 0.2
  done
  return 1
}

collections() {
  dbus-send --session --print-reply --dest=$BUS_DEST $BUS_PATH org.freedesktop.DBus.Properties.Get \
    string:org.freedesktop.Secret.Service string:Collections 2>&1
}

default_alias() {
  dbus-send --session --print-reply --dest=$BUS_DEST $BUS_PATH org.freedesktop.Secret.Service.ReadAlias \
    string:default 2>&1 | tail -n 1
}

has_login() { collections | grep -q 'collection/login'; }

report() {
  echo "--- 集合：$(collections | grep -o '/org/freedesktop/secrets/collection/[A-Za-z0-9_]*' | tr '\n' ' ')"
  echo "--- default 别名：$(default_alias)"
}

stop_daemon() {
  pkill -u "$(id -u)" gnome-keyring-daemon 2>/dev/null || true
  sleep 0.5
}

method=""
try_method() { # try_method <名字> <命令...>
  local name="$1"; shift
  echo "=== 尝试：$name"
  "$@" >"${RUNNER_TEMP:-/tmp}/gk.out" 2>&1
  cat "${RUNNER_TEMP:-/tmp}/gk.out"
  wait_service || { echo "--- org.freedesktop.secrets 未出现"; return 1; }
  report
  if has_login; then method="$name"; return 0; fi
  stop_daemon
  return 1
}

m_unlock() { printf '%s' "$PW" | gnome-keyring-daemon --unlock --components=secrets; }
m_login() { printf '%s' "$PW" | gnome-keyring-daemon --login --components=secrets; }
m_unlock_empty() { printf '%s' "" | gnome-keyring-daemon --unlock --components=secrets; }
m_seed() {
  # 预置一个无口令的 login 钥匙环文件，再起守护进程。
  local d="${XDG_DATA_HOME:-$HOME/.local/share}/keyrings"
  mkdir -p "$d"
  printf 'login' > "$d/default"
  printf '[keyring]\ndisplay-name=login\nctime=0\nmtime=0\nlock-on-idle=false\nlock-after=false\n' > "$d/login.keyring"
  gnome-keyring-daemon --start --components=secrets
}

export P3_KEYRING99_COLLECTION=login
echo "会话总线：$DBUS_SESSION_BUS_ADDRESS"
gnome-keyring-daemon --version || true

if try_method "--unlock（随机口令）" m_unlock \
  || try_method "--login（随机口令）" m_login \
  || try_method "--unlock（空口令）" m_unlock_empty \
  || { stop_daemon; try_method "预置无口令 login.keyring + --start" m_seed; }; then
  echo "### login 集合就绪：$method"
else
  echo "### 无法创建 login 集合，退回 session 集合（不可锁定）"
  stop_daemon
  gnome-keyring-daemon --start --components=secrets >/dev/null 2>&1 || true
  wait_service || { echo "Secret Service 起不来"; exit 1; }
  dbus-send --session --print-reply --dest=$BUS_DEST $BUS_PATH org.freedesktop.Secret.Service.SetAlias \
    string:default objpath:$BUS_PATH/collection/session || true
  export P3_KEYRING99_COLLECTION=session
  report
  method="session 集合（回退）"
fi
echo "### Secret Service 准备方式：$method" | tee -a "$SUMMARY"

rc=0
"$P3_BIN" -mode normal -summary "$SUMMARY" || rc=$?
P3_ALLOW_LOCK=1 "$P3_BIN" -mode locked -summary "$SUMMARY" || rc=$((rc | $?))
exit $rc
