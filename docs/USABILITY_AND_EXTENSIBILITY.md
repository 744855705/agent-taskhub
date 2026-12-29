# agent-taskhub 可用化演进与可扩展性架构分析

> **文档定位**：基于当前仓库真实代码实现（截至 v2.1 / v2.2：多架构师隔离、多执行器注册、DSH 多 Profile 识别与 Helper 子系统），系统性盘点项目的**可用化点**（从「开发者自用利器」迈向「低门槛、可长期稳定运维的工程产品」）与**可扩展点**（已有契约的横向扩展与待解耦的纵向架构演进），并给出分阶段落地路线图。

> **落地状态（v0.1.1 / G261229-001）**：本文件第一部分「可用化点」已由 TaskHub **v0.1.1**（任务组 `G261229-001`）整体落地：三段式版本号与 `VERSION`/构建注入、`doctor` / `restart` / `logs` / `prune` / `backup` / `config` / `finish-group` 与全局 `--format`、统一 `~/.taskhub/config.json`、`.taskhub.yml` Worktree 初始化与 Guardrail 配置、Scope/Guardrail 确定性校验与 Patch Diff、失败指纹/度量聚合，以及模块化 Web 控制台（SVG DAG、分文件 Patch Diff、主配置/守护日志/清理备份、ShellHook 与效能度量面板）。以下原文保留为设计依据与后续可扩展演进参照。

---

## 1. 项目现状评估

经过 v1.0 → v2.1/v2.2 的连续演进，`agent-taskhub` 的核心协议与安全骨架已经非常扎实：

- **单二进制轻量化底座**：零 CGO Go 核心（`core/`）、SQLite WAL 原子事务、`//go:embed` 内嵌 Web 控制台、跨 Win/Linux/macOS 脱离父进程组的独立守护进程。
- **高可靠多智能体协作机制**：DAG 依赖图与 Kahn 环检测、双闸门审批（`submit-plan` → `approve-plan` → `submit-verify` → `approve-delivery`）、`git worktree` 真并行隔离与集成枝保护、防停摆看门狗、托管弹窗问答闭环、断联离线暂存与启动对账。
- **清晰的双侧多实现抽象**：
  - 架构师侧：`architect-kit/interface.schema.json` 统一 `ArchitectClientAdapter` 契约，支持 `antigravity` / `claude-code` / `dsh` / `codex` 四端，并落实 `owner_architect` 严格隔离；
  - 执行器侧：`packages/taskhub-executor-sdk` 冻结 `ExecutorAdapter` 与 `HelperExecutor` 双接口，已跑通 `dsh-taskhub-bridge`（含多 Profile 识别）与 `codex-taskhub-bridge`。
- **上下文防火墙**：Helper 子系统（`inspect` / `review` / `test` / `triage`）经核心 Broker 统一转发、只读/只测防污染校验与全量留痕落盘。

然而，结合源码实查，项目当前仍明显呈现**「协议能力超前、工程化与产品可用性滞后，部分子系统仍为硬编码实现」**的特征。下文从**可用化点**与**可扩展点**两个维度展开深入拆解。

```mermaid
flowchart LR
    NOW["当前形态 (v2.1/v2.2)<br/>协议完备 · 开发者自用利器"]
    U["可用化演进 (Usability)<br/>Day-0 安装体检 · 真实仓库摩擦消除<br/>Day-2 数据治理 · 可观测与控制台升级"]
    E["可扩展演进 (Extensibility)<br/>执行器/架构师生态 · 通道/隔离/门禁插件化<br/>MCP 升级 · 远程与团队拓扑"]
    NEXT["目标形态<br/>低门槛 · 可观测 · 可插拔的多智能体编排平台"]

    NOW --> U --> NEXT
    NOW --> E --> NEXT
```

---

## 2. 可用化点（Usability & Production-Readiness）

可用化聚焦于：**降低新用户上手门槛、消除真实项目施工摩擦、保障长期运行不劣化、提升排障与人工介入效率**。

### 2.1 Day-0 / Day-1：安装、配置与版本运维

