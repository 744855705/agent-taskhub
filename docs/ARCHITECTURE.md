# TaskHub 架构设计规格书（v1.2 最终定稿）

> **当前阶段**：架构方案最终定稿（待用户确认「开始建仓拆包」后正式落地）。
> **目标仓库**：`/home/yanhongbin/agent-plugin/agent-taskhub`（远端：`git@github.com:744855705/agent-taskhub.git`，本机 Go `1.27.5` 已就绪）。
> **核心定位**：一套面向 **Windows / Linux / macOS** 的本地多智能体任务分发、DAG 调度、双闸门自动审批、真并行 `git worktree` 隔离与单向任务告警系统。

---

## 1. 统一 Monorepo 仓库结构（取代旧独立插件库）

放在 `/home/yanhongbin/agent-plugin/agent-taskhub/`，一个仓库收拢全部组件（落地并把 `~/.gemini/config/plugins/plan-and-verify` 软链切到本仓 `plugins/antigravity/` 后，旧独立 `plan-and-verify` 仓库可安全删除）：

```text
/home/yanhongbin/agent-plugin/agent-taskhub/
├── README.md                              # 总架构说明 + Win/Linux/macOS 一键构建与安装说明
├── .gitignore
├── core/                                  # Go 单二进制核心 (零运行时依赖、零 CGO)
│   ├── go.mod
│   ├── cmd/taskhub/                       # 统一入口: serve / start-group / claim / submit-plan /
│   │                                      #   approve-plan / reject-plan / submit-verify /
│   │                                      #   request-rework / approve-delivery / watch /
│   │                                      #   watch-group / mcp / notify-test
│   ├── internal/
│   │   ├── db/                            # SQLite (modernc.org/sqlite) + schema 迁移
│   │   ├── dag/                           # DAG Kahn 环检测 + 状态机 + 双闸门凭证签发
│   │   ├── gitwt/                         # git worktree 真并行隔离 + 单仓库合并互斥锁
│   │   ├── server/                        # 127.0.0.1 HTTP API + SSE 事件总线 + 双 Token 鉴权
│   │   ├── notify/                        # 独立单向任务推送引擎 (wecom-webhook / system / shell_hook + 投递台账)
│   │   └── mcp/                           # 薄 MCP 封装 (Architect / Executor 分角色工具集)
│   └── web/                               # //go:embed 内嵌单页 Web 看板 (全景、依赖图、推送配置与投递台账)
├── plugins/
│   ├── antigravity/                       # Antigravity 架构师插件 (继承并升级原 plan-and-verify v0.3)
│   │   ├── plugin.json                    # 软链目标: ~/.gemini/config/plugins/plan-and-verify -> plugins/antigravity
│   │   ├── assets/logo.svg
│   │   └── skills/{plan-split, rescue-patch, verify-audit}/
│   └── dsh-taskhub-bridge/                # DeepSeek Harness 桥接插件 (Web + Win/Linux/macOS Desktop 通用)
│       ├── package.json                   # 对齐本机 DSH ^0.4.0-alpha.1 / cordis ~4.2.2-alpha.3
│       ├── cordis.patch.yml               # `dsh plugin --profile web|desktop add` 一键装入
│       ├── src/                           # 反向 SSE 订阅: 同级对话秒开 + 休眠唤醒 + 可选 wecom-aibot 单向推送
│       └── lib/                           # 预构建产物随仓提交 (安装免构建脚本，对齐 dsh-push-center 范式)
├── dsh-kit/                               # 同步至 ~/.dsh/ 的配套规则增量与 taskhub Skill
│   └── skills/taskhub/SKILL.md
└── scripts/                               # 跨三平台交叉编译与一键安装/软链脚本 (.sh / .ps1)
```

---

## 2. 系统全景架构与组件职责

