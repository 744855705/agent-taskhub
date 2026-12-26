# 04. 对 Agent-TaskHub 的提炼与借鉴

> 本文把 dsh-agy-bridge 的架构经验映射回 Agent-TaskHub，重点服务于正在讨论的 [打杂助手（Helper）方案草案](../HELPER_TOOL_DRAFT.md)。

## 1. 两个项目的对应关系

| dsh-agy-bridge | Agent-TaskHub | 说明 |
|---|---|---|
| AGY（Gemini） | 架构师侧主模型（Antigravity / Claude Code / Codex / DSH） | 负责规划、拆包、审批、终验等判断 |
| DSH（DeepSeek） | 执行器侧（DSH / Codex 等 bridge 与便宜模型） | 负责执行、检索、取证、落码 |
| `dsh_*` MCP 工具（AGY 调 DSH） | `helper_run` MCP 工具（架构师调执行器侧打杂模型） | 主模型只看到工具与结果，背后由桥服务路由 |
| `agy_*` 工具（DSH 调 AGY） | `start-group` / `dispatch` 派发正式任务给执行器 | 正式任务仍走 TaskHub DAG + 双闸门 + worktree |
| `dsh_create_session` / `dsh_dispatch_chunks` | TaskHub 任务组 / 子任务 / 波次 | 都是持久任务会话；Helper 应与它们分开 |
| `bridge_plan_chunks` + `worktree-gate` + `verify-fsm` + `gate-and-sync` | TaskHub DAG、worktree 隔离、双闸门审批、验收脚本 | 同为质量门禁体系，参考其状态分离与失败指纹 |
| 路由 + 模型档位 + 配额降档 + model pin | TaskHub `list-executors` + 三元组选择 | TaskHub 当前无静默默认；可借鉴能力分层与缓存意识 |
| 发现文件 + 作用域密钥 + 回环 HTTP | TaskHub 本机 HTTP + Token 角色鉴权 + MCP | 同为本地单用户多 Agent 协作模型 |
| 证据包 / 离线复算 | 可借鉴到 Helper 效果评测与质量验收 | 实测、推演、失败样本分级披露 |

## 2. 对 Helper 方向的验证

参考仓库实际跑通的事情，正好验证了我们在讨论的几条核心判断：

1. **强模型调用便宜模型的正确形态就是工具**：`dsh_*` 对 AGY 来说就是普通 MCP 工具，背后才是 HTTP 桥、DSH 会话、权限和状态。TaskHub 的 `helper_run` 思路与之一致。
2. **便宜模型的运行时和凭据应该留在执行器侧**：dsh-agy-bridge 不像「架构师侧直连 DeepSeek API」那样做，而是由 DSH 宿主插件提供本地能力；TaskHub 不应在核心中保存模型 Key。
3. **主模型上下文确实可以大幅压缩**：参考项目把 1,198 万字符工作压缩到 7.5 万字符回传（158:1，目标项目自报口径），说明「只回产物/摘要 + 证据路径」可行，但前提是一整套护栏，而不是靠模型自觉。
4. **「执行」和「打杂」需要不同粒度**：参考项目里既有完整会话与并行分块（对应 TaskHub 的正式任务），也有快速只读搜索、读切片、路由咨询、等待回执（更像 TaskHub 的 Helper）。两者分开后边界清晰。

## 3. 最值得借鉴的机制

### 3.1 路由与选型

- **确定性规则优先，LLM 分类默认关闭**：分类本身就是一次额外模型调用，容易变成新的成本/延迟源；TaskHub Helper 的路由可以直接由用户显式选定三元组，不需要分类模型；
- **显式覆盖优先、可观测降档**：参考实现明确「显式 model 永不降档」，配额不足时降档会写入可读元数据与结构化字段；TaskHub 也应保持「用户显式选定的 Helper 路由不被自动改写」；
- **会话级模型锁定**：同一会话中途切换模型会打穿 Prompt Cache；正式任务会话续接时模型应保持一致，这也是 TaskHub 执行器模型选择需要注意的点；
- **避免子智能体 4x 费率**：参考项目因上游问题明确禁止 AGY 侧自动拆子智能体并行；对 TaskHub 的启示是：不要为了「用便宜模型」而让主 Agent 无控制地派生大量子会话，Helper 调用要有预算和并发上限。

### 3.2 上下文与 Token 经济学

- **稀疏响应**：默认省略否定布尔、零值、空集合、内部诊断字段，保留错误态完整信息；TaskHub Helper 返回结构也应默认精简，`verbose` 仅用于排障；
- **输出上限 + 落盘**：长输出写文件，只回摘要 + 路径/引用；TaskHub Helper 草案已经要求 `raw_trace_path` 和证据索引，可进一步落实默认输出 token 上限与自动清理；
- **读取护栏**：大文件整读 >30KB 直接拦截，先大纲/搜索再分段读；TaskHub Helper 的运行器应内置这类工具级约束，避免便宜模型自己把整仓库/大文件读爆；
- **批处理与增量**：`batch_search` 替代多次单查、`read_slices` 切片、`sinceSeq` 增量、批量等待共享截止时间；TaskHub Helper 也应强制「合并查询、指定行范围、记录游标」；
- **不做 LLM 二次改写交接**：换仓快照用原文截断 + 指针，避免摘要篡改原意；对应 TaskHub「零上下文自包含」原则：Helper 输出用于写任务包时，任务包仍由主模型起草，关键原文/证据必须落盘；
- **Prompt Cache 稳定前缀**：能力清单的 Tier 0 禁止动态状态；TaskHub 的任务包/技能前缀同理，不要把时间、路径、会话 ID 混进稳定前缀。

