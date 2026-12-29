(function () {
  "use strict";

  var EVENT_KEYS = ["escalated", "merge_conflict", "group_done", "manual_gate", "task_done", "pending_verify", "rework"];
  var SSE_EVENTS = [
    "group_created", "group_started", "group_done", "group_abandoned", "group_updated", "group_deleted", "task_claimed", "task_unlocked",
    "task_updated", "task_manual_held", "task_manual_released", "task_manual_gate_waiting", "task_progress",
    "plan_submitted", "plan_approved", "plan_rejected", "execution_started",
    "verify_submitted", "rework_requested", "merge_started", "merge_reverted", "task_done",
    "task_escalated", "task_cancelled", "wake_session", "launch_session", "cancel_session",
    "task_added", "task_dispatched", "architect_message", "issue_recorded", "issue_updated",
    "session_state_updated", "session_nudged", "session_stalled", "session_interrupted", "executor_question", "question_answered",
    "merge_task_created", "merge_task_dispatched", "merge_task_merged", "merge_task_conflict", "merge_task_failed", "task_branch_deleted"
  ];
  var STATUS_LABELS = {
    staged: "已登记", blocked: "阻塞", ready: "就绪", planning: "规划中",
    pending_approval: "待审批", plan_rejected: "计划被驳回", approved: "已授权",
    in_progress: "执行中", pending_verify: "待验收", rework: "返工中",
    merging: "合并中", done: "已完成", escalated: "需人工处理", cancelled: "已终止"
  };
  var DISPATCH_MODE_LABELS = { gated: "门控逐波推送", auto: "自动推送" };
  var MESSAGE_MODE_LABELS = { auto: "auto（自动选择通道）", session: "session（强制注入用户对话）" };
  var ISSUE_STATUS_LABELS = { open: "未处理", resolved: "已解决", wontfix: "不修（保留记录）" };
  var ISSUE_SOURCE_LABELS = { architect: "架构师", executor: "执行端" };
  var ISSUE_SEVERITY_LABELS = { blocker: "阻塞", suggestion: "建议", deferred: "延后" };
  var RUNTIME_LABELS = {
    unknown: "⚪ 未上报", running: "🟢 运行中", waiting_question: "🟡 等架构师答复",
    idle: "⚪ 空闲停摆", error: "🔴 停摆需介入", stalled: "🔴 停摆需介入", disconnected: "⚫ 桥接失联"
  };
  var QUESTION_STATUS_LABELS = { pending: "待答复", answered: "已答复", cancelled: "已取消", escalated: "需人工介入" };
  var QUESTION_SOURCE_LABELS = { bridge_modal: "弹窗拦截", cli_ask: "执行端提问" };
  var requestSeq = { board: 0, drawer: 0, groupDrawer: 0, notifier: 0, deliveries: 0, health: 0, issues: 0, runtime: 0 };
  var requestSeq = { board: 0, drawer: 0, groupDrawer: 0, notifier: 0, deliveries: 0, health: 0, issues: 0, runtime: 0, helperRuns: 0, helperDetail: 0, metrics: 0 };
  // boardIssueLimit 限制看板预取问题账本的并发面：本地控制台任务量有限，
  // 但仓库很多时仍要防止一次刷新打爆 SQLite 读连接。
  var boardIssueLimit = 60;
  var boardRuntimeLimit = 60;
  var GROUP_STATUS_LABELS = {
    staged: "📦 已暂存·待启动", running: "🟢 进行中", done: "✅ 已完成", abandoned: "⛔ 已终止"
  };
  var state = {
    groups: [], tasks: [], observers: [], notifierConfig: null, groupRecoveries: {},
    selectedTaskId: null, drawerTask: null, drawerGroup: null,
    qrScode: "", qrPollTimer: null, qrPolling: false,
    aibotTargetPollTimer: null, aibotTargetPolling: false, aibotHadTarget: false,
    refreshTimer: null, toastTimer: null, eventSource: null,
    activeTab: "board", issues: [], runtimeByTask: {},
    issueBusy: false, messageBusy: false, nudgeBusy: false, questionBusy: false,
    groupStatusFilter: "active", repoFilter: "", datePreset: "all", dateFrom: "", dateTo: "", groupSearch: "",
    architectFilter: "", executorFilter: "", executors: [], executorsError: "", executorStatusTab: "online",
    editingNotesGroupId: "", notesBusy: false, expandedDoneGroups: {},
    selectedGroupId: null, taskNotesBusy: false, groupDetailNotesBusy: false,
    groupDetailData: null, taskDetailBundle: null, groupDiffData: null, groupMetricsData: null,
    groupDocTab: "design", taskDocTab: "design", docRawMode: {},
    manualGateBusy: false
  };
  // Helper 助手页签状态：路由、历史筛选与全量留痕复核缓存。
  state.helperArchitect = "antigravity";
  state.helperRoute = null;
  state.helperRouteError = "";
  state.helperArchitectIds = [];
  state.helperRuns = [];
  state.helperRunsError = "";
  state.helperKindFilter = "all";
  state.helperStatusFilter = "";
  state.helperRepoFilter = "";
  state.helperGroupFilter = "";
  state.helperGroupTimer = null;
  state.helperSelectedRunId = "";
  state.helperRunDetail = null;
  state.helperDetailTab = "result";
  state.helperArtifacts = {};
  state.helperActiveRaw = "";

  function byId(id) {
    return document.getElementById(id);
  }

  function escapeHtml(value) {
    return String(value == null ? "" : value)
      .split("&").join("&amp;")
      .split("<").join("&lt;")
      .split(">").join("&gt;")
      .split(String.fromCharCode(34)).join("&quot;")
      .split(String.fromCharCode(39)).join("&#39;");
  }

  function splitList(raw) {
    var seen = {};
    var out = [];
    String(raw || "").split(/[\n,，;；]+/).forEach(function (part) {
      var item = part.trim();
      if (item && !seen[item]) {
        seen[item] = true;
        out.push(item);
      }
    });
    return out;
  }

  function formatTime(value) {
    var text = String(value == null ? "" : value);
    if (!text) {
      return "—";
    }
    var date = new Date(text);
    if (isNaN(date.getTime())) {
      return text;
    }
    return date.toLocaleString("zh-CN", { hour12: false });
  }

  function formatUptime(seconds) {
    var total = Math.max(0, Number(seconds) || 0);
    var days = Math.floor(total / 86400);
    var hours = Math.floor((total % 86400) / 3600);
    var minutes = Math.floor((total % 3600) / 60);
    var secs = Math.floor(total % 60);
    var parts = [];
    if (days > 0) { parts.push(days + " 天"); }
    if (hours > 0) { parts.push(hours + " 小时"); }
    if (minutes > 0) { parts.push(minutes + " 分"); }
    if (secs > 0 || parts.length === 0) { parts.push(secs + " 秒"); }
    return parts.join(" ");
  }

  function statusLabel(status) {
    return STATUS_LABELS[status] || status || "未知";
  }

  function statusClass(status) {
    switch (status) {
      case "escalated": return "escalated";
      case "pending_approval":
      case "pending_verify": return "pending";
      case "in_progress":
      case "merging": return "running";
      case "done": return "done";
      case "cancelled": return "cancelled";
      default: return "ready";
    }
  }

  function dispatchModeLabel(mode) {
    return DISPATCH_MODE_LABELS[mode] || DISPATCH_MODE_LABELS.gated;
  }

  // effectiveBase 复用后端口径：任务未记录链式基线时回退任务组 Base Commit，
  // 保证卡片与抽屉永远给出一个可用基线而不是空值。
  function effectiveBase(task, group) {
    var own = String((task && task.effective_base_commit) || "").trim();
    if (own) { return own; }
    return String((group && group.base_commit) || "");
  }

  function issueLabel(labels, value, fallback) {
    var key = String(value == null ? "" : value);
    return labels[key] || key || fallback;
  }

  // openIssues 只统计 open 状态：resolved / wontfix 属于已闭环记录，
  // 继续算进「未处理」会让看板永远显示有告警。
  function openIssues(list) {
    return (Array.isArray(list) ? list : []).filter(function (issue) {
      return String(issue.status || "") === "open";
    });
  }

  function issuesForTask(taskId) {
    return state.issues.filter(function (issue) {
      return String(issue.task_id || "") === String(taskId || "");
    });
  }

  function runtimeForTask(taskId) {
    return state.runtimeByTask[String(taskId || "")] || null;
  }

  function runtimeKey(runtime) {
    if (!runtime) { return "unknown"; }
    var status = String(runtime.runtime_status || "unknown");
    if (status === "disconnected") { return "disconnected"; }
    if (runtime.stalled_emitted && status !== "waiting_question") { return "stalled"; }
    return RUNTIME_LABELS[status] ? status : "unknown";
  }

  function isTerminalTask(taskStatus) {
    return taskStatus === "done" || taskStatus === "cancelled";
  }

  function runtimeBadgeHtml(runtime, taskStatus) {
    if (isTerminalTask(taskStatus)) {
      var raw = runtime ? String(runtime.runtime_status || "") : "";
      if (raw === "running") {
        return '<span class="runtime-badge runtime-running">🟢 收尾归档中</span>';
      }
      return '<span class="runtime-badge runtime-unknown">✅ 会话已收尾</span>';
    }
    var key = runtimeKey(runtime);
    return '<span class="runtime-badge runtime-' + escapeHtml(key) + '">' + escapeHtml(RUNTIME_LABELS[key]) + '</span>';
  }

  function runtimeNudgeHtml(runtime) {
    var count = Number(runtime && runtime.nudge_count) || 0;
    return '<span class="runtime-nudge">已轻推 ' + escapeHtml(count) + '/2</span>';
  }

  function parseJsonList(value) {
    if (Array.isArray(value)) { return value; }
    if (typeof value !== "string" || !value.trim()) { return []; }
    try {
      var parsed = JSON.parse(value);
      return Array.isArray(parsed) ? parsed : [];
    } catch (err) {
      return [];
    }
  }

  function questionStatusClass(status) {
    switch (status) {
      case "answered": return "done";
      case "cancelled": return "cancelled";
      case "escalated": return "escalated";
      case "pending": return "pending";
      default: return "ready";
    }
  }

  // dispatchableTasks 判定「可门控推送」：仅有前置已满足的 ready 任务，
  // 且尚未建树（worktree_path 为空）才算待在门外，避免重复开树。
  function dispatchableTasks(groupId) {
    return state.tasks.filter(function (task) {
      return task.group_id === groupId &&
        task.status === "ready" &&
        !String(task.worktree_path || "").trim();
    });
  }

  var INTERVENE_LADDER_TEXT = "1m → 5m → 10m → 15m → 30m → 60m";

  function recoveryForGroup(groupId) {
    var map = state.groupRecoveries || {};
    return map[groupId] || null;
  }

  function recoveryStateLabel(value) {
    switch (String(value || "")) {
      case "active": return "梯度恢复中";
      case "exhausted": return "6 档耗尽 · 全线暂停";
      case "quota_paused": return "额度耗尽 · 暂停待人工";
      default: return String(value || "恢复中");
    }
  }

  function recoveryAttachedIds(rec) {
    if (!rec || !Array.isArray(rec.attached_tasks)) { return []; }
    return rec.attached_tasks.map(function (item) { return item && item.task_id; }).filter(Boolean);
  }

  function groupNeedsIntervention(groupId) {
    if (recoveryForGroup(groupId)) { return true; }
    return state.tasks.some(function (task) {
      return task.group_id === groupId && task.status === "escalated";
    });
  }

  function groupInterventionTaskId(groupId) {
    var ids = recoveryAttachedIds(recoveryForGroup(groupId));
    if (ids.length) { return ids[0]; }
    var escalated = state.tasks.find(function (task) {
      return task.group_id === groupId && task.status === "escalated";
    });
    return escalated ? escalated.task_id : "";
  }

  function recoverySummaryHtml(rec) {
    if (!rec) { return ""; }
    var parts = [];
    parts.push(`<span class="recovery-state-badge">⚙ 组级恢复：${escapeHtml(recoveryStateLabel(rec.state))}</span>`);
    if (rec.reason) { parts.push(`<span>原因：${escapeHtml(rec.reason)}</span>`); }
    if (rec.state === "active") {
      parts.push(`<span>当前档位：第 ${Number(rec.tier || 0) + 1} 档 / ${escapeHtml(INTERVENE_LADDER_TEXT)}</span>`);
    }
    if (rec.next_attempt_at) { parts.push(`<span>下次尝试：${escapeHtml(formatTime(rec.next_attempt_at))}</span>`); }
    var ids = recoveryAttachedIds(rec);
    if (ids.length) {
      parts.push(`<span>挂靠任务：${ids.map(function (id) { return "<code>" + escapeHtml(id) + "</code>"; }).join("、")}</span>`);
    }
    return `<div class="group-recovery-strip">${parts.join("")}</div>`;
  }

  async function api(path, options) {
    var opts = Object.assign({ credentials: "same-origin" }, options || {});
    var headers = Object.assign({}, opts.headers || {});
    if (opts.body !== undefined && opts.body !== null && typeof opts.body !== "string") {
      headers["Content-Type"] = "application/json";
      opts.body = JSON.stringify(opts.body);
    }
    opts.headers = headers;
    var response = await fetch(path, opts);
    var raw = await response.text();
    var payload = null;
    if (raw) {
      try {
        payload = JSON.parse(raw);
      } catch (err) {
        payload = null;
      }
    }
    if (!response.ok) {
      var info = payload && payload.error ? payload.error : {};
      var message = info.message || ("请求失败（状态码 " + response.status + "）");
      var code = info.code ? " [" + info.code + "]" : "";
      var httpError = new Error(message + code);
      httpError.status = response.status;
      httpError.code = info.code || "";
      throw httpError;
    }
    if (raw && payload === null) {
      throw new Error("响应不是合法 JSON");
    }
    return payload;
  }

  function showNotice(id, message, kind) {
    var el = byId(id);
    if (!el) { return; }
    el.textContent = message;
    el.classList.remove("hidden", "ok", "error");
    el.classList.add(kind === "ok" ? "ok" : "error");
  }

  function hideNotice(id) {
    var el = byId(id);
    if (!el) { return; }
    el.classList.add("hidden");
    el.textContent = "";
  }

  function showToast(message, kind) {
    var el = byId("toast");
    if (!el) { return; }
    el.textContent = message;
    el.classList.remove("hidden", "toast-ok", "toast-error");
    el.classList.add(kind === "error" ? "toast-error" : "toast-ok");
    if (state.toastTimer) { window.clearTimeout(state.toastTimer); }
    state.toastTimer = window.setTimeout(function () {
      el.classList.add("hidden");
      state.toastTimer = null;
    }, 4200);
  }

  function setSSEStatus(kind) {
    var el = byId("sse-status");
    if (!el) { return; }
    el.classList.remove("status-live", "status-warn", "status-wait");
    if (kind === "live") {
      el.textContent = "SSE 实时刷新中";
      el.classList.add("status-live");
    } else if (kind === "retry") {
      el.textContent = "SSE 重连中…";
      el.classList.add("status-warn");
    } else {
      el.textContent = "SSE 连接中…";
      el.classList.add("status-wait");
    }
  }

  function connectSSE() {
    if (typeof EventSource === "undefined") {
      setSSEStatus("retry");
      return;
    }
    var es = new EventSource("/api/v1/events/ui");
    state.eventSource = es;
    var onEvent = function () {
      setSSEStatus("live");
      scheduleBoardRefresh();
    };
    SSE_EVENTS.forEach(function (name) {
      es.addEventListener(name, onEvent);
    });
    es.onopen = function () { setSSEStatus("live"); };
    es.onerror = function () { setSSEStatus("retry"); };
  }

  function scheduleBoardRefresh() {
    if (state.refreshTimer) { return; }
    state.refreshTimer = window.setTimeout(function () {
      state.refreshTimer = null;
      void loadBoard();
      if (state.activeTab === "board") { void loadOverviewMetrics(); }
      if (state.activeTab === "notify") { void loadDeliveries(); }
    }, 240);
  }

  async function loadBoard() {
    var seq = ++requestSeq.board;
    try {
      var results = await Promise.all([
        api("/api/v1/groups"),
        api("/api/v1/tasks"),
        api("/api/v1/observers"),
        api("/api/v1/executors").catch(function () { return null; })
      ]);
      if (seq !== requestSeq.board) { return; }
      state.groups = results[0] && Array.isArray(results[0].groups) ? results[0].groups : [];
      state.groupRecoveries = results[0] && results[0].recoveries ? results[0].recoveries : {};
      state.tasks = results[1] && Array.isArray(results[1].tasks) ? results[1].tasks : [];
      state.observers = results[2] && Array.isArray(results[2].observers) ? results[2].observers : [];
      if (results[3] && Array.isArray(results[3].executors)) {
        state.executors = results[3].executors;
        state.executorsError = "";
      } else {
        state.executorsError = "执行器列表加载失败，请点击「刷新执行器」重试";
      }
      hideNotice("board-error");
      renderRepoFilter();
      renderBoard();
      void loadBoardIssues(seq);
      void loadBoardRuntime(seq);
      if (state.selectedTaskId) { void refreshDrawer(state.selectedTaskId, true); }
      if (state.selectedGroupId) { void refreshGroupDrawer(state.selectedGroupId, true); }
    } catch (err) {
      if (seq !== requestSeq.board) { return; }
      showNotice("board-error", "看板加载失败：" + err.message, "error");
    }
  }

  // loadBoardIssues 为当前可见任务预取问题账本，供卡片展示「未处理问题」。
  //
  // 失败一律降级为「无问题」而不是弹错：问题账本只是看板增强信息，
  // 不能因为它拉取失败就让整块任务全景变成错误态。
  async function loadBoardIssues(boardSeq) {
    var seq = ++requestSeq.issues;
    var visible = visibleGroups().map(function (group) { return group.group_id; });
    var targets = state.tasks.filter(function (task) {
      return visible.indexOf(task.group_id) !== -1;
    }).slice(0, boardIssueLimit);
    if (!targets.length) {
      state.issues = [];
      if (seq === requestSeq.issues && boardSeq === requestSeq.board) { renderBoard(); }
      return;
    }
    var collected = [];
    var results = await Promise.all(targets.map(function (task) {
      return api("/api/v1/tasks/" + encodeURIComponent(task.task_id) + "/issues").catch(function () {
        return null;
      });
    }));
    results.forEach(function (payload) {
      if (payload && Array.isArray(payload.issues)) {
        Array.prototype.push.apply(collected, payload.issues);
      }
    });
    if (seq !== requestSeq.issues || boardSeq !== requestSeq.board) { return; }
    state.issues = collected;
    renderBoard();
  }

  // loadBoardRuntime 为带会话的可见任务预取运行态，供卡片与抽屉显示徽章和抽动计数。
  // 单任务失败静默降级，不影响看板主体刷新。
  async function loadBoardRuntime(boardSeq) {
    var seq = ++requestSeq.runtime;
    var visible = visibleGroups().map(function (group) { return group.group_id; });
    var targets = state.tasks.filter(function (task) {
      return visible.indexOf(task.group_id) !== -1 && String(task.session_id || "").trim() !== "";
    }).slice(0, boardRuntimeLimit);
    if (!targets.length) {
      state.runtimeByTask = {};
      if (seq === requestSeq.runtime && boardSeq === requestSeq.board) { renderBoard(); }
      return;
    }
    var results = await Promise.all(targets.map(function (task) {
      return api("/api/v1/tasks/" + encodeURIComponent(task.task_id) + "/session-state").catch(function () {
        return null;
      });
    }));
    if (seq !== requestSeq.runtime || boardSeq !== requestSeq.board) { return; }
    var collected = {};
    results.forEach(function (payload, index) {
      if (payload && payload.state) { collected[targets[index].task_id] = payload.state; }
    });
    state.runtimeByTask = collected;
    renderBoard();
  }

  // parseScopeCheckJson 解析任务持久化的 Scope/Guardrail 校验 JSON，脏值返回 null。
  function parseScopeCheckJson(raw) {
    if (!raw) { return null; }
    if (typeof raw === "object") { return raw; }
    if (typeof raw !== "string" || !raw.trim()) { return null; }
    try {
      var parsed = JSON.parse(raw);
      return parsed && typeof parsed === "object" ? parsed : null;
    } catch (err) {
      return null;
    }
  }

  // aggregateScopeCheck 把组内各任务最近一次 Scope 校验结果聚合成组级徽标数据。
  function aggregateScopeCheck(tasks) {
    var list = Array.isArray(tasks) ? tasks : [];
    var checked = false;
    var passed = true;
    var outOfScope = [];
    var guardrails = [];
    list.forEach(function (task) {
      var parsed = parseScopeCheckJson(task && task.scope_check_json);
      if (!parsed || !parsed.checked) { return; }
      checked = true;
      if (parsed.passed === false) { passed = false; }
      (Array.isArray(parsed.out_of_scope_files) ? parsed.out_of_scope_files : []).forEach(function (file) {
        if (outOfScope.indexOf(file) === -1) { outOfScope.push(file); }
      });
      (Array.isArray(parsed.guardrail_violations) ? parsed.guardrail_violations : []).forEach(function (file) {
        if (guardrails.indexOf(file) === -1) { guardrails.push(file); }
      });
    });
    if (!checked) { return null; }
    if (outOfScope.length || guardrails.length) { passed = false; }
    return {
      checked: true,
      passed: passed,
      out_of_scope_files: outOfScope,
      guardrail_violations: guardrails
    };
  }

  async function loadOverviewMetrics() {
    var box = byId("metrics-overview-body");
    if (!box) { return; }
    var seq = ++requestSeq.metrics;
    try {
      var payload = await api("/api/v1/metrics");
      if (seq !== requestSeq.metrics) { return; }
      var metrics = payload && payload.metrics ? payload.metrics : null;
      if (window.TaskHubModules && typeof window.TaskHubModules.renderOverviewMetrics === "function") {
        window.TaskHubModules.renderOverviewMetrics(box, metrics);
      } else {
        box.innerHTML = `<p class="muted">效能度量模块未加载。</p>`;
      }
    } catch (err) {
      if (seq !== requestSeq.metrics) { return; }
      box.innerHTML = `<p class="muted">效能度量加载失败：${escapeHtml(err.message)}</p>`;
    }
  }

  function renderGroupInsights(detail) {
    var group = detail.group || {};
    var tasks = Array.isArray(detail.tasks) ? detail.tasks : [];
    var dagBox = byId("group-page-dag-body");
    if (dagBox) {
      if (window.TaskHubModules && typeof window.TaskHubModules.renderGroupDagSvg === "function") {
        window.TaskHubModules.renderGroupDagSvg(dagBox, group, tasks, function (taskId) {
          openTaskPage(taskId, true);
        });
      } else {
        dagBox.innerHTML = `<p class="muted">DAG 模块未加载。</p>`;
      }
    }
    var metricsBox = byId("group-page-metrics-body");
    if (metricsBox) {
      var metrics = state.groupMetricsData || detail.metrics || null;
      if (window.TaskHubModules && typeof window.TaskHubModules.renderGroupMetrics === "function") {
        window.TaskHubModules.renderGroupMetrics(metricsBox, metrics);
      } else {
        metricsBox.innerHTML = `<p class="muted">度量模块未加载。</p>`;
      }
    }
    var diffBox = byId("group-page-diff-body");
    if (diffBox) {
      if (window.TaskHubModules && typeof window.TaskHubModules.renderPatchDiff === "function") {
        window.TaskHubModules.renderPatchDiff(diffBox, state.groupDiffData, aggregateScopeCheck(tasks));
      } else {
        diffBox.innerHTML = `<p class="muted">Diff 模块未加载。</p>`;
      }
    }
  }

  function repoBaseName(repo) {
    var clean = String(repo || "").replace(/[\\/]+$/, "");
    var parts = clean.split(/[\\/]/);
    return parts[parts.length - 1] || clean || "未命名工作区";
  }

  function repoLabel(repo) {
    var clean = String(repo || "").replace(/[\\/]+$/, "");
    return repoBaseName(clean) + " · " + clean;
  }

  function pad2(n) {
    return n < 10 ? "0" + n : String(n);
  }

  function formatLocalYMD(dateObj) {
    return dateObj.getFullYear() + "-" + pad2(dateObj.getMonth() + 1) + "-" + pad2(dateObj.getDate());
  }

  function groupDateYMD(group) {
    var gid = String(group && group.group_id || "").trim();
    var m = /^G(\d{2})(\d{2})(\d{2})-/.exec(gid);
    if (m) {
      return "20" + m[1] + "-" + m[2] + "-" + m[3];
    }
    var raw = String(group && group.created_at || "").trim();
    if (!raw) { return ""; }
    var parsed = new Date(raw);
    if (!Number.isNaN(parsed.getTime())) {
      return formatLocalYMD(parsed);
    }
    var iso = /^(\d{4}-\d{2}-\d{2})/.exec(raw);
    return iso ? iso[1] : "";
  }

  function dateMatchesFilter(ymd) {
    if (state.dateFrom || state.dateTo) {
      if (!ymd) { return false; }
      if (state.dateFrom && ymd < state.dateFrom) { return false; }
      if (state.dateTo && ymd > state.dateTo) { return false; }
      return true;
    }
    if (!state.datePreset || state.datePreset === "all") { return true; }
    if (!ymd) { return false; }
    var now = new Date();
    var endYmd = formatLocalYMD(now);
    var days = state.datePreset === "today" ? 0
      : state.datePreset === "3d" ? 2
      : state.datePreset === "7d" ? 6
      : state.datePreset === "30d" ? 29 : -1;
    if (days < 0) { return true; }
    var start = new Date(now.getFullYear(), now.getMonth(), now.getDate() - days);
    return ymd >= formatLocalYMD(start) && ymd <= endYmd;
  }

  function sortedUniqueValues(values) {
    var seen = {};
    var out = [];
    (Array.isArray(values) ? values : []).forEach(function (raw) {
      var value = String(raw == null ? "" : raw).trim();
      if (value && !Object.prototype.hasOwnProperty.call(seen, value)) {
        seen[value] = true;
        out.push(value);
      }
    });
    return out.sort();
  }

  function groupMatchesExecutor(group, executorId) {
    if (String(group && group.default_executor || "").trim() === executorId) { return true; }
    return state.tasks.some(function (task) {
      return task.group_id === (group && group.group_id) && String(task.target_executor || "").trim() === executorId;
    });
  }

  function taskTargetExecutor(task, group) {
    var target = String(task && task.target_executor || "").trim();
    if (target) { return target; }
    var fallback = String(group && group.default_executor || "").trim();
    return fallback || "默认路由";
  }

  function isTerminalGroupStatus(st) { return st === "done" || st === "abandoned"; }

  function groupStatusBadgeClass(status) {
    if (status === "done" || status === "abandoned") { return status; }
    if (status === "running") { return "in-progress"; }
    return "staged";
  }

  function matchesGroupBaseFilters(group, includeStatus) {
    if (state.repoFilter && group.repo_path !== state.repoFilter) { return false; }
    if (state.architectFilter && String(group.owner_architect || "").trim() !== state.architectFilter) { return false; }
    if (state.executorFilter && !groupMatchesExecutor(group, state.executorFilter)) { return false; }
    if (!dateMatchesFilter(groupDateYMD(group))) { return false; }
    if (state.groupSearch) {
      var needle = state.groupSearch.toLowerCase();
      var hay = [group.group_id, group.title, group.notes, group.repo_path, groupDateYMD(group)].join(" ").toLowerCase();
      if (hay.indexOf(needle) === -1) { return false; }
    }
    if (!includeStatus) { return true; }
    var st = String(group.status || "staged");
    if (state.groupStatusFilter === "all") { return true; }
    if (state.groupStatusFilter === "active") { return !isTerminalGroupStatus(st); }
    return st === state.groupStatusFilter;
  }

  function renderRepoFilter() {
    var select = byId("repo-filter");
    var pillBox = byId("repo-pills");
    var repoCounts = {};
    var repos = [];
    state.groups.forEach(function (group) {
      if (group.repo_path) {
        if (!Object.prototype.hasOwnProperty.call(repoCounts, group.repo_path)) {
          repos.push(group.repo_path);
          repoCounts[group.repo_path] = 0;
        }
        if (state.groupStatusFilter === "all" || (state.groupStatusFilter === "active" ? !isTerminalGroupStatus(group.status) : group.status === state.groupStatusFilter)) {
          repoCounts[group.repo_path] += 1;
        }
      }
    });
    repos.sort();
    if (state.repoFilter && repos.indexOf(state.repoFilter) === -1) {
      state.repoFilter = "";
    }
    if (select) {
      select.innerHTML = `<option value="">全部工作区</option>` + repos.map(function (repo) {
        return `<option value="${escapeHtml(repo)}">${escapeHtml(repoLabel(repo))}</option>`;
      }).join("");
      select.value = state.repoFilter;
    }
    if (pillBox) {
      var pills = [`<button type="button" class="pill-btn${state.repoFilter === "" ? " active" : ""}" data-repo-pill="">全部工作区</button>`];
      repos.forEach(function (repo) {
        var active = state.repoFilter === repo ? " active" : "";
        pills.push(`<button type="button" class="pill-btn${active}" data-repo-pill="${escapeHtml(repo)}" title="${escapeHtml(repo)}">${escapeHtml(repoBaseName(repo))} <span class="pill-count">${escapeHtml(repoCounts[repo] || 0)}</span></button>`);
      });
      pillBox.innerHTML = pills.join("");
    }
  }

  function executorProfileInfoShown(name, profile) {
    if (!name || !profile) { return false; }
    var lowerName = name.toLowerCase();
    var lowerProfile = profile.toLowerCase();
    var markers = ["(" + lowerProfile + ")", "[" + lowerProfile + "]", "[profile:" + lowerProfile + "]", "profile:" + lowerProfile];
    for (var i = 0; i < markers.length; i++) {
      if (lowerName.indexOf(markers[i]) !== -1) { return true; }
    }
    return false;
  }

  function executorDisplayLabel(record) {
    var executorId = String(record && record.executor_id || "").trim();
    var name = String(record && record.display_name || "").trim();
    var profile = String(record && record.profile || "").trim();
    var label = name && name !== executorId ? name + " · " + executorId : (name || executorId);
    if (profile && !executorProfileInfoShown(name, profile)) {
      label = name && name !== executorId
        ? name + " [profile:" + profile + "] · " + executorId
        : label + " [profile:" + profile + "]";
    }
    return label;
  }

  function executorOptionLabel(executorId) {
    var record = state.executors.find(function (item) { return String(item.executor_id || "") === executorId; });
    return executorDisplayLabel(record ? record : { executor_id: executorId });
  }

  function renderAssignmentFilters() {
    var architectSelect = byId("filter-architect");
    var executorSelect = byId("filter-executor");
    var architects = sortedUniqueValues(state.groups.map(function (group) { return group.owner_architect; }));
    var executors = sortedUniqueValues(
      state.groups.map(function (group) { return group.default_executor; })
        .concat(state.tasks.map(function (task) { return task.target_executor; }))
        .concat(state.executors.map(function (record) { return record.executor_id; }))
    );
    if (state.architectFilter && architects.indexOf(state.architectFilter) === -1) {
      state.architectFilter = "";
    }
    if (state.executorFilter && executors.indexOf(state.executorFilter) === -1) {
      state.executorFilter = "";
    }
    if (architectSelect) {
      architectSelect.innerHTML = `<option value="">全部架构师</option>` + architects.map(function (id) {
        return `<option value="${escapeHtml(id)}">${escapeHtml(id)}</option>`;
      }).join("");
      architectSelect.value = state.architectFilter;
    }
    if (executorSelect) {
      executorSelect.innerHTML = `<option value="">全部执行器</option>` + executors.map(function (id) {
        return `<option value="${escapeHtml(id)}">${escapeHtml(executorOptionLabel(id))}</option>`;
      }).join("");
      executorSelect.value = state.executorFilter;
    }
  }

  function capabilityBadges(capabilities) {
    var declared = capabilities && typeof capabilities === "object" ? capabilities : {};
    var defs = [
      { key: "auto_session", label: "自动开窗" },
      { key: "steer", label: "插话" },
      { key: "interrupt", label: "强停" },
      { key: "question_modal", label: "弹窗" },
      { key: "helper", label: "Helper" }
    ];
    return defs.map(function (def) {
      var on = !!declared[def.key];
      var stateText = on ? "已声明" : "未声明";
      return `<span class="cap-badge ${on ? "cap-on" : "cap-off"}" data-capability="${escapeHtml(def.key)}" title="${escapeHtml(def.key)} · ${stateText}">${escapeHtml(def.label)}</span>`;
    }).join("");
  }

  function isExecutorUnauthorized(record) {
    var authStatus = String((record && record.auth_status) || "").trim().toLowerCase();
    return authStatus === "pending" || authStatus === "revoked";
  }

  function renderExecutorStrip() {
    var box = byId("executor-strip");
    if (!box) { return; }
    var list = Array.isArray(state.executors) ? state.executors : [];
    var unauthorizedList = list.filter(function (record) { return isExecutorUnauthorized(record); });
    var onlineList = list.filter(function (record) { return !isExecutorUnauthorized(record) && String(record && record.status || "") === "online"; });
    var offlineList = list.filter(function (record) { return !isExecutorUnauthorized(record) && String(record && record.status || "") !== "online"; });
    var statusTab = state.executorStatusTab === "offline"
      ? "offline"
      : (state.executorStatusTab === "unauthorized" ? "unauthorized" : "online");
    var visibleList = statusTab === "offline"
      ? offlineList
      : (statusTab === "unauthorized" ? unauthorizedList : onlineList);
    var headHtml = `<div class="executor-strip-head">
      <div>
        <div class="executor-title-row">
          <h3>🛰️ 执行器在线状态</h3>
          <div class="executor-status-tabs" role="tablist" aria-label="执行器在线、未授权与离线切换">
            <button type="button" class="executor-status-tab${statusTab === "online" ? " active" : ""}" role="tab" aria-selected="${statusTab === "online" ? "true" : "false"}" data-executor-status-tab="online">🟢 在线 <span class="executor-tab-count">${escapeHtml(onlineList.length)}</span></button>
            <button type="button" class="executor-status-tab${statusTab === "unauthorized" ? " active" : ""}" role="tab" aria-selected="${statusTab === "unauthorized" ? "true" : "false"}" data-executor-status-tab="unauthorized">🔒 未授权 <span class="executor-tab-count">${escapeHtml(unauthorizedList.length)}</span></button>
            <button type="button" class="executor-status-tab${statusTab === "offline" ? " active" : ""}" role="tab" aria-selected="${statusTab === "offline" ? "true" : "false"}" data-executor-status-tab="offline">⚪ 离线 <span class="executor-tab-count">${escapeHtml(offlineList.length)}</span></button>
          </div>
        </div>
        <p class="muted">GET /api/v1/executors · 已注册执行器、鉴权状态、能力标签与当前负载（未授权卡片可直接一键授权）</p>
      </div>
      <button class="btn btn-ghost btn-sm" type="button" data-executor-refresh="1">刷新执行器</button>
    </div>`;
    var errorHtml = state.executorsError ? `<div class="notice error" role="alert">${escapeHtml(state.executorsError)}</div>` : "";
    var emptyText = statusTab === "offline"
      ? "暂无离线执行器。"
      : (statusTab === "unauthorized" ? "暂无未授权执行器。" : "暂无在线执行器。");
    var bodyHtml = !list.length
      ? `<div class="empty executor-empty">暂无已注册执行器。执行器完成注册或心跳后，会在这里展示在线状态、鉴权状态、能力标签与当前负载。</div>`
      : (!visibleList.length
        ? `<div class="empty executor-empty">${emptyText}</div>`
        : `<div class="executor-grid">` + visibleList.map(function (record) {
          var executorId = String(record.executor_id || "").trim();
          var nodeId = String(record.node_id || executorId).trim();
          var displayName = String(record.display_name || "").trim() || executorId || "未命名执行器";
          var profile = String(record.profile || "").trim();
          var authStatus = String(record.auth_status || "authorized").trim().toLowerCase();
          var unauthorized = isExecutorUnauthorized(record);
          var online = String(record.status || "") === "online";
          var activeTasks = Number(record.active_tasks) || 0;
          var models = Array.isArray(record.models) ? record.models : [];
          var modelsSummary = models.length
            ? models.slice(0, 4).map(function (m) {
                var label = String(m.display_name || m.id || "").trim();
                var effs = Array.isArray(m.reasoning_efforts) && m.reasoning_efforts.length ? " (" + m.reasoning_efforts.join("/") + ")" : "";
                return `<span class="cap-tag">${escapeHtml(label + effs)}</span>`;
              }).join("") + (models.length > 4 ? `<span class="cap-tag">+${models.length - 4} 更多</span>` : "")
            : `<span class="muted">${unauthorized ? "授权后上报可用模型" : "暂无上报模型"}</span>`;
          var cardClass = unauthorized ? "executor-unauthorized" : (online ? "executor-online" : "executor-offline");
          var badgeClass = unauthorized ? "is-unauthorized" : (online ? "is-online" : "is-offline");
          var badgeLabel = authStatus === "revoked"
            ? "🚫 已吊销"
            : (unauthorized ? "🔒 未授权" : (online ? "🟢 在线" : "⚪ 离线"));
          var approveActions = unauthorized && nodeId
            ? `<div class="executor-card-actions">
                <button type="button" class="btn btn-primary btn-sm" data-executor-approve-node="${escapeHtml(nodeId)}" data-executor-name="${escapeHtml(displayName)}">${authStatus === "revoked" ? "重新授权" : "一键授权"}</button>
              </div>`
            : "";
          return `<article class="executor-card ${cardClass}" data-executor-id="${escapeHtml(executorId)}" data-auth-status="${escapeHtml(authStatus)}">
            <div class="executor-head">
              <div class="executor-name">
                <strong>${escapeHtml(displayName)}</strong>
                <code>${escapeHtml(executorId || "—")}</code>
                ${profile ? `<span class="executor-profile-badge" data-executor-profile="${escapeHtml(profile)}">profile: ${escapeHtml(profile)}</span>` : ""}
              </div>
              <span class="executor-status-badge ${badgeClass}">${badgeLabel}</span>
            </div>
            <div class="executor-meta">
              <span>运行中 <strong>${escapeHtml(activeTasks)}</strong></span>
              <span>可用模型 <strong>${escapeHtml(models.length)}</strong></span>
              <span>最近心跳 <code>${escapeHtml(formatTime(record.last_seen_at))}</code></span>
              ${record.git_identity ? (record.git_identity.configured
                ? `<span class="executor-git-ok" title="执行器上报的 Git 提交身份">Git: <code>${escapeHtml(String(record.git_identity.name || ""))} &lt;${escapeHtml(String(record.git_identity.email || ""))}&gt;</code></span>`
                : `<span class="executor-git-missing" title="执行器宿主机未配置 git user.name/user.email">⚠ 未配置 Git 身份</span>`) : ""}
            </div>
            <div class="executor-caps">${capabilityBadges(record.capabilities)}</div>
            <div class="executor-caps" title="可用模型与推理强度">${modelsSummary}</div>
            ${approveActions}
          </article>`;
        }).join("") + `</div>`);
    box.innerHTML = headHtml + errorHtml + bodyHtml;
  }

  async function approveExecutorFromCard(nodeId, displayName, button) {
    if (!nodeId) { return; }
    var panel = window.TaskHubModules && window.TaskHubModules.authNodesPanel;
    if (panel && typeof panel.isAuthenticated === "function" && !panel.isAuthenticated()) {
      if (typeof panel.openLogin === "function") {
        panel.openLogin("请先使用 Admin Key 登录管理员后再授权执行器");
      }
      return;
    }
    var oldText = button ? button.textContent : "";
    if (button) {
      button.disabled = true;
      button.textContent = "授权中…";
    }
    try {
      var requestFn = (panel && typeof panel.adminRequest === "function") ? panel.adminRequest : api;
      await requestFn("/api/v1/auth/nodes/" + encodeURIComponent(nodeId) + "/approve", {
        method: "POST",
        body: {}
      });
      showToast("已授权执行器 " + (displayName || nodeId), "ok");
      await loadBoard();
      if (panel && typeof panel.reload === "function") {
        void panel.reload();
      }
    } catch (err) {
      if (err && err.status === 401 && panel && typeof panel.openLogin === "function") {
        panel.openLogin("管理员会话已失效，请重新登录");
      } else {
        showToast("授权失败：" + (err && err.message ? err.message : String(err)), "error");
      }
    } finally {
      if (button) {
        button.disabled = false;
        button.textContent = oldText || "一键授权";
      }
    }
  }

  // ===== v2.2 Helper 助手页签：路由配置、运行历史与全量留痕复核 =====
  var HELPER_KIND_LABELS = { inspect: "inspect · 巡检", review: "review · 复核", test: "test · 测试", triage: "triage · 分拣" };
  var HELPER_STATUS_LABELS = {
    pending_claim: "待认领", running: "执行中", ok: "成功",
    needs_clarification: "需澄清", timeout: "超时", cancelled: "已取消", error: "失败"
  };

  function helperKindLabel(kind) {
    return HELPER_KIND_LABELS[kind] || kind || "—";
  }

  function helperStatusLabel(status) {
    return HELPER_STATUS_LABELS[status] || status || "—";
  }

  function helperStatusClass(status) {
    switch (status) {
      case "ok": return "ok";
      case "running":
      case "pending_claim": return "pending";
      case "needs_clarification": return "warn";
      case "error":
      case "timeout":
      case "cancelled": return "fail";
      default: return "idle";
    }
  }

  function helperExecModeLabel(mode) {
    if (mode === "readonly") { return "readonly · 只读"; }
    if (mode === "test") { return "test · 可跑测试"; }
    return mode || "—";
  }

  function formatHelperElapsed(ms) {
    var value = Number(ms) || 0;
    if (value <= 0) { return "—"; }
    if (value < 1000) { return value + " ms"; }
    var seconds = value / 1000;
    if (seconds < 60) { return seconds.toFixed(2) + " 秒"; }
    var minutes = Math.floor(seconds / 60);
    var rest = Math.round(seconds - minutes * 60);
    return minutes + " 分 " + rest + " 秒";
  }

  function formatHelperTokens(run) {
    var input = Number(run && run.input_tokens) || 0;
    var output = Number(run && run.output_tokens) || 0;
    if (!input && !output) { return "—"; }
    return "入 " + input + " / 出 " + output;
  }

  function helperEligibleExecutors() {
    var list = Array.isArray(state.executors) ? state.executors : [];
    return list.filter(function (record) {
      return String(record && record.status || "") === "online" && !!(record.capabilities && record.capabilities.helper);
    });
  }

  function helperFindExecutor(executorId) {
    var match = null;
    helperEligibleExecutors().forEach(function (record) {
      if (String(record.executor_id || "") === String(executorId || "")) { match = record; }
    });
    return match;
  }

  function helperSelectedModel() {
    var execSelect = byId("helper-route-executor");
    var modelSelect = byId("helper-route-model");
    if (!execSelect || !modelSelect) { return null; }
    var executor = helperFindExecutor(String(execSelect.value || ""));
    if (!executor) { return null; }
    var models = Array.isArray(executor.models) ? executor.models : [];
    var modelId = String(modelSelect.value || "");
    var found = null;
    models.forEach(function (model) {
      if (String(model.id || "") === modelId) { found = model; }
    });
    return found;
  }

  function helperArchitectValue() {
    var input = byId("helper-architect-input");
    var value = input ? String(input.value || "").trim() : "";
    return value || String(state.helperArchitect || "").trim() || "antigravity";
  }

  function renderHelperArchitectPicks() {
    var box = byId("helper-architect-picks");
    if (!box) { return; }
    var ids = Array.isArray(state.helperArchitectIds) ? state.helperArchitectIds.slice() : [];
    var current = String(state.helperArchitect || "").trim();
    if (current && ids.indexOf(current) === -1) { ids.push(current); }
    if (!ids.length) { box.innerHTML = ""; return; }
    box.innerHTML = `<span class="label">已存在架构师</span>` + ids.map(function (id) {
      var active = id === current ? " active" : "";
      return `<button type="button" class="helper-architect-pick${active}" data-helper-architect-pick="${escapeHtml(id)}">${escapeHtml(id)}</button>`;
    }).join("");
  }

  function renderHelperRouteForm(preferredModelId, preferredEffort) {
    var archInput = byId("helper-architect-input");
    if (archInput && document.activeElement !== archInput) {
      archInput.value = String(state.helperArchitect || "").trim() || "antigravity";
    }
    var execSelect = byId("helper-route-executor");
    if (!execSelect) { return; }
    var eligible = helperEligibleExecutors();
    var route = state.helperRoute;
    var routeExecutor = route ? String(route.executor_id || "") : "";
    var preferredExecutor = routeExecutor;
    if (!preferredExecutor && eligible.length) { preferredExecutor = String(eligible[0].executor_id || ""); }
    execSelect.innerHTML = `<option value="">请选择在线且支持 Helper 的执行器…</option>` + eligible.map(function (record) {
      var id = String(record.executor_id || "");
      return `<option value="${escapeHtml(id)}">${escapeHtml(executorDisplayLabel(record))}</option>`;
    }).join("");
    var hasPreferred = eligible.some(function (record) { return String(record.executor_id || "") === preferredExecutor; });
    execSelect.value = hasPreferred ? preferredExecutor : "";
    renderHelperRouteModels(
      preferredModelId != null ? preferredModelId : (route ? String(route.model_id || "") : ""),
      preferredEffort != null ? preferredEffort : (route ? String(route.reasoning_effort || "") : "")
    );
    renderHelperArchitectPicks();
  }

  function renderHelperRouteModels(preferredModelId, preferredEffort) {
    var execSelect = byId("helper-route-executor");
    var modelSelect = byId("helper-route-model");
    if (!execSelect || !modelSelect) { return; }
    var executor = helperFindExecutor(String(execSelect.value || ""));
    if (!executor) {
      modelSelect.innerHTML = `<option value="">请先选择执行器</option>`;
      renderHelperRouteEfforts("");
      return;
    }
    var models = Array.isArray(executor.models) ? executor.models : [];
    if (!models.length) {
      modelSelect.innerHTML = `<option value="">该执行器未上报可用模型</option>`;
      renderHelperRouteEfforts("");
      return;
    }
    modelSelect.innerHTML = models.map(function (model) {
      var id = String(model.id || "");
      var label = String(model.display_name || "").trim() || id;
      if (model.provider) { label += " · " + model.provider; }
      return `<option value="${escapeHtml(id)}">${escapeHtml(label)}</option>`;
    }).join("");
    var preferred = String(preferredModelId || "");
    var exists = models.some(function (model) { return String(model.id || "") === preferred; });
    if (exists) {
      modelSelect.value = preferred;
    } else {
      var fallback = null;
      models.forEach(function (model) {
        if (!fallback && model.is_default) { fallback = model; }
      });
      if (!fallback) { fallback = models[0]; }
      modelSelect.value = String(fallback.id || "");
    }
    renderHelperRouteEfforts(preferredEffort || "");
  }

  function renderHelperRouteEfforts(preferredEffort) {
    var effortSelect = byId("helper-route-effort");
    if (!effortSelect) { return; }
    var model = helperSelectedModel();
    var efforts = model && Array.isArray(model.reasoning_efforts) && model.reasoning_efforts.length
      ? model.reasoning_efforts.slice()
      : ["default"];
    effortSelect.innerHTML = efforts.map(function (eff) {
      return `<option value="${escapeHtml(eff)}">${escapeHtml(eff)}</option>`;
    }).join("");
    var preferred = String(preferredEffort || "");
    if (preferred && efforts.indexOf(preferred) !== -1) {
      effortSelect.value = preferred;
    } else if (model && model.default_effort && efforts.indexOf(model.default_effort) !== -1) {
      effortSelect.value = model.default_effort;
    } else {
      effortSelect.value = efforts[0];
    }
    var hint = byId("helper-route-hint");
    if (hint) {
      var parts = [];
      var provider = model && model.provider ? model.provider : "（未声明）";
      parts.push("模型 provider：" + provider);
      if (state.helperRouteError) {
        parts.push(state.helperRouteError);
      } else if (state.helperRoute) {
        parts.push("架构师 " + (state.helperRoute.architect_id || state.helperArchitect) + " 当前已保存：" +
          (state.helperRoute.executor_id || "—") + " → " + (state.helperRoute.model_id || "—") +
          " → " + (state.helperRoute.reasoning_effort || "—"));
      } else {
        parts.push("架构师 " + (state.helperArchitect || "antigravity") + " 尚未配置 Helper 路由");
      }
      hint.textContent = parts.join(" · ");
    }
  }

  async function loadHelperExecutors() {
    try {
      var payload = await api("/api/v1/executors");
      state.executors = payload && Array.isArray(payload.executors) ? payload.executors : [];
      state.executorsError = "";
    } catch (err) {
      state.executorsError = "执行器列表加载失败：" + err.message;
    }
    renderHelperRouteForm();
  }

  async function loadHelperArchitectList() {
    try {
      var payload = await api("/api/v1/helper/route?all=true");
      var routes = payload && Array.isArray(payload.routes) ? payload.routes : [];
      var ids = ["antigravity"];
      routes.forEach(function (route) {
        var id = String(route && route.architect_id || "").trim();
        if (id && ids.indexOf(id) === -1) { ids.push(id); }
      });
      state.helperArchitectIds = ids;
      var list = byId("helper-architect-list");
      if (list) {
        list.innerHTML = ids.map(function (id) {
          return `<option value="${escapeHtml(id)}"></option>`;
        }).join("");
      }
    } catch (err) {
      state.helperArchitectIds = ["antigravity"];
    }
    renderHelperArchitectPicks();
  }

  async function loadHelperRoute() {
    var architect = String(state.helperArchitect || "").trim() || "antigravity";
    try {
      var payload = await api("/api/v1/helper/route?architect_id=" + encodeURIComponent(architect));
      if ((String(state.helperArchitect || "").trim() || "antigravity") !== architect) { return; }
      state.helperRoute = payload && payload.route ? payload.route : null;
      state.helperRouteError = "";
    } catch (err) {
      state.helperRoute = null;
      state.helperRouteError = "Helper 路由加载失败：" + err.message;
    }
    renderHelperRouteForm();
  }

  async function saveHelperRoute() {
    var button = byId("helper-route-save");
    var execSelect = byId("helper-route-executor");
    var modelSelect = byId("helper-route-model");
    var effortSelect = byId("helper-route-effort");
    var executorId = execSelect ? String(execSelect.value || "") : "";
    var modelId = modelSelect ? String(modelSelect.value || "") : "";
    var effort = effortSelect ? String(effortSelect.value || "") : "";
    var architect = helperArchitectValue();
    if (!executorId || !modelId || !effort) {
      showToast("请先选择执行器、模型与推理强度，再保存 Helper 路由", "error");
      return;
    }
    var model = helperSelectedModel();
    var provider = model && model.provider ? String(model.provider) : "";
    if (button) { button.disabled = true; }
    try {
      var payload = await api("/api/v1/helper/route", {
        method: "PUT",
        body: {
          architect_id: architect,
          executor_id: executorId,
          model_id: modelId,
          provider: provider,
          reasoning_effort: effort
        }
      });
      state.helperRoute = payload && payload.route ? payload.route : state.helperRoute;
      state.helperRouteError = "";
      renderHelperRouteForm(modelId, effort);
      showToast("已保存架构师 " + architect + " 的 Helper 路由：" + executorId + " → " + modelId + " → " + effort, "ok");
    } catch (err) {
      showToast("保存 Helper 路由失败：" + err.message, "error");
    } finally {
      if (button) { button.disabled = false; }
    }
  }

  function renderHelperKindFilter() {
    document.querySelectorAll("#helper-kind-filter button[data-helper-kind]").forEach(function (button) {
      var active = button.getAttribute("data-helper-kind") === state.helperKindFilter;
      button.classList.toggle("active", active);
      button.setAttribute("aria-pressed", active ? "true" : "false");
    });
  }

  function renderHelperRepoFilter() {
    var select = byId("helper-repo-filter");
    if (!select) { return; }
    var repos = [];
    function addRepo(repo) {
      var value = String(repo || "").trim();
      if (value && repos.indexOf(value) === -1) { repos.push(value); }
    }
    state.groups.forEach(function (group) { addRepo(group.repo_path); });
    (state.helperRuns || []).forEach(function (run) { addRepo(run.repo_path); });
    addRepo(state.helperRepoFilter);
    repos.sort();
    select.innerHTML = `<option value="">全部仓库</option>` + repos.map(function (repo) {
      return `<option value="${escapeHtml(repo)}">${escapeHtml(repoLabel(repo))}</option>`;
    }).join("");
    select.value = state.helperRepoFilter;
  }

  async function loadHelperRuns() {
    var seq = ++requestSeq.helperRuns;
    var params = [];
    if (state.helperKindFilter && state.helperKindFilter !== "all") {
      params.push("kind=" + encodeURIComponent(state.helperKindFilter));
    }
    if (state.helperStatusFilter) {
      params.push("status=" + encodeURIComponent(state.helperStatusFilter));
    }
    if (state.helperRepoFilter) {
      params.push("repo=" + encodeURIComponent(state.helperRepoFilter));
    }
    if (state.helperGroupFilter) {
      params.push("group=" + encodeURIComponent(state.helperGroupFilter));
    }
    var url = "/api/v1/helper/runs" + (params.length ? "?" + params.join("&") : "");
    try {
      var payload = await api(url);
      if (seq !== requestSeq.helperRuns) { return; }
      state.helperRuns = payload && Array.isArray(payload.runs) ? payload.runs : [];
      state.helperRunsError = "";
    } catch (err) {
      if (seq !== requestSeq.helperRuns) { return; }
      state.helperRuns = [];
      state.helperRunsError = "Helper 运行历史加载失败：" + err.message;
    }
    renderHelperRuns();
  }

  function renderHelperRunCard(run) {
    var record = run && typeof run === "object" ? run : {};
    var mutated = !!record.workspace_mutated;
    var runId = String(record.run_id || "");
    var statusClass = helperStatusClass(record.status);
    var modeClass = record.exec_mode === "test" ? " helper-mode-test" : "";
    return `<article class="helper-run-card${mutated ? " helper-run-mutated" : ""}" data-helper-run-id="${escapeHtml(runId)}">
      <div class="helper-run-head">
        <div class="helper-run-title">
          <code class="helper-run-id">${escapeHtml(runId || "—")}</code>
          <span class="helper-tag helper-kind-tag">${escapeHtml(helperKindLabel(record.kind))}</span>
          <span class="helper-tag helper-mode-tag${modeClass}" title="${escapeHtml(record.exec_mode || "")}">${escapeHtml(helperExecModeLabel(record.exec_mode))}</span>
          <span class="helper-tag helper-status-tag helper-status-${escapeHtml(statusClass)}">${escapeHtml(helperStatusLabel(record.status))}</span>
          ${mutated ? `<span class="helper-tag helper-mutated-badge" title="workspace_mutated：运行期间工作区被改动">⚠ 工作区被污染</span>` : ""}
        </div>
        <button type="button" class="btn btn-ghost btn-sm" data-helper-run-open="${escapeHtml(runId)}">打开复核</button>
      </div>
      <div class="helper-run-meta">
        <span>执行器 <strong>${escapeHtml(record.executor_id || "—")}</strong></span>
        <span>模型 <strong>${escapeHtml(record.model_id || "—")}</strong></span>
        <span>推理强度 <strong>${escapeHtml(record.reasoning_effort || "—")}</strong></span>
        <span>耗时 <strong>${escapeHtml(formatHelperElapsed(record.elapsed_ms))}</strong></span>
        <span>Token <strong>${escapeHtml(formatHelperTokens(record))}</strong></span>
        <span>访问文件 <strong>${escapeHtml(Number(record.accessed_files_count) || 0)}</strong></span>
        <span>命令 <strong>${escapeHtml(Number(record.commands_count) || 0)}</strong></span>
      </div>
      <div class="helper-run-meta">
        <span>仓库 <code>${escapeHtml(record.repo_path || "—")}</code></span>
        <span>任务组 <code>${escapeHtml(record.group_id || "—")}</code></span>
        <span>任务 <code>${escapeHtml(record.task_id || "—")}</code></span>
        <span>开始 <code>${escapeHtml(formatTime(record.started_at))}</code></span>
        <span>结束 <code>${escapeHtml(formatTime(record.finished_at))}</code></span>
      </div>
      ${record.error_message ? `<div class="notice error" role="alert">${escapeHtml(record.error_code ? "[" + record.error_code + "] " : "")}${escapeHtml(record.error_message)}</div>` : ""}
    </article>`;
  }

  function renderHelperRuns() {
    renderHelperKindFilter();
    renderHelperRepoFilter();
    var box = byId("helper-runs-list");
    if (!box) { return; }
    if (state.helperRunsError) {
      box.innerHTML = `<div class="notice error" role="alert">${escapeHtml(state.helperRunsError)}</div>`;
      return;
    }
    var runs = Array.isArray(state.helperRuns) ? state.helperRuns : [];
    if (!runs.length) {
      box.innerHTML = `<div class="empty">暂无 Helper 运行记录。可调整功能类型 / 状态 / 仓库 / 任务组过滤后重试。</div>`;
      return;
    }
    box.innerHTML = runs.map(renderHelperRunCard).join("");
  }

  function helperArtifactKey(runId, relPath) {
    return String(runId || "") + "::" + String(relPath || "");
  }

  function helperArtifactState(runId, relPath) {
    var key = helperArtifactKey(runId, relPath);
    return Object.prototype.hasOwnProperty.call(state.helperArtifacts, key) ? state.helperArtifacts[key] : null;
  }

  async function fetchHelperArtifactText(runId, relPath) {
    var url = "/api/v1/helper/runs/" + encodeURIComponent(runId) + "/artifact?path=" + encodeURIComponent(relPath);
    var response = await fetch(url, { credentials: "same-origin" });
    var text = await response.text();
    if (!response.ok) {
      var message = "留痕读取失败（状态码 " + response.status + "）";
      if (text) {
        try {
          var parsed = JSON.parse(text);
          if (parsed && parsed.error && parsed.error.message) { message = parsed.error.message; }
        } catch (err) {
          message = message + "：" + text.slice(0, 120);
        }
      }
      throw new Error(message);
    }
    return text;
  }

  async function ensureHelperArtifact(runId, relPath) {
    var key = helperArtifactKey(runId, relPath);
    if (Object.prototype.hasOwnProperty.call(state.helperArtifacts, key)) {
      return state.helperArtifacts[key];
    }
    state.helperArtifacts[key] = { status: "loading" };
    try {
      var text = await fetchHelperArtifactText(runId, relPath);
      state.helperArtifacts[key] = { status: "ok", text: text };
    } catch (err) {
      state.helperArtifacts[key] = { status: "error", error: err.message };
    }
    return state.helperArtifacts[key];
  }

  function helperDetailArtifactPath(tab) {
    if (tab === "result") { return "result.md"; }
    if (tab === "files") { return "accessed_files.json"; }
    if (tab === "commands") { return "commands.json"; }
    if (tab === "transcript") { return "transcript.jsonl"; }
    return "";
  }

  async function loadHelperDetailArtifact() {
    var runId = state.helperSelectedRunId;
    if (!runId) { return; }
    var relPath = helperDetailArtifactPath(state.helperDetailTab);
    if (!relPath) { return; }
    await ensureHelperArtifact(runId, relPath);
    if (state.helperSelectedRunId === runId) { renderHelperDetail(); }
  }

  async function loadHelperRawArtifact() {
    var runId = state.helperSelectedRunId;
    var rawId = String(state.helperActiveRaw || "");
    if (!runId || !rawId) { return; }
    await ensureHelperArtifact(runId, "raw/" + rawId + ".txt");
    if (state.helperSelectedRunId === runId && state.helperActiveRaw === rawId) { renderHelperDetail(); }
  }

  function renderHelperArtifactNotice(runId, relPath, label) {
    var art = helperArtifactState(runId, relPath);
    if (!art || art.status === "loading") {
      return `<p class="muted">正在加载 ${escapeHtml(label)}…</p>`;
    }
    if (art.status === "error") {
      return `<div class="notice error" role="alert">${escapeHtml(label)} 加载失败：${escapeHtml(art.error || "未知错误")}</div>`;
    }
    return "";
  }

  function renderHelperRawPanel(runId) {
    var rawId = String(state.helperActiveRaw || "");
    if (!rawId) { return ""; }
    var relPath = "raw/" + rawId + ".txt";
    var art = helperArtifactState(runId, relPath);
    var inner = "";
    if (!art || art.status === "loading") {
      inner = `<p class="muted">正在按需加载原始片段…</p>`;
    } else if (art.status === "error") {
      inner = `<div class="notice error" role="alert">原始片段加载失败：${escapeHtml(art.error || "未知错误")}</div>`;
    } else {
      inner = `<pre class="preview helper-raw-preview">${escapeHtml(art.text || "")}</pre>`;
    }
    return `<div class="helper-raw-panel">
      <div class="helper-raw-head">
        <strong>原始片段</strong>
        <code>${escapeHtml(relPath)}</code>
        <button type="button" class="btn btn-ghost btn-sm" data-helper-raw-open="${escapeHtml(rawId)}">收起</button>
      </div>
      ${inner}
    </div>`;
  }

  function renderHelperResultTab(run) {
    var relPath = "result.md";
    var art = helperArtifactState(run.run_id, relPath);
    if (!art || art.status !== "ok") {
      return renderHelperArtifactNotice(run.run_id, relPath, "result.md");
    }
    return `<div class="md-body helper-result-body">${renderMarkdown(art.text || "")}</div>`;
  }

  function renderHelperFileRow(file) {
    var record = file && typeof file === "object" ? file : {};
    var lineStart = Number(record.line_start) || 0;
    var lineEnd = Number(record.line_end) || 0;
    var lineText = lineStart || lineEnd ? "行 " + (lineStart || 1) + "–" + (lineEnd || lineStart || "?") : "";
    var meta = [];
    if (record.root) { meta.push("root " + escapeHtml(record.root)); }
    if (record.query) { meta.push("query " + escapeHtml(record.query)); }
    if (record.original_bytes) { meta.push(escapeHtml(record.original_bytes) + " 字节"); }
    if (record.truncated) { meta.push("片段已截断"); }
    var rawId = String(record.raw_id || "");
    return `<div class="helper-file-row">
      <div class="helper-file-head">
        <code class="helper-file-path">${escapeHtml(record.path || "—")}</code>
        <span class="helper-tag">${escapeHtml(record.operation || "read")}</span>
        ${lineText ? `<span class="hint">${escapeHtml(lineText)}</span>` : ""}
        ${rawId ? `<button type="button" class="btn btn-ghost btn-sm" data-helper-raw-open="${escapeHtml(rawId)}">原始片段 raw/${escapeHtml(rawId)}.txt</button>` : ""}
      </div>
      ${meta.length ? `<div class="helper-file-meta hint">${meta.join(" · ")}</div>` : ""}
      ${record.excerpt ? `<pre class="preview helper-excerpt">${escapeHtml(record.excerpt)}</pre>` : ""}
    </div>`;
  }

  function renderHelperFilesTab(run) {
    var relPath = "accessed_files.json";
    var art = helperArtifactState(run.run_id, relPath);
    if (!art || art.status !== "ok") {
      return renderHelperArtifactNotice(run.run_id, relPath, "accessed_files.json");
    }
    var files;
    try {
      files = JSON.parse(art.text || "[]");
    } catch (err) {
      return `<div class="notice error" role="alert">accessed_files.json 解析失败：${escapeHtml(err.message)}</div>`;
    }
    if (!Array.isArray(files)) { files = []; }
    var html = [];
    if (!files.length) {
      html.push(`<div class="empty">本次运行没有访问任何文件。</div>`);
    } else {
      html.push(`<div class="helper-file-list">` + files.map(renderHelperFileRow).join("") + `</div>`);
    }
    html.push(renderHelperRawPanel(run.run_id));
    return html.join("");
  }

  function renderHelperCommandRow(command) {
    var record = command && typeof command === "object" ? command : {};
    var exitCode = Number(record.exit_code) || 0;
    var failed = exitCode !== 0;
    var stdout = String(record.stdout != null && record.stdout !== "" ? record.stdout : (record.output || ""));
    var stderr = String(record.stderr || "");
    var rawId = String(record.raw_id || "");
    return `<div class="helper-cmd-row ${failed ? "helper-cmd-fail" : "helper-cmd-ok"}">
      <div class="helper-cmd-head">
        <code class="helper-cmd-text">${escapeHtml(record.command || "—")}</code>
        <span class="helper-tag ${failed ? "helper-exit-fail" : "helper-exit-ok"}">退出码 ${escapeHtml(exitCode)}</span>
        ${Number(record.duration_ms) ? `<span class="hint">${escapeHtml(formatHelperElapsed(record.duration_ms))}</span>` : ""}
        ${record.truncated ? `<span class="hint">输出已截断</span>` : ""}
        ${rawId ? `<button type="button" class="btn btn-ghost btn-sm" data-helper-raw-open="${escapeHtml(rawId)}">完整输出 raw/${escapeHtml(rawId)}.txt</button>` : ""}
      </div>
      ${record.cwd ? `<div class="helper-file-meta hint">cwd ${escapeHtml(record.cwd)}</div>` : ""}
      <details class="helper-cmd-details">
        <summary>展开查看完整 stdout / stderr</summary>
        <div class="helper-cmd-stream">
          <span class="label">stdout</span>
          <pre class="preview small">${escapeHtml(stdout || "（空）")}</pre>
        </div>
        <div class="helper-cmd-stream">
          <span class="label">stderr</span>
          <pre class="preview small">${escapeHtml(stderr || "（空）")}</pre>
        </div>
      </details>
    </div>`;
  }

  function renderHelperCommandsTab(run) {
    var relPath = "commands.json";
    var art = helperArtifactState(run.run_id, relPath);
    if (!art || art.status !== "ok") {
      return renderHelperArtifactNotice(run.run_id, relPath, "commands.json");
    }
    var commands;
    try {
      commands = JSON.parse(art.text || "[]");
    } catch (err) {
      return `<div class="notice error" role="alert">commands.json 解析失败：${escapeHtml(err.message)}</div>`;
    }
    if (!Array.isArray(commands)) { commands = []; }
    var html = [];
    if (!commands.length) {
      html.push(`<div class="empty">本次运行没有执行任何命令。</div>`);
    } else {
      html.push(`<div class="helper-cmd-list">` + commands.map(renderHelperCommandRow).join("") + `</div>`);
    }
    html.push(renderHelperRawPanel(run.run_id));
    return html.join("");
  }

  function renderHelperTranscriptEvent(event, index) {
    var record = event && typeof event === "object" ? event : { text: String(event) };
    var seq = record.seq != null ? record.seq : (index + 1);
    var inputText = "";
    if (record.input !== undefined && record.input !== null) {
      if (typeof record.input === "string") {
        inputText = record.input;
      } else {
        try { inputText = JSON.stringify(record.input, null, 2) || ""; } catch (err) { inputText = ""; }
      }
    }
    return `<li class="helper-transcript-item">
      <div class="helper-transcript-head">
        <span class="seq">#${escapeHtml(seq)}</span>
        <span class="helper-tag helper-kind-tag">${escapeHtml(record.type || "event")}</span>
        ${record.tool_name ? `<strong>${escapeHtml(record.tool_name)}</strong>` : ""}
        ${record.timestamp ? `<span class="hint">${escapeHtml(formatTime(record.timestamp))}</span>` : ""}
      </div>
      ${inputText ? `<div class="helper-transcript-block"><span class="label">input</span><pre class="preview small">${escapeHtml(inputText)}</pre></div>` : ""}
      ${record.output ? `<div class="helper-transcript-block"><span class="label">output</span><pre class="preview small">${escapeHtml(record.output)}</pre></div>` : ""}
      ${record.text ? `<div class="helper-transcript-text">${escapeHtml(record.text)}</div>` : ""}
    </li>`;
  }

  function renderHelperTranscriptTab(run) {
    var relPath = "transcript.jsonl";
    var art = helperArtifactState(run.run_id, relPath);
    if (!art || art.status !== "ok") {
      return renderHelperArtifactNotice(run.run_id, relPath, "transcript.jsonl");
    }
    var events = [];
    String(art.text || "").split("\n").forEach(function (line) {
      var trimmed = line.trim();
      if (!trimmed) { return; }
      try {
        events.push(JSON.parse(trimmed));
      } catch (err) {
        events.push({ type: "raw", text: trimmed });
      }
    });
    if (!events.length) {
      return `<div class="empty">本次运行没有轨迹事件。</div>`;
    }
    return `<ol class="helper-transcript">` + events.map(renderHelperTranscriptEvent).join("") + `</ol>`;
  }

  function helperRunDetailSummary(run) {
    var record = run && typeof run === "object" ? run : {};
    var parts = [];
    parts.push(`<span class="helper-tag helper-kind-tag">${escapeHtml(helperKindLabel(record.kind))}</span>`);
    parts.push(`<span class="helper-tag helper-mode-tag${record.exec_mode === "test" ? " helper-mode-test" : ""}">${escapeHtml(helperExecModeLabel(record.exec_mode))}</span>`);
    parts.push(`<span class="helper-tag helper-status-tag helper-status-${escapeHtml(helperStatusClass(record.status))}">${escapeHtml(helperStatusLabel(record.status))}</span>`);
    if (record.workspace_mutated) {
      parts.push(`<span class="helper-tag helper-mutated-badge" title="workspace_mutated">⚠ 工作区被污染（workspace_mutated）</span>`);
    }
    parts.push(`<span class="helper-meta-item">执行器 <strong>${escapeHtml(record.executor_id || "—")}</strong></span>`);
    parts.push(`<span class="helper-meta-item">模型 <strong>${escapeHtml(record.model_id || "—")}</strong>${record.provider ? " · " + escapeHtml(record.provider) : ""}</span>`);
    parts.push(`<span class="helper-meta-item">推理强度 <strong>${escapeHtml(record.reasoning_effort || "—")}</strong></span>`);
    parts.push(`<span class="helper-meta-item">耗时 <strong>${escapeHtml(formatHelperElapsed(record.elapsed_ms))}</strong></span>`);
    parts.push(`<span class="helper-meta-item">Token <strong>${escapeHtml(formatHelperTokens(record))}</strong></span>`);
    parts.push(`<span class="helper-meta-item">访问文件 <strong>${escapeHtml(Number(record.accessed_files_count) || 0)}</strong></span>`);
    parts.push(`<span class="helper-meta-item">命令 <strong>${escapeHtml(Number(record.commands_count) || 0)}</strong></span>`);
    if (record.repo_path) { parts.push(`<span class="helper-meta-item">仓库 <code>${escapeHtml(record.repo_path)}</code></span>`); }
    if (record.group_id) { parts.push(`<span class="helper-meta-item">任务组 <code>${escapeHtml(record.group_id)}</code></span>`); }
    if (record.task_id) { parts.push(`<span class="helper-meta-item">任务 <code>${escapeHtml(record.task_id)}</code></span>`); }
    if (record.error_message) {
      parts.push(`<span class="helper-meta-item helper-error-text">${escapeHtml(record.error_code ? "[" + record.error_code + "] " : "")}${escapeHtml(record.error_message)}</span>`);
    }
    return parts.join("");
  }

  function renderHelperDetail() {
    var box = byId("helper-run-detail");
    if (!box) { return; }
    var runId = String(state.helperSelectedRunId || "");
    if (!runId) {
      box.classList.add("hidden");
      var resetBody = byId("helper-detail-body");
      if (resetBody) { resetBody.innerHTML = ""; }
      return;
    }
    box.classList.remove("hidden");
    var title = byId("helper-run-title");
    if (title) { title.textContent = "运行复核 · " + runId; }
    var subtitle = byId("helper-run-subtitle");
    if (subtitle) {
      subtitle.innerHTML = state.helperRunDetail
        ? helperRunDetailSummary(state.helperRunDetail)
        : `<span class="muted">正在加载运行记录…</span>`;
    }
    document.querySelectorAll("#helper-run-detail button[data-helper-detail-tab]").forEach(function (button) {
      var active = button.getAttribute("data-helper-detail-tab") === state.helperDetailTab;
      button.classList.toggle("active", active);
      button.setAttribute("aria-selected", active ? "true" : "false");
    });
    var body = byId("helper-detail-body");
    if (!body) { return; }
    if (!state.helperRunDetail) {
      body.innerHTML = `<p class="muted">正在加载运行记录…</p>`;
      return;
    }
    var run = state.helperRunDetail;
    var content = "";
    if (state.helperDetailTab === "files") {
      content = renderHelperFilesTab(run);
    } else if (state.helperDetailTab === "commands") {
      content = renderHelperCommandsTab(run);
    } else if (state.helperDetailTab === "transcript") {
      content = renderHelperTranscriptTab(run);
    } else {
      content = renderHelperResultTab(run);
    }
    if (run.workspace_mutated) {
      content = `<div class="helper-mutated-banner" role="alert">⚠ 工作区被污染（workspace_mutated）：该 Helper 运行期间工作区文件被改动，请核对访问文件与测试命令留痕。</div>` + content;
    }
    body.innerHTML = content;
  }

  async function openHelperRunDetail(runId) {
    var target = String(runId || "");
    if (!target) { return; }
    state.helperSelectedRunId = target;
    state.helperRunDetail = null;
    state.helperDetailTab = "result";
    state.helperActiveRaw = "";
    var seq = ++requestSeq.helperDetail;
    renderHelperDetail();
    try {
      var payload = await api("/api/v1/helper/runs/" + encodeURIComponent(target));
      if (seq !== requestSeq.helperDetail || state.helperSelectedRunId !== target) { return; }
      state.helperRunDetail = payload && payload.run ? payload.run : null;
      renderHelperDetail();
      if (state.helperRunDetail) { await loadHelperDetailArtifact(); }
    } catch (err) {
      if (seq !== requestSeq.helperDetail || state.helperSelectedRunId !== target) { return; }
      state.helperRunDetail = { run_id: target, status: "error", error_code: "load_failed", error_message: err.message };
      renderHelperDetail();
      showToast("Helper 运行记录加载失败：" + err.message, "error");
    }
  }

  async function loadHelperTab() {
    await loadHelperExecutors();
    await Promise.all([loadHelperArchitectList(), loadHelperRoute(), loadHelperRuns()]);
  }

  function updateGroupStatusCounts() {
    var counts = { active: 0, running: 0, staged: 0, done: 0, abandoned: 0, all: 0 };
    state.groups.forEach(function (group) {
      if (!matchesGroupBaseFilters(group, false)) { return; }
      var st = String(group.status || "staged");
      counts.all += 1;
      if (st === "done") {
        counts.done += 1;
      } else if (st === "abandoned") {
        counts.abandoned += 1;
      } else {
        counts.active += 1;
        if (st === "running") { counts.running += 1; }
        else { counts.staged += 1; }
      }
    });
    ["active", "running", "staged", "done", "abandoned", "all"].forEach(function (key) {
      var el = byId("gcount-" + key);
      if (el) { el.textContent = String(counts[key]); }
    });
    document.querySelectorAll("#group-status-filter .pill-btn").forEach(function (btn) {
      btn.classList.toggle("active", btn.getAttribute("data-group-status") === state.groupStatusFilter);
    });
    document.querySelectorAll("#date-preset-filter .pill-btn").forEach(function (btn) {
      var isCustom = !!(state.dateFrom || state.dateTo);
      btn.classList.toggle("active", !isCustom && btn.getAttribute("data-date-preset") === state.datePreset);
    });
  }

  function groupSortPriority(group) {
    var st = String(group.status || "staged");
    if (st === "running") {
      var hasUrgent = state.tasks.some(function (t) {
        return t.group_id === group.group_id && (t.status === "escalated" || t.status === "pending_approval" || t.status === "pending_verify");
      });
      return hasUrgent ? 0 : 1;
    }
    if (st === "staged") { return 2; }
    if (st === "done") { return 3; }
    if (st === "abandoned") { return 4; }
    return 3;
  }

  function visibleGroups() {
    return state.groups.filter(function (group) {
      return matchesGroupBaseFilters(group, true);
    }).sort(function (a, b) {
      var pa = groupSortPriority(a);
      var pb = groupSortPriority(b);
      if (pa !== pb) { return pa - pb; }
      var ta = String(a.created_at || "");
      var tb = String(b.created_at || "");
      if (ta !== tb) { return tb.localeCompare(ta); }
      return String(b.group_id || "").localeCompare(String(a.group_id || ""));
    });
  }

  function renderStats(tasks) {
    var counts = { escalated: 0, manualHold: 0, pending: 0, running: 0, ready: 0, done: 0 };
    tasks.forEach(function (task) {
      if (task.status === "done") {
        counts.done += 1;
        return;
      }
      if (task.status === "cancelled") {
        return;
      }
      if (task.status === "escalated") {
        counts.escalated += 1;
        return;
      }
      if (task.manual_hold) {
        counts.manualHold += 1;
        return;
      }
      switch (task.status) {
        case "pending_approval":
        case "pending_verify": counts.pending += 1; break;
        case "in_progress":
        case "merging": counts.running += 1; break;
        default: counts.ready += 1;
      }
    });
    byId("count-escalated").textContent = String(counts.escalated);
    byId("count-manual-hold").textContent = String(counts.manualHold);
    byId("count-pending").textContent = String(counts.pending);
    byId("count-running").textContent = String(counts.running);
    byId("count-ready").textContent = String(counts.ready);
    byId("count-done").textContent = String(counts.done);
    byId("stat-escalated").classList.toggle("has-alert", counts.escalated > 0);
    byId("stat-manual-hold").classList.toggle("has-alert", counts.manualHold > 0);
  }

  function renderMeta(label, valueHtml) {
    return `<div class="meta-item"><span class="meta-label">${escapeHtml(label)}</span><span class="meta-value">${valueHtml}</span></div>`;
  }

  function canManualHold(task) {
    if (!task || task.manual_hold) { return false; }
    if (task.status === "staged" || task.status === "blocked") { return true; }
    return task.status === "ready" && !String(task.session_id || "").trim();
  }

  async function holdTask(taskId, reason, button) {
    if (!taskId || state.manualGateBusy) { return; }
    state.manualGateBusy = true;
    setBusy(button, true);
    try {
      await api("/api/v1/tasks/" + encodeURIComponent(taskId) + "/hold", {
        method: "POST",
        body: { reason: String(reason || "").trim() }
      });
      showToast("已手动 Block 任务 " + taskId + "（需人工点击放行后才会进入执行）", "ok");
      var jobs = [loadBoard()];
      if (state.selectedGroupId) { jobs.push(refreshGroupDrawer(state.selectedGroupId, true)); }
      if (state.selectedTaskId === taskId) { jobs.push(refreshDrawer(taskId, true)); }
      await Promise.all(jobs);
    } catch (err) {
      showToast("手动 Block 失败：" + err.message, "error");
    } finally {
      state.manualGateBusy = false;
      setBusy(button, false);
    }
  }

  async function releaseTask(taskId, reason, button) {
    if (!taskId || state.manualGateBusy) { return; }
    state.manualGateBusy = true;
    setBusy(button, true);
    try {
      var res = await api("/api/v1/tasks/" + encodeURIComponent(taskId) + "/release", {
        method: "POST",
        body: { reason: String(reason || "").trim() }
      });
      var msg = res && res.unlocked
        ? "已手动放行 " + taskId + "，任务已立即解锁进入就绪队列"
        : "已手动放行 " + taskId + "（解除人工闸门）";
      showToast(msg, "ok");
      var jobs = [loadBoard()];
      if (state.selectedGroupId) { jobs.push(refreshGroupDrawer(state.selectedGroupId, true)); }
      if (state.selectedTaskId === taskId) { jobs.push(refreshDrawer(taskId, true)); }
      await Promise.all(jobs);
    } catch (err) {
      showToast("手动放行失败：" + err.message, "error");
    } finally {
      state.manualGateBusy = false;
      setBusy(button, false);
    }
  }

  function renderTaskCard(task, group, taskMap, onlineTasks) {
    var deps = Array.isArray(task.depends_on) ? task.depends_on : [];
    var depHtml = deps.length ? deps.map(function (depId) {
      var dep = taskMap.get(depId);
      var label = dep ? statusLabel(dep.status) : "未知";
      var cls = dep ? statusClass(dep.status) : "ready";
      return `<span class="dep-chip status-${cls}">↳ ${escapeHtml(depId)} · ${escapeHtml(label)}</span>`;
    }).join("") : `<span class="muted">无前置依赖</span>`;
    var observing = onlineTasks.has(task.task_id);
    var observerText = observing ? "🟢监听中" : "⚪已休眠";
    var rejectCount = Number(task.reject_count) || 0;
    var reworkCount = Number(task.rework_count) || 0;
    var maxReject = Number(task.max_rejects) || 3;
    var maxRework = Number(task.max_reworks) || 3;
    var cls = statusClass(task.status);
    var baseCommit = escapeHtml(effectiveBase(task, group) || "—");
    var mergeCommit = String(task.merge_commit || "").trim();
    var mergeHtml = mergeCommit ? renderMeta("Merge Commit", `<code>${escapeHtml(mergeCommit)}</code>`) : "";
    var openCount = openIssues(issuesForTask(task.task_id)).length;
    var issueHtml = openCount > 0
      ? `<div class="issue-strip">⚠ 未处理问题 ${openCount} 条（在任务详情中登记与处理）</div>`
      : "";
    var branch = escapeHtml(task.branch_name || "—");
    var sessionId = escapeHtml(task.session_id || "未绑定");
    var runtime = runtimeForTask(task.task_id);
    var runtimeHtml = runtime
      ? '<div class="runtime-strip">' + runtimeBadgeHtml(runtime, task.status) + (isTerminalTask(task.status) ? "" : runtimeNudgeHtml(runtime)) + '</div>'
      : "";
    var held = !!task.manual_hold;
    var holdReason = String(task.manual_hold_reason || "").trim();
    var holdNoteHtml = held
      ? `<div class="manual-hold-note">✋ 人工前置闸门：${escapeHtml(holdReason || "需人工确认后放行")}</div>`
      : "";
    var quickActionHtml = held
      ? `<div class="card-quick-actions"><button class="btn btn-ok btn-sm" type="button" data-quick-release="${escapeHtml(task.task_id)}">✅ 手动放行</button></div>`
      : (canManualHold(task)
          ? `<div class="card-quick-actions"><button class="btn btn-ghost btn-sm" type="button" data-quick-hold="${escapeHtml(task.task_id)}">✋ 手动 Block</button></div>`
          : "");
    return `<article class="task-card status-border-${cls}${held ? " task-card-held" : ""}" data-task-id="${escapeHtml(task.task_id)}" tabindex="0" role="button" aria-label="查看任务 ${escapeHtml(task.task_id)} 详情">
      <div class="task-head">
        <div><span class="task-id">${escapeHtml(task.task_id)}</span><span class="task-title">${escapeHtml(task.title || "")}</span></div>
        <div class="group-task-right">
          ${held ? '<span class="manual-hold-badge">✋ 待人工放行</span>' : ""}
          <span class="status-badge status-${cls}" title="${escapeHtml(task.status || "")}">${escapeHtml(statusLabel(task.status))}</span>
        </div>
      </div>
      ${holdNoteHtml}
      ${runtimeHtml}
      <div class="task-meta-grid">
        ${renderMeta("Effective Base", `<code>${baseCommit}</code>`)}
        ${mergeHtml}
        ${renderMeta("发布架构师", `<code>${escapeHtml(String(group && group.owner_architect || "").trim() || "未标记")}</code>`)}
        ${renderMeta("目标执行器", `<code>${escapeHtml(taskTargetExecutor(task, group))}</code>`)}
        ${renderMeta("worktree 分支", `<code>${branch}</code>`)}
        ${renderMeta("会话 ID", `<code>${sessionId}</code>`)}
        ${renderMeta("观察者状态", `<span class="${observing ? "observer-online" : "observer-offline"}">${observerText}</span>`)}
        ${renderMeta("打回 / 返工", `<span class="counters">打回 ${rejectCount}/${maxReject} · 返工 ${reworkCount}/${maxRework}</span>`)}
      </div>
      <div class="dep-row"><span class="label">depends_on</span>${depHtml}</div>
      ${issueHtml}
      ${task.escalation_reason ? `<div class="escalation-reason">⚠ ${escapeHtml(task.escalation_reason)}</div>` : ""}
      ${quickActionHtml}
    </article>`;
  }

  function renderGroup(group, tasks, taskMap, onlineTasks) {
    var edges = [];
    tasks.forEach(function (task) {
      var deps = Array.isArray(task.depends_on) ? task.depends_on : [];
      deps.forEach(function (depId) {
        edges.push(`<span class="dag-edge">${escapeHtml(depId)} → ${escapeHtml(task.task_id)}</span>`);
      });
    });
    var cards = tasks.map(function (task) {
      return renderTaskCard(task, group, taskMap, onlineTasks);
    }).join("");
    var mode = String(group.dispatch_mode || "gated");
    var status = String(group.status || "staged");
    var readyCount = dispatchableTasks(group.group_id).length;
    var recovery = recoveryForGroup(group.group_id);
    var needsIntervention = groupNeedsIntervention(group.group_id);
    var interventionTaskId = groupInterventionTaskId(group.group_id);
    var interventionBadge = needsIntervention ? `<span class="intervention-badge">⚠ 需要介入</span>` : "";
    var interventionButton = needsIntervention && interventionTaskId
      ? `<button class="btn btn-danger btn-sm" type="button" data-jump-task="${escapeHtml(interventionTaskId)}">去处理介入</button>`
      : "";
    var recoveryStrip = recovery ? recoverySummaryHtml(recovery) : "";
    var dispatchButton = readyCount > 0
      ? `<button class="btn btn-primary" type="button" data-dispatch-group="${escapeHtml(group.group_id)}">推送就绪任务（${readyCount}）</button>`
      : "";
    var deleteButton = status === "staged"
      ? `<button class="btn btn-danger btn-sm" type="button" data-delete-group="${escapeHtml(group.group_id)}">删除暂存</button>`
      : "";
    var isDone = isTerminalGroupStatus(status);
    var collapsed = isDone && !state.expandedDoneGroups[group.group_id];
    var collapseButton = isDone
      ? `<button class="btn btn-ghost btn-sm" type="button" data-toggle-group="${escapeHtml(group.group_id)}">${collapsed ? "展开任务" : "收起任务"}</button>`
      : "";
    var ymd = groupDateYMD(group);
    var notes = String(group.notes || "").trim();
    var editingNotes = state.editingNotesGroupId === group.group_id;
    var notesHtml = editingNotes
      ? `<div class="group-notes-editor" data-notes-editor="${escapeHtml(group.group_id)}">
          <textarea class="notes-textarea" rows="2" data-notes-input="${escapeHtml(group.group_id)}" placeholder="输入给人类查看的备注（留空可清空；标题不可改）">${escapeHtml(group.notes || "")}</textarea>
          <div class="notes-editor-actions">
            <button class="btn btn-primary btn-sm" type="button" data-save-notes="${escapeHtml(group.group_id)}">保存备注</button>
            <button class="btn btn-ghost btn-sm" type="button" data-cancel-notes="${escapeHtml(group.group_id)}">取消</button>
          </div>
        </div>`
      : `<div class="group-notes-row">
          <span class="notes-text">${notes ? "📝 " + escapeHtml(notes) : '<span class="muted">📝 暂无备注</span>'}</span>
          <button class="btn btn-ghost btn-sm" type="button" data-edit-notes="${escapeHtml(group.group_id)}">${notes ? "编辑备注" : "添加备注"}</button>
        </div>`;
    return `<section class="group-card group-status-${escapeHtml(status)}" data-group-id="${escapeHtml(group.group_id)}">
      <header class="group-head">
        <div>
          <div class="group-title">
            <button class="group-title-link" type="button" data-open-group="${escapeHtml(group.group_id)}" title="点击查看任务组详情">
              <span class="group-id">${escapeHtml(group.group_id)}</span>
              <h2>${escapeHtml(group.title || group.group_id)}</h2>
            </button>
            <span class="status-badge status-${escapeHtml(groupStatusBadgeClass(status))}">${escapeHtml(GROUP_STATUS_LABELS[status] || status)}</span>
            <span class="dispatch-badge dispatch-${escapeHtml(mode)}">${escapeHtml(dispatchModeLabel(mode))}</span>
            ${interventionBadge}
          </div>
          <p class="group-meta">
            ${ymd ? `<span>日期 <code>${escapeHtml(ymd)}</code></span>` : ""}
            <span>工作区 <code>${escapeHtml(group.repo_path || "—")}</code></span>
            <span>Base <code>${escapeHtml(group.base_commit || "—")}</code></span>
            <span>发布架构师 <code>${escapeHtml(String(group.owner_architect || "").trim() || "未标记")}</code></span>
            <span>执行器 <code>${escapeHtml(String(group.default_executor || "").trim() || "暂存待选")}</code></span>
            ${String(group.default_model_provider || "").trim() ? `<span>Provider <code>${escapeHtml(String(group.default_model_provider).trim())}</code></span>` : ""}
            <span>模型 <code>${escapeHtml(String(group.default_model || "").trim() || "暂存待选")}</code></span>
            <span>推理强度 <code>${escapeHtml(String(group.default_reasoning_effort || "").trim() || "暂存待选")}</code></span>
            <span>集成枝 <code>${escapeHtml(group.integration_branch || "—")}</code></span>
            ${group.manifest_path ? `<span>交接单 <code>${escapeHtml(group.manifest_path)}</code></span>` : ""}
          </p>
          ${notesHtml}
        </div>
        <div class="group-actions">
          <span class="group-count">${tasks.length} 个任务</span>
          <button class="btn btn-sm" type="button" data-open-group="${escapeHtml(group.group_id)}">详情</button>
          ${interventionButton}
          ${dispatchButton}
          ${deleteButton}
          ${collapseButton}
        </div>
      </header>
      ${recoveryStrip}
      ${collapsed ? "" : (edges.length ? `<div class="dag-strip"><span class="dag-label">DAG 依赖</span>${edges.join("")}</div>` : "")}
      ${collapsed ? "" : `<div class="task-grid">${cards || `<div class="empty">该组暂无任务</div>`}</div>`}
    </section>`;
  }

  async function saveGroupNotes(groupId, button) {
    if (!groupId || state.notesBusy) { return; }
    var textarea = document.querySelector('textarea[data-notes-input="' + CSS.escape(groupId) + '"]');
    var notes = textarea ? textarea.value : "";
    state.notesBusy = true;
    setBusy(button, true);
    try {
      await api("/api/v1/groups/" + encodeURIComponent(groupId) + "/notes", {
        method: "PATCH",
        body: { notes: notes }
      });
      state.editingNotesGroupId = "";
      showToast("已保存任务组 " + groupId + " 备注", "ok");
      await loadBoard();
    } catch (err) {
      showToast("保存备注失败：" + err.message, "error");
    } finally {
      state.notesBusy = false;
      setBusy(button, false);
    }
  }

  async function deleteStagedGroup(groupId, button) {
    if (!groupId) { return; }
    if (!window.confirm("确认删除暂存任务组 " + groupId + "？（仅删除未启动的数据库记录与未用分支，本地 .tasks 文件不会丢失）")) {
      return;
    }
    setBusy(button, true);
    try {
      await api("/api/v1/groups/" + encodeURIComponent(groupId), { method: "DELETE" });
      showToast("已删除暂存组 " + groupId, "ok");
      await loadBoard();
    } catch (err) {
      showToast("删除暂存失败：" + err.message, "error");
    } finally {
      setBusy(button, false);
    }
  }

  function renderBoard() {
    renderRepoFilter();
    renderAssignmentFilters();
    renderExecutorStrip();
    updateGroupStatusCounts();
    var groups = visibleGroups();
    var groupIds = new Set(groups.map(function (group) { return group.group_id; }));
    var tasks = state.tasks.filter(function (task) { return groupIds.has(task.group_id); });
    renderStats(tasks);
    var container = byId("groups");
    var emptyEl = byId("board-empty");
    if (!groups.length) {
      container.innerHTML = "";
      emptyEl.textContent = state.groups.length
        ? "当前筛选条件下没有匹配的任务组（已完成组默认隐藏，可点击上方「已完成」或「全部」查看）。"
        : "暂无任务组。创建任务组后会自动显示在这里。";
      emptyEl.classList.remove("hidden");
      return;
    }
    emptyEl.classList.add("hidden");
    var taskMap = new Map();
    state.tasks.forEach(function (task) { taskMap.set(task.task_id, task); });
    var onlineTasks = new Set();
    state.observers.forEach(function (obs) {
      if (obs.online) { onlineTasks.add(obs.task_id); }
    });
    container.innerHTML = groups.map(function (group) {
      var groupTasks = tasks.filter(function (task) { return task.group_id === group.group_id; });
      return renderGroup(group, groupTasks, taskMap, onlineTasks);
    }).join("");
  }

  function openTaskPage(taskId, pushHash) {
    if (!taskId) { return; }
    if (state.activeTab === "task-detail" && state.selectedTaskId === taskId) { return; }
    state.selectedGroupId = null;
    state.selectedTaskId = taskId;
    state.taskDetailBundle = null;
    state.taskDocTab = "";
    state.activeTab = "task-detail";
    if (pushHash !== false) {
      var targetHash = "#/task/" + encodeURIComponent(taskId);
      if (window.location.hash !== targetHash) {
        window.location.hash = targetHash;
      }
    }
    showMainView("task-detail");
    byId("task-page-crumb").textContent = taskId;
    byId("task-page-hero").innerHTML = `<p class="muted">加载中…</p>`;
    byId("task-page-causality").innerHTML = `<p class="muted">加载中…</p>`;
    if (byId("task-page-git-body")) { byId("task-page-git-body").innerHTML = `<p class="muted">加载中…</p>`; }
    byId("detail-overview").innerHTML = `<p class="muted">加载中…</p>`;
    byId("task-page-docs").innerHTML = `<p class="muted">加载中…</p>`;
    byId("detail-summary").innerHTML = `<p class="muted">加载中…</p>`;
    byId("detail-actions").classList.add("hidden");
    byId("detail-message").innerHTML = `<p class="muted">加载中…</p>`;
    byId("detail-issues").innerHTML = `<p class="muted">加载中…</p>`;
    byId("detail-runtime").innerHTML = `<p class="muted">加载中…</p>`;
    byId("detail-questions").innerHTML = `<p class="muted">加载中…</p>`;
    byId("detail-timeline").innerHTML = `<p class="muted">加载中…</p>`;
    byId("detail-approvals").innerHTML = `<p class="muted">加载中…</p>`;
    window.scrollTo({ top: 0, behavior: "instant" });
    void refreshDrawer(taskId, false);
  }

  function openGroupPage(groupId, pushHash) {
    if (!groupId) { return; }
    if (state.activeTab === "group-detail" && state.selectedGroupId === groupId) { return; }
    state.selectedTaskId = null;
    state.drawerTask = null;
    state.drawerGroup = null;
    state.selectedGroupId = groupId;
    state.groupDetailData = null;
    state.groupDocTab = "";
    state.activeTab = "group-detail";
    if (pushHash !== false) {
      var targetHash = "#/group/" + encodeURIComponent(groupId);
      if (window.location.hash !== targetHash) {
        window.location.hash = targetHash;
      }
    }
    showMainView("group-detail");
    byId("group-page-crumb").textContent = groupId;
    byId("group-page-actions").innerHTML = "";
    byId("group-page-hero").innerHTML = `<p class="muted">加载中…</p>`;
    byId("group-page-overview").innerHTML = `<p class="muted">加载中…</p>`;
    byId("group-page-tasks").innerHTML = `<p class="muted">加载中…</p>`;
    byId("group-page-docs").innerHTML = `<p class="muted">加载中…</p>`;
    window.scrollTo({ top: 0, behavior: "instant" });
    void refreshGroupDrawer(groupId, false);
  }

  function openDrawer(taskId) {
    openTaskPage(taskId, true);
  }

  function openGroupDrawer(groupId) {
    openGroupPage(groupId, true);
  }

  function showMainView(viewName) {
    var topTab = (viewName === "notify" || viewName === "disaster" || viewName === "nodes") ? viewName : "board";
    if (viewName === "helper") { topTab = "helper"; }
    document.querySelectorAll(".tab-btn").forEach(function (button) {
      var active = button.getAttribute("data-tab") === topTab;
      button.classList.toggle("active", active);
      button.setAttribute("aria-selected", active ? "true" : "false");
    });
    [
      { id: "tab-board", key: "board" },
      { id: "page-group-detail", key: "group-detail" },
      { id: "page-task-detail", key: "task-detail" },
      { id: "tab-notify", key: "notify" },
      { id: "tab-disaster", key: "disaster" },
      { id: "tab-helper", key: "helper" },
      { id: "tab-nodes", key: "nodes" }
    ].forEach(function (entry) {
      var panel = byId(entry.id);
      if (panel) { panel.classList.toggle("active", entry.key === viewName); }
    });
  }

  function formatInlineMarkdown(escapedLine) {
    var s = escapedLine;
    s = s.replace(/`([^`]+)`/g, "<code>$1</code>");
    s = s.replace(/\*\*([^*]+)\*\*/g, "<strong>$1</strong>");
    s = s.replace(/\*([^*]+)\*/g, "<em>$1</em>");
    return s;
  }

  function renderMarkdown(rawText) {
    var lines = String(rawText || "").replace(/\r\n/g, "\n").split("\n");
    var html = [];
    var inCode = false;
    var codeBuf = [];
    var listTag = "";
    var quoteBuf = [];
    var tableRows = [];

    function flushList() {
      if (listTag) {
        html.push("</" + listTag + ">");
        listTag = "";
      }
    }
    function flushQuote() {
      if (quoteBuf.length) {
        html.push("<blockquote>" + quoteBuf.map(function (q) { return "<p>" + formatInlineMarkdown(escapeHtml(q)) + "</p>"; }).join("") + "</blockquote>");
        quoteBuf = [];
      }
    }
    function flushTable() {
      if (!tableRows.length) { return; }
      var header = tableRows[0];
      var bodyStart = 1;
      if (tableRows.length > 1 && /^[\s|:-]+$/.test(tableRows[1])) {
        bodyStart = 2;
      }
      function splitCells(row) {
        return row.trim().replace(/^\|/, "").replace(/\|$/, "").split("|").map(function (c) {
          return formatInlineMarkdown(escapeHtml(c.trim()));
        });
      }
      var ths = splitCells(header).map(function (c) { return "<th>" + c + "</th>"; }).join("");
      var trs = tableRows.slice(bodyStart).map(function (r) {
        return "<tr>" + splitCells(r).map(function (c) { return "<td>" + c + "</td>"; }).join("") + "</tr>";
      }).join("");
      html.push('<div class="table-wrap"><table><thead><tr>' + ths + "</tr></thead><tbody>" + trs + "</tbody></table></div>");
      tableRows = [];
    }

    lines.forEach(function (line) {
      var trimmed = line.trim();
      if (trimmed.indexOf("```") === 0) {
        flushList();
        flushQuote();
        flushTable();
        if (inCode) {
          html.push("<pre><code>" + escapeHtml(codeBuf.join("\n")) + "</code></pre>");
          codeBuf = [];
          inCode = false;
        } else {
          inCode = true;
          codeBuf = [];
        }
        return;
      }
      if (inCode) {
        codeBuf.push(line);
        return;
      }
      if (/^\|.*\|$/.test(trimmed)) {
        flushList();
        flushQuote();
        tableRows.push(trimmed);
        return;
      }
      flushTable();
      if (/^>\s?/.test(trimmed)) {
        flushList();
        quoteBuf.push(trimmed.replace(/^>\s?/, ""));
        return;
      }
      flushQuote();
      if (!trimmed) {
        flushList();
        return;
      }
      if (/^(-{3,}|\*{3,}|_{3,})$/.test(trimmed)) {
        flushList();
        html.push("<hr>");
        return;
      }
      var heading = trimmed.match(/^(#{1,4})\s+(.*)$/);
      if (heading) {
        flushList();
        var level = heading[1].length;
        html.push("<h" + level + ">" + formatInlineMarkdown(escapeHtml(heading[2])) + "</h" + level + ">");
        return;
      }
      var ul = trimmed.match(/^[-*+]\s+(.*)$/);
      if (ul) {
        if (listTag !== "ul") {
          flushList();
          listTag = "ul";
          html.push("<ul>");
        }
        html.push("<li>" + formatInlineMarkdown(escapeHtml(ul[1])) + "</li>");
        return;
      }
      var ol = trimmed.match(/^\d+\.\s+(.*)$/);
      if (ol) {
        if (listTag !== "ol") {
          flushList();
          listTag = "ol";
          html.push("<ol>");
        }
        html.push("<li>" + formatInlineMarkdown(escapeHtml(ol[1])) + "</li>");
        return;
      }
      flushList();
      html.push("<p>" + formatInlineMarkdown(escapeHtml(trimmed)) + "</p>");
    });
    if (inCode) {
      html.push("<pre><code>" + escapeHtml(codeBuf.join("\n")) + "</code></pre>");
    }
    flushList();
    flushQuote();
    flushTable();
    return '<div class="md-body">' + html.join("") + "</div>";
  }

  function renderRichDoc(preview, emptyText, docKey) {
    if (!preview) {
      return `<p class="muted">${escapeHtml(emptyText)}</p>`;
    }
    var rawMode = !!state.docRawMode[docKey];
    var pathHtml = preview.path
      ? `<span class="preview-path">文件路径：<code>${escapeHtml(preview.path)}</code></span>`
      : `<span class="preview-path muted">未绑定文件路径</span>`;
    if (preview.error) {
      return `<div class="doc-toolbar">${pathHtml}</div><div class="notice error">${escapeHtml(preview.error)}</div>`;
    }
    if (!preview.exists) {
      return `<div class="doc-toolbar">${pathHtml}</div><div class="notice">${escapeHtml(emptyText)}</div>`;
    }
    var toggleBtn = `<button type="button" class="btn btn-ghost btn-sm" data-doc-raw-toggle="${escapeHtml(docKey)}">${rawMode ? "切换排版阅读" : "查看 Markdown 原文"}</button>`;
    var bodyHtml = rawMode
      ? `<pre class="preview">${escapeHtml(preview.content || "")}</pre>`
      : `<div class="doc-body-wrap">${renderMarkdown(preview.content || "")}</div>`;
    return `<div class="doc-toolbar">${pathHtml}${toggleBtn}</div>` +
      (preview.truncated ? `<p class="hint">文档较大，仅展示前 256 KB 内容。</p>` : "") +
      bodyHtml;
  }

  function renderGitGroupPanel(gitSummary) {
    if (!gitSummary || !gitSummary.available) {
      return `<p class="muted">暂无可用的 Git 集成枝变更记录（可能尚未创建提交或工作区不可访问）。</p>`;
    }
    var commits = Array.isArray(gitSummary.commits) ? gitSummary.commits : [];
    var commitsHtml = commits.length
      ? `<ul class="git-commit-list">${commits.map(function (c) {
          return `<li class="git-commit-item"><code>${escapeHtml(c.sha)}</code><span>${escapeHtml(c.subject)}</span><span class="git-commit-date">${escapeHtml(c.author_date || "")}</span></li>`;
        }).join("")}</ul>`
      : `<p class="muted">当前集成枝 <code>${escapeHtml(gitSummary.target_ref)}</code> 相对基线 <code>${escapeHtml(gitSummary.base_commit)}</code> 暂无新提交。</p>`;
    var statHtml = gitSummary.diff_stat
      ? `<div><span class="meta-label">文件改动汇总（${escapeHtml(gitSummary.files_changed || 0)} 个文件）</span><pre class="preview">${escapeHtml(gitSummary.diff_stat)}</pre></div>`
      : "";
    return `<div class="git-summary-box">
      <p class="hint">基线 <code>${escapeHtml(gitSummary.base_commit)}</code> → 集成枝 <code>${escapeHtml(gitSummary.target_ref)}</code> · 累计 <strong>${escapeHtml(gitSummary.commit_count || 0)}</strong> 个提交 · 改动 <strong>${escapeHtml(gitSummary.files_changed || 0)}</strong> 个文件</p>
      ${commitsHtml}
      ${statHtml}
    </div>`;
  }

  function renderGitTaskDiffPanel(gitDiff) {
    if (!gitDiff || !gitDiff.available) {
      return `<p class="muted">该任务当前尚未产生合入提交或本地工作树改动。</p>`;
    }
    return `<div class="git-summary-box">
      <p class="hint"><strong>${escapeHtml(gitDiff.ref_label || "代码改动")}</strong>${gitDiff.commit_subject ? " · " + escapeHtml(gitDiff.commit_subject) : ""}${gitDiff.files_changed ? " · 涉及 " + escapeHtml(gitDiff.files_changed) + " 个文件" : ""}</p>
      ${gitDiff.diff_stat ? `<div><span class="meta-label">变更文件统计（git diff --stat）</span><pre class="preview">${escapeHtml(gitDiff.diff_stat)}</pre></div>` : ""}
      ${gitDiff.dirty_status ? `<div><span class="meta-label">工作树未提交文件（git status --short）</span><pre class="preview small">${escapeHtml(gitDiff.dirty_status)}</pre></div>` : ""}
    </div>`;
  }

  async function refreshGroupDrawer(groupId, silent) {
    var seq = ++requestSeq.groupDrawer;
    try {
      var results = await Promise.all([
        api("/api/v1/groups/" + encodeURIComponent(groupId) + "/detail"),
        api("/api/v1/groups/" + encodeURIComponent(groupId) + "/diff").catch(function () { return null; }),
        api("/api/v1/groups/" + encodeURIComponent(groupId) + "/metrics").catch(function () { return null; })
      ]);
      var detail = results[0];
      if (seq !== requestSeq.groupDrawer || state.selectedGroupId !== groupId) { return; }
      if (!detail || !detail.group) {
        throw new Error("任务组详情响应异常");
      }
      state.groupDetailData = detail;
      state.groupDiffData = results[1] && results[1].diff ? results[1].diff : null;
      state.groupMetricsData = results[2] && results[2].metrics ? results[2].metrics : (detail.metrics || null);
      renderGroupPage(detail);
    } catch (err) {
      if (seq !== requestSeq.groupDrawer || state.selectedGroupId !== groupId) { return; }
      byId("group-page-hero").innerHTML = `<div class="notice error">任务组详情加载失败：${escapeHtml(err.message)}</div>`;
      if (!silent) { showToast("任务组详情加载失败：" + err.message, "error"); }
    }
  }

  function renderGroupPage(detail) {
    var group = detail.group || {};
    var tasks = Array.isArray(detail.tasks) ? detail.tasks : [];
    var badges = detail.task_badges || {};
    var stats = detail.stats || {};
    var overview = detail.overview || {};
    var designDoc = detail.design_doc || null;
    var manifest = detail.manifest || null;
    var gitSummary = detail.git_summary || null;
    var timeline = Array.isArray(detail.timeline) ? detail.timeline : [];
    var status = String(group.status || "staged");
    var mode = String(group.dispatch_mode || "gated");
    var ymd = groupDateYMD(group);
    var total = Number(stats.total_tasks) || tasks.length || 0;
    var done = Number(stats.done_tasks) || 0;
    var pct = total > 0 ? Math.round((done * 100) / total) : 0;
    var readyCount = dispatchableTasks(group.group_id).length;
    var recovery = detail.recovery || recoveryForGroup(group.group_id);
    var needsIntervention = !!recovery || tasks.some(function (t) { return t.status === "escalated"; });
    var interventionTaskId = recoveryAttachedIds(recovery)[0] || "";
    if (!interventionTaskId) {
      var escalatedTask = tasks.find(function (t) { return t.status === "escalated"; });
      if (escalatedTask) { interventionTaskId = escalatedTask.task_id; }
    }
    var interventionBadge = needsIntervention ? `<span class="intervention-badge">⚠ 需要介入</span>` : "";
    var recoveryStrip = recovery ? recoverySummaryHtml(recovery) : "";

    byId("group-page-crumb").textContent = (group.group_id || "任务组") + " · " + (group.title || "");
    byId("group-page-actions").innerHTML = `
      ${needsIntervention && interventionTaskId ? `<button class="btn btn-danger btn-sm" type="button" data-jump-task="${escapeHtml(interventionTaskId)}">去处理介入</button>` : ""}
      ${readyCount > 0 ? `<button class="btn btn-primary btn-sm" type="button" data-group-page-dispatch="${escapeHtml(group.group_id)}">推送就绪任务（${readyCount}）</button>` : ""}
      ${status === "staged" ? `<button class="btn btn-danger btn-sm" type="button" data-group-detail-delete="${escapeHtml(group.group_id)}">删除暂存组</button>` : ""}
    `;

    byId("group-page-hero").innerHTML = `
      <div class="hero-top">
        <div>
          <div class="hero-title-row">
            <span class="group-id">${escapeHtml(group.group_id)}</span>
            <h2 class="hero-title">${escapeHtml(group.title || group.group_id)}</h2>
            <span class="status-badge status-${escapeHtml(groupStatusBadgeClass(status))}">${escapeHtml(GROUP_STATUS_LABELS[status] || status)}</span>
            <span class="dispatch-badge dispatch-${escapeHtml(mode)}">${escapeHtml(dispatchModeLabel(mode))}</span>
            ${interventionBadge}
          </div>
          <div class="hero-meta-row">
            <span>标题锁定不可修改</span>
            <span>日期 <code>${escapeHtml(ymd || "—")}</code></span>
            <span>工作区 <code>${escapeHtml(group.repo_path || "—")}</code></span>
            <span>起点基线 <code>${escapeHtml(group.base_commit || "—")}</code></span>
            <span>发布架构师 <code>${escapeHtml(String(group.owner_architect || "").trim() || "未标记")}</code></span>
            <span>执行器 <code>${escapeHtml(String(group.default_executor || "").trim() || "暂存待选")}</code></span>
            <span>Provider <code>${escapeHtml(String(group.default_model_provider || "").trim() || "—")}</code></span>
            <span>模型 <code>${escapeHtml(String(group.default_model || "").trim() || "暂存待选")}</code></span>
            <span>推理强度 <code>${escapeHtml(String(group.default_reasoning_effort || "").trim() || "暂存待选")}</code></span>
            <span>开发集成枝 <code>${escapeHtml(group.integration_branch || "—")}</code></span>
            <span>创建 <code>${escapeHtml(formatTime(group.created_at))}</code></span>
            <span>更新 <code>${escapeHtml(formatTime(group.updated_at))}</code></span>
          </div>
        </div>
      </div>
      ${recoveryStrip}
      <div class="progress-wrap">
        <div class="progress-head">
          <span>整体交付进度</span>
          <strong>${done} / ${total} 个子任务已完成（${pct}%）</strong>
        </div>
        <div class="progress-track"><div class="progress-fill" style="width:${pct}%"></div></div>
      </div>
      <div class="kpi-strip">
        <div class="kpi-item kpi-ok"><span>已完成 / 总数</span><strong>${done}/${total}</strong></div>
        <div class="kpi-item"><span>执行中 / 待审验</span><strong>${Number(stats.running_tasks) || 0} / ${Number(stats.pending_tasks) || 0}</strong></div>
        <div class="kpi-item ${(Number(stats.manual_held_tasks) || 0) > 0 ? "kpi-warn" : ""}"><span>✋ 待人工放行</span><strong>${Number(stats.manual_held_tasks) || 0}</strong></div>
        <div class="kpi-item ${(Number(stats.escalated_tasks) || 0) > 0 ? "kpi-alert" : ""}"><span>需人工处理</span><strong>${Number(stats.escalated_tasks) || 0}</strong></div>
        <div class="kpi-item ${(Number(stats.open_issues) || 0) + (Number(stats.open_questions) || 0) > 0 ? "kpi-warn" : ""}"><span>未处理问题 / 待答提问</span><strong>${Number(stats.open_issues) || 0} / ${Number(stats.open_questions) || 0}</strong></div>
        <div class="kpi-item"><span>集成枝提交 / 改动文件</span><strong>${gitSummary && gitSummary.available ? (gitSummary.commit_count + " / " + gitSummary.files_changed) : "—"}</strong></div>
      </div>
    `;

    var notesFocused = document.activeElement && document.activeElement.id === "group-detail-notes-input";
    var preservedNotes = notesFocused ? document.activeElement.value : (group.notes || "");
    var decisionsHtml = overview.decisions || overview.non_goals
      ? `<div class="overview-field">
          <span class="overview-label">⚖️ 关键拍板与边界约束</span>
          <div class="overview-value">${escapeHtml([overview.decisions, overview.non_goals ? "明确不做 / 边界：\n" + overview.non_goals : ""].filter(Boolean).join("\n\n"))}</div>
        </div>`
      : `<div class="overview-field">
          <span class="overview-label">⚖️ 关键拍板与开发分支约定</span>
          <div class="overview-value">所有子任务均在独立开发集成枝 ${escapeHtml(group.integration_branch || "—")} 上链式推进，主分支全程保持干净，人工实测确认后再合入主干。</div>
        </div>`;
    byId("group-page-overview").innerHTML = `
      <div class="overview-header">
        <div>
          <h3 class="overview-name">前因后果总览</h3>
          <p class="hint">为什么要做、要做成什么、影响面多大，以及关键架构拍板</p>
        </div>
      </div>
      <div class="overview-fields">
        <div class="overview-field">
          <span class="overview-label">⚙️ 共用执行配置（执行器 / Provider / 模型 / 推理强度）</span>
          <div class="overview-value">执行器：<code>${escapeHtml(String(group.default_executor || "").trim() || "暂存待选")}</code> · Provider：<code>${escapeHtml(String(group.default_model_provider || "").trim() || "—")}</code> · 模型：<code>${escapeHtml(String(group.default_model || "").trim() || "暂存待选")}</code> · 推理强度：<code>${escapeHtml(String(group.default_reasoning_effort || "").trim() || "暂存待选")}</code></div>
        </div>
        <div class="overview-field">
          <span class="overview-label">🎯 具体目的（为什么做）</span>
          <div class="overview-value">${escapeHtml(overview.purpose || group.title || "（暂无）")}</div>
        </div>
        <div class="overview-field">
          <span class="overview-label">🏁 要达成的目标（做成什么样）</span>
          <div class="overview-value">${escapeHtml(overview.goal || group.title || "（暂无）")}</div>
        </div>
        <div class="overview-field">
          <span class="overview-label">🌊 影响面有多大（涉及范围与风险）</span>
          <div class="overview-value">${escapeHtml(overview.impact_scope || "（暂无）")}</div>
        </div>
        ${decisionsHtml}
      </div>
      <div class="overview-notes-box">
        <label class="overview-label" for="group-detail-notes-input">📝 人类备注（可在此直接修改保存；标题锁定不可改）</label>
        <textarea id="group-detail-notes-input" class="notes-textarea" rows="3" placeholder="记录给人类查看的说明、排期、验收结论或注意事项（留空保存可清空）">${escapeHtml(preservedNotes)}</textarea>
        <div class="form-actions">
          <button id="group-detail-notes-save" class="btn btn-primary btn-sm" type="button" data-group-notes-save="${escapeHtml(group.group_id)}">保存备注</button>
        </div>
      </div>
    `;

    var taskRows = tasks.length ? tasks.map(function (t) {
      var cls = statusClass(t.status);
      var tNotes = String(t.notes || "").trim();
      var deps = Array.isArray(t.depends_on) && t.depends_on.length ? t.depends_on.join(", ") : "无前置（波次起点）";
      var b = badges[t.task_id] || {};
      var mergeInfo = deriveTaskMergeInfo(t, timeline);
      var held = !!t.manual_hold;
      var holdReason = String(t.manual_hold_reason || "").trim();
      var alerts = [];
      if (held) { alerts.push('<span class="manual-hold-badge">✋ 待人工放行</span>'); }
      if (t.status === "escalated") { alerts.push('<span class="intervention-badge">⚠ 需要介入</span>'); }
      if (b.open_issues > 0) { alerts.push(`<span class="issue-alert">⚠ ${b.open_issues} 问题</span>`); }
      if (b.open_questions > 0) { alerts.push(`<span class="issue-alert">❓ ${b.open_questions} 提问</span>`); }
      if (t.reject_count > 0 || t.rework_count > 0) { alerts.push(`<span class="counters">打回 ${t.reject_count} · 返工 ${t.rework_count}</span>`); }
      var gateBtn = held
        ? `<button class="btn btn-ok btn-sm" type="button" data-quick-release="${escapeHtml(t.task_id)}">✅ 放行</button>`
        : (canManualHold(t)
            ? `<button class="btn btn-ghost btn-sm" type="button" data-quick-hold="${escapeHtml(t.task_id)}">✋ Block</button>`
            : "");
      return `<div class="group-task-row${held ? " row-held" : ""}">
        <button type="button" class="group-task-main" data-jump-task="${escapeHtml(t.task_id)}">
          <span class="task-id">${escapeHtml(t.task_id)}</span>
          <span class="group-task-link-body">
            <strong>${escapeHtml(t.title || t.task_id)}</strong>
            <span class="group-task-meta">
              <span>前置：${escapeHtml(deps)}</span>
              <span>目标执行器 <code>${escapeHtml(taskTargetExecutor(t, group))}</code></span>
              <span>合并：<span class="merge-status-badge merge-status-${escapeHtml(mergeInfo.kind)}">${escapeHtml(mergeInfo.label)}</span></span>
              ${held && holdReason ? `<span>✋ ${escapeHtml(holdReason)}</span>` : ""}
              ${t.merge_commit ? `<span>合入：<code>${escapeHtml(t.merge_commit)}</code></span>` : ""}
              ${tNotes ? `<span>📝 ${escapeHtml(tNotes)}</span>` : ""}
            </span>
          </span>
        </button>
        <div class="group-task-right">
          ${alerts.join("")}
          <span class="status-badge status-${cls}">${escapeHtml(statusLabel(t.status))}</span>
          ${gateBtn}
        </div>
      </div>`;
    }).join("") : `<p class="muted">该任务组暂无子任务。</p>`;
    byId("group-page-tasks").innerHTML = `
      <div class="card-head">
        <div>
          <h3>组内子任务执行清单（${tasks.length} 个）</h3>
          <p class="muted">点击任意子任务进入独立的子任务详情页（支持查看原始总需求、上下游因果链与交付报告）</p>
        </div>
      </div>
      <div class="group-task-list">${taskRows}</div>
    `;

    if (!state.groupDocTab) {
      state.groupDocTab = (designDoc && designDoc.exists) ? "design" : ((manifest && manifest.exists) ? "manifest" : "design");
    }
    renderGroupDocsHub(detail);
    renderGroupInsights(detail);
  }

  function renderGroupDocsHub(detail) {
    var box = byId("group-page-docs");
    if (!box || !detail) { return; }
    var designDoc = detail.design_doc || null;
    var manifest = detail.manifest || null;
    var gitSummary = detail.git_summary || null;
    var timeline = Array.isArray(detail.timeline) ? detail.timeline : [];
    var active = state.groupDocTab || "design";
    var tabs = [
      { id: "design", label: "📐 原始总需求与设计文档 (DESIGN.md)", badge: designDoc && designDoc.exists ? "原始需求" : "未生成", missing: !(designDoc && designDoc.exists) },
      { id: "manifest", label: "📋 架构师交接单 (MANIFEST.md)", badge: manifest && manifest.exists ? "已就绪" : "无", missing: !(manifest && manifest.exists) },
      { id: "git", label: "🧬 代码变更与 Git 脉络", badge: gitSummary && gitSummary.available ? (gitSummary.commit_count + " commits") : "无", missing: !(gitSummary && gitSummary.available) },
      { id: "timeline", label: "🕒 全组事件时间线", badge: String(timeline.length), missing: !timeline.length }
    ];
    var contentHtml = "";
    if (active === "design") {
      contentHtml = renderRichDoc(designDoc, "该任务组尚未落盘总需求设计文档（DESIGN.md）。后续经 /taskhub 拆包时会自动生成并展示在这里。", "group-design");
    } else if (active === "manifest") {
      contentHtml = renderRichDoc(manifest, "暂无 MANIFEST.md 架构师交接单。", "group-manifest");
    } else if (active === "git") {
      contentHtml = renderGitGroupPanel(gitSummary);
    } else {
      contentHtml = renderTimeline(timeline);
    }
    box.innerHTML = `
      <div class="doc-hub-head">
        <div>
          <h3>原始需求、交接单与代码演进</h3>
          <p class="muted">从最初定稿的原始需求，到架构拆包交接单、真实 Git 提交与完整事件流</p>
        </div>
        <div class="doc-tabs" role="tablist">
          ${tabs.map(function (tab) {
            return `<button type="button" class="doc-tab-btn${tab.id === active ? " active" : ""}" data-group-doc-tab="${tab.id}">
              <span>${escapeHtml(tab.label)}</span>
              <span class="doc-tab-badge${tab.missing ? " missing" : ""}">${escapeHtml(tab.badge)}</span>
            </button>`;
          }).join("")}
        </div>
      </div>
      <div class="doc-hub-body">${contentHtml}</div>
    `;
  }

  async function saveGroupDetailNotes(groupId, button) {
    if (!groupId || state.groupDetailNotesBusy) { return; }
    var input = byId("group-detail-notes-input");
    var notes = input ? input.value : "";
    state.groupDetailNotesBusy = true;
    setBusy(button, true);
    try {
      await api("/api/v1/groups/" + encodeURIComponent(groupId) + "/notes", {
        method: "PATCH",
        body: { notes: notes }
      });
      showToast("已保存任务组 " + groupId + " 备注", "ok");
      await Promise.all([loadBoard(), refreshGroupDrawer(groupId, true)]);
    } catch (err) {
      showToast("保存备注失败：" + err.message, "error");
    } finally {
      state.groupDetailNotesBusy = false;
      setBusy(button, false);
    }
  }

  async function saveTaskDetailNotes(taskId, button) {
    if (!taskId || state.taskNotesBusy) { return; }
    var input = byId("task-detail-notes-input");
    var notes = input ? input.value : "";
    state.taskNotesBusy = true;
    setBusy(button, true);
    try {
      await api("/api/v1/tasks/" + encodeURIComponent(taskId) + "/notes", {
        method: "PATCH",
        body: { notes: notes }
      });
      showToast("已保存任务 " + taskId + " 备注", "ok");
      await Promise.all([loadBoard(), refreshDrawer(taskId, true)]);
    } catch (err) {
      showToast("保存任务备注失败：" + err.message, "error");
    } finally {
      state.taskNotesBusy = false;
      setBusy(button, false);
    }
  }

  async function refreshDrawer(taskId, silent) {
    var seq = ++requestSeq.drawer;
    try {
      var results = await Promise.all([
        api("/api/v1/tasks/" + encodeURIComponent(taskId)),
        api("/api/v1/tasks/" + encodeURIComponent(taskId) + "/detail"),
        api("/api/v1/tasks/" + encodeURIComponent(taskId) + "/session-state").catch(function () { return null; }),
        api("/api/v1/tasks/" + encodeURIComponent(taskId) + "/questions").catch(function () { return null; }),
        api("/api/v1/tasks/" + encodeURIComponent(taskId) + "/diff").catch(function () { return null; })
      ]);
      if (seq !== requestSeq.drawer || state.selectedTaskId !== taskId) { return; }
      var task = results[0];
      var detail = results[1] || {};
      if (!task || task.task_id !== taskId) {
        throw new Error("任务详情响应异常");
      }
      var runtime = results[2] && results[2].state ? results[2].state : (detail.runtime_state || null);
      var questions = results[3] && Array.isArray(results[3].questions)
        ? results[3].questions
        : (Array.isArray(detail.questions) ? detail.questions : []);
      var diffData = results[4] && results[4].diff ? results[4].diff : null;
      renderDrawer(task, detail, runtime, questions, diffData);
    } catch (err) {
      if (seq !== requestSeq.drawer || state.selectedTaskId !== taskId) { return; }
      byId("detail-summary").innerHTML = `<div class="notice error">任务详情加载失败：${escapeHtml(err.message)}</div>`;
      if (!silent) { showToast("任务详情加载失败：" + err.message, "error"); }
    }
  }

  function renderDetailItem(label, valueHtml) {
    return `<div class="detail-item"><span class="meta-label">${escapeHtml(label)}</span><span class="meta-value">${valueHtml}</span></div>`;
  }

  function renderDrawer(task, detail, runtimeState, questions, diffData) {
    var group = (detail && detail.group) || state.groups.find(function (item) { return item.group_id === task.group_id; }) || {};
    state.drawerTask = task;
    state.drawerGroup = group;
    state.taskDetailBundle = { task: task, group: group, detail: detail, diff: diffData || null };
    var runtime = runtimeState || detail.runtime_state || null;
    var questionList = Array.isArray(questions) ? questions : (Array.isArray(detail.questions) ? detail.questions : []);
    var observers = state.observers.filter(function (obs) { return obs.task_id === task.task_id; });
    var online = observers.some(function (obs) { return !!obs.online; });
    var depList = Array.isArray(task.depends_on) && task.depends_on.length ? task.depends_on.map(function (dep) { return escapeHtml(dep); }).join("、") : "无";
    var maxReject = Number(task.max_rejects) || 3;
    var maxRework = Number(task.max_reworks) || 3;
    var baseValue = effectiveBase(task, group) || "—";
    var mergeValue = String(task.merge_commit || detail.merge_commit || "").trim();
    var issueCount = openIssues(detail.issues).length;
    var overview = detail.overview || {};
    var groupOverview = detail.group_overview || {};
    var upstream = Array.isArray(detail.upstream_tasks) ? detail.upstream_tasks : [];
    var downstream = Array.isArray(detail.downstream_tasks) ? detail.downstream_tasks : [];
    var diagnosis = detail.diagnosis || null;
    var groupRecovery = detail.group_recovery || recoveryForGroup(task.group_id);

    byId("task-page-crumb").textContent = (task.task_id || "任务") + " · " + (task.title || "");
    var groupCrumb = byId("task-page-group-crumb");
    var groupSep = byId("task-page-group-sep");
    if (task.group_id) {
      groupCrumb.textContent = "任务组 " + task.group_id;
      groupCrumb.setAttribute("data-open-group-from-task", task.group_id);
      groupCrumb.classList.remove("hidden");
      groupSep.classList.remove("hidden");
    } else {
      groupCrumb.classList.add("hidden");
      groupSep.classList.add("hidden");
    }
    byId("task-page-actions").innerHTML = task.group_id
      ? `<button class="btn btn-sm" type="button" data-open-group-from-task="${escapeHtml(task.group_id)}">查看所属任务组详情</button>`
      : "";

    var held = !!task.manual_hold;
    var holdReason = String(task.manual_hold_reason || "").trim();
    var allUpstreamDone = upstream.every(function (u) { return u.status === "done"; });
    var manualGateHtml = "";
    if (held) {
      var readyHint = task.status === "staged"
        ? "当前任务组处于暂存态；您现在可以提前放行，也可以等启动组并核查完毕后再放行。"
        : (allUpstreamDone
            ? "所有前置依赖已全部满足，目前仅等待您点击「手动放行」，放行后立即解锁进入就绪队列！"
            : "仍有上游前置依赖未完成；您可提前解除人工闸门，解除后将在上游完成时自动解锁。");
      manualGateHtml = `<div class="manual-gate-banner">
        <strong>✋ 人工前置闸门已锁定 — 等待您的手动放行</strong>
        <p>卡住原因：${escapeHtml(holdReason || "需人工确认后放行")} · ${escapeHtml(readyHint)}</p>
        <div class="manual-gate-bar">
          <input id="task-release-reason-input" type="text" placeholder="可选：填写放行确认说明（记录进审计时间线）">
          <button class="btn btn-ok" type="button" data-task-release-btn="${escapeHtml(task.task_id)}">✅ 确认并手动放行</button>
        </div>
      </div>`;
    } else if (canManualHold(task)) {
      manualGateHtml = `<div class="manual-gate-bar">
        <span class="muted">${task.manual_released_at ? "✅ 已于 " + escapeHtml(formatTime(task.manual_released_at)) + " 人工放行 · " : ""}✋ 如需人工确认后再放行本任务：</span>
        <input id="task-hold-reason-input" type="text" placeholder="输入手动 Block 原因（例如：等模型下载完再跑）">
        <button class="btn btn-warning btn-sm" type="button" data-task-hold-btn="${escapeHtml(task.task_id)}">✋ 手动 Block（暂停放行）</button>
      </div>`;
    } else if (task.manual_released_at) {
      manualGateHtml = `<p class="hint">✅ 本任务曾设人工前置闸门，已于 ${escapeHtml(formatTime(task.manual_released_at))} 手动放行。</p>`;
    }

    byId("task-page-hero").innerHTML = `
      <div class="hero-top">
        <div>
          <div class="hero-title-row">
            <span class="task-id">${escapeHtml(task.task_id)}</span>
            <h2 class="hero-title">${escapeHtml(task.title || task.task_id)}</h2>
            ${held ? '<span class="manual-hold-badge">✋ 待人工放行</span>' : ""}
            <span class="status-badge status-${statusClass(task.status)}">${escapeHtml(statusLabel(task.status))}</span>
            ${runtimeBadgeHtml(runtime, task.status)}
          </div>
          <div class="hero-meta-row">
            <span>任务名锁定不可修改</span>
            <span>所属任务组 <code>${escapeHtml(task.group_id || "—")}</code>（${escapeHtml(group.title || "—")}）</span>
            <span>发布架构师 <code>${escapeHtml(String(group.owner_architect || "").trim() || "未标记")}</code></span>
            <span>目标执行器 <code>${escapeHtml(taskTargetExecutor(task, group))}</code></span>
            <span>工作区 <code>${escapeHtml(group.repo_path || "—")}</code></span>
            <span>创建 <code>${escapeHtml(formatTime(task.created_at))}</code></span>
            <span>更新 <code>${escapeHtml(formatTime(task.updated_at))}</code></span>
          </div>
        </div>
      </div>
      ${manualGateHtml}
      ${task.escalation_reason ? `<div class="escalation-reason">⚠ 升级原因：${escapeHtml(task.escalation_reason)}</div>` : ""}
      ${diagnosis ? `<div class="diagnosis-banner diagnosis-${escapeHtml(diagnosis.category || "healthy")}">
        <strong>🩺 故障诊断：${escapeHtml(diagnosis.reason || "未检测到异常")}</strong>
        <span>推荐动作：<span class="rec-action-highlight">${escapeHtml(diagnosis.recommended_label || diagnosis.recommended_action || "—")}</span></span>
        ${diagnosis.last_error ? `<code>${escapeHtml(diagnosis.last_error)}</code>` : ""}
        ${diagnosis.same_failure_streak ? `<span>连续同错：${escapeHtml(String(diagnosis.same_failure_streak))} 次</span>` : ""}
      </div>` : ""}
      ${groupRecovery ? recoverySummaryHtml(groupRecovery) : ""}
    `;

    var upHtml = upstream.length ? upstream.map(function (u) {
      return `<button type="button" class="chain-link" data-jump-task="${escapeHtml(u.task_id)}">
        <span class="chain-link-top">
          <span class="task-id">${escapeHtml(u.task_id)}</span>
          <span class="status-badge status-${statusClass(u.status)}">${escapeHtml(statusLabel(u.status))}</span>
        </span>
        <span class="chain-link-title">${escapeHtml(u.title || u.task_id)}</span>
        ${u.merge_commit ? `<small class="muted">合入：<code>${escapeHtml(u.merge_commit)}</code></small>` : ""}
      </button>`;
    }).join("") : `<p class="muted">无前置依赖（本任务为波次起点，直接从任务组基线启动）。</p>`;

    var downHtml = downstream.length ? downstream.map(function (d) {
      return `<button type="button" class="chain-link" data-jump-task="${escapeHtml(d.task_id)}">
        <span class="chain-link-top">
          <span class="task-id">${escapeHtml(d.task_id)}</span>
          <span class="status-badge status-${statusClass(d.status)}">${escapeHtml(statusLabel(d.status))}</span>
        </span>
        <span class="chain-link-title">${escapeHtml(d.title || d.task_id)}</span>
      </button>`;
    }).join("") : `<p class="muted">无下游依赖任务（末端收尾节点）。</p>`;

    byId("task-page-causality").innerHTML = `
      <div class="card-head">
        <div>
          <h3>前因后果链路（上游依赖 → 当前节点 → 下游影响）</h3>
          <p class="muted">理清本任务从哪里来、落在哪条代码基线上、完成后会解锁哪些后续任务</p>
        </div>
      </div>
      <div class="causality-grid">
        <div class="causality-col">
          <h3>⬅️ 前置依赖（前因 · ${upstream.length}）</h3>
          ${upHtml}
        </div>
        <div class="causality-col causality-current">
          <h3>📍 当前任务节点与代码血缘</h3>
          <div class="chain-meta-list">
            <div>开工基线（Effective Base）：<code>${escapeHtml(baseValue)}</code></div>
            <div>合入提交（Merge Commit）：<code>${escapeHtml(mergeValue || "尚未合入")}</code></div>
            <div>开发集成枝：<code>${escapeHtml(group.integration_branch || "—")}</code></div>
            <div>计划审次 / 交付轮次：Plan Rev ${escapeHtml(Number(task.plan_rev) || 0)} · Report Rev ${escapeHtml(Number(task.report_rev) || 0)}</div>
            <div>打回 / 返工：${Number(task.reject_count) || 0}/${maxReject} · ${Number(task.rework_count) || 0}/${maxRework}</div>
            <div>未处理问题 / 待答提问：${issueCount} / ${questionList.filter(function (q) { return q.status === "pending"; }).length}</div>
          </div>
        </div>
        <div class="causality-col">
          <h3>➡️ 下游解锁（后果 · ${downstream.length}）</h3>
          ${downHtml}
        </div>
      </div>
    `;

    var taskNotesFocused = document.activeElement && document.activeElement.id === "task-detail-notes-input";
    var preservedTaskNotes = taskNotesFocused ? document.activeElement.value : String(task.notes || "");
    byId("detail-overview").innerHTML = `
      <div class="overview-header">
        <div>
          <h3 class="overview-name">任务目的、目标、影响面与人类备注</h3>
          <p class="hint">任务名称锁定不可修改，人类备注可随时在此直接更新</p>
        </div>
      </div>
      <div class="overview-fields">
        <div class="overview-field">
          <span class="overview-label">🎯 具体目的（为什么做这个子任务）</span>
          <div class="overview-value">${escapeHtml(overview.purpose || task.title || "（暂无）")}</div>
        </div>
        <div class="overview-field">
          <span class="overview-label">🏁 要达成的目标（交付什么、怎么算完成）</span>
          <div class="overview-value">${escapeHtml(overview.goal || task.title || "（暂无）")}</div>
        </div>
        <div class="overview-field span-2">
          <span class="overview-label">🌊 影响面有多大（涉及文件、模块与风险边界）</span>
          <div class="overview-value">${escapeHtml(overview.impact_scope || "（暂无）")}</div>
        </div>
      </div>
      ${group.group_id ? `<div class="parent-context-strip">
        <strong>所属总需求背景（${escapeHtml(group.group_id)} · ${escapeHtml(group.title || "")}）：</strong>
        ${escapeHtml(groupOverview.purpose || groupOverview.goal || group.title || "")}
        ${group.notes ? `<br><span>📝 任务组备注：${escapeHtml(group.notes)}</span>` : ""}
      </div>` : ""}
      <div class="overview-notes-box">
        <label class="overview-label" for="task-detail-notes-input">📝 任务备注（可在此直接修改保存）</label>
        <textarea id="task-detail-notes-input" class="notes-textarea" rows="2" placeholder="记录给人类查看的备注（留空保存可清空；任务名不可改）">${escapeHtml(preservedTaskNotes)}</textarea>
        <div class="form-actions">
          <button id="task-detail-notes-save" class="btn btn-primary btn-sm" type="button" data-task-notes-save="${escapeHtml(task.task_id)}">保存任务备注</button>
        </div>
      </div>
    `;

    if (!state.taskDocTab) {
      var hasDesign = !!(detail.design_doc && detail.design_doc.exists);
      state.taskDocTab = hasDesign ? "design" : "task_md";
    }
    renderTaskGitSection(task, group, detail);
    renderTaskDocsHub(detail);

    byId("detail-summary").innerHTML = `
      <div class="detail-grid">
        ${renderDetailItem("Task ID", `<code>${escapeHtml(task.task_id)}</code>`)}
        ${renderDetailItem("所属任务组", `<code>${escapeHtml(task.group_id || "—")}</code>`)}
        ${renderDetailItem("发布架构师", `<code>${escapeHtml(String(group.owner_architect || "").trim() || "未标记")}</code>`)}
        ${renderDetailItem("目标执行器", `<code>${escapeHtml(taskTargetExecutor(task, group))}</code>`)}
        ${renderDetailItem("当前状态", `<span class="status-badge status-${statusClass(task.status)}">${escapeHtml(statusLabel(task.status))}</span>`)}
        ${renderDetailItem("Effective Base Commit", `<code>${escapeHtml(baseValue)}</code>`)}
        ${mergeValue ? renderDetailItem("Merge Commit", `<code>${escapeHtml(mergeValue)}</code>`) : ""}
        ${renderDetailItem("未处理问题", issueCount > 0 ? `<span class="issue-alert">⚠ ${issueCount} 条 open</span>` : "无")}
        ${renderDetailItem("worktree 分支", `<code>${escapeHtml(task.branch_name || "—")}</code>`)}
        ${renderDetailItem("worktree 路径", `<code>${escapeHtml(task.worktree_path || "—")}</code>`)}
        ${renderDetailItem("绑定的会话 ID", `<code>${escapeHtml(task.session_id || "未绑定")}</code>`)}
        ${renderDetailItem("观察者状态", `<span class="${online ? "observer-online" : "observer-offline"}">${online ? "🟢监听中" : "⚪已休眠"}</span>`)}
        ${renderDetailItem("实时运行态", runtime ? runtimeBadgeHtml(runtime, task.status) + (isTerminalTask(task.status) ? "" : " " + runtimeNudgeHtml(runtime)) : runtimeBadgeHtml(null, task.status))}
        ${renderDetailItem("打回 / 返工", `<span class="counters">打回 ${Number(task.reject_count) || 0}/${maxReject} · 返工 ${Number(task.rework_count) || 0}/${maxRework}</span>`)}
        ${renderDetailItem("depends_on 前置", depList)}
      </div>`;
    renderDrawerActions(task, group);
    renderMessagePanel(task);
    renderIssueSection(task, detail.issues);
    renderRuntimeSection(task, runtime);
    renderQuestionsSection(task, questionList);
    byId("detail-timeline").innerHTML = renderTimeline(detail.events);
    byId("detail-approvals").innerHTML = renderApprovals(detail.approvals);
    var taskDiffBox = byId("task-page-diff-body");
    if (taskDiffBox) {
      if (window.TaskHubModules && typeof window.TaskHubModules.renderPatchDiff === "function") {
        window.TaskHubModules.renderPatchDiff(taskDiffBox, diffData || null, detail.scope_check || null);
      } else {
        taskDiffBox.innerHTML = `<p class="muted">Diff 模块未加载。</p>`;
      }
    }
  }

  // deriveTaskMergeInfo 从任务字段与事件时间线推导目标 base 分支、最新合并任务与冲突文件。
  function deriveTaskMergeInfo(task, events) {
    var info = {
      label: "未推送",
      kind: "idle",
      mergeTaskId: "",
      status: "",
      mergeCommit: String(task.merge_commit || "").trim(),
      targetBaseBranch: "",
      sourceTaskBranch: String(task.branch_name || "").trim(),
      conflictFiles: [],
      error: "",
      updatedAt: "",
      branchDeleted: false,
      active: false
    };
    var taskId = String(task.task_id || "");
    var lastMergeEventSeq = 0;
    var lastBranchEventSeq = 0;
    var list = Array.isArray(events) ? events : [];
    list.forEach(function (ev) {
      if (!ev || !ev.event_type) { return; }
      if (taskId && ev.task_id && String(ev.task_id) !== taskId) { return; }
      var type = String(ev.event_type);
      var payload = ev.payload && typeof ev.payload === "object" ? ev.payload : {};
      var seq = Number(ev.seq) || 0;
      if (type === "merge_task_created") {
        info.mergeTaskId = String(payload.merge_task_id || info.mergeTaskId || "");
        info.status = String(payload.status || "queued");
        info.targetBaseBranch = String(payload.target_base_branch || info.targetBaseBranch || "");
        info.sourceTaskBranch = String(payload.source_task_branch || info.sourceTaskBranch || "");
        info.conflictFiles = [];
        info.error = "";
        info.updatedAt = String(ev.created_at || "");
        lastMergeEventSeq = seq;
      } else if (type === "merge_task_dispatched") {
        if (payload.merge_task_id && info.mergeTaskId && String(payload.merge_task_id) !== info.mergeTaskId) { return; }
        info.mergeTaskId = String(payload.merge_task_id || info.mergeTaskId || "");
        info.status = String(payload.status || "dispatched");
        info.updatedAt = String(ev.created_at || "");
        lastMergeEventSeq = seq;
      } else if (type === "merge_task_merged") {
        info.mergeTaskId = String(payload.merge_task_id || info.mergeTaskId || "");
        info.status = "merged";
        info.mergeCommit = String(payload.merge_commit || info.mergeCommit || "");
        info.conflictFiles = [];
        info.error = "";
        info.updatedAt = String(ev.created_at || "");
        lastMergeEventSeq = seq;
      } else if (type === "merge_task_conflict") {
        info.mergeTaskId = String(payload.merge_task_id || info.mergeTaskId || "");
        info.status = "conflict";
        info.conflictFiles = Array.isArray(payload.conflict_files) ? payload.conflict_files.map(String) : [];
        info.error = String(payload.error || payload.message || "");
        info.updatedAt = String(ev.created_at || "");
        lastMergeEventSeq = seq;
      } else if (type === "merge_task_failed") {
        info.mergeTaskId = String(payload.merge_task_id || info.mergeTaskId || "");
        info.status = "failed";
        info.error = String(payload.error || payload.message || "");
        info.updatedAt = String(ev.created_at || "");
        lastMergeEventSeq = seq;
      } else if (type === "task_branch_deleted") {
        info.branchDeleted = true;
        lastBranchEventSeq = seq;
      }
    });
    if (info.branchDeleted && lastMergeEventSeq > lastBranchEventSeq) {
      info.branchDeleted = false;
    }
    if (!info.status && info.mergeCommit) { info.status = "merged"; }
    var status = String(info.status || "");
    var activeStatuses = { queued: true, dispatched: true, pushing: true, in_progress: true, merging: true };
    var taskStatus = String(task.status || "");
    if (info.branchDeleted) {
      info.label = "已删分支";
      info.kind = "deleted";
    } else if (status === "conflict") {
      info.label = "合并冲突";
      info.kind = "conflict";
    } else if (status === "merged" || info.mergeCommit) {
      info.label = "已合并（分支留档）";
      info.kind = "merged";
    } else if (activeStatuses[status]) {
      info.label = status === "queued" ? "合并排队中" : "合并执行中";
      info.kind = "active";
      info.active = true;
    } else if (status === "failed") {
      info.label = "合并失败";
      info.kind = "failed";
    } else if (taskStatus === "done") {
      info.label = "待合并";
      info.kind = "pending";
    } else if (taskStatus === "pending_verify") {
      info.label = "待合并";
      info.kind = "pending";
    } else if (taskStatus === "merging") {
      info.label = "合并执行中";
      info.kind = "active";
      info.active = true;
      if (!info.status) { info.status = "merging"; }
    } else if (taskStatus === "escalated" && /preflight|预检|驳回/i.test(String(task.escalation_reason || ""))) {
      info.label = "预检驳回";
      info.kind = "rejected";
    } else {
      info.label = "未推送";
      info.kind = "idle";
    }
    return info;
  }

  // deriveTaskPreflight 优先读取预检事件，否则按任务是否已建立基线推导预检状态。
  function deriveTaskPreflight(task, events, baseCommit) {
    var list = Array.isArray(events) ? events : [];
    for (var i = list.length - 1; i >= 0; i--) {
      var ev = list[i];
      if (!ev || String(ev.event_type || "").indexOf("preflight") === -1) { continue; }
      var payload = ev.payload && typeof ev.payload === "object" ? ev.payload : {};
      var result = payload.preflight && typeof payload.preflight === "object" ? payload.preflight : payload;
      if (result && typeof result.ok === "boolean") {
        if (result.ok) { return { label: "预检通过", kind: "passed" }; }
        var code = String(result.code || "");
        var message = String(result.message || result.error || "");
        return {
          label: "预检驳回" + (code ? "（" + code + "）" : "") + (message ? "：" + message : ""),
          kind: "rejected"
        };
      }
    }
    if (!String(baseCommit || "").trim() || String(baseCommit) === "—") {
      return { label: "无法预检（缺少任务基线）", kind: "unknown" };
    }
    var status = String(task.status || "");
    if (status === "staged" || status === "blocked" || status === "ready") {
      return { label: "待预检（尚未开工）", kind: "pending" };
    }
    if (String(task.worktree_path || "").trim() || String(task.branch_name || "").trim() ||
        String(task.effective_base_commit || "").trim()) {
      return { label: "预检通过（已建立任务基线）", kind: "passed" };
    }
    return { label: "待预检", kind: "pending" };
  }

  function renderTaskGitSection(task, group, detail) {
    var box = byId("task-page-git-body");
    if (!box) { return; }
    var events = detail && Array.isArray(detail.events) ? detail.events : [];
    var info = deriveTaskMergeInfo(task, events);
    var baseCommit = String(task.effective_base_commit || (group && group.base_commit) || "").trim() || "—";
    var managedBaseBranch = group && group.group_id ? "refs/heads/taskhub/" + group.group_id + "/base" : "";
    var baseBranch = String(info.targetBaseBranch || managedBaseBranch || (group && group.integration_branch) || "").trim() || "—";
    var taskBranch = String(info.sourceTaskBranch || task.branch_name || "").trim() || "—";
    var preflight = deriveTaskPreflight(task, events, baseCommit);
    var taskStatus = String(task.status || "");
    var canMerge = !info.branchDeleted && !info.active && taskStatus !== "staged" && taskStatus !== "blocked" && taskStatus !== "ready";
    var canDelete = !info.branchDeleted && taskBranch !== "—";
    var rawLabel = window.TaskHubModules && typeof window.TaskHubModules.mergeStatusLabel === "function"
      ? window.TaskHubModules.mergeStatusLabel(info.status)
      : "";
    box.innerHTML = `
      <div class="task-git-grid">
        <div class="task-git-field"><span class="meta-label">目标 base_branch</span><span class="meta-value"><code>${escapeHtml(baseBranch)}</code></span></div>
        <div class="task-git-field"><span class="meta-label">base_commit（开工基线）</span><span class="meta-value"><code>${escapeHtml(baseCommit)}</code></span></div>
        <div class="task-git-field"><span class="meta-label">任务分支</span><span class="meta-value"><code>${escapeHtml(taskBranch)}</code></span></div>
        <div class="task-git-field"><span class="meta-label">最新提交（Merge Commit）</span><span class="meta-value"><code>${escapeHtml(info.mergeCommit || "尚未合入")}</code></span></div>
        <div class="task-git-field"><span class="meta-label">预检状态</span><span class="meta-value"><span class="merge-status-badge preflight-status-${escapeHtml(preflight.kind)}">${escapeHtml(preflight.label)}</span></span></div>
        <div class="task-git-field"><span class="meta-label">合并状态</span><span class="meta-value"><span class="merge-status-badge merge-status-${escapeHtml(info.kind)}">${escapeHtml(info.label)}</span>${rawLabel && info.status && rawLabel !== info.label ? `<span class="muted">（记录状态：${escapeHtml(rawLabel)}）</span>` : ""}</span></div>
      </div>
      <div class="task-git-actions">
        <button class="btn btn-primary btn-sm" type="button" data-task-git-merge="${escapeHtml(task.task_id)}"${canMerge ? "" : " disabled"}>合并到 base 分支</button>
        <button class="btn btn-danger btn-sm" type="button" data-task-branch-delete="${escapeHtml(task.task_id)}"${canDelete ? "" : " disabled"}>删除任务分支</button>
        <span class="muted">合并会创建合并任务并派发给执行器智能体；删除分支仅移除留档的任务分支 ref</span>
      </div>
      <div id="task-page-git-merge" class="merge-progress-container"></div>
    `;
    var mergeBox = byId("task-page-git-merge");
    if (mergeBox && window.TaskHubModules && typeof window.TaskHubModules.renderMergeProgress === "function") {
      window.TaskHubModules.renderMergeProgress(mergeBox, Object.assign({}, info, {
        updatedAt: info.updatedAt ? formatTime(info.updatedAt) : ""
      }));
    }
  }

  async function mergeTaskToBase(taskId, button) {
    var bundle = state.taskDetailBundle || {};
    var task = bundle.task || state.tasks.find(function (item) { return item.task_id === taskId; });
    if (!task) {
      showToast("未找到任务 " + taskId, "error");
      return;
    }
    var groupId = String(task.group_id || (bundle.group && bundle.group.group_id) || "").trim();
    if (!groupId) {
      showToast("任务缺少所属任务组，无法发起合并", "error");
      return;
    }
    var authPanel = window.TaskHubModules && window.TaskHubModules.authNodesPanel;
    if (!authPanel || typeof authPanel.adminRequest !== "function") {
      showToast("节点与授权模块未加载，无法发起合并", "error");
      return;
    }
    if (button) { button.disabled = true; }
    try {
      var result = await authPanel.adminRequest("/api/v1/groups/" + encodeURIComponent(groupId) + "/git/merge", {
        method: "POST",
        body: { task_id: taskId }
      });
      var mergeTaskId = result && result.merge_task_id ? result.merge_task_id : "";
      showToast("合并任务已创建" + (mergeTaskId ? "：" + mergeTaskId : "") + "（" + ((result && result.status) || "queued") + "）", "ok");
      await refreshDrawer(taskId, true);
    } catch (err) {
      if (!(err && (err.code === "login_required" || err.status === 401))) {
        showToast("创建合并任务失败：" + (err && err.message ? err.message : "未知错误"), "error");
      }
    } finally {
      if (button) { button.disabled = false; }
    }
  }

  async function deleteTaskBranch(taskId, button) {
    var bundle = state.taskDetailBundle || {};
    var task = bundle.task || state.tasks.find(function (item) { return item.task_id === taskId; });
    if (!task) {
      showToast("未找到任务 " + taskId, "error");
      return;
    }
    var groupId = String(task.group_id || (bundle.group && bundle.group.group_id) || "").trim();
    if (!groupId) {
      showToast("任务缺少所属任务组，无法删除分支", "error");
      return;
    }
    var authPanel = window.TaskHubModules && window.TaskHubModules.authNodesPanel;
    if (!authPanel || typeof authPanel.adminRequest !== "function") {
      showToast("节点与授权模块未加载，无法删除任务分支", "error");
      return;
    }
    if (!window.confirm("确认删除任务 " + taskId + " 的留档分支？\n该操作仅删除 TaskHub Managed Git 中的任务分支 ref，任务历史与合并提交保留，删除后不可恢复。")) {
      return;
    }
    if (button) { button.disabled = true; }
    try {
      await authPanel.adminRequest("/api/v1/groups/" + encodeURIComponent(groupId) + "/git/branches/" + encodeURIComponent(taskId), {
        method: "DELETE"
      });
      showToast("任务分支已删除（任务留档记录保留）", "ok");
      await refreshDrawer(taskId, true);
    } catch (err) {
      if (!(err && (err.code === "login_required" || err.status === 401))) {
        showToast("删除任务分支失败：" + (err && err.message ? err.message : "未知错误"), "error");
      }
    } finally {
      if (button) { button.disabled = false; }
    }
  }

  function renderTaskDocsHub(detail) {
    var box = byId("task-page-docs");
    if (!box || !detail) { return; }
    var active = state.taskDocTab || "design";
    var designDoc = detail.design_doc || null;
    var taskMd = detail.task_md || null;
    var report = detail.delivery_report || null;
    var patch = detail.patch || null;
    var manifest = detail.manifest || null;
    var gitDiff = detail.git_diff || null;
    var tabs = [
      { id: "design", label: "📐 原始总需求设计 (DESIGN.md)", badge: designDoc && designDoc.exists ? "原始需求" : "未生成", missing: !(designDoc && designDoc.exists) },
      { id: "task_md", label: "📄 本任务规格书 (TASK.md)", badge: taskMd && taskMd.exists ? "规格" : "无", missing: !(taskMd && taskMd.exists) },
      { id: "report", label: "📦 交付报告 (delivery_report.md)", badge: report && report.exists ? "已交付" : "待交付", missing: !(report && report.exists) },
      { id: "git_diff", label: "🧬 实际代码改动", badge: gitDiff && gitDiff.available ? (gitDiff.files_changed + " 文件") : "无", missing: !(gitDiff && gitDiff.available) },
      { id: "patch", label: "🔧 返工补丁 (PATCH.md)", badge: patch && patch.exists ? "有返工" : "无", missing: !(patch && patch.exists), warn: !!(patch && patch.exists) },
      { id: "manifest", label: "📋 任务组交接单 (MANIFEST.md)", badge: manifest && manifest.exists ? "交接单" : "无", missing: !(manifest && manifest.exists) }
    ];
    var bodyHtml = "";
    if (active === "design") {
      bodyHtml = renderRichDoc(designDoc, "所属任务组尚未落盘原始总需求设计文档（DESIGN.md）。后续经 /taskhub 拆包时会自动生成并同步展示在每个子任务详情页中。", "task-design");
    } else if (active === "task_md") {
      bodyHtml = renderRichDoc(taskMd, "暂无 TASK.md", "task-md");
    } else if (active === "report") {
      bodyHtml = renderRichDoc(report, "暂无 delivery_report.md（任务交付后会显示在这里）", "task-report");
    } else if (active === "git_diff") {
      bodyHtml = renderGitTaskDiffPanel(gitDiff);
    } else if (active === "patch") {
      bodyHtml = renderRichDoc(patch, "暂无 PATCH.md（未触发返工）", "task-patch");
    } else {
      bodyHtml = renderRichDoc(manifest, "暂无 MANIFEST.md", "task-manifest");
    }
    box.innerHTML = `
      <div class="doc-hub-head">
        <div>
          <h3>原始总需求、施工规格与实际成果</h3>
          <p class="muted">直接在此对照最初定稿的原始需求文档、本任务契约、执行器交付报告与真实代码改动</p>
        </div>
        <div class="doc-tabs" role="tablist">
          ${tabs.map(function (tab) {
            var badgeCls = tab.warn ? " warn" : (tab.missing ? " missing" : "");
            return `<button type="button" class="doc-tab-btn${tab.id === active ? " active" : ""}" data-task-doc-tab="${tab.id}">
              <span>${escapeHtml(tab.label)}</span>
              <span class="doc-tab-badge${badgeCls}">${escapeHtml(tab.badge)}</span>
            </button>`;
          }).join("")}
        </div>
      </div>
      <div class="doc-hub-body">${bodyHtml}</div>
    `;
  }

  function renderMessagePanel(task) {
    var box = byId("detail-message");
    if (!box) { return; }
    var sessionBound = !!String(task.session_id || "").trim();
    var options = ["auto", "session"].map(function (mode) {
      var disabled = mode === "session" && !sessionBound ? " disabled" : "";
      return `<option value="${mode}"${disabled}>${escapeHtml(MESSAGE_MODE_LABELS[mode] || mode)}</option>`;
    }).join("");
    box.innerHTML = `
      <label class="form-row" for="detail-message-text">
        <span>消息正文（自动附带已批准文件清单与授权边界提醒）</span>
        <textarea id="detail-message-text" rows="3" placeholder="例如：请按 ISS-01 修正并在当前已批准清单内直接调整，完成后更新 delivery_report.md"></textarea>
      </label>
      <label class="form-row" for="detail-message-mode">
        <span>投递模式${sessionBound ? "" : "（当前任务未绑定会话，session 模式不可用）"}</span>
        <select id="detail-message-mode">${options}</select>
      </label>
      <label class="form-row checkbox-row" for="detail-message-interrupt">
        <span>
          <input id="detail-message-interrupt" type="checkbox"${sessionBound ? "" : " disabled"}>
          ⚡ 强制打断当前执行再发送（先中止死锁/卡死的当前步骤，再立即注入本消息；不勾则为普通插话）
        </span>
      </label>
      <div id="detail-message-status" class="notice hidden" role="status"></div>
      <div class="form-actions">
        <button id="detail-message-send" class="btn btn-primary" type="button">发送给执行会话</button>
      </div>
      <p class="hint">普通插话等待当前工具调用自然结束后切入；勾选「强制打断」会先强停当前阻塞回合再开启新回合。消息不改变任务状态。</p>`;
  }

  function renderIssueSection(task, issues) {
    var box = byId("detail-issues");
    if (!box) { return; }
    var list = Array.isArray(issues) ? issues : [];
    var rows = list.length ? list.map(function (issue) {
      var issueId = String(issue.issue_id || "");
      var status = String(issue.status || "open");
      var open = status === "open";
      var resolutionCell = open
        ? `<input type="text" class="issue-resolution-input" data-issue-resolution="${escapeHtml(issueId)}" placeholder="处理说明（可选）">`
        : `<span>${escapeHtml(issue.resolution || "—")}</span>`;
      var actionCell = open
        ? `<button class="btn btn-warning" type="button" data-issue-action="resolve" data-issue-id="${escapeHtml(issueId)}">标记已解决</button>`
        : `<span class="muted">已闭环</span>`;
      return `<tr data-issue-id="${escapeHtml(issueId)}">
        <td><code>${escapeHtml(issueId || "—")}</code></td>
        <td>${escapeHtml(issueLabel(ISSUE_SOURCE_LABELS, issue.source, "—"))}</td>
        <td>${escapeHtml(issueLabel(ISSUE_SEVERITY_LABELS, issue.severity, "—"))}</td>
        <td>${escapeHtml(issue.location || "—")}</td>
        <td>${escapeHtml(issue.summary || "—")}</td>
        <td><span class="issue-status issue-status-${escapeHtml(status)}">${escapeHtml(issueLabel(ISSUE_STATUS_LABELS, status, status))}</span></td>
        <td class="issue-resolution-cell">${resolutionCell}</td>
        <td>${actionCell}</td>
      </tr>`;
    }).join("") : `<tr><td colspan="8" class="empty-cell">暂无问题记录</td></tr>`;
    box.innerHTML = `
      <div class="table-wrap">
        <table class="issue-table">
          <thead>
            <tr>
              <th>ID</th><th>来源</th><th>级别</th><th>位置</th><th>摘要</th><th>状态</th><th>处理说明</th><th>操作</th>
            </tr>
          </thead>
          <tbody>${rows}</tbody>
        </table>
      </div>
      <div class="issue-form">
        <h4>登记问题</h4>
        <div class="issue-form-grid">
          <label class="form-row" for="issue-severity">
            <span>级别</span>
            <select id="issue-severity">
              <option value="blocker">blocker（阻塞）</option>
              <option value="suggestion" selected>suggestion（建议）</option>
              <option value="deferred">deferred（延后）</option>
            </select>
          </label>
          <label class="form-row" for="issue-location">
            <span>位置（可选）</span>
            <input id="issue-location" type="text" placeholder="如 core/web/app.js:120">
          </label>
        </div>
        <label class="form-row" for="issue-summary">
          <span>问题摘要</span>
          <input id="issue-summary" type="text" placeholder="一句话描述问题与期望调整">
        </label>
        <div id="detail-issue-status" class="notice hidden" role="status"></div>
        <div class="form-actions">
          <button id="detail-issue-add" class="btn btn-primary" type="button">登记问题</button>
        </div>
        <p class="hint">登记后立即写入主仓 delivery_report.md 的锚点问题表；来源由当前调用角色自动判定。</p>
      </div>`;
  }

  function renderRuntimeSection(task, runtime) {
    var box = byId("detail-runtime");
    if (!box) { return; }
    var state = runtime || null;
    var bound = !!String(task.session_id || "").trim();
    var terminal = isTerminalTask(task.status);
    var canNudge = bound && !terminal;
    var excerpt = state && state.last_assistant_excerpt ? String(state.last_assistant_excerpt) : "";
    var lastError = state && state.last_error ? String(state.last_error) : "";
    var idleSince = state && state.idle_since ? formatTime(state.idle_since) : "";
    var lastHeartbeat = state && state.last_heartbeat_at ? formatTime(state.last_heartbeat_at) : "";
    var lastNudged = state && state.last_nudged_at ? formatTime(state.last_nudged_at) : "";
    box.innerHTML = `
      <div class="runtime-head">
        ${runtimeBadgeHtml(state, task.status)}
        ${state && !terminal ? runtimeNudgeHtml(state) : ""}
        ${state && state.stalled_emitted ? '<span class="runtime-note">已触发停摆升级</span>' : ""}
      </div>
      <p class="hint">最近心跳：${escapeHtml(lastHeartbeat)} ${idleSince ? "· 进入空闲：" + escapeHtml(idleSince) : ""} ${lastNudged ? "· 上次轻推：" + escapeHtml(lastNudged) : ""}</p>
      <div class="runtime-block">
        <span class="meta-label">末条回复摘要（last_assistant_excerpt）</span>
        <pre class="preview small">${escapeHtml(excerpt || "（暂无）")}</pre>
      </div>
      <div class="runtime-block">
        <span class="meta-label">最近错误（last_error）</span>
        <pre class="preview small">${escapeHtml(lastError || "（无）")}</pre>
      </div>
      <div class="form-actions">
        <button class="btn btn-warning" type="button" data-runtime-action="nudge"${canNudge ? "" : " disabled"}>手动轻推（Nudge）</button>
        <button class="btn btn-danger" type="button" data-runtime-action="nudge-interrupt"${canNudge ? "" : " disabled"}>⚡ 强制打断并轻推</button>
        <button class="btn btn-danger" type="button" data-runtime-action="interrupt"${canNudge ? "" : " disabled"}>⏹ 强制停止当前回合</button>
      </div>
      ${terminal ? '<p class="hint">任务已进入终态，无需再轻推；若上方显示「收尾归档中」，说明执行端正在回填收尾日志，片刻后自动结束。</p>' : (bound ? "" : '<p class="hint">当前任务尚未绑定会话，无法执行轻推。</p>')}
    `;
  }

  function renderQuestionsSection(task, questions) {
    var box = byId("detail-questions");
    if (!box) { return; }
    var list = Array.isArray(questions) ? questions : [];
    if (!list.length) {
      box.innerHTML = `<p class="muted">暂无托管提问。</p>`;
      return;
    }
    box.innerHTML = list.map(function (question) {
      var qid = String(question.question_id || "");
      var status = String(question.status || "pending");
      var items = parseJsonList(question.questions_json);
      var answers = parseJsonList(question.answers_json);
      var itemsHtml = items.length ? items.map(function (item) {
        var optionList = Array.isArray(item.options) ? item.options : [];
        var optionsHtml = optionList.length ? '<div class="chip-row">' + optionList.map(function (opt) {
          return '<span class="chip">' + escapeHtml(opt && opt.label != null ? opt.label : opt) + '</span>';
        }).join("") + '</div>' : "";
        return `<div class="question-item">
          <div class="question-text">${item.header ? "<strong>" + escapeHtml(item.header) + "</strong> " : ""}${escapeHtml(item.question || "")}</div>
          ${item.detail ? '<p class="hint">' + escapeHtml(item.detail) + '</p>' : ""}
          ${optionsHtml}
        </div>`;
      }).join("") : '<div class="question-text">（未解析到提问正文）</div>';
      var answersHtml = answers.length ? answers.map(function (answer) {
        var selected = Array.isArray(answer.selected) ? answer.selected.join("、") : "";
        var custom = answer.custom ? String(answer.custom) : "";
        var parts = [];
        if (selected) { parts.push("选项：" + selected); }
        if (custom) { parts.push("补充：" + custom); }
        return '<div class="question-answer-item"><code>' + escapeHtml(answer.id || "q") + '</code> ' + escapeHtml(parts.join(" · ") || "（空）") + '</div>';
      }).join("") : "";
      var answerTextHtml = !answersHtml && question.answer_text
        ? '<div class="question-answer-item">答复：' + escapeHtml(question.answer_text) + '</div>'
        : "";
      var pendingHtml = status === "pending" ? `
        <label class="form-row" for="question-answer-${escapeHtml(qid)}">
          <span>答复正文（简写答复将覆盖该提问的全部问题 ID）</span>
          <input id="question-answer-${escapeHtml(qid)}" type="text" data-question-answer="${escapeHtml(qid)}" placeholder="输入答复后点击「提交答复」">
        </label>
        <div class="form-actions">
          <button class="btn btn-primary" type="button" data-question-action="answer" data-question-id="${escapeHtml(qid)}">提交答复</button>
        </div>` : "";
      return `<article class="question-card question-status-${escapeHtml(status)}" data-question-id="${escapeHtml(qid)}">
        <header class="question-head">
          <div>
            <code>${escapeHtml(qid || "Q-?")}</code>
            <span class="status-badge status-${escapeHtml(questionStatusClass(status))}">${escapeHtml(QUESTION_STATUS_LABELS[status] || status)}</span>
            <span class="muted">${escapeHtml(QUESTION_SOURCE_LABELS[question.source] || question.source || "")}</span>
          </div>
          <span class="muted">${escapeHtml(formatTime(question.created_at))}</span>
        </header>
        ${itemsHtml}
        ${answersHtml}
        ${answerTextHtml}
        ${pendingHtml}
      </article>`;
    }).join("");
  }

  function setBusy(button, busy) {
    if (button) { button.disabled = busy; }
  }

  async function dispatchGroup(groupId, button) {
    if (!groupId) { return; }
    setBusy(button, true);
    try {
      var result = await api("/api/v1/groups/" + encodeURIComponent(groupId) + "/dispatch", {
        method: "POST",
        body: {}
      });
      var dispatched = result && Array.isArray(result.dispatched) ? result.dispatched : [];
      var warnings = result && Array.isArray(result.warnings) ? result.warnings : [];
      if (dispatched.length) {
        showToast("已推送 " + dispatched.length + " 个就绪任务" + (warnings.length ? "（含 " + warnings.length + " 条警告）" : ""), "ok");
      } else {
        showToast("没有可推送的就绪任务" + (warnings.length ? "：" + warnings[0] : ""), warnings.length ? "error" : "ok");
      }
      await loadBoard();
    } catch (err) {
      showToast("推送就绪任务失败：" + err.message, "error");
    } finally {
      setBusy(button, false);
    }
  }

  async function sendArchitectMessage(button) {
    var taskId = state.selectedTaskId;
    if (!taskId) { return; }
    var textarea = byId("detail-message-text");
    var modeSelect = byId("detail-message-mode");
    var interruptEl = byId("detail-message-interrupt");
    var text = textarea ? textarea.value.trim() : "";
    if (!text) {
      showToast("消息正文不能为空", "error");
      return;
    }
    var mode = modeSelect ? modeSelect.value : "auto";
    var interrupt = !!(interruptEl && interruptEl.checked);
    if (state.messageBusy) { return; }
    state.messageBusy = true;
    setBusy(button, true);
    try {
      var result = await api("/api/v1/tasks/" + encodeURIComponent(taskId) + "/message", {
        method: "POST",
        body: { message: text, mode: mode, interrupt: interrupt }
      });
      var channel = result && result.delivery_channel ? result.delivery_channel : "unknown";
      showToast((interrupt ? "⚡ 已强制打断并发送消息" : "消息已发送") + "（投递通道：" + channel + "）", "ok");
      if (textarea) { textarea.value = ""; }
      if (interruptEl) { interruptEl.checked = false; }
      await Promise.all([loadBoard(), refreshDrawer(taskId, true)]);
    } catch (err) {
      showToast("发送消息失败：" + err.message, "error");
    } finally {
      state.messageBusy = false;
      setBusy(button, false);
    }
  }

  async function addIssue(button) {
    var taskId = state.selectedTaskId;
    if (!taskId) { return; }
    var summaryEl = byId("issue-summary");
    var locationEl = byId("issue-location");
    var severityEl = byId("issue-severity");
    var summary = summaryEl ? summaryEl.value.trim() : "";
    if (!summary) {
      showToast("问题摘要不能为空", "error");
      return;
    }
    if (state.issueBusy) { return; }
    state.issueBusy = true;
    setBusy(button, true);
    try {
      var result = await api("/api/v1/tasks/" + encodeURIComponent(taskId) + "/issues", {
        method: "POST",
        body: {
          severity: severityEl ? severityEl.value : "suggestion",
          location: locationEl ? locationEl.value.trim() : "",
          summary: summary
        }
      });
      var issueId = result && result.issue && result.issue.issue_id ? result.issue.issue_id : "";
      showToast("已登记问题" + (issueId ? " " + issueId : ""), "ok");
      await Promise.all([loadBoard(), refreshDrawer(taskId, true)]);
    } catch (err) {
      showToast("登记问题失败：" + err.message, "error");
    } finally {
      state.issueBusy = false;
      setBusy(button, false);
    }
  }

  async function resolveIssue(button) {
    var taskId = state.selectedTaskId;
    var issueId = button ? button.getAttribute("data-issue-id") : "";
    if (!taskId || !issueId) { return; }
    var scope = byId("detail-issues");
    var input = scope ? scope.querySelector('.issue-resolution-input[data-issue-resolution="' + issueId.replace(/"/g, "") + '"]') : null;
    var resolution = input && input.value.trim() ? input.value.trim() : "网页端标记已解决";
    if (state.issueBusy) { return; }
    state.issueBusy = true;
    setBusy(button, true);
    try {
      await api("/api/v1/tasks/" + encodeURIComponent(taskId) + "/issues/" + encodeURIComponent(issueId), {
        method: "PATCH",
        body: { status: "resolved", resolution: resolution }
      });
      showToast("问题 " + issueId + " 已标记为解决", "ok");
      await Promise.all([loadBoard(), refreshDrawer(taskId, true)]);
    } catch (err) {
      showToast("标记已解决失败：" + err.message, "error");
    } finally {
      state.issueBusy = false;
      setBusy(button, false);
    }
  }

  async function nudgeTask(button, interrupt) {
    var taskId = state.selectedTaskId;
    if (!taskId || state.nudgeBusy) { return; }
    state.nudgeBusy = true;
    setBusy(button, true);
    try {
      var result = await api("/api/v1/tasks/" + encodeURIComponent(taskId) + "/nudge", {
        method: "POST",
        body: interrupt ? { interrupt: true } : {}
      });
      var count = result && result.nudge_count != null ? result.nudge_count : "?";
      showToast((interrupt ? "⚡ 已强制打断并轻推" : "已手动轻推") + "（已轻推 " + count + "/2）", "ok");
      await Promise.all([loadBoard(), refreshDrawer(taskId, true)]);
    } catch (err) {
      showToast((interrupt ? "强制打断并轻推失败：" : "手动轻推失败：") + err.message, "error");
    } finally {
      state.nudgeBusy = false;
      setBusy(button, false);
    }
  }

  async function interruptTask(button) {
    var taskId = state.selectedTaskId;
    if (!taskId || state.nudgeBusy) { return; }
    state.nudgeBusy = true;
    setBusy(button, true);
    try {
      await api("/api/v1/tasks/" + encodeURIComponent(taskId) + "/interrupt", {
        method: "POST",
        body: { reason: "控制台手动强制停止当前执行回合" }
      });
      showToast("⏹ 已下发强制急停，正在中止当前执行回合", "ok");
      await Promise.all([loadBoard(), refreshDrawer(taskId, true)]);
    } catch (err) {
      showToast("强制急停失败：" + err.message, "error");
    } finally {
      state.nudgeBusy = false;
      setBusy(button, false);
    }
  }

  async function answerQuestion(button) {
    var taskId = state.selectedTaskId;
    var qid = button ? button.getAttribute("data-question-id") : "";
    if (!taskId || !qid || state.questionBusy) { return; }
    var input = byId("question-answer-" + qid);
    var answer = input ? input.value.trim() : "";
    if (!answer) {
      showToast("答复内容不能为空", "error");
      return;
    }
    state.questionBusy = true;
    setBusy(button, true);
    try {
      await api("/api/v1/tasks/" + encodeURIComponent(taskId) + "/questions/" + encodeURIComponent(qid) + "/answer", {
        method: "POST",
        body: { answer: answer }
      });
      showToast("已提交答复 " + qid, "ok");
      await Promise.all([loadBoard(), refreshDrawer(taskId, true)]);
    } catch (err) {
      showToast("提交答复失败：" + err.message, "error");
    } finally {
      state.questionBusy = false;
      setBusy(button, false);
    }
  }

  function renderDrawerActions(task, group) {
    var box = byId("detail-actions");
    var buttons = "";
    if (task.status === "escalated") {
      buttons += `<button class="btn btn-warning" type="button" data-drawer-action="retry">放行重试</button>`;
      buttons += `<button class="btn btn-danger" type="button" data-drawer-action="cancel">终止任务</button>`;
    }
    buttons += `<button class="btn" type="button" data-drawer-action="wake">唤醒会话</button>`;
    buttons += `<button class="btn" type="button" data-drawer-action="copy-merge">复制集成枝合并命令</button>`;
    var detail = state.taskDetailBundle && state.taskDetailBundle.detail ? state.taskDetailBundle.detail : {};
    var diagnosis = detail.diagnosis || null;
    var rec = detail.group_recovery || recoveryForGroup(task.group_id);
    var recommended = diagnosis && diagnosis.recommended_action ? diagnosis.recommended_action : "";
    var terminal = task.status === "done" || task.status === "cancelled";
    var actionDefs = [
      { key: "resume", label: "🔄 原地恢复 (resume)", desc: "保留原会话与 worktree" },
      { key: "reset", label: "♻️ 重置会话重跑 (reset)", desc: "废弃旧会话并安全销毁未提交 worktree" },
      { key: "reassign", label: "🔀 切换执行配置 (reassign)", desc: "换供应商/模型/执行器，可勾选保留会话" },
      { key: "hard_block", label: "⛔ 硬阻断保留现场 (hard_block)", desc: "强停但保留 worktree 与诊断日志" },
      { key: "cancel", label: "🗑️ 终止任务 (cancel)", desc: "归档会话并销毁未合入 worktree" }
    ];
    var interveneButtons = actionDefs.map(function (def) {
      var cls = "btn" + (def.key === recommended ? " btn-rec" : "");
      var tag = def.key === recommended ? ' <span class="rec-tag">推荐</span>' : "";
      return `<button class="${cls}" type="button" data-intervene-action="${def.key}" ${terminal ? "disabled" : ""}>${escapeHtml(def.label)}${tag}</button>`;
    }).join("");
    var recommendList = diagnosis && Array.isArray(diagnosis.recommendations)
      ? diagnosis.recommendations.map(function (item) {
          var cls = "diagnosis-rec" + (item.highlight ? " diagnosis-rec-active" : "");
          return `<span class="${cls}">${escapeHtml(item.label || item.action || "")}：${escapeHtml(item.reason || "")}</span>`;
        }).join("")
      : "";
    var diagHtml = diagnosis
      ? `<div class="intervene-diag diagnosis-${escapeHtml(diagnosis.category || "healthy")}">
          <strong>🩺 故障诊断：${escapeHtml(diagnosis.reason || "未检测到明显故障")}</strong>
          ${diagnosis.last_error ? `<code>${escapeHtml(diagnosis.last_error)}</code>` : ""}
          <div class="diagnosis-recommendations">${recommendList}</div>
        </div>`
      : `<div class="intervene-diag muted">暂无故障诊断数据</div>`;
    var recHtml = rec ? recoverySummaryHtml(rec) : "";
    var hintHtml = terminal
      ? `<p class="hint">任务处于终态（done/cancelled），禁止任何分级介入。</p>`
      : `<p class="hint">以上 5 档动作均带二次确认，确认后调用 <code>POST /api/v1/tasks/{id}/intervene</code> 并实时刷新。</p>`;
    box.innerHTML = `<h3>人工操作</h3>
      <label class="form-row" for="detail-reason">
        <span>操作原因（可选）</span>
        <input id="detail-reason" type="text" placeholder="将记录到审计事件中">
      </label>
      <div class="form-actions">${buttons}</div>
      <div class="intervene-panel" data-intervene-panel>
        ${diagHtml}
        ${recHtml}
        <div class="intervene-grid">
          <label>目标执行器<input id="intervene-executor" type="text" value="${escapeHtml(task.target_executor || group.default_executor || "")}"></label>
          <label>目标模型<input id="intervene-model" type="text" value="${escapeHtml(task.target_model || group.default_model || "")}"></label>
          <label>目标 Provider<input id="intervene-provider" type="text" value="${escapeHtml(task.target_model_provider || group.default_model_provider || "")}"></label>
          <label>推理强度<input id="intervene-effort" type="text" value="${escapeHtml(task.target_reasoning_effort || group.default_reasoning_effort || "")}"></label>
        </div>
        <div class="intervene-toggles">
          <label><input type="checkbox" id="intervene-keep-session"> reassign 保留原会话（同供应商切换 / keep_session）</label>
          <label><input type="checkbox" id="intervene-preserve-worktree"> reassign 保留未合入 worktree</label>
          <label><input type="checkbox" id="intervene-interrupt-first"> resume 前先强停卡死回合</label>
          <label><input type="checkbox" id="intervene-auto-dispatch" checked> reset/reassign 后自动派发</label>
        </div>
        <div class="form-actions intervene-actions">${interveneButtons}</div>
        ${hintHtml}
      </div>
      <p class="hint">双闸门审批仍需在 CLI 或 Agent 中完成；此处仅提供人工运维操作。</p>`;
    box.setAttribute("data-merge-branch", group.integration_branch || "");
    box.classList.remove("hidden");
  }

  function renderTimeline(events) {
    if (!Array.isArray(events) || !events.length) {
      return `<p class="muted">暂无状态流转事件。</p>`;
    }
    return `<ol class="timeline">${events.map(function (ev) {
      var cls = statusClass(ev.status);
      var payload = ev.payload && typeof ev.payload === "object" ? JSON.stringify(ev.payload, null, 2) : "{}";
      var eventType = String(ev.event_type || "event");
      var isArchitectMessage = eventType === "architect_message";
      // architect_message 的正文与关联问题只存在事件负载/专用字段里：
      // 看板必须把它当作高亮的人机对话而不是普通状态跃迁，否则执行端收到的指令
      // 会被淹没在折叠的 payload 里。
      var msgBody = "";
      var msgIssueIds = [];
      var rawPayload = ev.payload && typeof ev.payload === "object" ? ev.payload : {};
      var isInterrupt = rawPayload.interrupt === true || rawPayload.interrupt === "true";
      if (isArchitectMessage) {
        msgBody = String(ev.message || rawPayload.message || "");
        msgIssueIds = Array.isArray(ev.issue_ids) ? ev.issue_ids :
          (Array.isArray(rawPayload.issue_ids) ? rawPayload.issue_ids : []);
        var issueHtml = msgIssueIds.length
          ? `<div class="architect-message-issues">关联问题：${msgIssueIds.map(function (id) {
              return `<span class="chip">${escapeHtml(id)}</span>`;
            }).join("")}</div>`
          : "";
        var interruptBadge = isInterrupt ? `<span class="chip">⚡ 强制打断</span> ` : "";
        msgBody = `<div class="architect-message">${interruptBadge}${escapeHtml(msgBody || "（空消息）")}</div>${issueHtml}`;
      } else if (eventType === "task_progress") {
        var progMsg = String(rawPayload.message || "");
        if (progMsg) {
          msgBody = `<div class="progress-message">📍 进度汇报：${escapeHtml(progMsg)}</div>`;
        }
      } else if (eventType === "session_interrupted") {
        var intReason = String(rawPayload.reason || "已强制停止当前回合");
        msgBody = `<div class="progress-message">⏹ 强制急停：${escapeHtml(intReason)}</div>`;
      } else if (eventType === "session_nudged" && isInterrupt) {
        msgBody = `<div class="progress-message">⚡ 强制打断并轻推：${escapeHtml(String(rawPayload.message || ""))}</div>`;
      }
      return `<li class="timeline-item">
        <span class="timeline-dot status-${cls}"></span>
        <div class="timeline-head">
          <span class="seq">#${escapeHtml(ev.seq)}</span>
          <span class="status-badge status-${cls}${isArchitectMessage ? " status-architect-message" : ""}">${escapeHtml(eventType)}</span>
          <span class="muted">${escapeHtml(formatTime(ev.created_at))}</span>
          <span class="muted">角色：${escapeHtml(ev.actor_role || "—")}</span>
        </div>
        ${msgBody}
        ${ev.reason ? `<p class="event-reason">原因：${escapeHtml(ev.reason)}</p>` : ""}
        ${ev.task_status ? `<p class="hint">当前任务状态：${escapeHtml(statusLabel(ev.task_status))}</p>` : ""}
        <details class="payload"><summary>事件载荷</summary><pre class="preview small">${escapeHtml(payload)}</pre></details>
      </li>`;
    }).join("")}</ol>`;
  }

  function renderPlan(plan) {
    var files = Array.isArray(plan.files) ? plan.files : [];
    var commands = Array.isArray(plan.commands) ? plan.commands : [];
    var filesHtml = files.length ? files.map(function (file) {
      return `<li><code>${escapeHtml(file)}</code></li>`;
    }).join("") : `<li class="muted">无</li>`;
    var commandsHtml = commands.length ? commands.map(function (command) {
      return `<li><code>${escapeHtml(command)}</code></li>`;
    }).join("") : `<li class="muted">无</li>`;
    return `<div class="plan-row"><span class="label">摘要</span><span>${escapeHtml(plan.summary || "—")}</span></div>
      <div class="plan-row"><span class="label">改动文件</span><ul>${filesHtml}</ul></div>
      <div class="plan-row"><span class="label">验证命令</span><ul>${commandsHtml}</ul></div>
      <div class="plan-row"><span class="label">回滚方式</span><span>${escapeHtml(plan.rollback || "—")}</span></div>`;
  }

  function renderApprovalHead(approval) {
    var decision = approval.decision || "pending";
    var decisionClass = decision === "approved" ? "running" : decision === "rejected" ? "escalated" : "pending";
    return `<div class="plan-head">
      <span class="status-badge">Plan Rev ${escapeHtml(approval.plan_rev)}</span>
      <span class="status-badge status-${decisionClass}">${escapeHtml(decision)}</span>
      <span class="muted">${escapeHtml(formatTime(approval.created_at))}</span>
      </div>`;
  }

  function renderApprovals(approvals) {
    if (!Array.isArray(approvals) || !approvals.length) {
      return `<p class="muted">暂无计划审批记录。</p>`;
    }
    var latest = approvals[approvals.length - 1];
    var parsed = null;
    try { parsed = JSON.parse(latest.plan_json || "{}"); } catch (err) { parsed = null; }
    var latestHtml = `<div class="plan-latest">
      ${renderApprovalHead(latest)}
      ${parsed ? renderPlan(parsed) : `<pre class="preview small">${escapeHtml(latest.plan_json || "")}</pre>`}
      ${latest.reason ? `<div class="plan-row"><span class="label">裁决原因</span><span>${escapeHtml(latest.reason)}</span></div>` : ""}
      ${latest.approval_id ? `<div class="plan-row"><span class="label">授权单号</span><span><code>${escapeHtml(latest.approval_id)}</code></span></div>` : ""}
    </div>`;
    var history = "";
    if (approvals.length > 1) {
      var older = approvals.slice(0, -1).reverse();
      history = `<details class="history"><summary>查看全部 ${approvals.length} 条审批历史</summary>${older.map(function (approval) {
        var plan = null;
        try { plan = JSON.parse(approval.plan_json || "{}"); } catch (err) { plan = null; }
        return `<details class="history-item"><summary>Plan Rev ${escapeHtml(approval.plan_rev)} · ${escapeHtml(approval.decision || "pending")} · ${escapeHtml(formatTime(approval.created_at))}</summary>
          ${renderApprovalHead(approval)}
          ${plan ? renderPlan(plan) : `<pre class="preview small">${escapeHtml(approval.plan_json || "")}</pre>`}
          ${approval.reason ? `<div class="plan-row"><span class="label">裁决原因</span><span>${escapeHtml(approval.reason)}</span></div>` : ""}
        </details>`;
      }).join("")}</details>`;
    }
    return latestHtml + history;
  }

  function renderPreview(preview, emptyText) {
    if (!preview) {
      return `<p class="muted">${escapeHtml(emptyText)}</p>`;
    }
    var pathHtml = preview.path ? `<p class="preview-path">路径：<code>${escapeHtml(preview.path)}</code></p>` : "";
    if (preview.error) {
      return pathHtml + `<div class="notice error">${escapeHtml(preview.error)}</div>`;
    }
    if (!preview.exists) {
      return pathHtml + `<p class="muted">${escapeHtml(emptyText)}</p>`;
    }
    return pathHtml + (preview.truncated ? `<p class="hint">文件较大，仅显示前部分内容。</p>` : "") + `<pre class="preview">${escapeHtml(preview.content || "")}</pre>`;
  }

  async function copyText(text) {
    if (navigator.clipboard && navigator.clipboard.writeText) {
      try {
        await navigator.clipboard.writeText(text);
        return true;
      } catch (err) {
        /* 回退到 textarea 复制 */
      }
    }
    var area = document.createElement("textarea");
    area.value = text;
    area.style.position = "fixed";
    area.style.opacity = "0";
    document.body.appendChild(area);
    area.focus();
    area.select();
    var ok = false;
    try { ok = document.execCommand("copy"); } catch (err) { ok = false; }
    document.body.removeChild(area);
    return ok;
  }

  async function loadNotifiers() {
    var seq = ++requestSeq.notifier;
    try {
      var results = await Promise.all([
        api("/api/v1/notifiers"),
        api("/api/v1/notifiers/status").catch(function () { return null; })
      ]);
      if (seq !== requestSeq.notifier) { return; }
      var cfg = results[0];
      if (!cfg || typeof cfg !== "object") { throw new Error("通知配置响应格式异常"); }
      state.notifierConfig = cfg;
      applyNotifierConfig(cfg);
      applyAIBotStatus(results[1], cfg);
      hideNotice("notifier-error");
    } catch (err) {
      if (seq !== requestSeq.notifier) { return; }
      showNotice("notifier-error", "推送配置加载失败：" + err.message, "error");
    }
  }

  function stopAIBotTargetPolling() {
    if (state.aibotTargetPollTimer) {
      window.clearInterval(state.aibotTargetPollTimer);
      state.aibotTargetPollTimer = null;
    }
    state.aibotTargetPolling = false;
  }

  async function pollAIBotStatus() {
    if (state.aibotTargetPolling || state.activeTab !== "notify") { return; }
    state.aibotTargetPolling = true;
    try {
      var st = await api("/api/v1/notifiers/status");
      if (!st) { return; }
      var hadBefore = state.aibotHadTarget;
      applyAIBotStatus(st, state.notifierConfig);
      if (!hadBefore && st.active_target) {
        stopAIBotTargetPolling();
        showToast("🎉 已自动学习到默认推送会话：" + st.active_target + "，现在可直接发送测试消息！", "ok");
        await loadNotifiers();
      }
    } catch (err) {
      /* 静默忽略单次轮询抖动 */
    } finally {
      state.aibotTargetPolling = false;
    }
  }

  function applyAIBotStatus(statusObj, cfg) {
    var connEl = byId("aibot-conn-status");
    var guideEl = byId("aibot-target-guide");
    var aibot = (cfg && cfg.wecom_aibot) || {};
    var enabled = statusObj ? !!statusObj.aibot_enabled : !!aibot.enabled;
    var connected = statusObj ? !!statusObj.aibot_connected : false;
    var activeTarget = statusObj && statusObj.active_target ? String(statusObj.active_target) : "";
    if (!activeTarget) {
      var defs = Array.isArray(aibot.default_targets) ? aibot.default_targets : [];
      var known = Array.isArray(aibot.known_targets) ? aibot.known_targets : [];
      activeTarget = (defs[0] || known[0] || "");
    }
    state.aibotHadTarget = !!activeTarget;
    if (statusObj && Array.isArray(statusObj.known_targets)) {
      renderKnownTargets(statusObj.known_targets, activeTarget);
    }
    if (connEl) {
      if (!enabled) {
        connEl.textContent = "⚪ 未启用";
        connEl.className = "muted";
      } else if (connected) {
        connEl.textContent = activeTarget ? ("🟢 长连接在线 · 默认目标 " + activeTarget) : "🟢 长连接已在线（等待学习默认会话）";
        connEl.className = "ok-text";
      } else {
        var botErr = statusObj && statusObj.aibot_error ? String(statusObj.aibot_error) : "";
        connEl.textContent = botErr ? ("🔴 " + botErr) : "🟡 长连接握手/重连中…";
        connEl.className = botErr ? "error-text" : "muted";
      }
    }
    var needGuide = enabled && !!String(aibot.bot_id || "").trim() && !activeTarget;
    if (guideEl) {
      guideEl.classList.toggle("hidden", !needGuide);
    }
    if (needGuide && state.activeTab === "notify") {
      if (!state.aibotTargetPollTimer) {
        state.aibotTargetPollTimer = window.setInterval(function () { void pollAIBotStatus(); }, 2000);
      }
    } else {
      stopAIBotTargetPolling();
    }
  }

  function renderKnownTargets(targets, activeTarget) {
    var box = byId("aibot-known-targets");
    if (!Array.isArray(targets) || !targets.length) {
      box.innerHTML = `<span class="muted">暂无（打开企微机器人聊天发一句 hi 即可自动学习）</span>`;
      return;
    }
    box.innerHTML = targets.map(function (target) {
      var suffix = activeTarget && target === activeTarget ? " · 当前默认" : "";
      return `<span class="chip">${escapeHtml(target + suffix)}</span>`;
    }).join("");
  }

  function applyNotifierConfig(cfg) {
    var webhook = cfg.wecom_webhook || {};
    var aibot = cfg.wecom_aibot || {};
    var events = cfg.events || {};
    var system = cfg.system || {};
    byId("notify-enabled").checked = !!cfg.enabled;
    byId("webhook-enabled").checked = !!webhook.enabled;
    var webhookUrl = webhook.webhook_url || "";
    var webhookInput = byId("webhook-url");
    webhookInput.value = "";
    webhookInput.placeholder = webhookUrl ? "已配置：" + webhookUrl + "（留空保持不变）" : "尚未配置 Webhook URL";
    byId("webhook-url-hint").textContent = webhookUrl ? "当前脱敏值：" + webhookUrl + "；留空保存不会覆盖原密钥。" : "尚未配置 Webhook URL。";
    byId("webhook-msg-type").value = webhook.msg_type === "text" ? "text" : "markdown";
    byId("webhook-mentions").value = Array.isArray(webhook.mentions) ? webhook.mentions.join(", ") : "";
    byId("aibot-enabled").checked = !!aibot.enabled;
    byId("aibot-bot-id").value = aibot.bot_id || "";
    var secret = aibot.secret || "";
    var secretInput = byId("aibot-secret");
    secretInput.value = "";
    secretInput.placeholder = secret ? "已配置：" + secret + "（留空保持不变）" : "尚未配置 Secret";
    byId("aibot-secret-hint").textContent = secret ? "当前脱敏值：" + secret + "；留空保存不会覆盖原密钥。" : "尚未配置 Secret。";
    byId("aibot-default-targets").value = Array.isArray(aibot.default_targets) ? aibot.default_targets.join(", ") : "";
    renderKnownTargets(aibot.known_targets);
    byId("system-enabled").checked = !!system.enabled;
    EVENT_KEYS.forEach(function (key) {
      var el = byId("event-" + key);
      if (el) { el.checked = !!events[key]; }
    });
    if (window.TaskHubModules && typeof window.TaskHubModules.renderShellHooks === "function") {
      window.TaskHubModules.renderShellHooks(Array.isArray(cfg.shell_hooks) ? cfg.shell_hooks : []);
    }
  }

  function collectNotifierConfig() {
    var base = state.notifierConfig ? JSON.parse(JSON.stringify(state.notifierConfig)) : {};
    var webhook = base.wecom_webhook && typeof base.wecom_webhook === "object" ? base.wecom_webhook : {};
    var aibot = base.wecom_aibot && typeof base.wecom_aibot === "object" ? base.wecom_aibot : {};
    var events = base.events && typeof base.events === "object" ? base.events : {};
    var system = base.system && typeof base.system === "object" ? base.system : {};
    base.enabled = byId("notify-enabled").checked;
    EVENT_KEYS.forEach(function (key) {
      var el = byId("event-" + key);
      events[key] = !!(el && el.checked);
    });
    base.events = events;
    webhook.enabled = byId("webhook-enabled").checked;
    var webhookUrl = byId("webhook-url").value.trim();
    if (webhookUrl) {
      webhook.webhook_url = webhookUrl;
    } else if (typeof webhook.webhook_url !== "string") {
      webhook.webhook_url = "";
    }
    webhook.msg_type = byId("webhook-msg-type").value;
    webhook.mentions = splitList(byId("webhook-mentions").value);
    base.wecom_webhook = webhook;
    aibot.enabled = byId("aibot-enabled").checked;
    aibot.bot_id = byId("aibot-bot-id").value.trim();
    var newSecret = byId("aibot-secret").value.trim();
    if (newSecret) {
      aibot.secret = newSecret;
    } else if (typeof aibot.secret !== "string") {
      aibot.secret = "";
    }
    aibot.default_targets = splitList(byId("aibot-default-targets").value);
    base.wecom_aibot = aibot;
    system.enabled = byId("system-enabled").checked;
    base.system = system;
    if (window.TaskHubModules && typeof window.TaskHubModules.collectShellHooks === "function") {
      base.shell_hooks = window.TaskHubModules.collectShellHooks();
    }
    return base;
  }

  async function saveNotifierConfig() {
    if (!state.notifierConfig) {
      showNotice("notifier-error", "配置尚未加载完成，请稍后重试", "error");
      return;
    }
    hideNotice("notifier-error");
    hideNotice("notifier-save-status");
    try {
      var payload = collectNotifierConfig();
      var result = await api("/api/v1/notifiers", { method: "PUT", body: payload });
      if (result && result.config) {
        state.notifierConfig = result.config;
        applyNotifierConfig(result.config);
      } else {
        await loadNotifiers();
      }
      showNotice("notifier-save-status", "推送配置已保存", "ok");
      showToast("推送配置已保存", "ok");
    } catch (err) {
      showNotice("notifier-error", "保存失败：" + err.message, "error");
      showToast("保存失败：" + err.message, "error");
    }
  }

  async function sendNotifierTest(button) {
    if (button) { button.disabled = true; }
    try {
      var result = await api("/api/v1/notifiers/test", { method: "POST", body: {} });
      var count = result && typeof result.count === "number" ? result.count : 0;
      if (count > 0) {
        showToast("测试消息已发送，投递 " + count + " 条", "ok");
      } else {
        showToast("测试消息已提交，但当前没有启用的出站通道", "error");
      }
      await loadDeliveries();
    } catch (err) {
      showNotice("notifier-error", "发送测试消息失败：" + err.message, "error");
      showToast("发送失败：" + err.message, "error");
    } finally {
      if (button) { button.disabled = false; }
    }
  }

  function stopQRPolling() {
    if (state.qrPollTimer) {
      window.clearInterval(state.qrPollTimer);
      state.qrPollTimer = null;
    }
    state.qrPolling = false;
  }

  async function pollQR(scode) {
    if (state.qrPolling || state.qrScode !== scode) { return; }
    state.qrPolling = true;
    try {
      var result = await api("/api/v1/notifiers/wecom-aibot/qr/poll?scode=" + encodeURIComponent(scode));
      if (state.qrScode !== scode) { return; }
      var status = String(result && result.status ? result.status : "").toLowerCase();
      if (status === "success") {
        stopQRPolling();
        byId("aibot-qr-status").textContent = "绑定成功" + (result.bot_id ? "：" + result.bot_id : "") + "；请在企微打开该机器人发一句 hi 以自动锁定默认会话";
        await loadNotifiers();
        showToast("机器人关联成功！请在企微给该机器人发一句 hi 自动锁定默认推送会话", "ok");
      } else if (status === "expired") {
        stopQRPolling();
        byId("aibot-qr-status").textContent = "二维码已过期，请重新获取";
      } else {
        byId("aibot-qr-status").textContent = "等待扫码确认…";
      }
    } catch (err) {
      if (state.qrScode !== scode) { return; }
      stopQRPolling();
      byId("aibot-qr-status").textContent = "轮询失败：" + err.message;
      showToast("二维码轮询失败：" + err.message, "error");
    } finally {
      state.qrPolling = false;
    }
  }

  async function startQR() {
    stopQRPolling();
    state.qrScode = "";
    byId("aibot-qr-box").classList.remove("hidden");
    byId("aibot-qr-svg").innerHTML = "";
    byId("aibot-qr-status").textContent = "正在生成二维码…";
    var button = byId("aibot-qr-start");
    button.disabled = true;
    try {
      var result = await api("/api/v1/notifiers/wecom-aibot/qr/start", { method: "POST", body: {} });
      var svg = result && typeof result.qr_svg === "string" ? result.qr_svg : "";
      if (!result || !result.scode || svg.indexOf("<svg") !== 0 || svg.toLowerCase().indexOf("<script") !== -1) {
        throw new Error("二维码响应格式异常");
      }
      state.qrScode = result.scode;
      byId("aibot-qr-svg").innerHTML = svg;
      byId("aibot-qr-status").textContent = "请使用企业微信扫码关联（每 2 秒自动轮询）";
      button.textContent = "重新获取二维码";
      state.qrPollTimer = window.setInterval(function () { void pollQR(result.scode); }, 2000);
    } catch (err) {
      state.qrScode = "";
      byId("aibot-qr-status").textContent = "获取二维码失败：" + err.message;
      showNotice("notifier-error", "获取二维码失败：" + err.message, "error");
    } finally {
      button.disabled = false;
    }
  }

  async function loadDeliveries() {
    var seq = ++requestSeq.deliveries;
    try {
      var data = await api("/api/v1/notifiers/deliveries");
      if (seq !== requestSeq.deliveries) { return; }
      if (!Array.isArray(data)) { throw new Error("投递台账响应必须为数组"); }
      renderDeliveries(data);
      hideNotice("deliveries-error");
    } catch (err) {
      if (seq !== requestSeq.deliveries) { return; }
      showNotice("deliveries-error", "投递台账加载失败：" + err.message, "error");
    }
  }

  function renderDeliveries(rows) {
    var body = byId("deliveries-body");
    if (!rows.length) {
      body.innerHTML = `<tr><td colspan="6" class="empty-cell">暂无投递记录</td></tr>`;
      return;
    }
    body.innerHTML = rows.map(function (row) {
      var ok = !!row.success;
      var errorHtml = escapeHtml(row.error_code || "—");
      if (row.error_msg) { errorHtml += `<span class="muted" title="${escapeHtml(row.error_msg)}"> · ${escapeHtml(row.error_msg)}</span>`; }
      return `<tr>
        <td>${escapeHtml(formatTime(row.created_at))}</td>
        <td><code>${escapeHtml(row.event_type || "—")}</code></td>
        <td>${escapeHtml(row.channel || "—")}</td>
        <td class="target-cell">${escapeHtml(row.target || "—")}</td>
        <td><span class="tag ${ok ? "tag-ok" : "tag-fail"}">${ok ? "成功" : "失败"}</span></td>
        <td>${errorHtml}</td>
      </tr>`;
    }).join("");
  }

  async function loadHealth() {
    var seq = ++requestSeq.health;
    try {
      var health = await api("/api/v1/health");
      if (seq !== requestSeq.health) { return; }
      byId("health-ok").textContent = health && health.ok ? "运行中" : "异常";
      byId("health-pid").textContent = health && health.pid != null ? String(health.pid) : "—";
      byId("health-uptime").textContent = health && health.uptime_sec != null ? formatUptime(health.uptime_sec) : "—";
      byId("health-addr").textContent = health && health.addr ? health.addr : "—";
      byId("health-version").textContent = health && health.version ? health.version : "—";
      byId("health-updated").textContent = "状态更新于 " + new Date().toLocaleTimeString("zh-CN", { hour12: false });
    } catch (err) {
      if (seq !== requestSeq.health) { return; }
      byId("health-ok").textContent = "不可达";
      byId("health-pid").textContent = "—";
      byId("health-uptime").textContent = "—";
      byId("health-addr").textContent = "—";
      byId("health-version").textContent = "—";
      byId("health-updated").textContent = "健康检查失败：" + err.message;
    }
    try {
      await api("/api/v1/groups");
      if (seq !== requestSeq.health) { return; }
      var sqliteEl = byId("health-sqlite");
      sqliteEl.textContent = "正常（SQLite 只读查询成功）";
      sqliteEl.className = "ok-text";
    } catch (err) {
      if (seq !== requestSeq.health) { return; }
      var sqliteEl = byId("health-sqlite");
      sqliteEl.textContent = "异常（SQLite 查询失败：" + err.message + "）";
      sqliteEl.className = "error-text";
    }
  }

  async function runRecover() {
    var button = byId("recover-btn");
    button.disabled = true;
    hideNotice("recover-error");
    byId("recover-result").textContent = "容灾自愈执行中…";
    try {
      var result = await api("/api/v1/recover", { method: "POST", body: {} });
      var report = result && result.report ? result.report : {};
      byId("recover-result").textContent = JSON.stringify(report, null, 2);
      var recovered = result && typeof result.recovered === "number" ? result.recovered : 0;
      showToast("容灾自愈完成，恢复 " + recovered + " 项", "ok");
      await Promise.all([loadBoard(), loadHealth()]);
    } catch (err) {
      showNotice("recover-error", "容灾自愈失败：" + err.message, "error");
      byId("recover-result").textContent = "执行失败：" + err.message;
      showToast("容灾自愈失败：" + err.message, "error");
    } finally {
      button.disabled = false;
    }
  }

  function activateTab(name, pushHash) {
    state.selectedTaskId = null;
    state.selectedGroupId = null;
    state.drawerTask = null;
    state.drawerGroup = null;
    state.activeTab = name;
    if (pushHash !== false) {
      var targetHash = name === "board" ? "#/board" : "#/" + name;
      if (window.location.hash !== targetHash) {
        window.location.hash = targetHash;
      }
    }
    showMainView(name);
    if (name === "notify") {
      void loadNotifiers();
      void loadDeliveries();
    } else if (name === "disaster") {
      void loadHealth();
      if (window.TaskHubModules && window.TaskHubModules.opsPanel) {
        window.TaskHubModules.opsPanel.load();
      }
    } else if (name === "helper") {
      void loadHelperTab();
    } else if (name === "nodes") {
      if (window.TaskHubModules && window.TaskHubModules.authNodesPanel &&
          typeof window.TaskHubModules.authNodesPanel.onShow === "function") {
        void window.TaskHubModules.authNodesPanel.onShow();
      }
    } else {
      void loadBoard();
      void loadOverviewMetrics();
    }
  }

  function applyRouteFromHash() {
    var raw = String(window.location.hash || "").replace(/^#\/?/, "");
    if (!raw || raw === "board") {
      activateTab("board", false);
      return;
    }
    if (raw === "notify" || raw === "disaster" || raw === "helper" || raw === "nodes") {
      activateTab(raw, false);
      return;
    }
    if (raw.indexOf("group/") === 0) {
      var gid = decodeURIComponent(raw.slice("group/".length)).trim();
      if (gid) {
        openGroupPage(gid, false);
        return;
      }
    }
    if (raw.indexOf("task/") === 0) {
      var tid = decodeURIComponent(raw.slice("task/".length)).trim();
      if (tid) {
        openTaskPage(tid, false);
        return;
      }
    }
    activateTab("board", false);
  }

  function bindEvents() {
    document.querySelectorAll(".tab-btn").forEach(function (button) {
      button.addEventListener("click", function () {
        activateTab(button.getAttribute("data-tab"), true);
      });
    });
    document.querySelectorAll("[data-nav-board]").forEach(function (button) {
      button.addEventListener("click", function () {
        activateTab("board", true);
      });
    });
    window.addEventListener("hashchange", function () {
      applyRouteFromHash();
    });
    byId("global-refresh").addEventListener("click", function () {
      if (state.activeTab === "notify") {
        void loadNotifiers();
        void loadDeliveries();
      } else if (state.activeTab === "disaster") {
        void loadHealth();
        if (window.TaskHubModules && window.TaskHubModules.opsPanel) {
          window.TaskHubModules.opsPanel.reload();
        }
      } else if (state.activeTab === "group-detail" && state.selectedGroupId) {
        void refreshGroupDrawer(state.selectedGroupId, false);
      } else if (state.activeTab === "task-detail" && state.selectedTaskId) {
        void refreshDrawer(state.selectedTaskId, false);
      } else if (state.activeTab === "helper") {
        void loadHelperTab();
      } else if (state.activeTab === "nodes") {
        if (window.TaskHubModules && window.TaskHubModules.authNodesPanel &&
            typeof window.TaskHubModules.authNodesPanel.onShow === "function") {
          void window.TaskHubModules.authNodesPanel.onShow();
        }
      } else if (state.activeTab === "board") {
        void loadOverviewMetrics();
      }
      void loadBoard();
    });
    byId("board-refresh").addEventListener("click", function () { void loadBoard(); });
    var metricsRefresh = byId("metrics-overview-refresh");
    if (metricsRefresh) {
      metricsRefresh.addEventListener("click", function () { void loadOverviewMetrics(); });
    }
    byId("repo-filter").addEventListener("change", function () {
      state.repoFilter = byId("repo-filter").value;
      renderBoard();
    });
    byId("repo-pills").addEventListener("click", function (event) {
      var btn = event.target.closest("button[data-repo-pill]");
      if (!btn) { return; }
      state.repoFilter = btn.getAttribute("data-repo-pill") || "";
      renderBoard();
    });
    byId("filter-architect").addEventListener("change", function () {
      state.architectFilter = byId("filter-architect").value || "";
      renderBoard();
    });
    byId("filter-executor").addEventListener("change", function () {
      state.executorFilter = byId("filter-executor").value || "";
      renderBoard();
    });
    byId("filters-reset").addEventListener("click", function () {
      state.groupStatusFilter = "active";
      state.repoFilter = "";
      state.datePreset = "all";
      state.dateFrom = "";
      state.dateTo = "";
      state.groupSearch = "";
      state.architectFilter = "";
      state.executorFilter = "";
      var searchInput = byId("group-search");
      if (searchInput) { searchInput.value = ""; }
      var fromInput = byId("date-from");
      if (fromInput) { fromInput.value = ""; }
      var toInput = byId("date-to");
      if (toInput) { toInput.value = ""; }
      renderBoard();
    });
    byId("executor-strip").addEventListener("click", function (event) {
      var tabBtn = event.target.closest("button[data-executor-status-tab]");
      if (tabBtn) {
        var nextTab = tabBtn.getAttribute("data-executor-status-tab");
        state.executorStatusTab = nextTab === "offline"
          ? "offline"
          : (nextTab === "unauthorized" ? "unauthorized" : "online");
        renderExecutorStrip();
        return;
      }
      var approveBtn = event.target.closest("button[data-executor-approve-node]");
      if (approveBtn) {
        var nodeId = approveBtn.getAttribute("data-executor-approve-node") || "";
        var displayName = approveBtn.getAttribute("data-executor-name") || nodeId;
        void approveExecutorFromCard(nodeId, displayName, approveBtn);
        return;
      }
      var btn = event.target.closest("button[data-executor-refresh]");
      if (!btn) { return; }
      void loadBoard();
    });
    byId("group-status-filter").addEventListener("click", function (event) {
      var btn = event.target.closest("button[data-group-status]");
      if (!btn) { return; }
      state.groupStatusFilter = btn.getAttribute("data-group-status") || "active";
      renderBoard();
    });
    byId("date-preset-filter").addEventListener("click", function (event) {
      var btn = event.target.closest("button[data-date-preset]");
      if (!btn) { return; }
      state.datePreset = btn.getAttribute("data-date-preset") || "all";
      state.dateFrom = "";
      state.dateTo = "";
      byId("date-from").value = "";
      byId("date-to").value = "";
      renderBoard();
    });
    byId("date-from").addEventListener("change", function () {
      state.dateFrom = byId("date-from").value || "";
      state.datePreset = "all";
      renderBoard();
    });
    byId("date-to").addEventListener("change", function () {
      state.dateTo = byId("date-to").value || "";
      state.datePreset = "all";
      renderBoard();
    });
    byId("date-clear").addEventListener("click", function () {
      state.datePreset = "all";
      state.dateFrom = "";
      state.dateTo = "";
      byId("date-from").value = "";
      byId("date-to").value = "";
      renderBoard();
    });
    byId("group-search").addEventListener("input", function () {
      state.groupSearch = byId("group-search").value.trim();
      renderBoard();
    });
    byId("groups").addEventListener("click", function (event) {
      var dispatchBtn = event.target.closest("button[data-dispatch-group]");
      if (dispatchBtn) {
        void dispatchGroup(dispatchBtn.getAttribute("data-dispatch-group"), dispatchBtn);
        return;
      }
      var editNotesBtn = event.target.closest("button[data-edit-notes]");
      if (editNotesBtn) {
        state.editingNotesGroupId = editNotesBtn.getAttribute("data-edit-notes") || "";
        renderBoard();
        return;
      }
      var cancelNotesBtn = event.target.closest("button[data-cancel-notes]");
      if (cancelNotesBtn) {
        state.editingNotesGroupId = "";
        renderBoard();
        return;
      }
      var saveNotesBtn = event.target.closest("button[data-save-notes]");
      if (saveNotesBtn) {
        void saveGroupNotes(saveNotesBtn.getAttribute("data-save-notes"), saveNotesBtn);
        return;
      }
      var deleteBtn = event.target.closest("button[data-delete-group]");
      if (deleteBtn) {
        void deleteStagedGroup(deleteBtn.getAttribute("data-delete-group"), deleteBtn);
        return;
      }
      var toggleBtn = event.target.closest("button[data-toggle-group]");
      if (toggleBtn) {
        var gid = toggleBtn.getAttribute("data-toggle-group");
        state.expandedDoneGroups[gid] = !state.expandedDoneGroups[gid];
        renderBoard();
        return;
      }
      var quickReleaseBtn = event.target.closest("button[data-quick-release]");
      if (quickReleaseBtn) {
        event.stopPropagation();
        var rtid = quickReleaseBtn.getAttribute("data-quick-release");
        if (window.confirm("确认手动放行任务 " + rtid + "？（解除人工前置闸门；若组已运行且上游已就绪将立即进入就绪队列）")) {
          void releaseTask(rtid, "看板一键放行", quickReleaseBtn);
        }
        return;
      }
      var quickHoldBtn = event.target.closest("button[data-quick-hold]");
      if (quickHoldBtn) {
        event.stopPropagation();
        var htid = quickHoldBtn.getAttribute("data-quick-hold");
        var reason = window.prompt("请输入手动 Block 任务 " + htid + " 的原因（可选，留空也可）：", "");
        if (reason !== null) {
          void holdTask(htid, reason, quickHoldBtn);
        }
        return;
      }
      var jumpTaskBtn = event.target.closest("button[data-jump-task]");
      if (jumpTaskBtn) {
        openTaskPage(jumpTaskBtn.getAttribute("data-jump-task"), true);
        return;
      }
      var openGroupBtn = event.target.closest("[data-open-group]");
      if (openGroupBtn) {
        openGroupPage(openGroupBtn.getAttribute("data-open-group"), true);
        return;
      }
      var card = event.target.closest(".task-card");
      if (card) { openTaskPage(card.getAttribute("data-task-id"), true); }
    });
    byId("groups").addEventListener("keydown", function (event) {
      if (event.key !== "Enter" && event.key !== " ") { return; }
      var card = event.target.closest(".task-card");
      if (card) {
        event.preventDefault();
        openTaskPage(card.getAttribute("data-task-id"), true);
      }
    });
    byId("page-group-detail").addEventListener("click", function (event) {
      var dispatchBtn = event.target.closest("button[data-group-page-dispatch]");
      if (dispatchBtn) {
        var dgid = dispatchBtn.getAttribute("data-group-page-dispatch");
        void dispatchGroup(dgid, dispatchBtn).then(function () {
          if (state.selectedGroupId === dgid) { void refreshGroupDrawer(dgid, true); }
        });
        return;
      }
      var saveBtn = event.target.closest("button[data-group-notes-save]");
      if (saveBtn) {
        void saveGroupDetailNotes(saveBtn.getAttribute("data-group-notes-save"), saveBtn);
        return;
      }
      var delBtn = event.target.closest("button[data-group-detail-delete]");
      if (delBtn) {
        var gid = delBtn.getAttribute("data-group-detail-delete");
        void deleteStagedGroup(gid, delBtn).then(function () {
          if (!state.groups.some(function (g) { return g.group_id === gid; })) {
            activateTab("board", true);
          }
        });
        return;
      }
      var quickReleaseBtn = event.target.closest("button[data-quick-release]");
      if (quickReleaseBtn) {
        var rtid = quickReleaseBtn.getAttribute("data-quick-release");
        if (window.confirm("确认手动放行任务 " + rtid + "？")) {
          void releaseTask(rtid, "任务组详情页放行", quickReleaseBtn);
        }
        return;
      }
      var quickHoldBtn = event.target.closest("button[data-quick-hold]");
      if (quickHoldBtn) {
        var htid = quickHoldBtn.getAttribute("data-quick-hold");
        var reason = window.prompt("请输入手动 Block 任务 " + htid + " 的原因（可选）：", "");
        if (reason !== null) {
          void holdTask(htid, reason, quickHoldBtn);
        }
        return;
      }
      var jumpTaskBtn = event.target.closest("button[data-jump-task]");
      if (jumpTaskBtn) {
        openTaskPage(jumpTaskBtn.getAttribute("data-jump-task"), true);
        return;
      }
      var tabBtn = event.target.closest("button[data-group-doc-tab]");
      if (tabBtn) {
        state.groupDocTab = tabBtn.getAttribute("data-group-doc-tab") || "design";
        if (state.groupDetailData) { renderGroupDocsHub(state.groupDetailData); }
        return;
      }
      var rawBtn = event.target.closest("button[data-doc-raw-toggle]");
      if (rawBtn) {
        var docKey = rawBtn.getAttribute("data-doc-raw-toggle");
        state.docRawMode[docKey] = !state.docRawMode[docKey];
        if (state.groupDetailData) { renderGroupDocsHub(state.groupDetailData); }
      }
    });
    byId("page-task-detail").addEventListener("click", function (event) {
      var jumpGroupBtn = event.target.closest("[data-open-group-from-task]");
      if (jumpGroupBtn) {
        var targetGid = jumpGroupBtn.getAttribute("data-open-group-from-task");
        if (targetGid) { openGroupPage(targetGid, true); }
        return;
      }
      var mergeBtn = event.target.closest("button[data-task-git-merge]");
      if (mergeBtn) {
        void mergeTaskToBase(mergeBtn.getAttribute("data-task-git-merge"), mergeBtn);
        return;
      }
      var deleteBranchBtn = event.target.closest("button[data-task-branch-delete]");
      if (deleteBranchBtn) {
        void deleteTaskBranch(deleteBranchBtn.getAttribute("data-task-branch-delete"), deleteBranchBtn);
        return;
      }
      var quickReleaseBtn = event.target.closest("button[data-quick-release]");
      if (quickReleaseBtn) {
        var rtid = quickReleaseBtn.getAttribute("data-quick-release");
        if (window.confirm("确认手动放行任务 " + rtid + "？")) {
          void releaseTask(rtid, "任务组详情页放行", quickReleaseBtn);
        }
        return;
      }
      var quickHoldBtn = event.target.closest("button[data-quick-hold]");
      if (quickHoldBtn) {
        var htid = quickHoldBtn.getAttribute("data-quick-hold");
        var reason = window.prompt("请输入手动 Block 任务 " + htid + " 的原因（可选）：", "");
        if (reason !== null) {
          void holdTask(htid, reason, quickHoldBtn);
        }
        return;
      }
      var jumpTaskBtn = event.target.closest("button[data-jump-task]");
      if (jumpTaskBtn) {
        openTaskPage(jumpTaskBtn.getAttribute("data-jump-task"), true);
        return;
      }
      var releaseBtn = event.target.closest("button[data-task-release-btn]");
      if (releaseBtn) {
        var relInput = byId("task-release-reason-input");
        void releaseTask(releaseBtn.getAttribute("data-task-release-btn"), relInput ? relInput.value : "", releaseBtn);
        return;
      }
      var holdBtn = event.target.closest("button[data-task-hold-btn]");
      if (holdBtn) {
        var holdInput = byId("task-hold-reason-input");
        void holdTask(holdBtn.getAttribute("data-task-hold-btn"), holdInput ? holdInput.value : "", holdBtn);
        return;
      }
      var saveBtn = event.target.closest("button[data-task-notes-save]");
      if (saveBtn) {
        void saveTaskDetailNotes(saveBtn.getAttribute("data-task-notes-save"), saveBtn);
        return;
      }
      var tabBtn = event.target.closest("button[data-task-doc-tab]");
      if (tabBtn) {
        state.taskDocTab = tabBtn.getAttribute("data-task-doc-tab") || "design";
        if (state.taskDetailBundle && state.taskDetailBundle.detail) {
          renderTaskDocsHub(state.taskDetailBundle.detail);
        }
        return;
      }
      var rawBtn = event.target.closest("button[data-doc-raw-toggle]");
      if (rawBtn) {
        var docKey = rawBtn.getAttribute("data-doc-raw-toggle");
        state.docRawMode[docKey] = !state.docRawMode[docKey];
        if (state.taskDetailBundle && state.taskDetailBundle.detail) {
          renderTaskDocsHub(state.taskDetailBundle.detail);
        }
      }
    });
    byId("detail-actions").addEventListener("click", async function (event) {
      var button = event.target.closest("button[data-drawer-action]");
      if (!button) { return; }
      var action = button.getAttribute("data-drawer-action");
      var taskId = state.selectedTaskId;
      if (!taskId) { return; }
      var reasonInput = byId("detail-reason");
      var reason = reasonInput ? reasonInput.value.trim() : "";
      if (action === "copy-merge") {
        var box = byId("detail-actions");
        var branch = box.getAttribute("data-merge-branch") || "";
        if (!branch) {
          showToast("当前任务组没有集成枝信息", "error");
          return;
        }
        var command = "git merge --no-ff " + branch;
        var copied = await copyText(command);
        showToast(copied ? "已复制：" + command : "复制失败，请手动复制：" + command, copied ? "ok" : "error");
        return;
      }
      button.disabled = true;
      try {
        if (action === "retry" || action === "cancel") {
          await api("/api/v1/tasks/" + encodeURIComponent(taskId) + "/resolve-escalation", {
            method: "POST",
            body: { action: action, reason: reason }
          });
          showToast(action === "retry" ? "已放行重试" : "已终止任务", "ok");
        } else if (action === "wake") {
          await api("/api/v1/tasks/" + encodeURIComponent(taskId) + "/wake", { method: "POST" });
          showToast("已发送唤醒指令", "ok");
        }
        await Promise.all([loadBoard(), refreshDrawer(taskId, true)]);
      } catch (err) {
        showToast("操作失败：" + err.message, "error");
      } finally {
        button.disabled = false;
      }
    });
    byId("detail-actions").addEventListener("click", async function (event) {
      var button = event.target.closest("button[data-intervene-action]");
      if (!button) { return; }
      var action = button.getAttribute("data-intervene-action");
      var taskId = state.selectedTaskId;
      if (!taskId) { return; }
      var reasonInput = byId("detail-reason");
      var payload = {
        action: action,
        reason: reasonInput ? reasonInput.value.trim() : "",
        interrupt_first: !!(byId("intervene-interrupt-first") && byId("intervene-interrupt-first").checked),
        keep_session: !!(byId("intervene-keep-session") && byId("intervene-keep-session").checked),
        preserve_worktree: !!(byId("intervene-preserve-worktree") && byId("intervene-preserve-worktree").checked),
        auto_dispatch: !!(byId("intervene-auto-dispatch") && byId("intervene-auto-dispatch").checked)
      };
      if (action === "reassign") {
        payload.executor = byId("intervene-executor") ? byId("intervene-executor").value.trim() : "";
        payload.model = byId("intervene-model") ? byId("intervene-model").value.trim() : "";
        payload.provider = byId("intervene-provider") ? byId("intervene-provider").value.trim() : "";
        payload.reasoning_effort = byId("intervene-effort") ? byId("intervene-effort").value.trim() : "";
      }
      var actionLabels = {
        resume: "原地恢复 (resume)",
        reset: "重置会话重跑 (reset)",
        reassign: "切换执行配置 (reassign)",
        hard_block: "硬阻断保留现场 (hard_block)",
        cancel: "终止任务 (cancel)"
      };
      var confirmText = "确认对任务 " + taskId + " 执行「" + (actionLabels[action] || action) + "」？";
      if (action === "reset" || action === "cancel") {
        confirmText += "\n将归档旧会话，并安全销毁未合入的 worktree 与临时分支，操作不可撤销。";
      } else if (action === "hard_block") {
        confirmText += "\n将强停会话但保留 worktree 现场与诊断日志，任务进入 escalated + manual_hold，禁止自动重跑。";
      } else if (action === "reassign") {
        confirmText += payload.keep_session ? "\n已勾选保留原会话与 worktree，仅更新配置后原地续跑。" : "\n将归档旧会话并以全新上下文重跑。";
      }
      if (!window.confirm(confirmText)) { return; }
      button.disabled = true;
      try {
        await api("/api/v1/tasks/" + encodeURIComponent(taskId) + "/intervene", {
          method: "POST",
          body: payload
        });
        showToast("已执行分级介入：" + (actionLabels[action] || action), "ok");
        await Promise.all([loadBoard(), refreshDrawer(taskId, true)]);
      } catch (err) {
        showToast("分级介入失败：" + err.message, "error");
      } finally {
        button.disabled = false;
      }
    });
    byId("detail-message").addEventListener("click", function (event) {
      var sendBtn = event.target.closest("#detail-message-send");
      if (sendBtn) { void sendArchitectMessage(sendBtn); }
    });
    byId("detail-issues").addEventListener("click", function (event) {
      var addBtn = event.target.closest("#detail-issue-add");
      if (addBtn) { void addIssue(addBtn); return; }
      var resolveBtn = event.target.closest("button[data-issue-action='resolve']");
      if (resolveBtn) { void resolveIssue(resolveBtn); }
    });
    byId("detail-runtime").addEventListener("click", function (event) {
      var nudgeBtn = event.target.closest("button[data-runtime-action='nudge']");
      if (nudgeBtn) { void nudgeTask(nudgeBtn, false); return; }
      var nudgeIntBtn = event.target.closest("button[data-runtime-action='nudge-interrupt']");
      if (nudgeIntBtn) { void nudgeTask(nudgeIntBtn, true); return; }
      var intBtn = event.target.closest("button[data-runtime-action='interrupt']");
      if (intBtn) { void interruptTask(intBtn); }
    });
    byId("detail-questions").addEventListener("click", function (event) {
      var answerBtn = event.target.closest("button[data-question-action='answer']");
      if (answerBtn) { void answerQuestion(answerBtn); }
    });
    byId("notify-save-all").addEventListener("click", function () { void saveNotifierConfig(); });
    byId("webhook-save").addEventListener("click", function () { void saveNotifierConfig(); });
    byId("aibot-save").addEventListener("click", function () { void saveNotifierConfig(); });
    byId("webhook-test").addEventListener("click", function () { void sendNotifierTest(byId("webhook-test")); });
    byId("aibot-test").addEventListener("click", function () { void sendNotifierTest(byId("aibot-test")); });
    byId("aibot-qr-start").addEventListener("click", function () { void startQR(); });
    byId("aibot-form").addEventListener("submit", function (event) { event.preventDefault(); });
    byId("deliveries-refresh").addEventListener("click", function () { void loadDeliveries(); });
    byId("health-refresh").addEventListener("click", function () {
      void loadHealth();
      void loadBoard();
    });
    byId("recover-btn").addEventListener("click", function () { void runRecover(); });
    var helperPanel = byId("tab-helper");
    if (helperPanel) {
      helperPanel.addEventListener("click", function (event) {
        var kindBtn = event.target.closest("button[data-helper-kind]");
        if (kindBtn) {
          state.helperKindFilter = kindBtn.getAttribute("data-helper-kind") || "all";
          renderHelperKindFilter();
          void loadHelperRuns();
          return;
        }
        var pickBtn = event.target.closest("button[data-helper-architect-pick]");
        if (pickBtn) {
          state.helperArchitect = pickBtn.getAttribute("data-helper-architect-pick") || "antigravity";
          var archInput = byId("helper-architect-input");
          if (archInput) { archInput.value = state.helperArchitect; }
          void loadHelperRoute();
          return;
        }
        if (event.target.closest("#helper-route-refresh")) {
          void loadHelperTab();
          return;
        }
        if (event.target.closest("#helper-route-save")) {
          void saveHelperRoute();
          return;
        }
        if (event.target.closest("#helper-runs-refresh")) {
          void loadHelperRuns();
          return;
        }
        var runBtn = event.target.closest("button[data-helper-run-open]");
        if (runBtn) {
          void openHelperRunDetail(runBtn.getAttribute("data-helper-run-open"));
          return;
        }
        if (event.target.closest("#helper-run-close")) {
          state.helperSelectedRunId = "";
          state.helperRunDetail = null;
          state.helperActiveRaw = "";
          renderHelperDetail();
          return;
        }
        var tabBtn = event.target.closest("button[data-helper-detail-tab]");
        if (tabBtn) {
          state.helperDetailTab = tabBtn.getAttribute("data-helper-detail-tab") || "result";
          state.helperActiveRaw = "";
          renderHelperDetail();
          void loadHelperDetailArtifact();
          return;
        }
        var rawBtn = event.target.closest("button[data-helper-raw-open]");
        if (rawBtn) {
          var rawId = rawBtn.getAttribute("data-helper-raw-open") || "";
          state.helperActiveRaw = state.helperActiveRaw === rawId ? "" : rawId;
          renderHelperDetail();
          if (state.helperActiveRaw) { void loadHelperRawArtifact(); }
        }
      });
      helperPanel.addEventListener("change", function (event) {
        var target = event.target;
        if (!target) { return; }
        if (target.id === "helper-architect-input") {
          state.helperArchitect = String(target.value || "").trim() || "antigravity";
          void loadHelperRoute();
          renderHelperArchitectPicks();
          return;
        }
        if (target.id === "helper-route-executor") {
          renderHelperRouteModels("", "");
          return;
        }
        if (target.id === "helper-route-model") {
          renderHelperRouteEfforts("");
          return;
        }
        if (target.id === "helper-status-filter") {
          state.helperStatusFilter = String(target.value || "");
          void loadHelperRuns();
          return;
        }
        if (target.id === "helper-repo-filter") {
          state.helperRepoFilter = String(target.value || "");
          void loadHelperRuns();
          return;
        }
        if (target.id === "helper-group-filter") {
          state.helperGroupFilter = String(target.value || "").trim();
          void loadHelperRuns();
        }
      });
      helperPanel.addEventListener("input", function (event) {
        if (event.target && event.target.id === "helper-group-filter") {
          state.helperGroupFilter = String(event.target.value || "").trim();
          if (state.helperGroupTimer) { window.clearTimeout(state.helperGroupTimer); }
          state.helperGroupTimer = window.setTimeout(function () {
            state.helperGroupTimer = null;
            void loadHelperRuns();
          }, 260);
        }
      });
    }
    window.addEventListener("beforeunload", function () {
      stopQRPolling();
      stopAIBotTargetPolling();
      if (state.eventSource) { state.eventSource.close(); }
      if (state.refreshTimer) { window.clearTimeout(state.refreshTimer); }
      if (state.toastTimer) { window.clearTimeout(state.toastTimer); }
      if (state.helperGroupTimer) { window.clearTimeout(state.helperGroupTimer); }
    });
  }

  function init() {
    bindEvents();
    initModules();
    connectSSE();
    void loadBoard();
    void loadOverviewMetrics();
    void loadNotifiers();
    void loadDeliveries();
    void loadHealth();
    applyRouteFromHash();
  }

  function initModules() {
    if (window.TaskHubModules && window.TaskHubModules.opsPanel &&
        typeof window.TaskHubModules.opsPanel.init === "function") {
      window.TaskHubModules.opsPanel.init({
        api: api,
        showToast: showToast,
        escapeHtml: escapeHtml
      });
    }
    if (window.TaskHubModules && window.TaskHubModules.authNodesPanel &&
        typeof window.TaskHubModules.authNodesPanel.init === "function") {
      void window.TaskHubModules.authNodesPanel.init({
        api: api,
        showToast: showToast,
        escapeHtml: escapeHtml,
        copyText: copyText,
        formatTime: formatTime
      });
    }
  }

  if (document.readyState === "loading") {
    document.addEventListener("DOMContentLoaded", init);
  } else {
    init();
  }
})();