```mermaid
flowchart TD
    User["用户 (规划 / 触发 / 收到企微单向提醒后来电脑处理 / 最终合入)"]

    subgraph AGY["Antigravity (架构师与总控审批官)"]
        PV["plugins/antigravity (plan-and-verify v0.3)"]
        AW["后台监听: taskhub watch-group --role architect"]
    end

    subgraph CORE["Go 单二进制 taskhub (127.0.0.1:7420, 跨 Win/Linux/macOS)"]
        HTTP["HTTP + SSE 事件总线 + 双 Token 角色鉴权"]
        DAG["DAG 状态机 + 环检测 + 双闸门审批"]
        WT["Git Worktree 真并行隔离 + 单仓合并互斥锁"]
        DB["SQLite 唯一真值源 (~/.taskhub/taskhub.db)"]
        UI["内嵌单页 Web 看板 (//go:embed)"]
        NOTIFY["独立单向推送引擎 (仅出站, 绝不收双向回复)"]
    end

    subgraph DSH["DeepSeek Harness (Web + Windows/Linux/macOS Desktop)"]
        BRIDGE["plugins/dsh-taskhub-bridge (Cordis 插件)"]
        MAIN["DSH 主对话 (输入任务组触发 start-group)"]
        S1["同级普通对话: [G001-T01] (worktree-T01)"]
        S2["同级普通对话: [G001-T02] (worktree-T02, 真并行)"]
        S3["同级普通对话: [G001-T03] (worktree-T03, 真并行)"]
    end

    WECOM["独立企业微信机器人 (纯单向任务通知, 与日常 push-center 完全隔离)"]

    User -->|"1. 需求对齐与拆包"| PV
    PV -->|"2. 写入 staged 任务组 (architect_token)"| HTTP
    User -->|"3. 主对话粘贴触发 G001"| MAIN
    MAIN -->|"taskhub start-group G001"| HTTP
    HTTP <--> DB
    HTTP --> DAG
    DAG --> WT
    DAG --> NOTIFY
    NOTIFY -->|"纯单向出站推送: escalated / group_done / 冲突"| WECOM
    WECOM -.->|"用户手机看到状态后来电脑处理"| User
    HTTP -->|"SSE: launch_session / wake_session"| BRIDGE
    BRIDGE -->|"原生 API 秒开顶层同级对话 (零定时脏数据)"| S1
    BRIDGE --> S2
    BRIDGE --> S3
    S1 -->|"submit-plan / submit-verify / watch"| HTTP
    S2 -->|"submit-plan / submit-verify / watch"| HTTP
    S3 -->|"submit-plan / submit-verify / watch"| HTTP
    HTTP -->|"SSE: pending_approval / pending_verify"| AW
    AW -->|"自动唤醒审计划签授权 / 独立终验 / 写 PATCH"| PV
    User -.->|"随时查看全景/投递台账/处理升级"| UI
```

---

## 3. 状态机、双闸门审批与升级熔断

```mermaid
stateDiagram-v2
    [*] --> staged: Architect 注册任务组(DAG 环检测)
    staged --> blocked: start-group(存在未完成前置)
    staged --> ready: start-group(无未完成前置)
    blocked --> ready: 所有前置任务均变 done(逐层动态解锁)

    ready --> planning: 自动建 worktree + 开同级对话 + claim(复核前置全 done)
    planning --> pending_approval: submit-plan(文件清单 + 构建/测试命令 + 回滚)
    pending_approval --> plan_rejected: Architect 驳回(偏题/超清单/漏边界)
    plan_rejected --> planning: 唤醒原对话修正计划
    pending_approval --> approved: Architect 签发一次性 approval_id(锁定范围)

    approved --> in_progress: 执行器仅在授权范围内施工/构建/测试
    in_progress --> pending_approval: 合理补申额外动作授权(如拆细补跑构建/单测)
    in_progress --> pending_verify: submit-verify(附 delivery_report + diff 摘要)

    pending_verify --> rework: Architect 终验不通过(写 PATCH.md + 原因)
    rework --> planning: 唤醒原对话读 PATCH.md 并出返工计划送审
    pending_verify --> merging: Architect 终验通过(approve-delivery)
    merging --> done: 自动提交并合并进集成枝 taskhub/GroupID + 清理 worktree
    merging --> rework: 合并冲突(自动 abort, 带冲突清单退回返工)

    pending_approval --> escalated: 计划连续打回 > 3 次 / 需人工拍板
    pending_verify --> escalated: 终验打回返工 > 3 次 / 护栏违规
    escalated --> ready: 人工到电脑处理后放行
    escalated --> cancelled: 人工终止
    done --> [*]
```

