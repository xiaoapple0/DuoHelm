#!/usr/bin/env bash
# 仓库级全量测试互斥锁（suite.lock）：同一仓库的所有 worktree 共享一把锁，
# 确保同一时刻只运行一套全量测试。
# 用法：
#   ./scripts/with-suite-lock.sh -- <command...>
# 可选环境变量：
#   DUOHELM_SUITE_LOCK        自定义锁文件路径（默认 <git-common-dir>/duohelm-suite.lock）
#   DUOHELM_SUITE_LOCK_WAIT   等待秒数上限（默认 1800）
#   DUOHELM_SUITE_LOCK_LABEL  写入诊断信息的任务标签（可选，不要放敏感信息）
#   DUOHELM_SUITE_LOCK_HELD   内部变量：当前进程树已持有的锁令牌（逗号分隔）。由本脚本与 with-suite-lock.ps1
#                             设置并经环境继承给被包装命令的子孙进程，请勿手动设置或清除。
# 退出码：被包装命令的退出码；用法错误 2；等锁超时、无法打开锁文件或无法生成锁令牌 1；Ctrl-C 130；TERM 143。
#
# 锁由操作系统持有，而不是由文件是否存在、或 owner 记录里的 PID 判断：
# - Linux 等：对锁文件的 fd 9 加 flock。被包装的命令及其子进程继承 fd 9，所以只杀掉本脚本、
#   测试仍在运行时锁仍被持有；持有它的进程全部退出（包括崩溃）后，系统自动释放锁。需要 util-linux 的 flock。
# - Windows（Git Bash）：转交 with-suite-lock.ps1 以可继承的独占句柄加锁，与 PowerShell 入口互斥；
#   锁内再回到 bash 执行原命令，保留 bash 语义。
# 锁文件内容只是诊断信息（最后一个持有者的 kind/pid/host/started/exe 与可选 label；不记命令参数），
# 不参与是否持有的判断，是否持有只看系统锁；锁文件在运行结束后保留，无需也不应手动删除。
# 其中 token=<32 位小写十六进制随机令牌> 是例外地参与“嵌套可重入”判定：拿到锁的进程把令牌写入锁文件，
# 并追加到 DUOHELM_SUITE_LOCK_HELD。被包装命令的子孙进程里再次调用本脚本时，若锁被占用，则当
# HELD 的某一项与锁文件里的 token 精确相等（两者都必须是 32 位小写十六进制，否则一律视为不匹配）才判定为
# 嵌套，直接执行命令并透传退出码，不再等待；令牌对不上（别的会话持锁、伪造、过期）仍按原逻辑排队。
# 嵌套判定期间不碰继承来的 fd 9（那正是被包装命令保住锁的手段），只用独立的 fd 8 探测锁是否空闲。
# 令牌只用于这个判定，超时时打印持有者信息会过滤掉 token= 行。
set -euo pipefail

SELF="${BASH_SOURCE[0]}"
SELF_DIR="$(cd "$(dirname "$SELF")" && pwd)"

# 另一种 shell 的入口拿到锁之后，经由环境变量把原始参数交回给本脚本执行（避免命令行转义问题）。
# 只清理 ARGC / ARG_* / KIND；DUOHELM_SUITE_LOCK_HELD 必须原样保留给被包装命令的子孙进程。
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

# 令牌格式：32 位小写十六进制。用 case 而不是 [a-f] 区间：区间在部分 locale 下会匹配大写字母。
is_lock_token() {
  case "$1" in
    "" | *[!0123456789abcdef]*) return 1 ;;
  esac
  [[ "${#1}" -eq 32 ]]
}