#### 1. 守护进程版本漂移检测与构建版本注入（P0）
- **现状痛点（代码依据）**：
  - `core/internal/daemon/daemon.go` 中 `var Version = "0.1.0"` 为硬编码常量，`scripts/build-all.sh` 与 `scripts/install.sh` 编译时均未通过 `-ldflags` 注入真实版本号或 Git Commit；
  - `EnsureDaemon()` 仅通过 `/api/v1/health` 返回 `ok: true` 即复用现有守护进程。当用户拉取代码重新运行 `install.sh` 升级二进制后，旧 `taskhub serve` 仍常驻内存，导致新 CLI/MCP 请求打到旧服务端出现 `404` 或缺少新库列，必须人工记着执行 `taskhub down && taskhub up`。
- **落地方案**：
  - 在构建/安装脚本中通过 `-ldflags "-X .../daemon.Version=<tag> -X .../daemon.Commit=<sha>"` 注入真实版本；
  - `EnsureDaemon()` 与 `taskhub status` 比对客户端版本与 `/api/v1/health` 返回的服务端版本：不一致时给出醒目告警，并提供 `taskhub restart` 或 `TASKHUB_AUTO_UPGRADE_DAEMON=1` 优雅重启能力。

#### 2. 统一环境诊断命令 `taskhub doctor`（P0）
- **现状痛点**：
  - 完整跑通 TaskHub 涉及 Go 二进制、PATH、双 Token 权限、`taskhub serve` 监听、架构师软链、各客户端 MCP 配置、DSH 插件（Web/Desktop profile 差异及 Desktop 需退出后安装）、`codex-taskhub-bridge` 守护进程与 `codex app-server` 可达性、Git 版本、企微推送连通性等近十个环节；
  - 出问题时用户需要分别排查 CLI、日志文件、Web 看板和各宿主配置，排障链路过长。
- **落地方案**：
  - 新增 `taskhub doctor [--fix] [--json]`，逐项检测：
    1. `taskhub` 二进制版本与常驻守护进程版本是否一致；
    2. `~/.taskhub` 目录权限、双 Token 存在性与唯一性、SQLite WAL 健康度；
    3. 已挂载的架构师适配器软链与对应 MCP 配置文件中是否已注册 `taskhub`；
    4. 在线/离线执行器列表、`codex-taskhub-bridge` / `dsh` 可执行探测；
    5. 通知通道连通性与最近失败原因；
  - 对失败项直接输出**一条可复制执行的修复命令**。

#### 3. 统一主配置文件（收口分散环境变量）（P1）
- **现状痛点（代码依据）**：
  - 当前核心运行参数分散在 12+ 个环境变量中（`TASKHUB_HOME`、`TASKHUB_ADDR`、`TASKHUB_URL`、`TASKHUB_NO_AUTOSTART`、`TASKHUB_ARCHITECT_ID`、看门狗 6 个 `TASKHUB_*_MS`、`TASKHUB_HELPER_CLAIM_TIMEOUT_MS`、`TASKHUB_HELPER_MAX_CONCURRENCY`），此外还有 `notifiers.json` 和 SQLite 中的路由表；
  - 用户难以知道有哪些参数可调，重启守护进程时环境变量也容易丢失。
- **落地方案**：
  - 引入 `~/.taskhub/config.json`（或 `config.toml`），统一承载服务监听、看门狗阈值、Helper 并发与超时、留痕保留策略、默认派发模式与最大并行任务数；
  - 保持优先级：`CLI Flag > 环境变量 > config.json > 内置默认值`，并在 Web 控制台提供可视化配置与热生效能力。

#### 4. 降低安装门槛与工具链耦合（P1）
- **现状痛点（代码依据）**：
  - `core/go.mod` 要求 `go 1.27.5`（高于常见环境默认 Go 版本），`scripts/install.sh` 强依赖本机 `go` 编译 + `--architects` 强依赖 `python3`；
  - `architect-kit` 的 MCP 接入（`manual_merge` / `manual_cli`）和 DSH 插件安装仍需用户手工复制粘贴，且 `taskhub up/down` 与 `codex-taskhub-bridge up/down` 生命周期割裂。
- **落地方案**：
  - 核查 Go 实际用到的最低语言特性（如 1.22+ HTTP 增强路由），将 `go.mod` 降至合理 LTS 版本，降低源码编译门槛；
  - 发布预编译二进制（GitHub Releases + 校验和），安装脚本支持 `--from-release` 免 Go/Python 安装；
  - 在 `taskhub setup` 中提供安全、可回滚（自动备份原文件）的 MCP 配置写入向导，并支持可选托管本地桥接进程状态展示。

---

### 2.2 真实仓库施工摩擦与质量保障

