// Command taskhub 是 TaskHub 的唯一入口：服务端、CLI 与分角色 MCP Server 共用一个二进制。
package main

import (
	"fmt"
	"os"

	"github.com/744855705/agent-taskhub/core/internal/daemon"
	"github.com/744855705/agent-taskhub/core/internal/mcp"
)

// mcpNew 让 main 不直接依赖 mcp 包的构造细节（同时方便测试替换）。
func mcpNew(role, baseURL, token, architect string) (*mcp.Server, error) {
	return mcp.NewWithArchitect(mcp.Role(role), baseURL, token, architect, os.Stdin, os.Stdout)
}

// usage 是唯一的帮助文本（错误路径也打印它，避免两种口径漂移）。
const usage = `taskhub — 本地多智能体任务分发控制面

用法: taskhub <command> [args]

服务运维:
  serve [--listen 127.0.0.1:7420] 前台启动 HTTP/SSE 服务（缺省回环；跨机显式传 0.0.0.0:7420）
  install [--dir <dir>]           原生安装服务端二进制（默认 ~/.local/bin，幂等不降级）
  uninstall [--dir <dir>]         原生卸载服务端二进制（保留 ~/.taskhub 数据与令牌）
  version                         输出服务端版本号
  auth init [--key <key>] [--force]
                                  初始化/重置本机 Admin Key（明文只输出一次）
  auth session list|revoke <session-id>
                                  查看活跃管理员会话 / 吊销指定会话
  auth node list [--status <s>] [--role <r>] [--online <true|false>] [--q <text>]
  auth node approve <node-id> [--ttl <sec>]
  auth node pairing-code <node-id> [--role <r>] [--ttl <sec>]
  auth node rotate <node-id> [--ttl <sec>]
  auth node revoke <node-id>      节点授权 / 配对码 / 轮换 / 吊销
  git hook pre-receive            服务端 Go pre-receive Hook（Managed Git 裸仓直接调用）
  up                              确保守护进程在跑（必要时独立拉起）
  down                            按 daemon.json 的 PID 停止守护进程
  status                          输出守护进程与健康检查状态
  ui [--open]                     确保守护进程在跑并打印看板 URL
  recover                         容灾对账与离线暂存补交

任务组与双闸门:
  create-group --file <group.json>      注册 staged 任务组（architect.token）
  list-groups [--status <staged|running|done>] [--repo <path>]
                                        列出任务组（支持按状态与工作区过滤）
  group-info <group_id>                 查看任务组完整自包含详情（含 notes / manifest_path / tasks）
  group-notes <group_id> --notes <text> 修改任务组人类备注（title 锁定不可改）
  delete-group <group_id>               删除尚未启动的 staged 暂存组（architect.token）
  start-group <group_id> [--base-commit <sha>] [--git-user-name <name> --git-user-email <email>]
                                        启动任务组并开窗（前置校验 Git 提交身份；可选刷新暂存组基线）
  add-task <group_id> (--file <task.json> | --task-id <id> --title <t> --task-dir <dir> [--depends-on <csv>])
                                        动态追加任务（architect.token，不自动开窗）
  dispatch <group_id> [--task <task_id>] [--git-user-name <name> --git-user-email <email>]
                                        门控派发：前置校验 Git 身份并给 ready 任务开 worktree 推执行端
  task-info <task_id> [--role executor|architect]
                                        只读查看单任务全景（状态/最新计划原文/问题/提问/最近事件）
  claim <task_id> --executor <name> --session <id>
  submit-plan <task_id> (--file <plan.json> | --files <csv> --commands <csv> --summary <text> --rollback <text>)
                                        提交或修订计划（亦支持 JSON stdin；pending_approval 可直接修订重交）
  approve-plan <task_id> --reason <text>
  reject-plan <task_id> --reason <text>
  start-execution <task_id> --approval-id <id>
  progress <task_id> --message <text> [--role executor|architect]
                                        长任务里程碑进度汇报（不改状态，重置防停摆空闲计时）
  submit-verify <task_id> --report <path> --summary <text>
                                        提交或补交终验报告（pending_verify 合并前可直接补交）
  request-rework <task_id> --patch <path> --reason <text>
  approve-delivery <task_id> --summary <text> [--git-user-name <name> --git-user-email <email>]
  resolve-escalation <task_id> --action retry|cancel --reason <text>
  hold <task_id> [--reason <text>]      手动 Block（加人工前置闸门，未放行前不会进入执行）
  release <task_id> [--reason <text>]   手动放行人工前置闸门（上游就绪时自动转 ready）
  cancel <task_id> --reason <text>
  send <task_id> (--message <text> | --file <md>) [--mode auto|session|watch] [--issues <csv>] [--interrupt]
                                        架构师自由发消息（默认普通插话 steer；--interrupt 先强停死锁回合再发送）
  report <task_id>                      读取主仓 delivery_report.md 与问题账本
  issue add|resolve|list ...            问题登记表读写（自动同步进交付报告）
  ask <task_id> (--question <text> | --file <md>) [--options <csv>]
                                        执行端向架构师提问（亦支持 stdin，executor.token）
  questions <task_id> [--status pending|answered] [--role executor|architect]
                                        查询任务全部提问与答复记录
  answer <task_id> <question_id> (--answer <text> | --answers-json <json>) [--selected <csv>]
                                        架构师答复托管提问（architect.token）
  nudge <task_id> [--message <text>] [--interrupt]
                                        手动抽一下（architect.token；--interrupt 先强停死锁回合再抽动）
  interrupt <task_id> [--reason <text>] 纯强制急停（只停执行端当前卡死回合，不发新消息、不取消任务）
  intervene <task_id> --action <resume|reset|reassign|hard_block|cancel> [--reason <text>]
                                       5 档统一分级介入：resume/reset/reassign/hard_block/cancel
                                       [--interrupt-first] [--keep-session] [--executor ...] [--model ...]
                                       [--provider ...] [--effort ...] [--preserve-worktree] [--no-dispatch]
  reset-session <task_id> [--reason <text>] [--no-dispatch]
                                       intervene --action reset 的快捷别名（全新上下文重跑）
  session-state <task_id> [--role architect|executor]
                                        查询任务实时运行态（运行态/末条摘要/抽动计数）
  notify-test                           发送一条纯单向测试推送
  list-executors [--online]             列出已注册执行器（可只看在线；供选型查询）
  register-executor --id <id> [--name <name>] [--kind <kind>] [--capabilities <csv>]
                                        注册/续活执行器（能力：auto_session,steer,interrupt,question_modal,helper）
  pending-actions [--architect <id>]    按架构师作用域聚合未闭环待办

运维与可用性 (v0.1.1):
  doctor [--repo <path>]                一键体检（版本/守护可达与漂移/Token/数据库/git/执行器/配置）
  restart                               平滑重启守护进程（切换新版本二进制）
  logs [-n 200] [--local]               查看守护进程日志（默认走控制面，不可达或 --local 直读本地）
  prune [--older-than 30d] [--dry-run]  清理过期事件与 Helper 留痕（支持 30d / 720h）
  backup [--out <path>]                 在线热备份 taskhub.db（--out 省略写默认 backups/ 目录）
  config [show | set <key> <value>]     查看或修改统一配置（在线热更新，离线直接写盘）
  finish-group <group_id> [--target <branch>] [--strategy merge|squash|ff-only] [--delete-branch] [--git-user-name <name> --git-user-email <email>]
                                        将已 done 任务组的集成枝合入目标分支并收口

Helper 打杂助手（架构师专属）:
  helper inspect|review|test|triage --repo <path> --prompt <text> [选项]
                                        同步执行一次 Helper 调用（可选 --worktree/--focus-paths/--group/--task/--timeout）
  helper configure --executor <id> --model <id> [--provider <p>] --effort <level>
                                        校验并保存 Helper 路由
  helper route                         查询当前架构师的 Helper 路由
  helper list [--repo <path>] [--kind inspect|review|test|triage] [--group <gid>] [--limit 20]
                                        列出 Helper 运行记录
  helper show <run_id>                 查看单次 Helper 运行记录

监听与 MCP:
  watch <task_id> --since-seq <N> [--timeout 3600] [--reconnect-grace 60]
                                        退出码: 0 裁决 / 124 超时 / 125 不可达
  watch-group <group_id> --role architect [--since-seq 0] [--timeout 3600] [--architect <id>]
  mcp --role architect|executor [--architect <id>]
                                        stdio JSON-RPC 2.0 MCP Server

环境变量: TASKHUB_HOME (默认 ~/.taskhub) / TASKHUB_ADDR (默认 127.0.0.1:7420) /
          TASKHUB_URL (默认 http://<ADDR>) / TASKHUB_NO_AUTOSTART=1 禁止自动拉起 /
          TASKHUB_ARCHITECT_ID 架构师身份（可被任意子命令的 --architect 覆盖）
全局选项: --format json|pretty|table（默认 json；table 对列表类输出对齐 ASCII 表格）
`

