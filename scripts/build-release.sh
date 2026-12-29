#!/usr/bin/env bash
set -euo pipefail

usage() {
  cat <<'EOF'
用法: scripts/build-release.sh [--targets <csv>] [--out-dir <目录>] [--version <版本>]

按端（taskhub-server）与按宿主（antigravity / dsh / codex / claude-code）构建独立发布压缩包：
  taskhub-server-<ver>-<os>-<arch>.(tar.gz|zip)
  taskhub-plugin-antigravity-<ver>-<os>-<arch>.(tar.gz|zip)
  taskhub-plugin-dsh-<ver>-<os>-<arch>.(tar.gz|zip)
  taskhub-plugin-codex-<ver>-<os>-<arch>.(tar.gz|zip)
  taskhub-plugin-claude-code-<ver>-<os>-<arch>.(tar.gz|zip)

每个压缩包内含对应二进制、manifest.json、INSTALL_FOR_AGENT.md 与宿主插件文件；
Linux / macOS 目标产出 .tar.gz，Windows 目标产出 .zip，并统一生成 SHA256SUMS.txt。
--targets 默认 linux/amd64,windows/amd64,darwin/arm64,darwin/amd64，可指定单平台加速验证，
例如 --targets linux/amd64。--out-dir 默认仓库根 dist/。
EOF
}

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"
OUT_DIR="$REPO_ROOT/dist"
TARGETS="linux/amd64,windows/amd64,darwin/arm64,darwin/amd64"
VERSION_OVERRIDE=""

while [ "$#" -gt 0 ]; do
  case "$1" in
    --targets)
      if [ "$#" -lt 2 ]; then
        echo "错误：--targets 需要一个逗号分隔的 os/arch 列表" >&2
        exit 2
      fi
      TARGETS="$2"
      shift 2
      ;;
    --targets=*)
      TARGETS="${1#*=}"
      shift
      ;;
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
    --version)
      if [ "$#" -lt 2 ]; then
        echo "错误：--version 需要一个版本号" >&2
        exit 2
      fi
      VERSION_OVERRIDE="$2"
      shift 2
      ;;
    --version=*)
      VERSION_OVERRIDE="${1#*=}"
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
if [ ! -d "$REPO_ROOT/core" ]; then
  echo "错误：未找到 core 目录：$REPO_ROOT/core" >&2
  exit 1
fi

if [ -n "$VERSION_OVERRIDE" ]; then
  VERSION="$VERSION_OVERRIDE"
else
  if [ ! -f "$REPO_ROOT/VERSION" ]; then
    echo "错误：未找到版本文件 $REPO_ROOT/VERSION" >&2
    exit 1
  fi
  VERSION="$(tr -d '[:space:]' < "$REPO_ROOT/VERSION")"
fi
if [ -z "$VERSION" ]; then
  echo "错误：版本号为空。" >&2
  exit 1
fi

BUILD_COMMIT="$(git -C "$REPO_ROOT" rev-parse --short HEAD 2>/dev/null || true)"
if [ -z "$BUILD_COMMIT" ]; then
  BUILD_COMMIT="unknown"
fi

export CGO_ENABLED=0
if [ -z "${GOPROXY:-}" ]; then
  export GOPROXY="https://goproxy.cn,https://goproxy.io,direct"
fi
if [ -z "${GOSUMDB:-}" ]; then
  export GOSUMDB="sum.golang.google.cn"
fi
LDFLAGS="-X github.com/744855705/agent-taskhub/core/internal/daemon.Version=${VERSION} -X github.com/744855705/agent-taskhub/core/internal/daemon.Commit=${BUILD_COMMIT}"

for required in plugins/antigravity plugins/dsh-taskhub-bridge dsh-kit/skills/taskhub plugins/codex-taskhub-bridge executor-kit/skills/taskhub architect-kit/core; do
  if [ ! -d "$REPO_ROOT/$required" ]; then
    echo "错误：缺少打包源目录 $REPO_ROOT/$required" >&2
    exit 1
  fi
done

TMP_BASE="${TMPDIR:-/tmp}"
if [ -z "$TMP_BASE" ]; then TMP_BASE="/tmp"; fi
BUILD_ROOT="$(mktemp -d "$TMP_BASE/taskhub-release-XXXXXX")"
cleanup() { rm -rf "$BUILD_ROOT"; }
trap cleanup EXIT