#### 1. Worktree 环境初始化钩子（消除「裸 Worktree 跑不通测试」）（P0）
- **现状痛点（代码依据）**：
  - `core/internal/gitwt/manager.go` 通过 `git worktree add` 建出干净工作树。在真实业务仓库中，未入库的 `.env` / `.env.local`、庞大的 `node_modules` / `.venv` / `vendor` / 构建缓存均位于主工作区；
  - 新开 3 个并行 worktree 时，执行器要么测试直接因缺配置/缺依赖报错，要么重复执行耗时数分钟的 `npm ci` / `pip install`，极大拖慢并行收益。
- **落地方案**：
  - 支持项目根目录可选配置 `.taskhub.yml`（或仓库级设置）：
    - `worktree.copy_files`: 如 `[".env.local", "config/local.yaml"]`（建树后自动复制）；
    - `worktree.symlink_paths`: 如 `["node_modules"]`（只读依赖目录按需软链或硬链缓存复用）；
    - `worktree.post_create_cmd`: 建树后自动执行的引导命令（带超时与日志落盘）。

#### 2. `submit-verify` / `approve-delivery` 的确定性范围与护栏自动预检（P0）
- **现状痛点（代码依据）**：
  - 源码检索显示，`approved_scope_json` 目前仅用于持久化记录与拼装到 `architectDeliveryText` 中提醒执行器（`core/internal/server/handlers_dispatch.go`），Go Core 在 `submit-verify` 或 `approve-delivery` 时**并未自动比对 worktree 实际 `git diff --name-only` 与 `approved_scope.files`**；
  - 执行器若越界修改了未批准文件或护栏文件（如 `verify_*.py`），只能靠架构师模型在终验阶段人工复核发现，存在漏检风险且浪费强模型 Token。
- **落地方案**：
  - 在 `submit-verify` 时由 Go Core 确定性执行 `git status --porcelain` + `git diff --name-only <effective_base>`，自动计算：
    - `actual_changed_files`
    - `out_of_scope_files`（不在 `approved_scope.files` 中的改动）
    - `guardrail_violations`（触碰任务包内只读/裁判脚本等受保护路径）
  - 将检查结果写入交付事件与 Web 抽屉醒目徽标；支持策略配置 `scope_enforcement: warn | strict`（strict 模式下越界直接拒收 `submit-verify` 并返回精确文件清单）。

#### 3. 任务组交付收口闭环（`finish-group` 与完整 Diff 审阅）（P1）
- **现状痛点（代码依据）**：
  - 整组任务合并进 `taskhub/<GroupID>` 后，系统止步于 `group_done`。用户仍需手动切分支、看 diff、合主干、删集成枝、归档 `.tasks/<GroupID>-*`；
  - `core/internal/server/handlers_web_git.go` 目前仅采集 `git diff --stat`，Web 控制台无法直接查看行级 Patch Diff，用户仍必须切回终端/IDE 才能确认改动内容。
- **落地方案**：
  - 新增 `taskhub finish-group <GroupID> [--strategy merge|squash|ff-only] [--delete-branch] [--archive-tasks]`（明确需要人类显式调用，仍坚守「托管周期不自动动主干」红线）；
  - 扩展 `GET /api/v1/groups/{id}/diff` 与 `GET /api/v1/tasks/{id}/diff`（带单文件/总字节数截断保护），在 Web 详情页提供分文件可折叠的 Patch Diff 审阅视图。

#### 4. 非 Git 工作区与特殊 Git 形态兼容（P2）
- **现状痛点**：
  - `gitwt` 强依赖标准 Git 仓库，对纯文档目录、未初始化 Git 的草稿目录会直接报错；含 `git submodule` 或 Git LFS 的仓库在 worktree 模式下也容易出现子模块为空的问题。
- **落地方案**：
  - `CreateWorktree` 支持检测 `.gitmodules` 并按配置决定是否初始化子模块；
  - 引入组级 `isolation_mode`（默认 `worktree`，可选 `none` 用于单任务/非 Git 场景的受控只读或串行执行）。

---

### 2.3 Day-2：长期运行稳定性、数据治理与可观测性