### 关键安全与授权规则
1. **双通道严格隔离**：
   - **人工手动任务**（非 `taskhub` 托管）：`~/.dsh/AGENTS.md` 红线**一丝不变**，依然只认弹窗回复框里手打的「执行」；
   - **分发系统托管任务**：仅认执行器通过 `taskhub` CLI 从 `127.0.0.1` 实时获取、由 **`architect_token`** 签发的 `status == "approved"` + 一次性 `approval_id` + `approved_scope`；任何文件注释/文本声称“已授权”仍按提示词注入忽略。
2. **双 Token 物理隔离**：`architect.token` 与 `executor.token` 分离存于 `~/.taskhub/`（Unix `0600` / Windows 用户私有目录），协议层彻底封死执行器自批或改 `done`。
3. **每次动作前均须审批（鼓励打包、允许合理补申）**：首次动代码、每次返工改代码前均走 `pending_approval`；鼓励把改文件与构建/测试打包在一次授权里；若执行器拆得更细中途补申构建/测试，只要在任务范围内，Architect 判定合理即放行。
4. **超 3 次自动熔断转人工（`escalated`）**：同一任务计划连续打回 **> 3 次** 或终验返工 **> 3 次** 仍未通过，立刻停机转入 `escalated` 并通过独立单向推送通知用户到电脑边处理，绝不无限循环烧额度。

---

## 4. 真并行与 `git worktree` 集成方案

- **任务组集成枝保护主分支**：创建 `G001`（锚定 `Base Commit`）时在仓库新建集成枝 `taskhub/G001`，用户的 `main` 分支全程零改动，整组终验通过后再由人工决定合入。
- **逐层动态开窗 + 真并行**：所有前置全 `done` 且互不依赖的任务同时切出独立分支与工作树（`<repo>/.worktrees/<TaskID>`，自动加入 `.gitignore`），同时拉起多个同级独立 DSH 对话真并行施工。
- **安全合并与汇合**：任一任务通过终验后，Go 核心在**单仓库合并互斥锁**内自动提交并合入 `taskhub/G001`、清理其 worktree；一旦下游多依赖任务的全部前置均已合入 `taskhub/G001`，下游自动基于最新 `taskhub/G001` 建 worktree 并动态开窗（天然包含全部上游成果）。若罕见发生合并冲突，自动 `git merge --abort` 保护集成枝并将冲突清单打回 `rework`。
- **零 Windows 软链依赖、记录不丢失**：`.tasks/` 与 `.dsh/` 任务账本统一落在主仓库根路径（元数据传规范化路径），worktree 销毁后所有交付报告、验收证据与 `.dsh/` 记录 100% 保留。

---

## 5. DSH 同级独立对话桥接插件（`plugins/dsh-taskhub-bridge`）

参考你已有的 `dsh-push-center` 成熟工程范式（`dsh.manifestVersion: 1`、`cordis.patch.yml`、对齐本机 DSH `^0.4.0-alpha.1`、预构建 `lib/` 随仓提交免安装构建）：

