#!/usr/bin/env bash
set -euo pipefail

usage() {
  cat <<'EOF'
用法: scripts/install.sh [--dry-run]

编译当前平台的 taskhub 并安装到 ~/.local/bin/taskhub，同时将
~/.gemini/config/plugins/plan-and-verify 指向本仓库 plugins/antigravity，
并将 ~/.dsh/skills/taskhub 指向本仓库 dsh-kit/skills/taskhub。
--dry-run 仅打印计划，不编译、不创建或修改任何文件。
EOF
}

DRY_RUN=0
while [ "$#" -gt 0 ]; do
  case "$1" in
    --dry-run|-n)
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

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"

if [ -z "${HOME:-}" ]; then
  echo "错误：HOME 未设置，无法确定安装目录。" >&2
  exit 1
fi

BIN_DIR="$HOME/.local/bin"
BIN_PATH="$BIN_DIR/taskhub"
PLUGIN_LINK="$HOME/.gemini/config/plugins/plan-and-verify"
PLUGIN_SRC="$REPO_ROOT/plugins/antigravity"
DSH_SKILL_LINK="$HOME/.dsh/skills/taskhub"
DSH_SKILL_SRC="$REPO_ROOT/dsh-kit/skills/taskhub"

print_next_steps() {
  echo
  echo "下一步："
  echo "  1) 安装并启用桥接插件（按当前宿主 profile 选择，可同时安装）："
  echo "     # Web profile："
  echo "     dsh plugin --profile web add \"$REPO_ROOT/plugins/dsh-taskhub-bridge\""
  echo "     # Desktop profile（须先启动 Desktop 一次初始化、用菜单安装内置 dsh 命令、并完全退出 Desktop 后再执行）："
  echo "     dsh plugin --profile desktop add \"$REPO_ROOT/plugins/dsh-taskhub-bridge\""
  echo "     注意：dsh plugin add 仅写入 dependencies；还需在对应 ~/.dsh/profiles/<profile>/package.json"
  echo "     的 dsh.profile.bundles 数组中加入 \"dsh-taskhub-bridge\"（或在 DSH 插件管理页启用）才会挂载生效。"
  echo "  2) 若 $BIN_DIR 尚未加入 PATH，请先加入；然后启动本地 Web 看板："
  echo "     taskhub ui"
  echo "     # 或直接执行 \"$BIN_PATH\" ui"
  echo "  3) 打开 http://127.0.0.1:7420 ，在推送/绑定页配置单向企业微信机器人并发送测试消息。"
}

if [ "$DRY_RUN" -eq 1 ]; then
  echo "[dry-run] 不会创建或修改任何文件"
  echo "[dry-run] 将编译当前平台 taskhub 并安装到 $BIN_PATH"
  echo "[dry-run] 将创建/替换插件软链 $PLUGIN_LINK -> $PLUGIN_SRC"
  echo "[dry-run] 将创建/替换执行端 Skill 软链 $DSH_SKILL_LINK -> $DSH_SKILL_SRC"
  print_next_steps
  exit 0
fi

if ! command -v go >/dev/null 2>&1; then
  echo "错误：未找到 go 命令，请先安装 Go 并加入 PATH。" >&2
  exit 1
fi
if [ ! -d "$PLUGIN_SRC" ]; then
  echo "错误：未找到插件目录 $PLUGIN_SRC" >&2
  exit 1
fi
if [ ! -d "$DSH_SKILL_SRC" ]; then
  echo "错误：未找到执行端 Skill 目录 $DSH_SKILL_SRC" >&2
  exit 1
fi
if [ -d "$BIN_PATH" ] || [ -L "$BIN_PATH" ]; then
  echo "错误：$BIN_PATH 已存在且是目录或软链，请先手工移走后再安装。" >&2
  exit 1