#### 1. 补全存储自动清理与日志轮转（发现的现成代码缺口）（P0）
- **现状痛点（代码依据）**：
  - **Helper 留痕清理未接线**：`core/internal/helper/artifacts.go` 已完整实现 `CleanupOldRuns(repoPath, maxAge, maxKeep)` 且有单测覆盖，但 `core/internal/helper/broker.go` **从未调用该方法**，导致 `<repo>/.tasks/_helper/runs/` 无限膨胀；
  - **守护进程日志无轮转**：`core/internal/daemon/daemon.go` 以 `os.O_APPEND` 打开 `~/.taskhub/daemon.log`，长期运行会持续增长；
  - **SQLite 数据无限增长**：`events`、`helper_runs`、`groups`/`tasks` 仅 `notification_deliveries` 有 200 条上限裁剪（`db/store.go`），其余表无归档/清理/压缩手段。
- **落地方案**：
  - 在 `Broker.completeRun` / `persistFailure` 后异步触发 `artifacts.CleanupOldRuns(repoPath, 30*24h, 200)`（阈值可配）；
  - 为 `daemon.log` 增加轻量轮转（如单文件超过 10MB 轮转保留 3 份），并提供 `taskhub logs [-f] [-n 200]`；
  - 新增 `taskhub prune --older-than 30d [--dry-run]`（清理已完结孤立 worktree、过期 Helper 留痕、归档旧事件并执行 `PRAGMA wal_checkpoint(TRUNCATE)` / `VACUUM`）与 `taskhub backup <path>`（基于 SQLite `VACUUM INTO` 热备份）。

#### 2. 正式任务的成本、耗时与质量可观测性（P1）
- **现状痛点（代码依据）**：
  - `helper_runs` 表已记录 `input_tokens`、`output_tokens`、`elapsed_ms`，但正式任务 `tasks` 与 `groups` 缺少 Token 用量、模型成本估算与分阶段耗时（排队 / 规划 / 等审批 / 施工 / 返工 / 合并）；
  - 架构师和用户难以评估「哪些任务拆包划算」「哪个执行器/模型性价比更高」「瓶颈卡在执行器施工还是架构师审批」。
- **落地方案**：
  - 在桥接事件协议 `AdapterEvent` 与 `POST /tasks/{id}/session-state` 中补充可选的 `usage { input_tokens, output_tokens, cached_input_tokens }`；
  - 在服务端基于 `events` 时间戳聚合每个任务的阶段耗时分布，在 Web 控制台新增「效能与成本概览」统计卡片（任务一次通过率、平均返工次数、看门狗抽动率、Token/耗时分布）。

#### 3. 失败指纹去重与预算熔断（P1）
- **现状痛点**：
  - 当前熔断仅依赖固定计数（`reject_count > 3` / `rework_count > 3`、`maxAutoNudges = 2`）。如果执行器连续两次撞上完全相同的测试报错、合并冲突或范围违规，仍会盲目再跑 1–2 轮消耗额度。
- **落地方案**：
  - 对打回/返工原因、合并冲突文件集、裁判失败摘要生成规范化**失败指纹（Failure Fingerprint）**；同一指纹连续命中 2 次即提前升级 `escalated` 或提示架构师切换思路/模型；
  - 支持组级/任务级可选预算护栏（`max_duration_sec` / `max_tokens`），超限时暂停派发并单向告警。

#### 4. Web 控制台工程化与交互可用性升级（P1）
- **现状痛点（代码依据）**：
  - `core/web/app.js` 已达 **4,119 行单文件原生 JS**，状态管理、DOM 拼接、SSE 处理、4 个 Tab 与 2 个独立详情页全部耦合在一起，修改与扩展风险越来越高；
  - 功能缺口明显：
    - 「任务全景与 DAG」页签尚无真正的 **DAG 依赖拓扑可视化图**（仅有分组卡片列表）；
    - 后端已完整支持的 `shell_hook` 通知配置、`watchdog` 参数、守护进程日志均未在前端暴露；
    - 缺少 Web 端直接触发 `start-group` / 编辑暂存组元数据 / 复制一键 CLI 命令 / 实时查看 Helper 执行进度（目前 Helper 同步等待 30 分钟内前端无实时中间流）。
- **落地方案**：
  - 将 `core/web/app.js` 拆分为原生 ES Modules（`js/api.js`、`js/store.js`、`js/sse.js`、`js/views/board.js`、`js/views/dag-graph.js`、`js/views/helper.js`、`js/views/notify.js` 等），保持零构建步骤或极简内嵌打包，依然 `//go:embed` 零外部依赖；
  - 使用轻量 SVG 布局渲染真实 DAG 拓扑图（点击节点联动高亮上下游阻塞链与关键路径）；
  - 补齐 `shell_hook` 编辑卡片、守护进程日志尾随查看、运行参数只读/可编辑视图、以及 CLI 面向人类的 `--format table|pretty|json` 输出选项。

