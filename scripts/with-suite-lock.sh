#!/usr/bin/env bash
# 仓库级全量测试互斥锁（suite.lock）：同一仓库的所有 worktree 共享一把锁，
# 确保同一时刻只运行一套全量测试。
# 用法：
#   ./scripts/with-suite-lock.sh -- <command...>
# 只在最外层加一次，严禁嵌套：需要互斥时由最外层调用方包一次（如 with-suite-lock.sh -- task test），
# 被包装的命令及其子进程内部不得再调用任何 with-suite-lock.*。同一把锁已被外层持有时，内层只会等到超时
# （脚本不做嵌套检测，这是靠文档与提示约束的软约束）；拆成多条顺序命令时，逐条各自持锁、跑完释放再跑下一条。
# 可选环境变量：
#   DUOHELM_SUITE_LOCK        自定义锁文件路径（默认 <git-common-dir>/duohelm-suite.lock）
#   DUOHELM_SUITE_LOCK_WAIT   等待秒数上限（默认 1800）
#   DUOHELM_SUITE_LOCK_LABEL  写入诊断信息的任务标签（可选，不要放敏感信息）
# 退出码：被包装命令的退出码；用法错误 2；等锁超时或无法打开锁文件 1；Ctrl-C 130；TERM 143。
#
# 锁由操作系统持有，而不是由文件是否存在、或 owner 记录里的 PID 判断：
# - Linux 等：对锁文件的 fd 9 加 flock。被包装的命令及其子进程继承 fd 9，所以只杀掉本脚本、
#   测试仍在运行时锁仍被持有；持有它的进程全部退出（包括崩溃）后，系统自动释放锁。需要 util-linux 的 flock。
# - Windows（Git Bash）：转交 with-suite-lock.ps1 以可继承的独占句柄加锁，与 PowerShell 入口互斥；
#   锁内再回到 bash 执行原命令，保留 bash 语义。
# 锁文件内容只是诊断信息（最后一个持有者的 kind/pid/host/started/exe 与可选 label；不记命令参数），
# 不参与是否持有的判断；
# 锁文件在运行结束后保留，无需也不应手动删除。
set -euo pipefail

SELF="${BASH_SOURCE[0]}"
SELF_DIR="$(cd "$(dirname "$SELF")" && pwd)"

# 另一种 shell 的入口拿到锁之后，经由环境变量把原始参数交回给本脚本执行（避免命令行转义问题）
if [[ "${1:-}" == "--exec-from-env" ]]; then
  ARGS=()
  for ((i = 0; i < ${DUOHELM_SUITE_LOCK_ARGC:-0}; i++)); do
    var="DUOHELM_SUITE_LOCK_ARG_$i"
    ARGS+=("${!var}")
    unset "$var"
  done
  unset DUOHELM_SUITE_LOCK_ARGC DUOHELM_SUITE_LOCK_KIND
  "${ARGS[@]}"
  exit $?
fi

if [[ "${1:-}" == "--" ]]; then
  shift
fi

if [[ "$#" -eq 0 ]]; then
  echo "Usage: $0 -- <command...>" >&2
  exit 2
fi

export_args() {
  export DUOHELM_SUITE_LOCK_ARGC="$#"
  local i=0 a
  for a in "$@"; do
    export "DUOHELM_SUITE_LOCK_ARG_$i=$a"
    i=$((i + 1))
  done
}

case "$(uname -s)" in
  MINGW* | MSYS* | CYGWIN*)
    PS_EXE="$(command -v powershell.exe || command -v pwsh.exe || true)"
    if [[ -z "$PS_EXE" ]]; then
      echo "with-suite-lock.sh on Windows needs powershell.exe or pwsh.exe to hold the lock." >&2
      exit 1
    fi
    export_args "$@"
    export DUOHELM_SUITE_LOCK_KIND=bash
    if [[ -n "${DUOHELM_SUITE_LOCK:-}" ]]; then
      DUOHELM_SUITE_LOCK="$(cygpath -w "$DUOHELM_SUITE_LOCK")"
      export DUOHELM_SUITE_LOCK
    fi
    exec "$PS_EXE" -NoProfile -ExecutionPolicy Bypass -File "$(cygpath -w "$SELF_DIR/with-suite-lock.ps1")" \
      -- "$(cygpath -w "$BASH")" "$(cygpath -w "$SELF_DIR/with-suite-lock.sh")" --exec-from-env
    ;;
