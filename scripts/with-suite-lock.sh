#!/usr/bin/env bash
# 仓库级全量测试互斥锁（suite.lock）：同一仓库的所有 worktree 共享一把锁，
# 确保同一时刻只运行一套全量测试。
# 用法：
#   ./scripts/with-suite-lock.sh -- <command...>
# 可选环境变量：
#   DUOHELM_SUITE_LOCK        自定义锁目录路径（默认 <git-common-dir>/duohelm-suite.lock）
#   DUOHELM_SUITE_LOCK_WAIT   等待秒数上限（默认 1800）
# 退出码：被包装命令的退出码；用法错误 2；等锁超时 1；Ctrl-C 130；TERM 143。
#
# 陈旧锁回收：只有 owner.txt 中 kind=bash、host 与本机相同、且 pid 已不存在时，
# 才把锁目录原子改名移走并重新抢锁。其他情况（缺 owner.txt、PowerShell 持有、
# 其他主机持有、进程仍在）一律等待，绝不静默覆盖。
set -euo pipefail

if [[ "${1:-}" == "--" ]]; then
  shift
fi

if [[ "$#" -eq 0 ]]; then
  echo "Usage: $0 -- <command...>" >&2
  exit 2
fi

if [[ -n "${DUOHELM_SUITE_LOCK:-}" ]]; then
  LOCK_DIR="$DUOHELM_SUITE_LOCK"
else
  COMMON_DIR="$(git rev-parse --path-format=absolute --git-common-dir 2>/dev/null ||
    git rev-parse --git-common-dir 2>/dev/null || pwd)"
  LOCK_DIR="${COMMON_DIR}/duohelm-suite.lock"
fi

MAX_WAIT="${DUOHELM_SUITE_LOCK_WAIT:-1800}"
HOST_NAME="$(hostname)"
ACQUIRED=0
START_TS="$(date +%s)"

cleanup() {
  if [[ "$ACQUIRED" -eq 1 ]]; then
    rm -f "${LOCK_DIR}/owner.txt" 2>/dev/null || true
    rmdir "$LOCK_DIR" 2>/dev/null || true
  fi
}
# INT/TERM 必须真正退出：只挂 cleanup 的话，bash 执行完处理函数会继续等锁循环，Ctrl-C 无法中止等待。
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

lower() {
  printf '%s' "$1" | tr '[:upper:]' '[:lower:]'
}

owner_field() {
  # $1 = owner.txt 内容，$2 = 字段名
  printf '%s\n' "$1" | sed -n "s/^$2=//p" | head -n 1 | tr -d '\r'
}

pid_is_alive() {
  local err
  if err="$(kill -0 "$1" 2>&1)"; then
    return 0
  fi
  # EPERM：进程存在但属于其他用户
  [[ "$err" == *"ermitted"* ]]
}

# 判断当前锁是否陈旧；陈旧时把读到的 owner.txt 内容写到 stdout。
stale_owner_snapshot() {
  local owner_file="${LOCK_DIR}/owner.txt" snapshot kind host pid
  [[ -f "$owner_file" ]] || return 1
  snapshot="$(cat "$owner_file" 2>/dev/null)" || return 1
  kind="$(owner_field "$snapshot" kind)"
  host="$(owner_field "$snapshot" host)"
  pid="$(owner_field "$snapshot" pid)"
  [[ "$kind" == "bash" ]] || return 1
  [[ -n "$host" && "$(lower "$host")" == "$(lower "$HOST_NAME")" ]] || return 1
  [[ "$pid" =~ ^[0-9]+$ ]] || return 1
  pid_is_alive "$pid" && return 1
  printf '%s' "$snapshot"
}

# 把陈旧锁原子改名移走；若改名后发现内容已不是读到的那份（别人抢先回收并重新持有），放回原处。
reclaim_stale_lock() {
  local snapshot="$1" grave
  grave="${LOCK_DIR}.stale.$$.${RANDOM}"
  mv "$LOCK_DIR" "$grave" 2>/dev/null || return 1
  if [[ "$(cat "${grave}/owner.txt" 2>/dev/null)" == "$snapshot" ]]; then
    rm -rf "$grave"
    echo "Reclaimed stale suite lock $LOCK_DIR (owner process is gone):" >&2
    printf '%s\n' "$snapshot" >&2
    return 0
  fi
  if [[ ! -e "$LOCK_DIR" ]] && mv "$grave" "$LOCK_DIR" 2>/dev/null; then
    return 1
  fi
  echo "Warning: moved a live suite lock to $grave and could not restore it; check it manually." >&2
  return 1
}

while ! mkdir "$LOCK_DIR" 2>/dev/null; do
  if SNAPSHOT="$(stale_owner_snapshot)"; then
    if reclaim_stale_lock "$SNAPSHOT"; then
      continue
    fi
  fi
  NOW="$(date +%s)"
  ELAPSED=$((NOW - START_TS))
  if [[ "$ELAPSED" -ge "$MAX_WAIT" ]]; then
    echo "Timed out after ${MAX_WAIT}s waiting for suite lock: $LOCK_DIR" >&2
    if [[ -f "${LOCK_DIR}/owner.txt" ]]; then
      echo "Current lock owner:" >&2
      cat "${LOCK_DIR}/owner.txt" >&2
    else
      echo "Lock has no owner.txt; if no suite is running, remove $LOCK_DIR manually." >&2
    fi
    exit 1
  fi
  if [[ $((ELAPSED % 15)) -eq 0 ]]; then
    echo "Waiting for suite lock ($LOCK_DIR, ${ELAPSED}s elapsed)..." >&2
  fi
  sleep 1
done

ACQUIRED=1
{
  echo "kind=bash"
  echo "pid=$$"
  echo "host=${HOST_NAME}"
  echo "started=$(date -u +%Y-%m-%dT%H:%M:%SZ)"
  echo "cmd=$*"
} > "${LOCK_DIR}/owner.txt"

"$@"