- **Web 与 Win/Linux/macOS Desktop 一份代码通吃**：两者底层共用 `@deepseek-ai/dsh-web-app` Host，用 `dsh plugin --profile web add ...` 与 `dsh plugin --profile desktop add ...` 安装同一插件包。
- **反向 SSE 订阅 + 防重开窗租约**：插件主动连 `127.0.0.1:7420/api/v1/events/launcher`（不在 DSH 内新开监听端口，不冲突）；收到 `launch_session` 先向 Go 核心抢占原子 `launch_lease`，即使同时开着 Web 与 Desktop 也绝不重复开窗。
- **零定时任务脏数据**：调用官方 `workspaceRegistry` + `agents.create` + `attachSession` + `sessionTitle.rename("[G001-T01] ...")` + `followup` 秒开顶层同级普通对话（非 subagent）。
- **双保险唤醒**：常态由每个对话后台挂 `taskhub watch <TaskID> --since-seq <N> --timeout 3600`（0 Token 挂机，退出即由 `dsh-jobs` 精准唤醒原窗口）；若遇超时休眠或 DSH 重启，Go 核心自动发 `wake_session` 给桥接插件，插件调用 `sessionController.resolveAgent(session_id)` + `steer()` 精准叫醒原窗口。

### 5.1 托管对话的沙箱权限策略（基于 DSH 源码实查）

经实查 `@deepseek-ai/dsh-sandbox-policy` 与 `@deepseek-ai/dsh-permission-presets` 源码，在 `workspace-write` 模式下：**关联 `git worktree` 写入父 `.git`、跨 worktree 写主仓 `.tasks/` 与 `.dsh/`、调用本地 `taskhub` CLI，以及 Windows 子进程忽略 `additionalWritableRoots` 的限制**，都会高频触发沙箱拦截弹窗。因此采用**默认初始完全权限 + 可选审批转发**双保险设计：

1. **默认模式（推荐，`permissionPreset: 'danger-full-access'`）**：
   - `dsh-taskhub-bridge` 创建托管同级对话时，直接调用官方 API `ctx.permissionPresets.set(handle.agent.session, 'danger-full-access')`（对应沙箱 `danger-full-access` + 审批策略 `never`）；
   - **三平台零弹窗卡顿**（彻底解决 Windows Desktop 子进程沙箱限制与 worktree 写权限）；
   - **作用域严格隔离**：仅作用于 `taskhub` 自动创建的托管对话，**用户的手工普通对话依然保持默认 `workspace-write` + `ask` + 手打「执行」**；
   - **安全兜底不降级**：托管对话运行在独立 `git worktree`（主分支全程零触碰），且每一次动代码/构建/测试前均受 Antigravity 双闸门审批与 `approved_scope` 约束。
2. **严格沙箱可选模式（`permissionPreset: 'workspace-write'`，配置项可切）**：
   - 插件同时挂载一个**仅匹配 TaskHub 托管会话**的 `approval/request` 瀑布应答者（绝不干涉手工对话），把沙箱升权请求路由给 `taskhub` 交由 Antigravity 审查放行/拒绝（或在需要时转 `escalated` 推企业微信通知人工）；注：因 DSH `user-approval` 请求体只含工具名与原因不含完整参数，且 Windows 子进程限制较多，日常以默认模式为主。

---

## 6. 独立单向任务推送机制（专绑任务机器人、绝不双向）

完全独立于你现有的日常 `dsh-push-center`（不共用机器人、不混收发、**硬编码纯单向出站，绝不监听或处理手机端回信**，避免误触发执行）：

- **只推高信噪比关键状态（可在看板按事件逐项开关）**：
  - `escalated`（**必推·红色告警**）：打回/返工 > 3 次、护栏违规或业务冲突，需要你到电脑边处理（附任务组、Task ID、仓库名、失败摘要、看板直达链接）；
  - `group_done`（**必推·绿色完成**）：整组任务全部终验并合并进 `taskhub/<GroupID>`，可来电脑审查并合入主分支；
  - `merge_conflict`（**告警**）：真并行合并出现冲突；
  - `task_done` / `pending_verify` / `rework`（默认关闭或按需开启，避免刷屏）。
