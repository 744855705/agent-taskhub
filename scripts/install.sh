#!/usr/bin/env bash
set -euo pipefail

usage() {
  cat <<'EOF'
用法: scripts/install.sh [--dry-run] [--architects <csv|all>] [--executors <csv|all>] [--with-codex-bridge]

编译当前平台的 taskhub 并安装到 ~/.local/bin/taskhub。
未指定 --architects 时保持 v1.x 兼容行为：将
~/.gemini/config/plugins/plan-and-verify 指向本仓库 plugins/antigravity，
并将 ~/.dsh/skills/taskhub 指向本仓库 dsh-kit/skills/taskhub。

--architects <csv|all>
  按 architect-kit/adapters/*.json 驱动安装所选架构师客户端适配器。
  取值是适配器的 architect_id（或文件名），如 antigravity,claude-code,dsh,codex；
  all 表示 architect-kit/adapters/ 下全部适配器。
  未提供适配器的名称（如 opencode）会被拒绝：退出码非 0 且不修改 $HOME。
--executors <csv|all>
  同步安装所选执行器（dsh,codex 或 all）：调用 scripts/install-executors.sh
  挂载执行端 Skill 并安装 ~/.local/bin/codex-taskhub-bridge 命令。
--with-codex-bridge
  等价于额外安装 codex 执行器（~/.local/bin/codex-taskhub-bridge + ~/.codex/skills/taskhub-executor）。
--dry-run 仅打印计划，不编译、不创建或修改任何文件。
EOF
}

DRY_RUN=0
ARCHITECTS=""
ARCHITECTS_SET=0
EXECUTORS=""
EXECUTORS_SET=0
WITH_CODEX_BRIDGE=0
while [ "$#" -gt 0 ]; do
  case "$1" in
    --dry-run|-n)
      DRY_RUN=1
      shift
      ;;
    --architects)
      if [ "$#" -lt 2 ]; then
        echo "错误：--architects 需要一个逗号分隔的列表或 all" >&2
        exit 2
      fi
      ARCHITECTS="$2"
      ARCHITECTS_SET=1
      shift 2
      ;;
    --architects=*)
      ARCHITECTS="${1#*=}"
      ARCHITECTS_SET=1
      shift
      ;;
    --executors)
      if [ "$#" -lt 2 ]; then
        echo "错误：--executors 需要参数（如 dsh,codex 或 all）" >&2
        exit 2
      fi
      EXECUTORS="$2"
      EXECUTORS_SET=1
      shift 2
      ;;
    --executors=*)
      EXECUTORS="${1#*=}"
      EXECUTORS_SET=1
      shift
      ;;
    --with-codex-bridge)
      WITH_CODEX_BRIDGE=1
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
CODEX_BRIDGE_DIR="$REPO_ROOT/plugins/codex-taskhub-bridge"
CODEX_BRIDGE_BIN="$CODEX_BRIDGE_DIR/bin/codex-taskhub-bridge.mjs"

ADAPTER_LINES=()
if [ "$ARCHITECTS_SET" -eq 1 ]; then
  if ! command -v python3 >/dev/null 2>&1; then
    echo "错误：--architects 需要 python3 解析 architect-kit/adapters/*.json（Python 3，仅标准库）。" >&2
    exit 1
  fi
  ADAPTER_PLAN="$(python3 - "$REPO_ROOT" "$ARCHITECTS" <<'PY'
import json
import pathlib
import sys

root = pathlib.Path(sys.argv[1])
raw = sys.argv[2].strip()
adir = root / "architect-kit" / "adapters"
if not adir.is_dir():
    print(f"错误：未找到架构师适配器目录 {adir}", file=sys.stderr)
    sys.exit(1)
adapters = {}
order = []
for path in sorted(adir.glob("*.json")):
    try:
        data = json.loads(path.read_text(encoding="utf-8"))
    except json.JSONDecodeError as exc:
        print(f"错误：适配器 {path.name} 不是合法 JSON：{exc}", file=sys.stderr)
        sys.exit(1)
    if not isinstance(data, dict):
        print(f"错误：适配器 {path.name} 顶层必须是 JSON 对象", file=sys.stderr)
        sys.exit(1)
    aid = str(data.get("architect_id") or path.stem).strip()
    for key in {path.stem, aid}:
        adapters.setdefault(key, (aid, data))
    if aid not in order:
        order.append(aid)

if raw == "all":
    wanted = list(order)
else:
    wanted = [token.strip() for token in raw.split(",") if token.strip()]
if not wanted:
    print("错误：--architects 列表为空；用法 --architects <csv|all>", file=sys.stderr)
    sys.exit(2)

selected = []
seen = set()
for name in wanted:
    if name not in adapters:
        available = ", ".join(sorted(set(order))) or "(无)"
        print(f"错误：不支持的架构师 \"{name}\"；可用适配器：{available}", file=sys.stderr)
        sys.exit(2)
    aid, data = adapters[name]
    if aid in seen:
        continue
    seen.add(aid)
    skill_target = data.get("skill_target")
    mcp_config = data.get("mcp_config")
    if not isinstance(skill_target, dict) or not isinstance(mcp_config, dict):
        print(f"错误：适配器 {name} 缺少 skill_target 或 mcp_config", file=sys.stderr)
        sys.exit(1)
    skill_path = str(skill_target.get("path") or "").strip()
    skill_source = str(skill_target.get("source") or "").strip()
    skill_kind = str(skill_target.get("kind") or "skill_symlink").strip()
    config_path = str(mcp_config.get("config_path") or "").strip()
    strategy = str(mcp_config.get("strategy") or "").strip()
    server_name = str(mcp_config.get("server_name") or "").strip()
    if not skill_path.startswith("~/") or not skill_source or not config_path or not server_name:
        print(
            f"错误：适配器 {name} 的 skill_target/mcp_config 不完整（path 必须以 ~/ 开头，source/config_path/server_name 不能为空）",
            file=sys.stderr,
        )
        sys.exit(1)
    display_name = str(data.get("display_name") or aid).strip()
    loop_mode = str(data.get("event_loop_mode") or "").strip()
    selected.append(
        "\t".join(
            [aid, display_name, loop_mode, skill_path, skill_source, skill_kind, config_path, strategy, server_name]
        )
    )
if not selected:
    print("错误：没有选中任何架构师适配器", file=sys.stderr)
    sys.exit(2)
print("\n".join(selected))
PY
)" || exit $?
  while IFS= read -r adapter_line; do
    if [ -n "$adapter_line" ]; then
      ADAPTER_LINES+=("$adapter_line")
    fi
  done <<< "$ADAPTER_PLAN"
fi

print_adapter_plan() {
  local line aid display loop_mode skill_path skill_source skill_kind config_path strategy server_name
  for line in "${ADAPTER_LINES[@]}"; do
    IFS=$'\t' read -r aid display loop_mode skill_path skill_source skill_kind config_path strategy server_name <<< "$line"
    echo "[dry-run] 架构师适配器 ${aid}（${display}，event_loop_mode=${loop_mode}）"
    echo "[dry-run]   将创建/替换 Skill 软链 ${HOME}${skill_path#\~} -> ${REPO_ROOT}/${skill_source}（kind=${skill_kind}）"
    echo "[dry-run]   MCP 接入：${config_path}（strategy=${strategy}，server=${server_name}）"
  done
}

print_codex_bridge_plan() {
  local prefix="$1"
  if [ -d "$CODEX_BRIDGE_DIR" ]; then
    echo "${prefix}Codex 执行器桥接目录：$CODEX_BRIDGE_DIR"
    echo "${prefix}Codex 执行器桥接启动命令：node \"$CODEX_BRIDGE_BIN\" --executor-id codex --server-url http://127.0.0.1:7420"
  else
    echo "${prefix}未找到 $CODEX_BRIDGE_DIR（Codex 执行器桥接由对应任务交付）；合入后重跑本脚本即可。"
  fi
}

link_adapter_target() {
  local link_path="$1"
  local src_dir="$2"
  local label="$3"
  mkdir -p "$(dirname "$link_path")"
  if [ -L "$link_path" ]; then
    local old_target
    old_target="$(readlink "$link_path" || true)"
    rm -f "$link_path"
    if ! ln -s "$src_dir" "$link_path"; then
      echo "错误：创建${label}软链失败：$link_path" >&2
      if [ -n "$old_target" ]; then
        ln -s "$old_target" "$link_path" 2>/dev/null || true
      fi
      exit 1
    fi
    echo "==> 已替换${label}软链：$link_path -> $src_dir"
  else
    if ! ln -s "$src_dir" "$link_path"; then
      echo "错误：创建${label}软链失败：$link_path" >&2
      exit 1
    fi
    echo "==> 已创建${label}软链：$link_path -> $src_dir"
  fi
}

print_adapter_mcp_hint() {
  local aid="$1"
  python3 - "$REPO_ROOT" "$aid" <<'PY'
import json
import pathlib
import sys

root = pathlib.Path(sys.argv[1])
aid = sys.argv[2]
adir = root / "architect-kit" / "adapters"
for path in sorted(adir.glob("*.json")):
    data = json.loads(path.read_text(encoding="utf-8"))
    candidate = str(data.get("architect_id") or path.stem)
    if aid not in (candidate, path.stem):
        continue
    mcp = data.get("mcp_config", {})
    print(f"  - MCP 接入：{mcp.get('config_path')}（strategy={mcp.get('strategy')}，server={mcp.get('server_name')}）")
    snippet = str(mcp.get("snippet") or "").rstrip("\n")
    if snippet:
        print("    片段：")
        for line in snippet.splitlines():
            print("      " + line)
    break
PY
}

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
  echo "  4) v2.0 多架构师可选安装：bash scripts/install.sh --architects all（按 architect-kit/adapters/*.json 挂载）；"
  echo "     Codex 执行器桥接接入计划可加 --with-codex-bridge。"
}

if [ "$DRY_RUN" -eq 1 ]; then
  echo "[dry-run] 不会创建或修改任何文件"
  echo "[dry-run] 将编译当前平台 taskhub 并安装到 $BIN_PATH"
  if [ "$ARCHITECTS_SET" -eq 1 ]; then
    print_adapter_plan
  else
    echo "[dry-run] 将创建/替换插件软链 $PLUGIN_LINK -> $PLUGIN_SRC"
    echo "[dry-run] 将创建/替换执行端 Skill 软链 $DSH_SKILL_LINK -> $DSH_SKILL_SRC"
  fi
  if [ "$EXECUTORS_SET" -eq 1 ]; then
    bash "$REPO_ROOT/scripts/install-executors.sh" --dry-run --executors "$EXECUTORS"
  elif [ "$WITH_CODEX_BRIDGE" -eq 1 ]; then
    print_codex_bridge_plan "[dry-run] "
    bash "$REPO_ROOT/scripts/install-executors.sh" --dry-run --executors codex
  fi
  print_next_steps
  exit 0
fi

if ! command -v go >/dev/null 2>&1; then
  echo "错误：未找到 go 命令，请先安装 Go 并加入 PATH。" >&2
  exit 1
fi

if [ "$ARCHITECTS_SET" -eq 1 ]; then
  for adapter_line in "${ADAPTER_LINES[@]}"; do
    IFS=$'\t' read -r adapter_aid adapter_display adapter_mode adapter_skill_path adapter_skill_source adapter_skill_kind adapter_config_path adapter_strategy adapter_server_name <<< "$adapter_line"
    adapter_src_dir="$REPO_ROOT/$adapter_skill_source"
    adapter_link_path="${HOME}${adapter_skill_path#\~}"
    if [ ! -d "$adapter_src_dir" ]; then
      echo "错误：未找到架构师适配器 ${adapter_aid} 的源目录 $adapter_src_dir" >&2
      exit 1
    fi
  done
  if [ -d "$BIN_PATH" ] || [ -L "$BIN_PATH" ]; then
    echo "错误：$BIN_PATH 已存在且是目录或软链，请先手工移走后再安装。" >&2
    exit 1
  fi
  for adapter_line in "${ADAPTER_LINES[@]}"; do
    IFS=$'\t' read -r adapter_aid adapter_display adapter_mode adapter_skill_path adapter_skill_source adapter_skill_kind adapter_config_path adapter_strategy adapter_server_name <<< "$adapter_line"
    adapter_link_path="${HOME}${adapter_skill_path#\~}"
    if [ -e "$adapter_link_path" ] || [ -L "$adapter_link_path" ]; then
      if [ -L "$adapter_link_path" ]; then
        echo "==> 将替换已有 Skill 软链：$adapter_link_path -> $(readlink "$adapter_link_path" || true)"
      else
        echo "错误：$adapter_link_path 已存在且不是软链；为保护现有内容已中止。请先手工移走或备份该路径后重试。" >&2
        exit 1
      fi
    fi
  done
else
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
TMP_BIN=""
cleanup() {
  if [ -n "$TMP_BIN" ] && [ -e "$TMP_BIN" ]; then
    rm -f "$TMP_BIN"
  fi
}
trap cleanup EXIT
TMP_BIN="$(mktemp "$BIN_DIR/.taskhub.XXXXXX")"
echo "==> 编译当前平台 taskhub..."
(cd "$REPO_ROOT/core" && CGO_ENABLED=0 go build -trimpath -ldflags "$LDFLAGS" -o "$TMP_BIN" ./cmd/taskhub)
chmod 0755 "$TMP_BIN"
mv -f "$TMP_BIN" "$BIN_PATH"
TMP_BIN=""
echo "==> 已安装 $BIN_PATH"

if [ "$ARCHITECTS_SET" -eq 1 ]; then
  for adapter_line in "${ADAPTER_LINES[@]}"; do
    IFS=$'\t' read -r adapter_aid adapter_display adapter_mode adapter_skill_path adapter_skill_source adapter_skill_kind adapter_config_path adapter_strategy adapter_server_name <<< "$adapter_line"
    adapter_src_dir="$REPO_ROOT/$adapter_skill_source"
    adapter_link_path="${HOME}${adapter_skill_path#\~}"
    link_adapter_target "$adapter_link_path" "$adapter_src_dir" "架构师 Skill(${adapter_aid})"
    echo "==> 架构师适配器 ${adapter_display}（${adapter_aid}，event_loop_mode=${adapter_mode}）已就绪"
    print_adapter_mcp_hint "$adapter_aid"
  done
else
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
fi

if [ "$EXECUTORS_SET" -eq 1 ]; then
  bash "$REPO_ROOT/scripts/install-executors.sh" --executors "$EXECUTORS"
elif [ "$WITH_CODEX_BRIDGE" -eq 1 ]; then
  bash "$REPO_ROOT/scripts/install-executors.sh" --executors codex
fi

print_next_steps