# INSTALL_FOR_AGENT.md 优先使用仓库基准稿，仓库未追踪时回退到内建同步模板。
if [ -f "$REPO_ROOT/docs/AGENT_INSTALL_GUIDE.md" ]; then
  INSTALL_SRC="$REPO_ROOT/docs/AGENT_INSTALL_GUIDE.md"
else
  INSTALL_SRC="$BUILD_ROOT/INSTALL_FOR_AGENT.md.embedded"
  cat > "$INSTALL_SRC" <<'MD'
# TaskHub / TaskHub-Agent 自动化安装说明（Agent 专用）

本压缩包由 `scripts/build-release.sh` 生成。请先读取同目录 `manifest.json` 判断包类型与宿主，再按对应流程安装。

## 1. 识别包类型

- `manifest.json` 中 `package_type` 为 `server`：TaskHub 中心服务端包，根目录含 `taskhub`（Windows 为 `taskhub.exe`），仅在 TaskHub 主机安装。
- `manifest.json` 中 `package_type` 为 `plugin`：宿主插件包，根目录含 `taskhub-agent`（Windows 为 `taskhub-agent.exe`），按 `host` 字段安装到对应宿主机。

## 2. 安装 TaskHub 中心服务端

```text
./taskhub install
taskhub auth init
taskhub up
taskhub status
taskhub version
```

- 首次安装执行 `taskhub auth init` 初始化/重置 Admin Key；已有 Admin Key 时未经用户确认不要重置。
- 默认仅监听 `127.0.0.1:7420`；局域网访问需由用户显式配置 `--listen 0.0.0.0:7420`。

## 3. 安装宿主插件与 taskhub-agent

```text
./taskhub-agent install --plugin . --role <architect|executor>
```

- 先核对 `manifest.json` 中的 `host` 与 `default_role`；用户未指定角色且无默认角色时先向用户确认。
- 安装过程自动检测本机 `taskhub-agent` 版本并无损升级，保留已有 `hubs.json` 与 `0600` 凭证文件。
- 禁止修改用户仓库的 `.git/config`、`origin`、hooks 或全局 `insteadOf`。

## 4. 绑定中心服务端并完成授权

```text
taskhub-agent hub add <url>
taskhub-agent hub pair <alias> --agent <agent-id> --code <pairing-code>
taskhub-agent hub wait-auth <alias> --agent <agent-id>
taskhub-agent hub test <alias> --agent <agent-id>
```

- 管理员可在 TaskHub Web 控制台「节点与授权」页使用 Admin Key 登录，对节点一键授权、生成一次性 Pairing Code、轮换或吊销令牌。
- Pairing Code 短时效且仅展示一次，禁止写入日志。

## 5. 安装后校验

- 回报实际安装路径、`taskhub version` / `taskhub-agent --version` 输出与节点授权状态。
- 无法确认参数或遇到安装失败时停止并如实报告，禁止猜测关键参数或破坏已有配置。
MD
fi

write_manifest() {
  local path="$1" pkgtype="$2" pkgname="$3" host="$4" role="$5" binary="$6" files_json="$7" mcp_json="$8"
  shift 8
  {
    printf '{\n'
    printf '  "package_type": "%s",\n' "$pkgtype"
    printf '  "package_name": "%s",\n' "$pkgname"
    if [ -n "$host" ]; then
      printf '  "host": "%s",\n' "$host"
      printf '  "default_role": "%s",\n' "$role"
    fi
    printf '  "version": "%s",\n' "$VERSION"
    printf '  "os": "%s",\n' "$os"
    printf '  "arch": "%s",\n' "$arch"
    printf '  "binary": "%s",\n' "$binary"
    printf '  "build_commit": "%s",\n' "$BUILD_COMMIT"
    printf '  "created_at": "%s",\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ)"
    if [ -n "$files_json" ]; then
      printf '  "files": %s,\n' "$files_json"
    fi
    if [ -n "$mcp_json" ]; then
      printf '  "mcp_config": %s,\n' "$mcp_json"
    fi
    printf '  "contents": ['
    local first=1 item
    for item in "$@"; do
      if [ "$first" -eq 1 ]; then first=0; else printf ', '; fi
      printf '"%s"' "$item"
    done
    printf ']\n}\n'
  } > "$path"
}