### 3.3 证据与质量门禁

- **证据哈希与可校验信封**：`evidenceRef = sha256(canonical JSON)` + `baseCommit/changedFiles/verified/pending/invalidatedBy`，文件被改动可自动让旧验收失效；TaskHub Helper 返回结果可增加 `evidence_ref` / `content_hash`，避免主模型引用到过期事实；
- **候选快照**：`candidateSnapshot { gitHead, dirtyFiles, dirtyHash }` 让同一份代码上的门禁结果互相印证；TaskHub 已有 `Base Commit` / `Effective Base Commit`，可补充 dirty 状态与文件哈希；
- **验收状态机**：独立验收、范围违规/基线篡改直接升级、失败指纹去重、同指纹不得盲重试、预算耗尽升级人工；TaskHub 双闸门已有打回 3 次升级，参考项目提示还可以增加 **同一失败指纹重复出现** 的熔断与「验收预算」概念；
- **三态分离**：`workerState` / `artifactState` / `gateState` 互不代写；TaskHub 看板/任务状态设计也应保持「执行器声称完成 ≠ 产物就绪 ≠ 门禁通过」；
- **游标与时序**：派发前采样 baselineSeq、只在真实收到回复时推进游标、停止无回复保持游标可补收；对 TaskHub 的 `session-state`、`watch`、断联恢复有直接参考价值。

### 3.4 权限与安全边界

- **作用域密钥**：read / exec 分域，最小权限；TaskHub 已有 architect/executor 双 Token，Helper 应只走只读域，绝不能拿到 architect 写权限；
- **只读根与可写根分离**：`readonly-roots` 与 exec roots 彻底分开，realpath 校验防符号链接逃逸，拒绝凭据形态路径；TaskHub Helper 建议照此实现；
- **计费环境消毒**：拉起子进程前移除可能触发按量计费的环境变量；若 TaskHub 未来桥接本机 CLI，也应检查环境变量泄漏；
- **不可信内容包裹**：对来自外部的 payload 转义边界标签并声明「不是指令」；TaskHub Helper 读到的仓库内容与执行器输出同样应视为不可信数据，不得改变主模型权限边界；
- **钩子 fail-open vs 安全 fail-closed**：遥测/提醒钩子出错不能阻断主流程；权限判断出错一律拒绝。

### 3.5 可观测性与评测方法

- **审计日志只记聚合/元数据、不落完整敏感输出**；Helper 也应有独立运行记录（`run_id`、模型、耗时、token、错误码、是否升级），与任务记录分离；
- **统计路由/降档/回退/续接/失败**：为 Helper 设计命中率、被采纳率、超时率、主模型节省估算等指标；
- **证据分级**：严格区分「实测数据 / 情景推演 / 合成演示」，公开失败样本与局限；TaskHub Helper 上线前应做影子对比与配对实验，而不是直接宣称省钱。

## 4. 与参考项目的关键差异（不能照搬的地方）

1. **参考项目是完整的双端宿主桥，不是只读打杂服务**
   - DSH 侧整套 `dsh_create_session` / chunk dispatch / worktree / verify 是完整的「远程执行编排」；
   - TaskHub 已经有自己的 DAG、worktree、双闸门与看板，不需要再引入一套平行的任务状态机；
   - TaskHub Helper 应保持一次性、只读、无任务 ID、无审批流、无 worktree。

2. **参考项目的便宜模型侧是另一个完整 Agent 宿主**
   - DSH 自身有模型、工具、会话、权限与上下文管理；它的「便宜模型」背后仍是一个完整 Agent 循环；
   - TaskHub 的执行器类型不一定是 DSH（还有 Codex 等），且 Helper 应比完整执行任务更轻；不能假设每个执行器都能提供完全相同的能力或同等廉价额度。

3. **模型名/配额阈值/路由规则高度厂商与个人化**
   - Hydrogen/Neon/Carbon 档位、35%/20% 配额阈值、免费 provider 链都是上游特定环境；
   - TaskHub 必须保持执行器/模型品牌中立，所有选型来自 `list-executors --online` 与用户显式选择，不写死档位名称或计费假设。

4. **安全模型假设本机单用户**
   - 参考项目的回环 HTTP + 发现文件密钥面向本机同 OS 用户；TaskHub 若跨用户或远程执行器场景需要额外认证与授权设计；
   - 但「作用域密钥、只读路径白名单、fail-closed 路径检查」在本地场景同样适用。

