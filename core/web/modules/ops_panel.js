(function () {
  "use strict";

  var root = (window.TaskHubModules = window.TaskHubModules || {});
  var env = null;
  var currentConfig = null;
  var EVENT_OPTIONS = [
    ["", "所有事件"],
    ["escalated", "escalated"],
    ["merge_conflict", "merge_conflict"],
    ["group_done", "group_done"],
    ["manual_gate", "manual_gate"],
    ["task_done", "task_done"],
    ["pending_verify", "pending_verify"],
    ["rework", "rework"]
  ];

  function escapeHtml(value) {
    return String(value == null ? "" : value)
      .split("&").join("&amp;")
      .split("<").join("&lt;")
      .split(">").join("&gt;")
      .split(String.fromCharCode(34)).join("&quot;")
      .split(String.fromCharCode(39)).join("&#39;");
  }

  function byId(id) {
    return document.getElementById(id);
  }

  function setNotice(id, message, kind) {
    var el = byId(id);
    if (!el) { return; }
    el.textContent = message;
    el.classList.remove("hidden", "ok", "error");
    el.classList.add(kind === "error" ? "error" : "ok");
  }

  function hideNotice(id) {
    var el = byId(id);
    if (!el) { return; }
    el.classList.add("hidden");
    el.textContent = "";
  }

  function toast(message, kind) {
    if (env && typeof env.showToast === "function") {
      env.showToast(message, kind || "ok");
    }
  }

  function numberValue(id, fallback) {
    var el = byId(id);
    if (!el) { return fallback; }
    var parsed = Number(el.value);
    if (!isFinite(parsed)) { return fallback; }
    return parsed;
  }

  function parseIntField(id, fallback) {
    var value = numberValue(id, fallback);
    return Math.trunc(value);
  }

  function fieldHtml(id, label, inputHtml, hint) {
    return '<label class="config-field" for="' + id + '">' +
      '<span class="config-field-label">' + escapeHtml(label) + '</span>' +
      inputHtml +
      (hint ? '<small class="hint">' + escapeHtml(hint) + '</small>' : '') +
      '</label>';
  }

  function renderConfigForm(cfg) {
    var box = byId("ops-config-body");
    if (!box) { return; }
    var watchdog = cfg.watchdog || {};
    var helper = cfg.helper || {};
    var log = cfg.log || {};
    var scope = cfg.scope_enforcement === "strict" ? "strict" : "warn";
    var dispatch = cfg.default_dispatch_mode === "auto" ? "auto" : "gated";
    var html = '<div class="config-grid">' +
      fieldHtml("ops-config-scope", "scope_enforcement（Scope 校验策略）",
        '<select id="ops-config-scope">' +
          '<option value="warn"' + (scope === "warn" ? " selected" : "") + '>warn（越界告警放行）</option>' +
          '<option value="strict"' + (scope === "strict" ? " selected" : "") + '>strict（越界拒绝提交终验）</option>' +
        '</select>') +
      fieldHtml("ops-config-dispatch", "default_dispatch_mode（默认派发模式）",
        '<select id="ops-config-dispatch">' +
          '<option value="gated"' + (dispatch === "gated" ? " selected" : "") + '>gated（门控逐波推送）</option>' +
          '<option value="auto"' + (dispatch === "auto" ? " selected" : "") + '>auto（自动推送）</option>' +
        '</select>') +
      fieldHtml("ops-config-max-parallel", "max_parallel_tasks（0 为不限制）",
        '<input id="ops-config-max-parallel" type="number" min="0" step="1" value="' + escapeHtml(Number(cfg.max_parallel_tasks) || 0) + '">') +
      fieldHtml("ops-config-auto-restart", "auto_restart_on_version_drift",
        '<span class="config-switch"><input id="ops-config-auto-restart" type="checkbox"' + (cfg.auto_restart_on_version_drift ? " checked" : "") + '><span>版本漂移时自动重启守护进程</span></span>') +
      fieldHtml("ops-config-idle-grace", "watchdog.idle_grace_ms",
        '<input id="ops-config-idle-grace" type="number" min="0" step="1000" value="' + escapeHtml(Number(watchdog.idle_grace_ms) || 0) + '">') +
      fieldHtml("ops-config-max-nudges", "watchdog.max_auto_nudges",
        '<input id="ops-config-max-nudges" type="number" min="0" step="1" value="' + escapeHtml(Number(watchdog.max_auto_nudges) || 0) + '">') +
      fieldHtml("ops-config-helper-concurrency", "helper.max_concurrency",
        '<input id="ops-config-helper-concurrency" type="number" min="1" step="1" value="' + escapeHtml(Number(helper.max_concurrency) || 1) + '">') +
      fieldHtml("ops-config-helper-retention", "helper.artifact_retention_days",
        '<input id="ops-config-helper-retention" type="number" min="1" step="1" value="' + escapeHtml(Number(helper.artifact_retention_days) || 30) + '">') +
      fieldHtml("ops-config-helper-keep", "helper.artifact_max_keep",
        '<input id="ops-config-helper-keep" type="number" min="1" step="1" value="' + escapeHtml(Number(helper.artifact_max_keep) || 200) + '">') +
      fieldHtml("ops-config-log-size", "log.max_size_mb",
        '<input id="ops-config-log-size" type="number" min="1" step="1" value="' + escapeHtml(Number(log.max_size_mb) || 1) + '">') +
      fieldHtml("ops-config-log-backups", "log.max_backups",
        '<input id="ops-config-log-backups" type="number" min="0" step="1" value="' + escapeHtml(Number(log.max_backups) || 0) + '">') +
      '</div>' +
      '<p class="hint">配置文件路径：<code>' + escapeHtml((env && env.configPath) || "config.json") + '</code> · 保存后热更新内存配置并重启看门狗</p>';
    box.innerHTML = html;
  }

  function collectConfig() {
    var base = currentConfig ? JSON.parse(JSON.stringify(currentConfig)) : {};
    base.scope_enforcement = byId("ops-config-scope") ? byId("ops-config-scope").value : "warn";
    base.default_dispatch_mode = byId("ops-config-dispatch") ? byId("ops-config-dispatch").value : "gated";
    base.max_parallel_tasks = parseIntField("ops-config-max-parallel", 0);
    base.auto_restart_on_version_drift = !!(byId("ops-config-auto-restart") && byId("ops-config-auto-restart").checked);
    base.watchdog = base.watchdog || {};
    base.watchdog.idle_grace_ms = parseIntField("ops-config-idle-grace", 25000);
    base.watchdog.max_auto_nudges = parseIntField("ops-config-max-nudges", 2);
    base.helper = base.helper || {};
    base.helper.max_concurrency = parseIntField("ops-config-helper-concurrency", 3);
    base.helper.artifact_retention_days = parseIntField("ops-config-helper-retention", 30);
    base.helper.artifact_max_keep = parseIntField("ops-config-helper-keep", 200);
    base.log = base.log || {};
    base.log.max_size_mb = parseIntField("ops-config-log-size", 10);
    base.log.max_backups = parseIntField("ops-config-log-backups", 3);
    return base;
  }

  async function loadConfig() {
    if (!env || typeof env.api !== "function") { return; }
    var box = byId("ops-config-body");
    try {
      var payload = await env.api("/api/v1/config");
      if (!payload || !payload.config) { throw new Error("主配置响应格式异常"); }
      currentConfig = payload.config;
      if (env && typeof env.setConfigPath === "function") {
        env.setConfigPath(payload.path || "");
      } else if (env) {
        env.configPath = payload.path || "";
      }
      renderConfigForm(currentConfig);
      hideNotice("ops-config-status");
    } catch (err) {
      if (box) { box.innerHTML = '<p class="muted">主配置加载失败：' + escapeHtml(err.message) + '</p>'; }
      setNotice("ops-config-status", "主配置加载失败：" + err.message, "error");
    }
  }

  async function saveConfig() {
    if (!env || typeof env.api !== "function") { return; }
    hideNotice("ops-config-status");
    try {
      var payload = await env.api("/api/v1/config", { method: "PUT", body: collectConfig() });
      if (payload && payload.config) {
        currentConfig = payload.config;
        renderConfigForm(currentConfig);
        if (payload.path && env) { env.configPath = payload.path; }
      }
      setNotice("ops-config-status", "主配置已保存并热更新", "ok");
      toast("主配置已保存", "ok");
    } catch (err) {
      setNotice("ops-config-status", "保存主配置失败：" + err.message, "error");
      toast("保存主配置失败：" + err.message, "error");
    }
  }

  async function loadLogs() {
    if (!env || typeof env.api !== "function") { return; }
    var output = byId("ops-logs-output");
    var pathEl = byId("ops-logs-path");
    hideNotice("ops-logs-status");
    if (output) { output.textContent = "加载中…"; }
    try {
      var payload = await env.api("/api/v1/ops/logs?lines=200");
      var lines = payload && Array.isArray(payload.lines) ? payload.lines : [];
      if (pathEl) { pathEl.textContent = payload && payload.path ? "日志文件：" + payload.path : ""; }
      if (output) { output.textContent = lines.length ? lines.join("\n") : "（暂无日志）"; }
    } catch (err) {
      if (output) { output.textContent = "日志加载失败：" + err.message; }
      setNotice("ops-logs-status", "日志加载失败：" + err.message, "error");
    }
  }

  async function runPrune(dryRun) {
    if (!env || typeof env.api !== "function") { return; }
    hideNotice("ops-maintenance-status");
    var resultBox = byId("ops-maintenance-result");
    if (resultBox) { resultBox.textContent = dryRun ? "正在预览清理…" : "正在执行清理…"; }
    try {
      var payload = await env.api("/api/v1/ops/prune", {
        method: "POST",
        body: { older_than_days: 30, dry_run: !!dryRun }
      });
      var report = payload && payload.report ? payload.report : payload;
      if (resultBox) { resultBox.textContent = JSON.stringify(report, null, 2); }
      setNotice("ops-maintenance-status", dryRun ? "清理预览完成（未删除数据）" : "数据清理完成", "ok");
      toast(dryRun ? "清理预览完成" : "数据清理完成", "ok");
    } catch (err) {
      if (resultBox) { resultBox.textContent = "清理失败：" + err.message; }
      setNotice("ops-maintenance-status", "清理失败：" + err.message, "error");
      toast("清理失败：" + err.message, "error");
    }
  }

  async function runBackup() {
    if (!env || typeof env.api !== "function") { return; }
    hideNotice("ops-maintenance-status");
    var resultBox = byId("ops-maintenance-result");
    if (resultBox) { resultBox.textContent = "正在执行热备份…"; }
    try {
      var payload = await env.api("/api/v1/ops/backup", { method: "POST", body: {} });
      var dest = payload && payload.dest_path ? payload.dest_path : "";
      if (resultBox) {
        resultBox.textContent = JSON.stringify({ ok: true, dest_path: dest }, null, 2);
      }
      setNotice("ops-maintenance-status", "热备份完成：" + dest, "ok");
      toast("热备份完成", "ok");
    } catch (err) {
      if (resultBox) { resultBox.textContent = "热备份失败：" + err.message; }
      setNotice("ops-maintenance-status", "热备份失败：" + err.message, "error");
      toast("热备份失败：" + err.message, "error");
    }
  }

  function shellHookRowHtml(hook) {
    var item = hook || {};
    var event = String(item.event || "");
    var command = String(item.command || "");
    var timeout = Number(item.timeout_sec) > 0 ? Number(item.timeout_sec) : 10;
    var known = EVENT_OPTIONS.some(function (option) { return option[0] === event; });
    var optionsHtml = EVENT_OPTIONS.map(function (option) {
      return '<option value="' + escapeHtml(option[0]) + '"' + (option[0] === event ? " selected" : "") + '>' + escapeHtml(option[1]) + '</option>';
    }).join("");
    if (event && !known) {
      optionsHtml += '<option value="' + escapeHtml(event) + '" selected>' + escapeHtml(event) + '</option>';
    }
    return '<div class="shell-hook-row" data-shell-hook-row>' +
      '<label class="form-row shell-hook-field"><span>event</span>' +
        '<select data-shell-hook-field="event">' + optionsHtml + '</select></label>' +
      '<label class="form-row shell-hook-field shell-hook-command"><span>command</span>' +
        '<input type="text" data-shell-hook-field="command" placeholder="要执行的本地命令" value="' + escapeHtml(command) + '"></label>' +
      '<label class="form-row shell-hook-field shell-hook-timeout"><span>timeout_sec</span>' +
        '<input type="number" min="1" step="1" data-shell-hook-field="timeout_sec" value="' + escapeHtml(timeout) + '"></label>' +
      '<button type="button" class="btn btn-danger btn-sm" data-shell-hook-remove>删除</button>' +
      '</div>';
  }

  function renderShellHooks(hooks) {
    var box = byId("shell-hooks-body");
    if (!box) { return; }
    var list = Array.isArray(hooks) ? hooks : [];
    if (!list.length) {
      box.innerHTML = '<p class="muted shell-hooks-empty">尚未配置 ShellHook；点击「新增钩子」添加事件触发命令。</p>';
      return;
    }
    box.innerHTML = list.map(function (hook) { return shellHookRowHtml(hook); }).join("");
  }

  function collectShellHooks() {
    var box = byId("shell-hooks-body");
    if (!box) { return []; }
    var rows = box.querySelectorAll("[data-shell-hook-row]");
    var out = [];
    Array.prototype.forEach.call(rows, function (row) {
      var eventEl = row.querySelector('[data-shell-hook-field="event"]');
      var commandEl = row.querySelector('[data-shell-hook-field="command"]');
      var timeoutEl = row.querySelector('[data-shell-hook-field="timeout_sec"]');
      var command = commandEl ? String(commandEl.value || "").trim() : "";
      if (!command) { return; }
      var timeout = timeoutEl ? Math.trunc(Number(timeoutEl.value)) : 10;
      if (!isFinite(timeout) || timeout <= 0) { timeout = 10; }
      out.push({
        event: eventEl ? String(eventEl.value || "").trim() : "",
        command: command,
        timeout_sec: timeout
      });
    });
    return out;
  }

  function appendShellHook() {
    var box = byId("shell-hooks-body");
    if (!box) { return; }
    var empty = box.querySelector(".shell-hooks-empty");
    if (empty) { box.innerHTML = ""; }
    var wrapper = document.createElement("div");
    wrapper.innerHTML = shellHookRowHtml({ event: "", command: "", timeout_sec: 10 });
    if (wrapper.firstElementChild) { box.appendChild(wrapper.firstElementChild); }
  }

  function bindEvents() {
    var configSave = byId("ops-config-save");
    if (configSave) { configSave.addEventListener("click", function () { void saveConfig(); }); }
    var configRefresh = byId("ops-config-refresh");
    if (configRefresh) { configRefresh.addEventListener("click", function () { void loadConfig(); }); }
    var logsRefresh = byId("ops-logs-refresh");
    if (logsRefresh) { logsRefresh.addEventListener("click", function () { void loadLogs(); }); }
    var pruneDry = byId("ops-prune-dry-run");
    if (pruneDry) { pruneDry.addEventListener("click", function () { void runPrune(true); }); }
    var pruneRun = byId("ops-prune-run");
    if (pruneRun) { pruneRun.addEventListener("click", function () { void runPrune(false); }); }
    var backupRun = byId("ops-backup-run");
    if (backupRun) { backupRun.addEventListener("click", function () { void runBackup(); }); }
    var addHook = byId("shell-hooks-add");
    if (addHook) { addHook.addEventListener("click", function () { appendShellHook(); }); }
    var hooksBox = byId("shell-hooks-body");
    if (hooksBox) {
      hooksBox.addEventListener("click", function (event) {
        var removeBtn = event.target.closest ? event.target.closest("button[data-shell-hook-remove]") : null;
        if (!removeBtn) { return; }
        var row = removeBtn.closest("[data-shell-hook-row]");
        if (row && row.parentNode) { row.parentNode.removeChild(row); }
        if (hooksBox.querySelectorAll("[data-shell-hook-row]").length === 0) {
          renderShellHooks([]);
        }
      });
    }
  }

  function loadOps() {
    void loadConfig();
    void loadLogs();
  }

  function init(envObj) {
    env = envObj || {};
    bindEvents();
  }

  root.opsPanel = {
    init: init,
    load: loadOps,
    reload: loadOps,
    renderShellHooks: renderShellHooks,
    collectShellHooks: collectShellHooks
  };
  root.renderShellHooks = renderShellHooks;
  root.collectShellHooks = collectShellHooks;
})();