create_zip() {
  local stage="$1" out="$2"
  if command -v zip >/dev/null 2>&1; then
    (cd "$stage" && zip -qr "$out" .)
    return
  fi
  if command -v python3 >/dev/null 2>&1; then
    python3 - "$stage" "$out" <<'PY'
import os
import sys
import zipfile

root, out = sys.argv[1], sys.argv[2]
with zipfile.ZipFile(out, "w", zipfile.ZIP_DEFLATED) as archive:
    for base, dirs, files in os.walk(root):
        dirs.sort()
        for name in sorted(files):
            full = os.path.join(base, name)
            arc = os.path.relpath(full, root).replace(os.sep, "/")
            archive.write(full, arc)
PY
    return
  fi
  echo "错误：目标包含 Windows zip 包，但缺少 zip 与 python3 命令。" >&2
  exit 1
}

PRODUCED=()

make_archive() {
  local stage="$1" name="$2"
  local out="$OUT_DIR/$name.$ext"
  rm -f "$out"
  if [ "$ext" = "tar.gz" ]; then
    tar -czf "$out" -C "$stage" .
  else
    create_zip "$stage" "$out"
  fi
  if [ ! -s "$out" ]; then
    echo "错误：压缩包生成失败或为空：$out" >&2
    exit 1
  fi
  PRODUCED+=("$name.$ext")
}

stage_plugin() {
  local host="$1" role="$2" files_json="$3" mcp_json="$4"
  shift 4
  local pkg="taskhub-plugin-$host-$VERSION-$os-$arch"
  local s="$BUILD_ROOT/stage/${os}-${arch}/$pkg"
  rm -rf "$s"
  mkdir -p "$s"
  cp "$build_dir/$agentname" "$s/$agentname"
  chmod 755 "$s/$agentname"
  cp "$INSTALL_SRC" "$s/INSTALL_FOR_AGENT.md"
  local item
  for item in "$@"; do
    if [ ! -e "$REPO_ROOT/$item" ]; then
      echo "错误：缺少打包源路径 $REPO_ROOT/$item" >&2
      exit 1
    fi
    mkdir -p "$s/$(dirname "$item")"
    cp -R "$REPO_ROOT/$item" "$s/$item"
  done
  local contents=()
  for item in "$@"; do contents+=("$item/"); done
  contents+=("manifest.json" "INSTALL_FOR_AGENT.md")
  write_manifest "$s/manifest.json" "plugin" "taskhub-plugin-$host" "$host" "$role" "$agentname" "$files_json" "$mcp_json" "${contents[@]}"
  make_archive "$s" "$pkg"
}

mkdir -p "$OUT_DIR"
IFS=',' read -r -a TARGET_LIST <<< "$TARGETS"
if [ "${#TARGET_LIST[@]}" -eq 0 ]; then
  echo "错误：--targets 至少需要一个 os/arch。" >&2
  exit 2
fi

