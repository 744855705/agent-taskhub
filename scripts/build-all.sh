#!/usr/bin/env bash
set -euo pipefail

usage() {
  cat <<'EOF'
用法: scripts/build-all.sh [--out-dir <目录>]

在 core/ 下设置 CGO_ENABLED=0，一次交叉编译四个单文件二进制到输出目录：
  taskhub-linux-amd64
  taskhub-windows-amd64.exe
  taskhub-darwin-arm64
  taskhub-darwin-amd64
同时生成 SHA256SUMS.txt。默认输出目录为仓库根 dist/。
GOPROXY / GOSUMDB 仅在未设置时使用国内友好默认值，环境变量优先。
EOF
}

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"
OUT_DIR="$REPO_ROOT/dist"

while [ "$#" -gt 0 ]; do
  case "$1" in
    --out-dir)
      if [ "$#" -lt 2 ]; then
        echo "错误：--out-dir 需要一个目录参数" >&2
        exit 2
      fi
      OUT_DIR="$2"
      shift 2
      ;;
    --out-dir=*)
      OUT_DIR="${1#*=}"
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

if [ -z "$OUT_DIR" ]; then
  echo "错误：--out-dir 不能为空" >&2
  exit 2
fi

CALLER_PWD="$(pwd)"
case "$OUT_DIR" in
  /*) ;;
  *) OUT_DIR="$CALLER_PWD/$OUT_DIR" ;;
esac

if ! command -v go >/dev/null 2>&1; then
  echo "错误：未找到 go 命令，请先安装 Go 并加入 PATH。" >&2
  exit 1
fi

export CGO_ENABLED=0
if [ -z "${GOPROXY:-}" ]; then
  GOPROXY="https://goproxy.cn,https://goproxy.io,direct"
  export GOPROXY
fi
if [ -z "${GOSUMDB:-}" ]; then
  GOSUMDB="sum.golang.google.cn"
  export GOSUMDB
fi

mkdir -p "$OUT_DIR"

VERSION_FILE="$REPO_ROOT/VERSION"
if [ ! -f "$VERSION_FILE" ]; then
  echo "错误：未找到版本文件 $VERSION_FILE" >&2
  exit 1
fi
BUILD_VERSION="$(tr -d '[:space:]' < "$VERSION_FILE")"
BUILD_COMMIT="$(git -C "$REPO_ROOT" rev-parse --short HEAD 2>/dev/null || true)"
if [ -z "$BUILD_COMMIT" ]; then
  BUILD_COMMIT="unknown"
fi
LDFLAGS="-X github.com/744855705/agent-taskhub/core/internal/daemon.Version=${BUILD_VERSION} -X github.com/744855705/agent-taskhub/core/internal/daemon.Commit=${BUILD_COMMIT}"

TARGETS=(
  "linux amd64 taskhub-linux-amd64"
  "windows amd64 taskhub-windows-amd64.exe"
  "darwin arm64 taskhub-darwin-arm64"
  "darwin amd64 taskhub-darwin-amd64"
)
HASH_FILES=(
  "taskhub-linux-amd64"
  "taskhub-windows-amd64.exe"
  "taskhub-darwin-arm64"
  "taskhub-darwin-amd64"
)

for target in "${TARGETS[@]}"; do
  read -r goos goarch filename <<< "$target"
  printf '==> 编译 %s/%s -> %s\n' "$goos" "$goarch" "$OUT_DIR/$filename"
  (cd "$REPO_ROOT/core" && GOOS="$goos" GOARCH="$goarch" CGO_ENABLED=0 go build -trimpath -ldflags "$LDFLAGS" -o "$OUT_DIR/$filename" ./cmd/taskhub)
done

for filename in "${HASH_FILES[@]}"; do
  if [ ! -s "$OUT_DIR/$filename" ]; then
    echo "错误：构建产物不存在或为空：$OUT_DIR/$filename" >&2
    exit 1
  fi
done

if command -v sha256sum >/dev/null 2>&1; then
  (cd "$OUT_DIR" && sha256sum "${HASH_FILES[@]}" > SHA256SUMS.txt)
elif command -v shasum >/dev/null 2>&1; then
  (cd "$OUT_DIR" && shasum -a 256 "${HASH_FILES[@]}" > SHA256SUMS.txt)
else
  echo "错误：找不到 sha256sum 或 shasum，无法生成 SHA256SUMS.txt" >&2
  exit 1
fi

echo "构建完成：$OUT_DIR"
echo "校验清单：$OUT_DIR/SHA256SUMS.txt"
