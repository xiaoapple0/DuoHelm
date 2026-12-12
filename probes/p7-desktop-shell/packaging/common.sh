# 打包形态验证的公共函数（被各平台的脚本 source）。要求 bash；Windows 上是 Git Bash。
# shellcheck shell=bash

# 汇总行写到 $GITHUB_STEP_SUMMARY（没有则只打印）。
note() {
  echo "$*"
  if [ -n "${GITHUB_STEP_SUMMARY:-}" ]; then echo "$*" >> "$GITHUB_STEP_SUMMARY"; fi
}

is_windows() { [ "${OS:-}" = "Windows_NT" ]; }

# event_pid <events 文件> <事件名>：打印该事件里的 pid（外壳自己写的 Windows / POSIX 原生 pid）。
event_pid() { grep "\"event\":\"$2\"" "$1" 2>/dev/null | head -n 1 | sed -n 's/.*"pid":\([0-9]*\).*/\1/p'; }

# api_pid <state-dir>：mock-daemon 写在 api.json 里的 pid。
api_pid() { sed -n 's/.*"pid":\([0-9]*\).*/\1/p' "$1/api.json" 2>/dev/null; }

pid_alive() {
  if is_windows; then tasklist //FI "PID eq $1" 2>/dev/null | grep -q " $1 "; else kill -0 "$1" 2>/dev/null; fi
}
kill_pid() {
  if is_windows; then taskkill //F //PID "$1" >/dev/null 2>&1 || true; else kill -9 "$1" 2>/dev/null || true; fi
}

# wait_event <events 文件> <事件名> <超时秒>：等到事件出现返回 0，超时返回 1。
wait_event() {
  local i=0
  while [ "$i" -lt $(( $3 * 5 )) ]; do
    if grep -q "\"event\":\"$2\"" "$1" 2>/dev/null; then return 0; fi
    sleep 0.2; i=$((i + 1))
  done
  return 1
}

# verify_launch <shell 可执行文件> <标签>：用全新的临时 state-dir 启动安装后的外壳，断言
#   ① 首屏就绪（页面在真实 WebView 里加载并显示了首次 GetStatus）；② Linux 上 X 窗口树里有主窗口；
#   ③ 外壳被强杀后外壳拉起的内核仍然存活（脱离）。通过返回 0；失败打印原因与外壳输出并返回 1。
verify_launch() {
  local shell_bin="$1" label="$2" dir ev rc=0 spid dpid tree bgpid
  dir="$(mktemp -d)"
  ev="$dir/shell-events.jsonl"
  "$shell_bin" --state-dir "$dir" --instance-id "com.duohelm.probe.p7pkg.p$$" --daemon-arg=--max-lifetime=10m > "$dir/shell.out" 2>&1 &
  bgpid=$!
  if ! wait_event "$ev" first-screen 90; then
    note "| ${label} | **FAIL** | 90 秒内没有首屏就绪：$(tail -c 300 "$dir/shell.out" | tr '\n|' '  ') |"
    rc=1
  fi
  spid="$(event_pid "$ev" shell-start)"
  if [ "$rc" = 0 ] && command -v xwininfo >/dev/null 2>&1 && ! is_windows && [ "$(uname)" = Linux ]; then
    # 容器里 locale 常是 POSIX，xwininfo 会把中文标题转义输出，所以在 UTF-8 locale 下查，并只匹配标题里的 ASCII 部分 "P7"。
    tree="$(LC_ALL=C.UTF-8 xwininfo -root -tree 2>&1)"
    if printf '%s\n' "$tree" | grep -q "P7"; then :; else
      note "| ${label} | **FAIL** | 首屏已就绪但 X 窗口树里没有主窗口（窗口树末尾：$(printf '%s' "$tree" | tail -n 8 | tr '\n|' '  ')） |"; rc=1
    fi
  fi
  dpid="$(api_pid "$dir")"
  if [ -n "$spid" ]; then kill_pid "$spid"; else kill "$bgpid" 2>/dev/null || true; fi # 外壳没来得及写 shell-start 时也要收掉后台进程
  sleep 2
  if [ "$rc" = 0 ]; then
    if [ -n "$dpid" ] && pid_alive "$dpid"; then
      note "| ${label} | PASS | 首屏就绪（外壳 pid ${spid}）；强杀外壳后内核 pid ${dpid} 仍存活 |"
    else
      note "| ${label} | **FAIL** | 强杀外壳后内核（pid ${dpid:-?}）没有存活 |"; rc=1
    fi
  fi
  [ -n "$dpid" ] && kill_pid "$dpid"
  sleep 1
  if [ "$rc" != 0 ]; then echo "--- 事件日志"; tail -n 20 "$ev" 2>/dev/null || true; fi
  rm -rf "$dir" 2>/dev/null || true
  return "$rc"
}

# write_icon <输出 png>：把 packaging/icon.png.b64 解成图标。
write_icon() { base64 -d "$(dirname "${BASH_SOURCE[0]}")/icon.png.b64" > "$1"; }