---

## 3. 可扩展点（Architectural Extensibility）

为了清晰指导后续演进，下面把可扩展点分为两类：
- **A 类（横向扩展 · 已有接口契约）**：现有架构已预留清晰接口，只需新增实现即可扩展生态；
- **B 类（纵向扩展 · 需抽离接口解耦）**：当前在核心中硬编码，抽离接口后将打开全新的能力维度。

```mermaid
flowchart TB
    CORE["TaskHub Core 控制面"]

    subgraph A["A 类：已有契约的横向扩展"]
        A1["ExecutorAdapter + HelperExecutor<br/>OpenCode / Claude Code / Gemini CLI / 通用 CLI"]
        A2["ArchitectClientAdapter<br/>OpenCode / Cursor / Windsurf / Cline"]
        A3["Helper Kind 模板<br/>安全审计 / 性能体检 / 文档巡检"]
    end

    subgraph B["B 类：待解耦的纵向架构扩展"]
        B1["NotificationChannel 插件化<br/>飞书 / 钉钉 / Slack / Discord / Webhook"]
        B2["IsolationProvider 抽象<br/>Worktree / Docker 容器 / 非 Git / jj"]
        B3["Gate Pipeline 中间件<br/>自动裁判 / Scope 门禁 / 低风险自动放行"]
        B4["Scheduler & Executor Pool<br/>并发上限 / 标签路由 / 负载均衡"]
        B5["MCP 协议升级<br/>Streamable HTTP / Resources / Prompts"]
        B6["Store & Remote Topology<br/>Repository 抽象 / SSH & mTLS 远程执行器"]
    end

    CORE --- A
    CORE --- B
```

### 3.1 执行器生态与调度模型扩展

1. **横向接入更多执行器（已有契约）**
   - 基于 `packages/taskhub-executor-sdk` 冻结的 `ExecutorAdapter` + `HelperExecutor`，零核心改动即可扩展：
     - **OpenCode Bridge**：对接 OpenCode Server/CLI；
     - **Claude Code Bridge**：基于 Claude Code headless/SDK 模式实现双向会话与只读 Helper；
     - **Gemini CLI / Aider / Roo / Cursor CLI Bridge**。
   - **通用配置驱动桥接器（`plugins/generic-cli-bridge`）**：为大量仅提供一次性 CLI 命令的本地工具提供声明式模板桥接（配置启动命令、stdin/stdout 解析规则、只读参数即可注册为执行器），避免每接一个工具都重写一套 Node 守护进程。

2. **执行器画像、标签路由与并发池（纵向扩展）**
   - **现状局限**：`model.ExecutorRecord` 仅有 5 个固定布尔能力与单一 `executor_id` 静态绑定；且 `handleDispatchGroup` 对同批 `ready` 任务不做并发度限制。
   - **扩展设计**：
     - 为执行器增加 `tags`（如 `["linux", "gpu", "fast", "large-context"]`）、`max_concurrency`、`cost_tier` 字段；
     - 支持任务声明 `selector`（例如 `tags: ["go", "fast"]` 而非写死某一个 `executor_id`），由调度器在在线池中按 `active_tasks < max_concurrency` 自动择优派发；
     - 引入组级/全局 `max_parallel_tasks` 并发水位线，避免 6 个并行 worktree 同时触发 `go test -race` 或 `webpack build` 导致本机 OOM/卡死。

### 3.2 架构师客户端与 MCP 协议面扩展

1. **声明式客户端扩展（已有契约）**
   - `architect-kit/interface.schema.json` 已将数据与协议解耦，接入 OpenCode、Cursor、Windsurf、Cline 等仅需新增 `architect-kit/adapters/<id>.json` 并补充 dry-run 测试，无需改核心代码。