# 去掉首尾空白（含 \r），结果放进 TRIMMED（避免为此再起子 shell）
trim_ws() {
  TRIMMED="$1"
  TRIMMED="${TRIMMED#"${TRIMMED%%[![:space:]]*}"}"
  TRIMMED="${TRIMMED%"${TRIMMED##*[![:space:]]}"}"
}

# 候选值去掉 -、转小写（macOS 的 uuidgen 输出大写），格式合法才接受
accept_token() {
  local raw="${1//-/}"
  raw="$(printf '%s' "$raw" | tr 'A-F' 'a-f' || true)"
  if is_lock_token "$raw"; then
    LOCK_TOKEN="$raw"
    return 0
  fi
  return 1
}

# 令牌是绕过互斥的凭证，必须不可预测：依次尝试内核 uuid → uuidgen → /dev/urandom，
# 全部失败就返回 1，绝不退化为 $$ / $RANDOM / 时间戳。不用 Bash 4 才有的写法（macOS 自带 Bash 3.2）。
generate_lock_token() {
  local raw=""
  LOCK_TOKEN=""
  if [[ -r /proc/sys/kernel/random/uuid ]]; then
    IFS= read -r raw 2>/dev/null </proc/sys/kernel/random/uuid || raw=""
    if accept_token "$raw"; then return 0; fi
  fi
  if command -v uuidgen >/dev/null 2>&1; then
    raw="$(uuidgen 2>/dev/null || true)"
    if accept_token "$raw"; then return 0; fi
  fi
  if command -v od >/dev/null 2>&1 && [[ -r /dev/urandom ]]; then
    raw="$(od -An -tx1 -N16 /dev/urandom 2>/dev/null | tr -d ' \n' || true)"
    if accept_token "$raw"; then return 0; fi
  fi
  return 1
}

# 嵌套判定：锁文件里恰好一行 token=（合法），且精确等于 DUOHELM_SUITE_LOCK_HELD 逗号分隔列表中的某一（合法）项。
# 缺失、重复、格式不合法、HELD 为空一律视为不匹配。纯 bash 逐行解析，不用裸 grep（set -e 下无匹配会直接退出）；
# 比较时右侧加双引号，防止 HELD=* 被当成通配符。
held_by_ancestor() {
  local line tok="" count=0 rest item
  [[ -n "${DUOHELM_SUITE_LOCK_HELD:-}" ]] || return 1
  while IFS= read -r line || [[ -n "$line" ]]; do
    line="${line%$'\r'}"
    if [[ "$line" == token=* ]]; then
      count=$((count + 1))
      tok="${line#token=}"
    fi
  done 2>/dev/null <"$LOCK_FILE" || true
  [[ "$count" -eq 1 ]] || return 1
  trim_ws "$tok"
  tok="$TRIMMED"
  is_lock_token "$tok" || return 1
  rest="$DUOHELM_SUITE_LOCK_HELD"
  while :; do
    item="${rest%%,*}"
    trim_ws "$item"
    item="$TRIMMED"
    if is_lock_token "$item" && [[ "$item" == "$tok" ]]; then
      return 0
    fi
    [[ "$rest" == *,* ]] || break
    rest="${rest#*,}"
  done
  return 1
}

# 超时时打印持有者信息；令牌是绕过互斥的凭证，过滤掉 token= 行
print_lock_owner() {
  local line shown=""
  while IFS= read -r line || [[ -n "$line" ]]; do
    line="${line%$'\r'}"
    trim_ws "$line"
    case "$TRIMMED" in
      token=*) continue ;;
    esac
    shown+="$line"$'\n'
  done 2>/dev/null <"$LOCK_FILE" || true
  if [[ -n "$shown" ]]; then
    echo "Current lock owner:" >&2
    printf '%s' "$shown" >&2
  fi
}

if [[ ! -d "$(dirname "$LOCK_FILE")" ]]; then
  echo "Cannot open suite lock file $LOCK_FILE: its directory does not exist." >&2
  exit 1
fi

# 令牌在进入加锁流程之前生成：失败时单独报错（与等锁超时区分），此时尚未碰过锁文件
if ! generate_lock_token; then
  echo "Cannot generate suite lock token" >&2
  exit 1