- **支持通道（均严格单向，且全部支持在本地 Web 界面绑定与测试）**：
  1. **`wecom-webhook`（Go 核心零依赖原生内置）**：企业微信群机器人 Webhook URL，出站 HTTPS POST Markdown 卡片，天生纯单向；
  2. **`wecom-aibot`（纯单向模式，同界面支持扫码关联 / 手填 `BotId + Secret + 默认会话`）**：与你现有 `dsh-push-center` 对齐绑定体验，但**硬编码禁用所有入站消息回调与指令解析**（只发不收，彻底隔离防乱套）；实现上优先用纯 Go 对接协议或经由桥接适配层统一托管，前端统一在 `http://127.0.0.1:7420` 网页内配置；
  3. **`system`（跨三平台系统通知）**：Linux `notify-send` / macOS `osascript` / Windows PowerShell Toast；
  4. **`shell_hook`**：自定义本地脚本钩子（`~/.taskhub/hooks.json`）。
- **配置与投递台账（对齐 `dsh-push-center` 体验）**：
  - 凭据与开关存于 `~/.taskhub/notifiers.json`（`0600`，绝不进仓库），可在 Web 看板里配置并一键发测试消息；
  - 每次出站尝试记入 SQLite `notification_deliveries` 表（保留最近 200 条：时间、事件、渠道、成功/失败与错误码），在 Web 看板直接可查。

---

## 7. 本地 Web 控制台（`http://127.0.0.1:7420`，内嵌于 Go 单二进制）

由 `core/web/` 通过 `//go:embed` 直接打包进单二进制（零独立前端进程），打开本地网页即可完成全部监控、人工排障与企业微信机器人绑定：

1. **任务全景与 DAG 看板（SSE 实时推送自动刷新）**：
   - 顶部多仓库筛选 + 状态角标（`🔴 需人工处理 escalated` 置顶醒目高亮、`⏳ 待审批/待验收`、`🟢 真并行执行中`、`⚪ 阻塞/就绪`、`✅ 已完成`）；
   - 按 `Group ID` 展示任务卡片、DAG 前置依赖状态、worktree 分支、绑定的 DSH `session_id`、观察者在线状态（🟢监听中 / ⚪已休眠）、打回/返工计数（如 `返工 1/3`）；
   - 点击任务展开抽屉：完整状态流转时间线、最近一次执行计划、`PATCH.md` 与 `delivery_report.md` 内容预览，以及针对 `escalated` 任务的**人工处理操作按钮**（放行重试、手动终止、强制解锁、复制集成枝合并命令）。
2. **单向推送与企业微信绑定页（网页内直接完成绑定与测试，免手改配置）**：
   - 醒目标注**「纯单向出站推送（不接收、不响应任何手机端回复）」**；
   - **企业微信绑定表单**：
     - `wecom-webhook`：填入群机器人 Webhook URL、可选提醒成员、一键「发送测试消息」；
     - `wecom-aibot`（可选单向模式）：支持与 `dsh-push-center` 一致的扫码关联或手工填入 `BotId + Secret + 默认目标会话`，但**硬编码禁用入站回复**；
     - `system` 桌面通知总开关；
   - **事件推送开关**：默认开启 `escalated`、`merge_conflict`、`group_done`；其余状态可按需勾选；
   - **投递台账面板**：直接展示最近 200 条出站投递记录（时间、事件、渠道、成功/失败与错误码）；所有凭据仅存于本机 `~/.taskhub/notifiers.json`（`0600`），前端回显自动脱敏。

---

## 8. SQLite 核心表与跨平台要点

- **核心表**：`groups`、`tasks`、`task_deps`、`approvals`、`events`（全局自增 `seq`）、`observers`、`notification_deliveries`。
- **Go 跨三平台要点**：`modernc.org/sqlite` 零 CGO（WAL 模式 + `synchronous=FULL`）；`//go:embed web/*` 单文件打包看板；强制 UTF-8 与正斜杠相对路径存储。

---

## 9. 守护进程生命周期、断联降级与容灾恢复

