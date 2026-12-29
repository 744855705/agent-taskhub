#!/usr/bin/env bash
# 版本单一真值源 VERSION 的三段式递增脚本。
set -euo pipefail

usage() {
  cat <<'EOF'
用法: scripts/bump-version.sh [--patch|--minor] [--dry-run]

读取仓库根目录 VERSION（必须为 MAJOR.MINOR.PATCH 三段式）并递增：
  --patch   第三位 +1（默认）
  --minor   第二位 +1，第三位置 0
  --dry-run 仅打印新版本号，不修改 VERSION
EOF
}

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"
VERSION_FILE="$REPO_ROOT/VERSION"

BUMP="patch"
DRY_RUN=0

while [ "$#" -gt 0 ]; do
  case "$1" in
    --patch)
      BUMP="patch"
      shift
      ;;
    --minor)
      BUMP="minor"
      shift
      ;;
    --dry-run)
      DRY_RUN=1
      shift
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      echo "错误：未知参数 $1" >&2
      usage >&2
      exit 2
      ;;
  esac
done

if [ ! -f "$VERSION_FILE" ]; then
  echo "错误：未找到版本文件 $VERSION_FILE" >&2
  exit 1
fi

CURRENT="$(tr -d '[:space:]' < "$VERSION_FILE")"
if ! [[ "$CURRENT" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
  echo "错误：VERSION 内容非法：$CURRENT（必须为 MAJOR.MINOR.PATCH）" >&2
  exit 1
fi

IFS='.' read -r MAJOR MINOR PATCH <<< "$CURRENT"
if [ "$BUMP" = "minor" ]; then
  MINOR=$((10#$MINOR + 1))
  PATCH=0
else
  PATCH=$((10#$PATCH + 1))
fi
NEW_VERSION="$MAJOR.$MINOR.$PATCH"

if [ "$DRY_RUN" -eq 1 ]; then
  printf '%s\n' "$NEW_VERSION"
  exit 0
fi

TMP_FILE="$(mktemp "${VERSION_FILE}.XXXXXX")"
trap 'rm -f "$TMP_FILE"' EXIT
printf '%s\n' "$NEW_VERSION" > "$TMP_FILE"
mv -f "$TMP_FILE" "$VERSION_FILE"
trap - EXIT
printf '%s\n' "$NEW_VERSION"