for raw_target in "${TARGET_LIST[@]}"; do
  target="$(printf '%s' "$raw_target" | tr -d '[:space:]')"
  if [ -z "$target" ]; then
    continue
  fi
  case "$target" in
    */*) ;;
    *)
      echo "错误：非法目标 \"$target\"，应为 <os>/<arch>，例如 linux/amd64。" >&2
      exit 2
      ;;
  esac
  os="${target%%/*}"
  arch="${target#*/}"
  if [ -z "$os" ] || [ -z "$arch" ] || [ "${arch#*/}" != "$arch" ]; then
    echo "错误：非法目标 \"$target\"，应为 <os>/<arch>，例如 linux/amd64。" >&2
    exit 2
  fi
  case "$os" in
    windows)
      ext="zip"
      binname="taskhub.exe"
      agentname="taskhub-agent.exe"
      ;;
    *)
      ext="tar.gz"
      binname="taskhub"
      agentname="taskhub-agent"
      ;;
  esac

  build_dir="$BUILD_ROOT/build/${os}-${arch}"
  mkdir -p "$build_dir"
  printf '==> 编译 %s/%s：taskhub 与 taskhub-agent\n' "$os" "$arch"
  (cd "$REPO_ROOT/core" && GOOS="$os" GOARCH="$arch" CGO_ENABLED=0 go build -trimpath -ldflags "$LDFLAGS" -o "$build_dir/$binname" ./cmd/taskhub)
  (cd "$REPO_ROOT/core" && GOOS="$os" GOARCH="$arch" CGO_ENABLED=0 go build -trimpath -o "$build_dir/$agentname" ./cmd/taskhub-agent)
  if [ ! -s "$build_dir/$binname" ] || [ ! -s "$build_dir/$agentname" ]; then
    echo "错误：编译产物为空（$os/$arch）。" >&2
    exit 1
  fi

  # 1) 中心服务端包
  pkg="taskhub-server-$VERSION-$os-$arch"
  stage="$BUILD_ROOT/stage/${os}-${arch}/$pkg"
  rm -rf "$stage"
  mkdir -p "$stage"
  cp "$build_dir/$binname" "$stage/$binname"
  chmod 755 "$stage/$binname"
  cp "$INSTALL_SRC" "$stage/INSTALL_FOR_AGENT.md"
  write_manifest "$stage/manifest.json" "server" "taskhub-server" "" "" "$binname" "" "" "$binname" "manifest.json" "INSTALL_FOR_AGENT.md"
  make_archive "$stage" "$pkg"

  # 2) 按宿主独立插件包（含 files 真实宿主目标路径与 mcp_config）
  stage_plugin "antigravity" "architect" \
    '[{"source":"plugins/antigravity","target":"~/.gemini/config/plugins/plan-and-verify"}]' \
    '{"config_path":"~/.gemini/settings.json","format":"json","server_name":"taskhub","entry":{"command":"taskhub-agent"}}' \
    "plugins/antigravity"
  stage_plugin "dsh" "executor" \
    '[{"source":"dsh-kit/skills/taskhub","target":"~/.dsh/skills/taskhub"},{"source":"plugins/dsh-taskhub-bridge","target":"dsh-taskhub-bridge"}]' \
    '{"config_path":"~/.dsh/taskhub/mcp.json","format":"json","server_name":"taskhub","entry":{"command":"taskhub-agent"}}' \
    "plugins/dsh-taskhub-bridge" "dsh-kit/skills/taskhub"
  stage_plugin "codex" "executor" \
    '[{"source":"executor-kit/skills/taskhub","target":"~/.codex/skills/taskhub-executor"},{"source":"plugins/codex-taskhub-bridge","target":"codex-taskhub-bridge"},{"source":"packages/taskhub-executor-sdk","target":"~/.codex/packages/taskhub-executor-sdk"}]' \
    '{"config_path":"~/.codex/config.toml","format":"toml","server_name":"taskhub","entry":{"command":"taskhub-agent"}}' \
    "plugins/codex-taskhub-bridge" "executor-kit/skills/taskhub" "packages/taskhub-executor-sdk"
  stage_plugin "claude-code" "architect" \
    '[{"source":"architect-kit/core","target":"~/.claude/skills/taskhub"}]' \
    '{"config_path":"~/.claude.json","format":"json","server_name":"taskhub","entry":{"command":"taskhub-agent"}}' \
    "architect-kit/core"
done

if [ "${#PRODUCED[@]}" -eq 0 ]; then
  echo "错误：没有生成任何发布压缩包。" >&2
  exit 1
fi

CHECKSUM_TMP="$BUILD_ROOT/SHA256SUMS.txt"
if command -v sha256sum >/dev/null 2>&1; then
  (cd "$OUT_DIR" && sha256sum "${PRODUCED[@]}") > "$CHECKSUM_TMP"
elif command -v shasum >/dev/null 2>&1; then
  (cd "$OUT_DIR" && shasum -a 256 "${PRODUCED[@]}") > "$CHECKSUM_TMP"
else
  echo "错误：找不到 sha256sum 或 shasum，无法生成 SHA256SUMS.txt。" >&2
  exit 1
fi
mv "$CHECKSUM_TMP" "$OUT_DIR/SHA256SUMS.txt"

echo "构建完成：$OUT_DIR"
for name in "${PRODUCED[@]}"; do
  echo "  - $name"
done
echo "校验清单：$OUT_DIR/SHA256SUMS.txt"