fi
if [ -e "$PLUGIN_LINK" ] || [ -L "$PLUGIN_LINK" ]; then
  if [ -L "$PLUGIN_LINK" ]; then
    echo "==> 将替换已有插件软链：$PLUGIN_LINK -> $(readlink "$PLUGIN_LINK" || true)"
  else
    echo "错误：$PLUGIN_LINK 已存在且不是软链；为保护现有内容已中止。请先手工移走或备份该路径后重试。" >&2
    exit 1
  fi
fi
if [ -e "$DSH_SKILL_LINK" ] || [ -L "$DSH_SKILL_LINK" ]; then
  if [ -L "$DSH_SKILL_LINK" ]; then
    echo "==> 将替换已有执行端 Skill 软链：$DSH_SKILL_LINK -> $(readlink "$DSH_SKILL_LINK" || true)"
  else
    echo "错误：$DSH_SKILL_LINK 已存在且不是软链；为保护现有内容已中止。请先手工移走或备份该路径后重试。" >&2
    exit 1
  fi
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

mkdir -p "$BIN_DIR"
TMP_BIN=""
cleanup() {
  if [ -n "$TMP_BIN" ] && [ -e "$TMP_BIN" ]; then
    rm -f "$TMP_BIN"
  fi
}
trap cleanup EXIT
TMP_BIN="$(mktemp "$BIN_DIR/.taskhub.XXXXXX")"
echo "==> 编译当前平台 taskhub..."
(cd "$REPO_ROOT/core" && CGO_ENABLED=0 go build -trimpath -o "$TMP_BIN" ./cmd/taskhub)
chmod 0755 "$TMP_BIN"
mv -f "$TMP_BIN" "$BIN_PATH"
TMP_BIN=""
echo "==> 已安装 $BIN_PATH"

mkdir -p "$(dirname "$PLUGIN_LINK")"
if [ -L "$PLUGIN_LINK" ]; then
  OLD_TARGET="$(readlink "$PLUGIN_LINK" || true)"
  rm -f "$PLUGIN_LINK"
  if ! ln -s "$PLUGIN_SRC" "$PLUGIN_LINK"; then
    echo "错误：创建插件软链失败：$PLUGIN_LINK" >&2
    if [ -n "$OLD_TARGET" ]; then
      ln -s "$OLD_TARGET" "$PLUGIN_LINK" 2>/dev/null || true
    fi
    exit 1
  fi
  echo "==> 已替换插件软链：$PLUGIN_LINK -> $PLUGIN_SRC"
else
  if ! ln -s "$PLUGIN_SRC" "$PLUGIN_LINK"; then
    echo "错误：创建插件软链失败：$PLUGIN_LINK" >&2
    exit 1
  fi
  echo "==> 已创建插件软链：$PLUGIN_LINK -> $PLUGIN_SRC"
fi

mkdir -p "$(dirname "$DSH_SKILL_LINK")"
if [ -L "$DSH_SKILL_LINK" ]; then
  OLD_SKILL_TARGET="$(readlink "$DSH_SKILL_LINK" || true)"
  rm -f "$DSH_SKILL_LINK"
  if ! ln -s "$DSH_SKILL_SRC" "$DSH_SKILL_LINK"; then
    echo "错误：创建执行端 Skill 软链失败：$DSH_SKILL_LINK" >&2
    if [ -n "$OLD_SKILL_TARGET" ]; then
      ln -s "$OLD_SKILL_TARGET" "$DSH_SKILL_LINK" 2>/dev/null || true
    fi
    exit 1
  fi
  echo "==> 已替换执行端 Skill 软链：$DSH_SKILL_LINK -> $DSH_SKILL_SRC"
else
  if ! ln -s "$DSH_SKILL_SRC" "$DSH_SKILL_LINK"; then
    echo "错误：创建执行端 Skill 软链失败：$DSH_SKILL_LINK" >&2
    exit 1
  fi
  echo "==> 已创建执行端 Skill 软链：$DSH_SKILL_LINK -> $DSH_SKILL_SRC"
fi

print_next_steps