2. **MCP 协议能力升级（纵向扩展）**
   - **现状局限（代码依据）**：`core/internal/mcp/mcp.go` 当前仅支持 `stdio` 传输，能力声明仅包含 `tools`（无 `resources` / `prompts` / `logging` / 进度通知），且每次宿主会话都要拉起一个独立 `taskhub mcp` 进程。
   - **扩展设计**：
     - **内嵌 Streamable HTTP / SSE MCP Endpoint**（如 `http://127.0.0.1:7420/mcp?role=architect&architect=<id>`）：客户端可直接通过 URL 接入，省去子进程管理并原生支持流式进度；
     - **暴露 MCP Resources**：将 `taskhub://groups/{id}/manifest`、`taskhub://tasks/{id}/report`、`taskhub://tasks/{id}/patch`、`taskhub://helper/{run_id}/result` 作为标准只读资源提供给客户端上下文引用；
     - **暴露 MCP Prompts**：把「拆包 ROI 评估」「双闸门终验清单」「整组回归测试」封装为标准 Prompt 模板，进一步减轻不同宿主客户端维护各自 Skill 文本的负担；
     - **MCP 进度通知（`notifications/progress`）**：在 `helper_inspect` / `helper_test` 长耗时调用期间，将执行器过程事件以 MCP 进度通知推送给客户端，避免宿主 UI 误判超时卡死。

3. **架构师权限策略插件化（已有接口可延伸）**
   - `core/internal/server/architect_scope.go` 已抽离 `ArchitectAuthorizer` 接口（当前默认 `StrictOwnerAuthorizer`）。在不破坏「默认严禁跨架构师接盘」红线的前提下，未来可平滑扩展只读观察者模式（`ReadOnlyObserverAuthorizer`）或显式双签交接策略，便于多端协作审计。

### 3.3 通知通道与外部系统事件集成扩展

1. **`NotificationChannel` 插件化抽象（纵向解耦）**
   - **现状局限（代码依据）**：`core/internal/notify/engine.go` 的 `deliver()` 硬编码了 4 个固定分支（`WecomWebhook` / `WecomAIBot` / `System` / `ShellHooks`），新增任何 IM 渠道都要同时改 `Config` 结构体、`Engine`、HTTP Handler 和 Web HTML/JS。
   - **扩展设计**：
     - 抽象统一接口：
       ```go
       type Channel interface {
           Name() string
           Validate(cfg json.RawMessage) error
           Mask(cfg json.RawMessage) json.RawMessage
           Send(ctx context.Context, cfg json.RawMessage, ev NotificationEvent) model.NotificationDelivery
       }
       ```
     - 通过注册表装配通道，快速扩展 **飞书（Feishu/Lark）、钉钉（DingTalk）、Slack、Discord、Telegram、通用自定义 Webhook（可配 Header/HMAC 签名/Payload 模板）、SMTP 邮件**；前端按通道 Schema 渲染配置表单。

2. **标准化生命周期钩子与外部工具联动**
   - 将当前仅面向通知的 `shell_hook` 升级为分层生命周期钩子（支持配置在 `~/.taskhub/hooks.json` 或仓库 `.taskhub.yml`）：
     - **只读通知类（Fail-Open）**：`on_group_done`、`on_task_done`、`on_escalated` → 自动同步 GitHub Issue / Linear / Jira 状态、写团队日报、触发外部监控；
     - **门禁校验类（Fail-Closed）**：`before_submit_verify`、`before_approve_delivery` → 自动运行项目 Lint、类型检查、密钥扫描或裁判脚本，非 0 退出即附带输出退回。

### 3.4 隔离后端抽象（`IsolationProvider`）

- **现状局限（代码依据）**：`core/internal/server/server.go` 直接持有 `*gitwt.Manager` 具体实现，将任务生命周期绑定在本地 Git Worktree 上。
- **扩展设计**：抽象 `IsolationProvider` 接口：
  ```go
  type IsolationProvider interface {
      PrepareGroup(ctx context.Context, group model.Group) (string, error)
      PrepareTask(ctx context.Context, group model.Group, task model.Task) (WorkspaceHandle, error)
      InspectDiff(ctx context.Context, handle WorkspaceHandle) (DiffReport, error)
      IntegrateTask(ctx context.Context, group model.Group, task model.Task, msg string) (MergeResult, error)
      CleanupTask(ctx context.Context, handle WorkspaceHandle) error
      Reconcile(ctx context.Context, repoPath string, expected []string) (*ReconcileReport, error)
  }
  ```
