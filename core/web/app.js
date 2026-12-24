(function () {
  "use strict";

  var EVENT_KEYS = ["escalated", "merge_conflict", "group_done", "task_done", "pending_verify", "rework"];
  var SSE_EVENTS = [
    "group_created", "group_started", "group_done", "task_claimed", "task_unlocked",
    "task_updated", "plan_submitted", "plan_approved", "plan_rejected", "execution_started",
    "verify_submitted", "rework_requested", "merge_started", "merge_reverted", "task_done",
    "task_escalated", "task_cancelled", "wake_session", "launch_session"
  ];
  var STATUS_LABELS = {
    staged: "已登记", blocked: "阻塞", ready: "就绪", planning: "规划中",
    pending_approval: "待审批", plan_rejected: "计划被驳回", approved: "已授权",
    in_progress: "执行中", pending_verify: "待验收", rework: "返工中",
    merging: "合并中", done: "已完成", escalated: "需人工处理", cancelled: "已终止"
  };
  var requestSeq = { board: 0, drawer: 0, notifier: 0, deliveries: 0, health: 0 };
  var state = {
    groups: [], tasks: [], observers: [], notifierConfig: null,
    selectedTaskId: null, drawerTask: null, drawerGroup: null,
    qrScode: "", qrPollTimer: null, qrPolling: false,
    refreshTimer: null, toastTimer: null, eventSource: null,
    activeTab: "board"
  };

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
      throw new Error(message + code);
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
      if (state.activeTab === "notify") { void loadDeliveries(); }
    }, 240);
  }

  async function loadBoard() {
    var seq = ++requestSeq.board;
    try {
      var results = await Promise.all([
        api("/api/v1/groups"),
        api("/api/v1/tasks"),
        api("/api/v1/observers")
      ]);
      if (seq !== requestSeq.board) { return; }
      state.groups = results[0] && Array.isArray(results[0].groups) ? results[0].groups : [];
      state.tasks = results[1] && Array.isArray(results[1].tasks) ? results[1].tasks : [];
      state.observers = results[2] && Array.isArray(results[2].observers) ? results[2].observers : [];
      hideNotice("board-error");
      renderRepoFilter();
      renderBoard();
      if (state.selectedTaskId) { void refreshDrawer(state.selectedTaskId, true); }
    } catch (err) {
      if (seq !== requestSeq.board) { return; }
      showNotice("board-error", "看板加载失败：" + err.message, "error");
    }
  }

  function repoLabel(repo) {
    var clean = String(repo || "").replace(/[\\/]+$/, "");
    var parts = clean.split(/[\\/]/);
    var base = parts[parts.length - 1] || clean;
    return base + " · " + clean;
  }

  function renderRepoFilter() {
    var select = byId("repo-filter");
    if (!select) { return; }
    var current = select.value;
    var repos = [];
    state.groups.forEach(function (group) {
      if (group.repo_path && repos.indexOf(group.repo_path) === -1) {
        repos.push(group.repo_path);
      }
    });
    repos.sort();
    select.innerHTML = `<option value="">全部仓库</option>` + repos.map(function (repo) {
      return `<option value="${escapeHtml(repo)}">${escapeHtml(repoLabel(repo))}</option>`;
    }).join("");
    select.value = repos.indexOf(current) !== -1 ? current : "";
  }

  function visibleGroups() {
    var filter = byId("repo-filter").value;
    return state.groups.filter(function (group) {
      return !filter || group.repo_path === filter;
    });
  }

  function renderStats(tasks) {
    var counts = { escalated: 0, pending: 0, running: 0, ready: 0, done: 0 };
    tasks.forEach(function (task) {
      switch (task.status) {
        case "escalated": counts.escalated += 1; break;
        case "pending_approval":
        case "pending_verify": counts.pending += 1; break;
        case "in_progress":
        case "merging": counts.running += 1; break;
        case "done": counts.done += 1; break;
        case "cancelled": break;
        default: counts.ready += 1;
      }
    });
    byId("count-escalated").textContent = String(counts.escalated);
    byId("count-pending").textContent = String(counts.pending);
    byId("count-running").textContent = String(counts.running);
    byId("count-ready").textContent = String(counts.ready);
    byId("count-done").textContent = String(counts.done);
    byId("stat-escalated").classList.toggle("has-alert", counts.escalated > 0);
  }

  function renderMeta(label, valueHtml) {
    return `<div class="meta-item"><span class="meta-label">${escapeHtml(label)}</span><span class="meta-value">${valueHtml}</span></div>`;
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
    var baseCommit = escapeHtml(group.base_commit || "—");
    var branch = escapeHtml(task.branch_name || "—");
    var sessionId = escapeHtml(task.session_id || "未绑定");
    return `<article class="task-card status-border-${cls}" data-task-id="${escapeHtml(task.task_id)}" tabindex="0" role="button" aria-label="查看任务 ${escapeHtml(task.task_id)} 详情">
      <div class="task-head">
        <div><span class="task-id">${escapeHtml(task.task_id)}</span><span class="task-title">${escapeHtml(task.title || "")}</span></div>
        <span class="status-badge status-${cls}" title="${escapeHtml(task.status || "")}">${escapeHtml(statusLabel(task.status))}</span>
      </div>
      <div class="task-meta-grid">
        ${renderMeta("Base Commit", `<code>${baseCommit}</code>`)}
        ${renderMeta("worktree 分支", `<code>${branch}</code>`)}
        ${renderMeta("会话 ID", `<code>${sessionId}</code>`)}
        ${renderMeta("观察者状态", `<span class="${observing ? "observer-online" : "observer-offline"}">${observerText}</span>`)}
        ${renderMeta("打回 / 返工", `<span class="counters">打回 ${rejectCount}/${maxReject} · 返工 ${reworkCount}/${maxRework}</span>`)}
      </div>
      <div class="dep-row"><span class="label">depends_on</span>${depHtml}</div>
      ${task.escalation_reason ? `<div class="escalation-reason">⚠ ${escapeHtml(task.escalation_reason)}</div>` : ""}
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
    return `<section class="group-card" data-group-id="${escapeHtml(group.group_id)}">
      <header class="group-head">
        <div>
          <div class="group-title"><span class="group-id">${escapeHtml(group.group_id)}</span><h2>${escapeHtml(group.title || group.group_id)}</h2><span class="status-badge">${escapeHtml(group.status || "")}</span></div>
          <p class="group-meta">
            <span>仓库 <code>${escapeHtml(group.repo_path || "—")}</code></span>
            <span>Base Commit <code>${escapeHtml(group.base_commit || "—")}</code></span>
            <span>集成枝 <code>${escapeHtml(group.integration_branch || "—")}</code></span>
          </p>
        </div>
        <span class="group-count">${tasks.length} 个任务</span>
      </header>
      ${edges.length ? `<div class="dag-strip"><span class="dag-label">DAG 依赖</span>${edges.join("")}</div>` : ""}
      <div class="task-grid">${cards || `<div class="empty">该组暂无任务</div>`}</div>
    </section>`;
  }

  function renderBoard() {
    var groups = visibleGroups();
    var groupIds = new Set(groups.map(function (group) { return group.group_id; }));
    var tasks = state.tasks.filter(function (task) { return groupIds.has(task.group_id); });
    renderStats(tasks);
    var container = byId("groups");
    if (!groups.length) {
      container.innerHTML = "";
      byId("board-empty").classList.remove("hidden");
      return;
    }
    byId("board-empty").classList.add("hidden");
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

  function openDrawer(taskId) {
    if (!taskId) { return; }
    state.selectedTaskId = taskId;
    byId("drawer-backdrop").classList.remove("hidden");
    byId("drawer").classList.add("open");
    byId("drawer").setAttribute("aria-hidden", "false");
    document.body.classList.add("no-scroll");
    byId("detail-summary").innerHTML = `<p class="muted">加载中…</p>`;
    byId("detail-actions").classList.add("hidden");
    byId("detail-timeline").innerHTML = `<p class="muted">加载中…</p>`;
    byId("detail-approvals").innerHTML = `<p class="muted">加载中…</p>`;
    byId("detail-patch").innerHTML = `<p class="muted">加载中…</p>`;
    byId("detail-report").innerHTML = `<p class="muted">加载中…</p>`;
    void refreshDrawer(taskId, false);
  }

  function closeDrawer() {
    state.selectedTaskId = null;
    state.drawerTask = null;
    state.drawerGroup = null;
    byId("drawer-backdrop").classList.add("hidden");
    byId("drawer").classList.remove("open");
    byId("drawer").setAttribute("aria-hidden", "true");
    document.body.classList.remove("no-scroll");
  }

  async function refreshDrawer(taskId, silent) {
    var seq = ++requestSeq.drawer;
    try {
      var results = await Promise.all([
        api("/api/v1/tasks/" + encodeURIComponent(taskId)),
        api("/api/v1/tasks/" + encodeURIComponent(taskId) + "/detail")
      ]);
      if (seq !== requestSeq.drawer || state.selectedTaskId !== taskId) { return; }
      var task = results[0];
      var detail = results[1] || {};
      if (!task || task.task_id !== taskId) {
        throw new Error("任务详情响应异常");
      }
      renderDrawer(task, detail);
    } catch (err) {
      if (seq !== requestSeq.drawer || state.selectedTaskId !== taskId) { return; }
      byId("detail-summary").innerHTML = `<div class="notice error">任务详情加载失败：${escapeHtml(err.message)}</div>`;
      if (!silent) { showToast("任务详情加载失败：" + err.message, "error"); }
    }
  }

  function renderDetailItem(label, valueHtml) {
    return `<div class="detail-item"><span class="meta-label">${escapeHtml(label)}</span><span class="meta-value">${valueHtml}</span></div>`;
  }

  function renderDrawer(task, detail) {
    var group = state.groups.find(function (item) { return item.group_id === task.group_id; }) || {};
    state.drawerTask = task;
    state.drawerGroup = group;
    byId("drawer-title").textContent = (task.task_id || "任务") + " · " + (task.title || "");
    var observers = state.observers.filter(function (obs) { return obs.task_id === task.task_id; });
    var online = observers.some(function (obs) { return !!obs.online; });
    var depList = Array.isArray(task.depends_on) && task.depends_on.length ? task.depends_on.map(function (dep) { return escapeHtml(dep); }).join("、") : "无";
    var maxReject = Number(task.max_rejects) || 3;
    var maxRework = Number(task.max_reworks) || 3;
    byId("detail-summary").innerHTML = `
      <div class="detail-grid">
        ${renderDetailItem("Task ID", `<code>${escapeHtml(task.task_id)}</code>`)}
        ${renderDetailItem("所属任务组", `<code>${escapeHtml(task.group_id || "—")}</code>`)}
        ${renderDetailItem("当前状态", `<span class="status-badge status-${statusClass(task.status)}">${escapeHtml(statusLabel(task.status))}</span>`)}
        ${renderDetailItem("Base Commit", `<code>${escapeHtml(group.base_commit || "—")}</code>`)}
        ${renderDetailItem("worktree 分支", `<code>${escapeHtml(task.branch_name || "—")}</code>`)}
        ${renderDetailItem("worktree 路径", `<code>${escapeHtml(task.worktree_path || "—")}</code>`)}
        ${renderDetailItem("绑定的会话 ID", `<code>${escapeHtml(task.session_id || "未绑定")}</code>`)}
        ${renderDetailItem("观察者状态", `<span class="${online ? "observer-online" : "observer-offline"}">${online ? "🟢监听中" : "⚪已休眠"}</span>`)}
        ${renderDetailItem("打回 / 返工", `<span class="counters">打回 ${Number(task.reject_count) || 0}/${maxReject} · 返工 ${Number(task.rework_count) || 0}/${maxRework}</span>`)}
        ${renderDetailItem("depends_on 前置", depList)}
      </div>
      ${task.escalation_reason ? `<div class="escalation-reason">⚠ 升级原因：${escapeHtml(task.escalation_reason)}</div>` : ""}`;
    renderDrawerActions(task, group);
    byId("detail-timeline").innerHTML = renderTimeline(detail.events);
    byId("detail-approvals").innerHTML = renderApprovals(detail.approvals);
    byId("detail-patch").innerHTML = renderPreview(detail.patch, "暂无 PATCH.md");
    byId("detail-report").innerHTML = renderPreview(detail.delivery_report, "暂无 delivery_report.md");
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
    box.innerHTML = `<h3>人工操作</h3>
      <label class="form-row" for="detail-reason">
        <span>操作原因（可选）</span>
        <input id="detail-reason" type="text" placeholder="将记录到审计事件中">
      </label>
      <div class="form-actions">${buttons}</div>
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
      return `<li class="timeline-item">
        <span class="timeline-dot status-${cls}"></span>
        <div class="timeline-head">
          <span class="seq">#${escapeHtml(ev.seq)}</span>
          <span class="status-badge status-${cls}">${escapeHtml(ev.event_type || "event")}</span>
          <span class="muted">${escapeHtml(formatTime(ev.created_at))}</span>
          <span class="muted">角色：${escapeHtml(ev.actor_role || "—")}</span>
        </div>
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
      var cfg = await api("/api/v1/notifiers");
      if (seq !== requestSeq.notifier) { return; }
      if (!cfg || typeof cfg !== "object") { throw new Error("通知配置响应格式异常"); }
      state.notifierConfig = cfg;
      applyNotifierConfig(cfg);
      hideNotice("notifier-error");
    } catch (err) {
      if (seq !== requestSeq.notifier) { return; }
      showNotice("notifier-error", "推送配置加载失败：" + err.message, "error");
    }
  }

  function renderKnownTargets(targets) {
    var box = byId("aibot-known-targets");
    if (!Array.isArray(targets) || !targets.length) {
      box.innerHTML = `<span class="muted">暂无</span>`;
      return;
    }
    box.innerHTML = targets.map(function (target) {
      return `<span class="chip">${escapeHtml(target)}</span>`;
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
        byId("aibot-qr-status").textContent = "绑定成功" + (result.bot_id ? "：" + result.bot_id : "");
        await loadNotifiers();
        showToast("企业微信智能机器人绑定成功", "ok");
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

  function activateTab(name) {
    state.activeTab = name;
    document.querySelectorAll(".tab-btn").forEach(function (button) {
      var active = button.getAttribute("data-tab") === name;
      button.classList.toggle("active", active);
      button.setAttribute("aria-selected", active ? "true" : "false");
    });
    ["board", "notify", "disaster"].forEach(function (key) {
      var panel = byId("tab-" + key);
      if (panel) { panel.classList.toggle("active", key === name); }
    });
    if (name === "notify") {
      void loadNotifiers();
      void loadDeliveries();
    } else if (name === "disaster") {
      void loadHealth();
    } else {
      void loadBoard();
    }
  }

  function bindEvents() {
    document.querySelectorAll(".tab-btn").forEach(function (button) {
      button.addEventListener("click", function () {
        activateTab(button.getAttribute("data-tab"));
      });
    });
    byId("global-refresh").addEventListener("click", function () {
      if (state.activeTab === "notify") {
        void loadNotifiers();
        void loadDeliveries();
      } else if (state.activeTab === "disaster") {
        void loadHealth();
      }
      void loadBoard();
    });
    byId("board-refresh").addEventListener("click", function () { void loadBoard(); });
    byId("repo-filter").addEventListener("change", function () { renderBoard(); });
    byId("groups").addEventListener("click", function (event) {
      var card = event.target.closest(".task-card");
      if (card) { openDrawer(card.getAttribute("data-task-id")); }
    });
    byId("groups").addEventListener("keydown", function (event) {
      if (event.key !== "Enter" && event.key !== " ") { return; }
      var card = event.target.closest(".task-card");
      if (card) {
        event.preventDefault();
        openDrawer(card.getAttribute("data-task-id"));
      }
    });
    byId("drawer-close").addEventListener("click", closeDrawer);
    byId("drawer-backdrop").addEventListener("click", closeDrawer);
    document.addEventListener("keydown", function (event) {
      if (event.key === "Escape" && state.selectedTaskId) { closeDrawer(); }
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
    window.addEventListener("beforeunload", function () {
      stopQRPolling();
      if (state.eventSource) { state.eventSource.close(); }
      if (state.refreshTimer) { window.clearTimeout(state.refreshTimer); }
      if (state.toastTimer) { window.clearTimeout(state.toastTimer); }
    });
  }

  function init() {
    bindEvents();
    connectSSE();
    void loadBoard();
    void loadNotifiers();
    void loadDeliveries();
    void loadHealth();
  }

  if (document.readyState === "loading") {
    document.addEventListener("DOMContentLoaded", init);
  } else {
    init();
  }
})();
