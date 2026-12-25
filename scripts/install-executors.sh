#!/usr/bin/env bash
set -euo pipefail

usage() {
  cat <<'EOF'
用法: scripts/install-executors.sh [--dry-run] [--executors <dsh,codex|all>]

独立安装 TaskHub v2.0 执行器（不重编 Go 二进制，也不触碰架构师 Skill 软链）：
  - dsh   ：挂载执行端 Skill ~/.dsh/skills/taskhub -> dsh-kit/skills/taskhub，
            并打印 DSH 桥接插件安装与启用指引（不覆盖 ~/.dsh/skills/taskhub-architect）。
  - codex ：安装命令行工具 ~/.local/bin/codex-taskhub-bridge（支持 up / down / status / run），
            并挂载执行端 Skill ~/.codex/skills/taskhub-executor -> executor-kit/skills/taskhub
            （不覆盖 ~/.codex/skills/taskhub 架构师 Skill）。

参数：
  --executors <csv|all>   要安装的执行器列表，默认 all（即 dsh,codex）。
                          不支持的名称（如 opencode）会被拒绝且不修改 $HOME。
  --dry-run, -n           仅打印安装计划，不创建或修改任何文件。
  -h, --help              显示帮助。
EOF
}

DRY_RUN=0
EXECUTORS="all"
while [ "$#" -gt 0 ]; do
  case "$1" in
    --dry-run|-n)
      DRY_RUN=1
      shift
      ;;
    --executors)
      if [ "$#" -lt 2 ]; then
        echo "错误：--executors 需要参数（如 dsh,codex 或 all）" >&2
        exit 2
      fi
      EXECUTORS="$2"
      shift 2
      ;;
    --executors=*)
      EXECUTORS="${1#*=}"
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

INSTALL_DSH=0
INSTALL_CODEX=0
IFS=',' read -r -a RAW_LIST <<< "$EXECUTORS"
if [ "${#RAW_LIST[@]}" -eq 0 ] || [ -z "${EXECUTORS// /}" ]; then
  echo "错误：--executors 不能为空（可选：dsh, codex, all）" >&2
  exit 2
fi
for item in "${RAW_LIST[@]}"; do
  trimmed="$(echo "$item" | tr -d '[:space:]' | tr '[:upper:]' '[:lower:]')"
  case "$trimmed" in
    all)
      INSTALL_DSH=1
      INSTALL_CODEX=1
      ;;
    dsh)
      INSTALL_DSH=1
      ;;
    codex)
      INSTALL_CODEX=1
      ;;
    *)
      echo "错误：不支持的执行器名称 '$item'（当前仅支持 dsh、codex、all）" >&2
      exit 2
      ;;
  esac
done

DSH_SKILL_LINK="$HOME/.dsh/skills/taskhub"
DSH_SKILL_SRC="$REPO_ROOT/dsh-kit/skills/taskhub"
CODEX_BIN_LINK="$HOME/.local/bin/codex-taskhub-bridge"
CODEX_BIN_SRC="$REPO_ROOT/plugins/codex-taskhub-bridge/bin/codex-taskhub-bridge.mjs"
CODEX_SKILL_LINK="$HOME/.codex/skills/taskhub-executor"
CODEX_SKILL_SRC="$REPO_ROOT/executor-kit/skills/taskhub"

if [ "$DRY_RUN" -eq 1 ]; then
  echo "[dry-run] 不会创建或修改任何文件"
  if [ "$INSTALL_DSH" -eq 1 ]; then
    echo "[dry-run] 执行器 dsh："
    echo "[dry-run]   将创建/替换执行端 Skill 软链 $DSH_SKILL_LINK -> $DSH_SKILL_SRC"
    echo "[dry-run]   桥接插件目录：$REPO_ROOT/plugins/dsh-taskhub-bridge"
  fi
  if [ "$INSTALL_CODEX" -eq 1 ]; then
    echo "[dry-run] 执行器 codex："
    echo "[dry-run]   将创建/替换命令软链 $CODEX_BIN_LINK -> $CODEX_BIN_SRC"
    echo "[dry-run]   将创建/替换执行端 Skill 软链 $CODEX_SKILL_LINK -> $CODEX_SKILL_SRC"
    echo "[dry-run]   后台启动命令：codex-taskhub-bridge up"
  fi
  exit 0