- 解耦后可自然扩展多种隔离后端：
  1. **`git-worktree`（默认）**：继续服务 90% 本地代码仓库，并叠加 bootstrap 钩子；
  2. **`container`（Docker / Podman / DevContainer）**：为高风险任务（如装依赖、改系统配置、跑集成数据库）提供容器级文件系统与网络隔离，彻底消除 `danger-full-access` 对宿主机的潜在影响；
  3. **`directory-copy` / `none`**：支持非 Git 仓库（文档工程、设计稿、数据分析目录）；
  4. **`jj`（Jujutsu VCS）**：适配新一代无冲突工作区版本控制工具。

### 3.5 可插拔门禁流水线与工作流模板（DAG & Gate Pipeline）

1. **双闸门前置确定性策略链（Deterministic Gate Pipeline）**
   - 在架构师 LLM 审阅之前增加可编排的确定性 Gate 阶段，减少强模型做机械核查的 Token 消耗：
     - **Plan Gate**：检查计划中引用的文件是否存在、是否命中仓库受保护路径黑名单、改动文件数是否超阈值；
     - **Verify Gate**：自动校验 `approved_scope` 越界、自动执行任务包绑定的 `verify_cmd`（如 `verify_*.py` / `go test`）并将确定性结果附在 `pending_verify` 事件中；
     - **Policy-based Auto-Approve（可选，默认关闭）**：针对纯文档或低风险测试任务，允许用户显式开启规则化自动放行，减少人工/强模型来回确认。

2. **可复用任务流模板（Workflow Playbooks）**
   - 当前每个任务组均需架构师从零编写 `group.json` 与 `TASK.md`。
   - 可支持仓库内 `.taskhub/templates/` 存放常见工程模板（如「新功能开发：后端 → 前端 → 集成回归」「依赖升级与回归」「安全体检 + 修复」），架构师或用户在创建组时一键实例化 DAG 骨架与默认裁判脚本。

### 3.6 Helper 子系统的能力延伸

`core/internal/helper` 已经具备 `Store` / `ExecutorLookup` / `Dispatcher` / `GitSnapshotter` / `ArtifactWriter` 五层良好接口，非常适合继续向以下方向扩展：

1. **自定义 Helper Kind / Profile**：除内置 `inspect` / `review` / `test` / `triage` 外，允许在仓库 `.taskhub.yml` 中声明自定义只读/测试 Kind（含专属系统提示词、默认 `focus_paths`、默认 `test_commands`），例如 `security_audit`、`api_compat_check`、`migration_check`；
2. **证据哈希与幂等结果缓存**：基于 `(kind, repo_head, dirty_hash, prompt_hash, focus_paths)` 计算缓存键，短时间内对同一代码快照的重复查证可直接命中缓存并标注 `cached: true`，附带 `evidence_ref = sha256(...)`；
3. **实时进度流（`helper_progress` SSE）**：利用 SDK 已预留的 `HelperExecutorContext.emitEvent`，把 Helper 运行中的工具调用摘要通过 SSE 实时推向 Web 复核页与 MCP 进度通道，消除长耗时回归测试的「黑盒等待感」；
4. **影子评测与质量回流**：记录 Helper 结论在后续正式任务/终验中的采纳情况与偏差样本，帮助用户科学对比不同便宜模型在 `inspect`/`review`/`test` 上的真实性价比。

### 3.7 拓扑边界与前端/外部生态扩展（中长期）

1. **存储层 `Repository` 接口化**
   - 当前 `dag.Engine` 与 `server.Server` 直接耦合 `*db.Store` 和 `*sql.Tx`。将其抽象为接口后，默认仍保持零 CGO SQLite 单文件开箱体验，但在团队共享看板场景下可无缝替换 PostgreSQL / libSQL 后端。

2. **从本机回环向受控远程执行器扩展**
   - 当前 `daemon.NormalizeAddr` 严格锁定 `127.0.0.1` 是本机场景的优秀安全基线；
   - 未来面向「本机架构师 + 远程 Linux/GPU/macOS 构建机执行器」场景，可在**默认保持 `127.0.0.1` 零改动**的前提下，提供可选的受控远程接入模式：
     - 传输层：SSH 端口转发 / Tailscale / 可选 mTLS 监听；
     - 鉴权层：按执行器签发的独立 Scoped Executor Token（替代全局共享 `executor.token`）与最小权限域；
     - 代码同步：借助 Helper 已经验证的「执行器零直写共享盘、HTTP 回传全量产物」模式 + Git bundle / 远端临时集成枝同步，实现真正的跨机并行执行。