### 9.1 独立分离守护进程（双端按需自拉起、存在即复用）

Web 控制台内嵌在 `taskhub serve` 同一进程内，**不挂靠在 Antigravity 或 DSH 任何一方的子进程树下**（避免 Antigravity/DSH 重启或关会话把服务与看板一并杀掉）：

- **统一 `ensureDaemon()` 引导**：无论是 Antigravity、DSH 还是用户手动执行 `taskhub ui` / 任一 CLI 子命令：
  1. 先对 `http://127.0.0.1:7420/api/v1/health` 做 150ms 探活，存活则直接复用；
  2. 未运行则对 `~/.taskhub/daemon.lock` 加 OS 级文件排他锁（Unix `flock` / Windows `LockFileEx`，防双端并发双起），二次探活仍不通时，以**独立脱离父进程组**方式（Unix `Setsid` / Windows `DETACHED_PROCESS | CREATE_NEW_PROCESS_GROUP`）拉起 `taskhub serve --daemon`；
  3. 写入 `~/.taskhub/daemon.json`（PID、端口、版本、启动时间），等 `/health` 就绪（≤2s）后放锁并继续原请求；
  4. 提供 `taskhub up` / `taskhub ui`（自拉起并打开浏览器）/ `taskhub down` / `taskhub status` 运维子命令。

### 9.2 执行器断联时的优雅降级

若极端情况下执行器无法连通 `taskhub`（如端口冲突、守护异常无法自拉起）：

- **未获授权期（`planning` / `pending_approval`）**：立刻停在只读态，绝不改任何代码；将计划草案落盘到 `.tasks/<GroupID>/<TaskID>/.pending_plan.json` 待恢复后补交。
- **已获授权施工期（`in_progress`）**：在已有 `approved_scope` 范围内把当前能完成的改动与本地自测做完（**绝不超清单、绝不擅自回滚**），将交付报告写盘并生成 `.tasks/<GroupID>/<TaskID>/.pending_submit.json` 暂存，随后干净停止并汇报现状。
- **挂钩等待期（`taskhub watch`）**：SSE 断线先做 60 秒指数退避重连（平滑抗过服务热重启）；60 秒仍不通则优雅退出并返回专用退出码 **`rc=125`（`SERVER_UNREACHABLE`）**，与 `rc=0`（收到裁决）和 `rc=124`（正常等待超时）严格区分，原对话保持现状绝不回滚。

### 9.3 启动自愈与全链路容灾（Crash & Reboot Recovery）

1. **SQLite 事务原子持久化**：全部状态流转、`approvals` 与 `events` 均在单事务 WAL 落盘，断电零半态。
2. **启动自动对账（Startup Reconciler）**：`taskhub serve` 每次重启自动幂等执行：
   - 清理失效 PID 的僵尸 `observers` 记录（看板准确刷新为 `⚪ 已休眠`）；
   - 检测上次是否在 `merging` 瞬间中断（存在残留 `MERGE_HEAD`），自动 `git merge --abort` 保护集成枝并将该任务安全退回 `pending_verify`；
   - 校验所有活跃任务的 `worktree_path` 磁盘存在性，异常项在看板醒目标警；
   - 扫描活跃任务目录中的 `.pending_submit.json` / `.pending_plan.json`（亦支持手动运行 `taskhub recover`），幂等补交断联期间暂存的成果。
3. **双端无痛断点续接**：
   - `dsh-taskhub-bridge` 自动指数退避重连 SSE；连回后 `taskhub` 自动补推未建会话的 `ready` 任务（`launch_session`）与处于已裁决态但 `detached` 的原会话唤醒指令（`wake_session`）；
   - Antigravity 侧只需一句恢复托管（`taskhub watch-group <GroupID> --role architect --since-seq 0`），自动拉回所有待审与待验队列；
   - Web 看板提供「容灾自检 / 补交暂存 / 重新唤醒休眠会话 / 清理残留 worktree / 重建 INDEX.md」一键操作。