fi

# 前置安全校验：任何真实非软链文件/目录均拒绝覆盖，防止破坏用户现有配置。
check_symlink_slot() {
  local target="$1"
  local label="$2"
  if [ -e "$target" ] || [ -L "$target" ]; then
    if [ -L "$target" ]; then
      echo "==> 将替换已有${label}软链：$target -> $(readlink "$target" || true)"
    else
      echo "错误：$target 已存在且不是软链；为保护现有内容已中止。请先手工移走或备份后重试。" >&2
      exit 1
    fi
  fi
}

install_symlink() {
  local target="$1"
  local src="$2"
  local label="$3"
  mkdir -p "$(dirname "$target")"
  if [ -L "$target" ]; then
    local old_target
    old_target="$(readlink "$target" || true)"
    rm -f "$target"
    if ! ln -s "$src" "$target"; then
      echo "错误：创建${label}软链失败：$target" >&2
      [ -n "$old_target" ] && ln -s "$old_target" "$target" 2>/dev/null || true
      exit 1
    fi
    echo "==> 已替换${label}软链：$target -> $src"
  else
    if ! ln -s "$src" "$target"; then
      echo "错误：创建${label}软链失败：$target" >&2
      exit 1
    fi
    echo "==> 已创建${label}软链：$target -> $src"
  fi
}

if [ "$INSTALL_DSH" -eq 1 ]; then
  [ -d "$DSH_SKILL_SRC" ] || { echo "错误：未找到 $DSH_SKILL_SRC" >&2; exit 1; }
  check_symlink_slot "$DSH_SKILL_LINK" "DSH 执行端 Skill"
fi
if [ "$INSTALL_CODEX" -eq 1 ]; then
  [ -f "$CODEX_BIN_SRC" ] || { echo "错误：未找到 $CODEX_BIN_SRC" >&2; exit 1; }
  [ -d "$CODEX_SKILL_SRC" ] || { echo "错误：未找到 $CODEX_SKILL_SRC" >&2; exit 1; }
  check_symlink_slot "$CODEX_BIN_LINK" "codex-taskhub-bridge 命令"
  check_symlink_slot "$CODEX_SKILL_LINK" "Codex 执行端 Skill"
fi

if [ "$INSTALL_DSH" -eq 1 ]; then
  install_symlink "$DSH_SKILL_LINK" "$DSH_SKILL_SRC" "DSH 执行端 Skill"
fi
if [ "$INSTALL_CODEX" -eq 1 ]; then
  chmod 0755 "$CODEX_BIN_SRC"
  install_symlink "$CODEX_BIN_LINK" "$CODEX_BIN_SRC" "codex-taskhub-bridge 命令"
  install_symlink "$CODEX_SKILL_LINK" "$CODEX_SKILL_SRC" "Codex 执行端 Skill"
fi

echo
echo "执行器安装完成！常用运维命令："
if [ "$INSTALL_CODEX" -eq 1 ]; then
  echo "  # 启动 / 查看 / 停止 Codex 执行器后台守护进程："
  echo "  codex-taskhub-bridge up"
  echo "  codex-taskhub-bridge status"
  echo "  codex-taskhub-bridge down"
fi
if [ "$INSTALL_DSH" -eq 1 ]; then
  echo "  # DSH 桥接插件（如尚未安装或刚更新，请在 DSH 中重载 taskhub-bridge）："
  echo "  dsh plugin --profile web add \"$REPO_ROOT/plugins/dsh-taskhub-bridge\""
fi
echo "  # 查看当前全部在线执行器："
echo "  taskhub list-executors --online"