3. **OpenAPI 契约与多形态客户端生态**
   - 目前 HTTP API 已有约 50+ 个清晰 REST + SSE 端点（`core/internal/server/server.go`），但尚未沉淀机器可读的 `openapi.yaml` / `asyncapi.yaml`；
   - 输出标准契约并自动生成 Go/TS/Python SDK 后，社区和用户可极低成本构建：
     - **终端仪表盘（TUI）**：面向 SSH/Vim/tmux 重度用户的 `taskhub top`；
     - **系统托盘应用（Tray）**：常驻状态栏显示运行中任务数、待审批红点、一键打开看板/重启守护进程；
     - **IDE 原生侧边栏扩展**：VS Code / JetBrains 内嵌看板与 Worktree 一键跳转。

---

## 4. 优先级矩阵与分阶段演进路线图

综合**用户感知收益（ROI）**与**工程改动成本**，建议按三个阶段有序推进：

| 阶段 | 核心目标 | 关键交付项 | 涉及模块 | 预估周期 |
|---|---|---|---|---|
| **Phase 1：可用化收口（P0）** | 消除日常最高频痛点与隐性隐患 | 1. 接线 `helper.CleanupOldRuns` + `daemon.log` 轮转 + `taskhub logs/prune/backup`<br/>2. `-ldflags` 注入真实版本 + 守护进程版本漂移检测与 `taskhub restart`<br/>3. `taskhub doctor` 全链路一键诊断<br/>4. `submit-verify` 确定性 Scope & Guardrail 自动预检<br/>5. `.taskhub.yml` Worktree `copy_files` / `post_create_cmd` 钩子 | `core/internal/{daemon,helper,server,gitwt}`、`core/cmd/taskhub`、`scripts/` | 1–2 周 |
| **Phase 2：体验与生态跃升（P1）** | 产品化控制台、统一配置与插件化核心 | 1. 统一 `~/.taskhub/config.json` 与 Web 配置面板<br/>2. `core/web/app.js` ES Module 拆分 + SVG DAG 拓扑图 + 在线 Patch Diff + `shell_hook` 界面<br/>3. `taskhub finish-group` 交付收口 + 任务级 Token/阶段耗时统计<br/>4. `NotificationChannel` 接口化（新增飞书/钉钉/Slack/通用 Webhook）<br/>5. MCP Streamable HTTP + Resources + Helper 实时进度流<br/>6. 并发水位线 `max_parallel_tasks` + 失败指纹去重熔断 | `core/web`、`core/internal/{notify,mcp,dag,server,helper}`、`packages/taskhub-executor-sdk` | 1–2 月 |
| **Phase 3：平台化与远期扩展（P2）** | 多环境隔离、弹性执行池与跨机拓扑 | 1. `IsolationProvider` 接口化（Docker/DevContainer 隔离 + 非 Git 模式）<br/>2. 执行器 `tags` / 并发池调度 + `generic-cli-bridge` + OpenCode/Claude Code 桥接<br/>3. 可插拔 Gate Pipeline 与 `.taskhub/templates/` 工作流模板<br/>4. `Repository` 存储抽象 + 独立执行器 Scoped Token + 远程执行器（mTLS/SSH 隧道）<br/>5. OpenAPI 规范导出与 `taskhub top` TUI | 全仓架构升级 | 季度级 |

---

## 5. 演进过程中的架构红线（不可妥协的底线）

在推进任何可用化与扩展能力时，必须守住 `agent-taskhub` 区别于重型编排框架的核心竞争力：

1. **零依赖单二进制底线**：默认形态必须保持单文件、零 CGO、零外部数据库/消息队列依赖，开箱即用；所有高级扩展（容器隔离、远程执行器、外部数据库）均应为可选特性。
2. **中立协议与解耦底线**：核心控制面与架构师核心协议保持 100% 品牌中立，不向任何具体执行器或模型厂商耦合特定逻辑。
3. **默认安全与边界底线**：默认仅监听 `127.0.0.1`、双 Token 物理隔离不可打破、手动对话通道绝不被托管桥接污染、通知通道默认保持纯单向出站、托管流程绝不擅自改写主分支。
4. **确定性优先底线**：凡是能通过 Git、静态脚本或状态机确定性校验的护栏（路径越界、基线指纹、工作区污染、合并冲突），优先下沉到 Go 核心确定性执行，把昂贵的强模型上下文留给真正需要语义判断与架构决策的环节。
