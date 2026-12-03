#!/usr/bin/env bash
# 机器级全量测试互斥锁（suite.lock）：确保同一台机器同一时刻只运行一套全量测试。
# 用法：
#   ./scripts/with-suite-lock.sh -- <command...>
# 可选环境变量：
#   DUOHELM_SUITE_LOCK        自定义锁目录路径（默认 <git-common-dir>/duohelm-suite.lock）
#   DUOHELM_SUITE_LOCK_WAIT   等待秒数上限（默认 1800）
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
  COMMON_DIR="$(git rev-parse --git-common-dir 2>/dev/null || pwd)"
  LOCK_DIR="${COMMON_DIR}/duohelm-suite.lock"
fi

MAX_WAIT="${DUOHELM_SUITE_LOCK_WAIT:-1800}"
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

while ! mkdir "$LOCK_DIR" 2>/dev/null; do
  NOW="$(date +%s)"
  ELAPSED=$((NOW - START_TS))
  if [[ "$ELAPSED" -ge "$MAX_WAIT" ]]; then
    echo "Timed out after ${MAX_WAIT}s waiting for suite lock: $LOCK_DIR" >&2
    if [[ -f "${LOCK_DIR}/owner.txt" ]]; then
      echo "Current lock owner:" >&2
      cat "${LOCK_DIR}/owner.txt" >&2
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
  echo "pid=$$"
  echo "host=$(hostname)"
  echo "started=$(date -u +%Y-%m-%dT%H:%M:%SZ)"
  echo "cmd=$*"
} > "${LOCK_DIR}/owner.txt"

"$@"