fi

# 嵌套探测：不碰继承来的 fd 9（被包装命令靠它保住外层的锁，先 exec 9<> 会把它替换掉）。
# 在子 shell 里用独立的 fd 8（macOS 自带 Bash 3.2 不支持 exec {fd}<>）做 flock -n：
#   0 = 锁空闲（令牌已过期或持有者已退出；子 shell 退出即释放探针锁，再走下面原来的加锁流程）
#   3 = 锁被占用（再比对令牌）
#   1 = 打开锁文件失败（既不当作“锁空闲”，也不当作“被占用”）
if [[ -n "${DUOHELM_SUITE_LOCK_HELD:-}" ]]; then
  PROBE_RC=0
  (
    if ! { exec 8<>"$LOCK_FILE"; } 2>/dev/null; then exit 1; fi
    if flock -n 8; then exit 0; fi
    exit 3
  ) || PROBE_RC=$?
  case "$PROBE_RC" in
    0) ;;
    3)
      if held_by_ancestor; then
        NESTED_RC=0
        "$@" || NESTED_RC=$?
        exit "$NESTED_RC"
      fi
      ;;
    *)
      echo "Cannot open suite lock file $LOCK_FILE: cannot open it for reading and writing." >&2
      exit 1
      ;;
  esac
fi

# fd 9 不设 close-on-exec：被包装的命令及其子进程都持有它，锁随最后一个持有者退出而释放
if ! { exec 9<>"$LOCK_FILE"; } 2>/dev/null; then
  echo "Cannot open suite lock file $LOCK_FILE: cannot open it for reading and writing." >&2
  exit 1
fi

START_TS="$(date +%s)"
LAST_NOTICE=-15
until flock -n 9; do
  ELAPSED=$(($(date +%s) - START_TS))
  if [[ "$ELAPSED" -ge "$MAX_WAIT" ]]; then
    echo "Timed out after ${MAX_WAIT}s waiting for suite lock: $LOCK_FILE" >&2
    print_lock_owner
    echo "If this is a nested call from a process that already holds the lock, make sure DUOHELM_SUITE_LOCK_HELD has not been cleared." >&2
    exit 1
  fi
  if [[ $((ELAPSED - LAST_NOTICE)) -ge 15 ]]; then
    LAST_NOTICE="$ELAPSED"
    echo "Waiting for suite lock ($LOCK_FILE, ${ELAPSED}s elapsed)..." >&2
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
# 换行会让可执行文件名伪造出额外的行（如 token=）
EXE_NAME="${EXE_NAME//[$'\r\n']/ }"
HOST_NAME="$(hostname 2>/dev/null || true)"
STARTED="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
# 先拼好全部内容，再截断并一次性写入（flock 是建议锁，不妨碍写文件内容）
OWNER_TEXT="kind=${KIND}
pid=$$
host=${HOST_NAME}
started=${STARTED}
exe=${EXE_NAME}
token=${LOCK_TOKEN}"
if [[ -n "${DUOHELM_SUITE_LOCK_LABEL:-}" ]]; then
  OWNER_TEXT+=$'\n'"label=${DUOHELM_SUITE_LOCK_LABEL//[$'\r\n']/ }"
fi
printf '%s\n' "$OWNER_TEXT" >"$LOCK_FILE"

# 令牌已落盘之后再放进环境：被包装命令的子孙进程据此识别自己处在已持锁的进程树里。
# 逗号分隔的列表，每拿到一把锁追加一项，使 锁 A → 锁 B → 锁 A 的交错嵌套也能判定。
# 锁文件不清空、不删除：外层包装脚本先退出而子进程仍持锁时，嵌套重入还要读其中的令牌。
export DUOHELM_SUITE_LOCK_HELD="${DUOHELM_SUITE_LOCK_HELD:+$DUOHELM_SUITE_LOCK_HELD,}${LOCK_TOKEN}"

"$@"