// main 只做分发：每个子命令自己负责参数解析与 JSON 输出。
func main() {
	os.Exit(run(os.Args[1:]))
}

// run 是 main 的可测试内核。
func run(args []string) int {
	architectOverride = ""
	formatOverride = ""
	defer func() {
		architectOverride = ""
		formatOverride = ""
	}()
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, usage)
		return exitUsage
	}
	cleaned, architect, extractErr := extractArchitectFlag(args)
	if extractErr != nil {
		return fail(extractErr)
	}
	cleaned, format, formatErr := extractFormatFlag(cleaned)
	if formatErr != nil {
		return fail(formatErr)
	}
	architectOverride = architect
	formatOverride = format
	args = cleaned
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, usage)
		return exitUsage
	}
	command := args[0]
	rest := args[1:]
	switch command {
	case "serve":
		return cmdServe(rest)
	case "install":
		return cmdInstall(rest)
	case "uninstall":
		return cmdUninstall(rest)
	case "auth":
		return cmdAuth(rest)
	case "git":
		return cmdGit(rest)
	case "up":
		return cmdUp(rest)
	case "down":
		return cmdDown(rest)
	case "status":
		return cmdStatus(rest)
	case "ui":
		return cmdUI(rest)
	case "recover":
		return cmdRecover(rest)
	case "create-group":
		return cmdCreateGroup(rest)
	case "list-groups":
		return cmdListGroups(rest)
	case "group-info":
		return cmdGroupInfo(rest)
	case "group-notes":
		return cmdGroupNotes(rest)
	case "delete-group":
		return cmdDeleteGroup(rest)
	case "start-group":
		return cmdStartGroup(rest)
	case "add-task":
		return cmdAddTask(rest)
	case "dispatch":
		return cmdDispatch(rest)
	case "task-info":
		return cmdTaskInfo(rest)
	case "claim":
		return cmdClaim(rest)
	case "submit-plan":
		return cmdSubmitPlan(rest)
	case "approve-plan":
		return cmdApprovePlan(rest)
	case "reject-plan":
		return cmdRejectPlan(rest)
	case "start-execution":
		return cmdStartExecution(rest)
	case "progress":
		return cmdProgress(rest)
	case "submit-verify":
		return cmdSubmitVerify(rest)
	case "request-rework":
		return cmdRequestRework(rest)
	case "approve-delivery":
		return cmdApproveDelivery(rest)
	case "resolve-escalation":
		return cmdResolveEscalation(rest)
	case "hold":
		return cmdHoldTask(rest)
	case "release":
		return cmdReleaseTask(rest)
	case "cancel":
		return cmdCancelTask(rest)
	case "send":
		return cmdSend(rest)
	case "report":
		return cmdReport(rest)
	case "issue":
		return cmdIssue(rest)
	case "ask":
		return cmdAsk(rest)
	case "questions":
		return cmdQuestions(rest)
	case "answer":
		return cmdAnswer(rest)
	case "nudge":
		return cmdNudge(rest)
	case "interrupt":
		return cmdInterrupt(rest)
	case "intervene":
		return cmdIntervene(rest)
	case "reset-session":
		return cmdResetSession(rest)
	case "session-state":
		return cmdSessionState(rest)
	case "notify-test":
		return cmdNotifyTest(rest)
	case "list-executors":
		return cmdListExecutors(rest)
	case "register-executor":
		return cmdRegisterExecutor(rest)
	case "pending-actions":
		return cmdPendingActions(rest)
	case "doctor":
		return cmdDoctor(rest)
	case "restart":
		return cmdRestart(rest)
	case "logs":
		return cmdLogs(rest)
	case "prune":
		return cmdPrune(rest)
	case "backup":
		return cmdBackup(rest)
	case "config":
		return cmdConfig(rest)
	case "finish-group":
		return cmdFinishGroup(rest)
	case "helper":
		return cmdHelper(rest)
	case "watch":
		return cmdWatch(rest)
	case "watch-group":
		return cmdWatchGroup(rest)
	case "mcp":
		return cmdMCP(rest)
	case "version", "--version", "-v":
		return printJSON(map[string]any{"ok": true, "version": daemon.Version})
	case "help", "--help", "-h":
		fmt.Fprint(os.Stdout, usage)
		return exitOK
	}
	fmt.Fprintf(os.Stderr, "taskhub: unknown command %q\n%s", command, usage)
	return exitUsage
}
