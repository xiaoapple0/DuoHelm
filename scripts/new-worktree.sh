#!/usr/bin/env bash
# 为单次 Agent 会话创建隔离的 git worktree，避免多会话共用同一工作目录互相污染。
# 用法：
#   ./scripts/new-worktree.sh <task-slug> [base-ref]
#   ./scripts/new-worktree.sh --detach <task-slug> [base-ref]
set -euo pipefail

DETACH=0
if [[ "${1:-}" == "--detach" ]]; then
  DETACH=1
  shift
fi

NAME="${1:-}"
BASE_REF="${2:-origin/main}"

if [[ -z "$NAME" ]]; then
  echo "Usage: $0 [--detach] <task-slug> [base-ref]" >&2
  exit 2
fi

if [[ ! "$NAME" =~ ^[A-Za-z0-9._-]+$ ]]; then
  echo "Invalid task slug '$NAME': use only letters, digits, '.', '_' or '-'." >&2
  exit 2
fi

REPO_ROOT="$(git rev-parse --show-toplevel)"
REPO_NAME="$(basename "$REPO_ROOT")"
PARENT_DIR="$(dirname "$REPO_ROOT")"
TARGET_DIR="${PARENT_DIR}/${REPO_NAME}-${NAME}"

if [[ -e "$TARGET_DIR" ]]; then
  echo "Target worktree path already exists: $TARGET_DIR" >&2
  exit 1
fi

# 基于远端引用时先刷新，否则 origin/main 可能是很久以前 fetch 的陈旧树。
if [[ "$BASE_REF" == origin/* ]]; then
  git fetch origin "${BASE_REF#origin/}"
fi

if [[ "$DETACH" -eq 1 ]]; then
  git worktree add --detach "$TARGET_DIR" "$BASE_REF"
else
  git worktree add -b "$NAME" "$TARGET_DIR" "$BASE_REF"
fi

echo ""
echo "Created isolated worktree: $TARGET_DIR"
echo "Reminder: after committing, run 'git -C \"$TARGET_DIR\" show --stat HEAD' to verify only your files changed."