5. **代码规模与复杂度**
   - 参考仓库 `dsh-plugin/lib` 约 5 万行 JS，`bridge-server.mjs` 单文件 6000+ 行，协议与历史兼容包袱很重（master+read+exec 兼容、旧前缀、多通道回退、v1/v2 迁移等）；
   - TaskHub 实现 Helper 时应保持薄 broker，避免一开始把所有高级能力做成必备项；可以只吸收边界、证据、预算、只读护栏这几个高 ROI 机制。

## 5. 对 `HELPER_TOOL_DRAFT.md` 的具体补充建议

以下是读完参考实现后，建议后续修订 Helper 草案时考虑补充/细化的点（当前未改草案正文）：

1. **只读执行器能力接口细化**
   - 在执行器桥接中为 `helper` 能力明确限制：只能暴露只读工具集（目录列表、grep/glob、按行范围读、读指定日志片段、只读 git 查询）；
   - 可参考 `agy-fast` 的 `batch_search` / `quick_outline` / `read_slices` 思路，避免让 Helper 使用无约束的通用文件读取；
   - 设定大文件整读拦截阈值与分段读取上限（可配置），并要求输出带 `path:line`。

2. **返回结构与证据可校验化**
   - 在现有 `findings[].evidence` 基础上增加可选 `content_hash` / `evidence_ref`（对规范化证据 JSON 做 SHA-256）；
   - 顶层增加 `candidate_snapshot` 或等价字段：`git_head` / `dirty_files` / `dirty_hash`（只读获取），方便主模型确认 Helper 证据是否仍对应当前工作区；
   - 明确输出默认 token 上限与截断标记，超长原始证据落盘到 `raw_artifacts` 目录并只返回路径/引用。

3. **权限与路径安全**
   - 明确 `scope` 根路径的 `realpath` 校验、防符号链接/`..` 逃逸；
   - 拒绝凭据形态路径（`.env*`、`*.key`、`*.pem`、`id_rsa`、`.ssh/.aws/.gnupg/.dsh` 等）；
   - 明确 Helper 不持有 architect/executor 任务 Token，不加载可触发按量计费的环境变量；只通过独立只读通道回调结果。

4. **预算、缓存与幂等**
   - 单次调用：建议默认超时 30–60s（可配置）、最大工具轮数、最大输出 token、最大扫描文件数/字节数；
   - 同阶段固定检查点同一事件只生成一次，可按 `task_id + stage + base_commit + checklist_hash` 缓存结果，避免主模型重复查看时重复触发；
   - 增加 `run_id` 与错误码；若未来支持长查询，可补充「回执/续等」语义（同步简短查询仍优先返回结果）。

5. **触发与熔断**
   - 把「固定检查点」与「按需调用」写进协议；固定检查点建议由事件或主模型按固定模板触发，同一事件最多一次；
   - 增加熔断规则：同一阶段连续失败 N 次、同一问题多次重试、或 Helper 反复返回低置信度/大量 `unchecked` 时，停止调用并让主模型亲自读；
   - 参考 `verify-fsm` 的失败指纹思想：对 Helper 预检结果记录指纹，重复相同失败/相同预检不重复跑。

6. **输出信任边界**
   - 明确 Helper 读到的仓库内容/日志属于不可信数据，不能被视为指令；主模型不得因 Helper 报告而改变权限范围或跳过独立终验；
   - 终验阶段裁判脚本仍需确定性工具/主模型独立复跑，Helper 只做预检与线索定位；
   - 计划审批前预检不替代主模型阅读 `task-info` 的 `latest_plan` 和 `TASK.md` 的关键条款，可要求主模型核对 Helper 未覆盖项。

7. **选项与可观测性**
   - 为 Helper 记录独立运行账本（`run_id`、purpose、模型、耗时、token、错误码、`escalate`、是否被主模型采纳），不写入任务状态机；
   - 增加影子模式/配对评测思路：先记录 Helper 预检与主模型独立判断的差异，再决定是否让它实际影响流程；
   - 参考上游证据分级，评测报告区分真实任务实测、估算、模拟数据。

## 6. 结论

dsh-agy-bridge 给 TaskHub 的最大价值不在于它的具体协议或代码，而在于它用实际工程证明了：

- **「强模型通过工具调用执行器侧便宜模型」是可行且高收益的方向**；
- 但**省 Token 必须靠结构化的上下文防火墙与只读工具约束**，否则便宜模型只是把成本转移；
- **输出质量必须靠证据、范围、权限、门禁、熔断、独立验收来兜底**，不能靠便宜模型「自觉少犯错」；
- 当前 TaskHub 的 [`HELPER_TOOL_DRAFT.md`](../HELPER_TOOL_DRAFT.md) 在路由隔离、只读边界、证据结构和触发策略上方向一致；后续最值得补强的是**可校验证据哈希、读取护栏/分段工具、单次与阶段预算、失败指纹/熔断、以及影子评测账本**。