esac

if ! command -v flock >/dev/null 2>&1; then
  echo "with-suite-lock.sh needs flock (util-linux) to hold the lock." >&2
  exit 1
fi

if [[ -n "${DUOHELM_SUITE_LOCK:-}" ]]; then
  LOCK_FILE="$DUOHELM_SUITE_LOCK"
else
  COMMON_DIR="$(git rev-parse --path-format=absolute --git-common-dir 2>/dev/null ||
    git rev-parse --git-common-dir 2>/dev/null || pwd)"
  LOCK_FILE="${COMMON_DIR}/duohelm-suite.lock"
fi

MAX_WAIT="${DUOHELM_SUITE_LOCK_WAIT:-1800}"

# INT/TERM 必须真正退出，否则 Ctrl-C 无法中止等待
trap 'exit 130' INT
trap 'exit 143' TERM

if [[ ! -d "$(dirname "$LOCK_FILE")" ]]; then
  echo "Cannot open suite lock file $LOCK_FILE: its directory does not exist." >&2
  exit 1
fi
# fd 9 不设 close-on-exec：被包装的命令及其子进程都持有它，锁随最后一个持有者退出而释放
exec 9<>"$LOCK_FILE"

# 嵌套加锁（在已持有同一把锁的命令内部再包一层）会一直等到超时。脚本不检测嵌套，只在第一行等锁输出与超时信息里提示。
NESTED_HINT="Hint: if this command runs inside a command that already holds this same suite lock (nested locking), it will wait until the timeout. Remove the inner with-suite-lock.* wrapper and take the lock only once, at the outermost level."

START_TS="$(date +%s)"
LAST_NOTICE=-15
HINT_SHOWN=0
until flock -n 9; do
  ELAPSED=$(($(date +%s) - START_TS))
  if [[ "$ELAPSED" -ge "$MAX_WAIT" ]]; then
    echo "Timed out after ${MAX_WAIT}s waiting for suite lock: $LOCK_FILE" >&2
    echo "$NESTED_HINT" >&2
    if [[ -s "$LOCK_FILE" ]]; then
      echo "Current lock owner:" >&2
      cat "$LOCK_FILE" >&2
    fi
    exit 1
  fi
  if [[ $((ELAPSED - LAST_NOTICE)) -ge 15 ]]; then
    LAST_NOTICE="$ELAPSED"
    echo "Waiting for suite lock ($LOCK_FILE, ${ELAPSED}s elapsed)..." >&2
    if [[ "$HINT_SHOWN" -eq 0 ]]; then
      HINT_SHOWN=1
      echo "$NESTED_HINT" >&2
    fi
  fi
  sleep 0.5
done

KIND="${DUOHELM_SUITE_LOCK_KIND:-bash}"
# 锁文件在释放后保留，超时时还会打印到日志：只记可执行文件名，绝不记参数（可能含令牌或连接串）。
# 需要区分是哪套测试时，用不含敏感信息的 DUOHELM_SUITE_LOCK_LABEL。
EXE_NAME="$1"
if [[ "$KIND" == "powershell" ]]; then
  EXE_NAME="${DUOHELM_SUITE_LOCK_ARG_0:-}"
fi
EXE_NAME="${EXE_NAME##*[\\/]}"
# 持锁后覆盖诊断信息（flock 是建议锁，不妨碍写文件内容）
{
  echo "kind=${KIND}"
  echo "pid=$$"
  echo "host=$(hostname)"
  echo "started=$(date -u +%Y-%m-%dT%H:%M:%SZ)"
  echo "exe=${EXE_NAME}"
  if [[ -n "${DUOHELM_SUITE_LOCK_LABEL:-}" ]]; then
    echo "label=${DUOHELM_SUITE_LOCK_LABEL//[$'\r\n']/ }"
  fi
} >"$LOCK_FILE"

"$@"
