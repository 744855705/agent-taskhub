(function () {
  "use strict";

  var root = (window.TaskHubModules = window.TaskHubModules || {});

  function escapeHtml(value) {
    return String(value == null ? "" : value)
      .split("&").join("&amp;")
      .split("<").join("&lt;")
      .split(">").join("&gt;")
      .split(String.fromCharCode(34)).join("&quot;")
      .split(String.fromCharCode(39)).join("&#39;");
  }

  function formatDuration(seconds) {
    var total = Math.max(0, Number(seconds) || 0);
    if (total < 60) { return Math.round(total) + " 秒"; }
    var minutes = Math.floor(total / 60);
    if (minutes < 60) { return minutes + " 分 " + Math.round(total % 60) + " 秒"; }
    var hours = Math.floor(minutes / 60);
    return hours + " 小时 " + (minutes % 60) + " 分";
  }

  function formatNumber(value) {
    var num = Number(value) || 0;
    try {
      return num.toLocaleString("zh-CN");
    } catch (err) {
      return String(num);
    }
  }

  function formatPercent(rate) {
    return (Math.round((Number(rate) || 0) * 1000) / 10) + "%";
  }

  function usageHtml(title, usage) {
    var u = usage || {};
    return '<div class="metrics-usage-block">' +
      '<div class="metrics-usage-title">' + escapeHtml(title) + '</div>' +
      '<div class="metrics-usage-grid">' +
      '<div><span>输入 Token</span><strong>' + escapeHtml(formatNumber(u.input_tokens)) + '</strong></div>' +
      '<div><span>输出 Token</span><strong>' + escapeHtml(formatNumber(u.output_tokens)) + '</strong></div>' +
      '<div><span>缓存 Token</span><strong>' + escapeHtml(formatNumber(u.cached_input_tokens)) + '</strong></div>' +
      '</div></div>';
  }

  function metricCard(label, value, sub, className) {
    return '<div class="metric-card' + (className ? " " + className : "") + '">' +
      '<span class="metric-label">' + escapeHtml(label) + '</span>' +
      '<strong class="metric-value">' + escapeHtml(value) + '</strong>' +
      (sub ? '<span class="metric-sub">' + escapeHtml(sub) + '</span>' : '') +
      '</div>';
  }

  function renderOverviewMetrics(container, metrics) {
    if (!container) { return; }
    if (!metrics) {
      container.innerHTML = '<p class="muted">暂无效能度量数据。</p>';
      return;
    }
    var totalTasks = Number(metrics.total_tasks) || 0;
    var doneTasks = Number(metrics.done_tasks) || 0;
    var completion = totalTasks > 0 ? (Math.round((doneTasks * 1000) / totalTasks) / 10) + "%" : "—";
    var html = '<div class="metrics-grid">' +
      metricCard("任务完成率", completion, "已完成 " + doneTasks + " / 总任务 " + totalTasks) +
      metricCard("一次通过率", formatPercent(metrics.first_pass_rate), "first_pass_rate") +
      metricCard("总返工 / 打回 / 抽动",
        (Number(metrics.total_reworks) || 0) + " / " + (Number(metrics.total_rejects) || 0) + " / " + (Number(metrics.total_nudges) || 0),
        "返工 / 打回 / 抽动") +
      metricCard("任务组", (Number(metrics.total_groups) || 0) + " 组",
        "进行中 " + (Number(metrics.active_groups) || 0) + " · 已完成 " + (Number(metrics.done_groups) || 0) + " · 已终止 " + (Number(metrics.abandoned_groups) || 0)) +
      '</div>' +
      '<div class="metrics-usage-row">' +
      usageHtml("正式任务 Token 用量", metrics.task_usage) +
      usageHtml("Helper Token 用量（" + (Number(metrics.helper_runs) || 0) + " 次运行）", metrics.helper_usage) +
      '</div>';
    container.innerHTML = html;
  }

  function stageBar(label, seconds, maxSeconds) {
    var sec = Math.max(0, Number(seconds) || 0);
    var max = Math.max(1, Number(maxSeconds) || 0);
    var pct = Math.min(100, Math.round((sec * 100) / max));
    return '<div class="metrics-stage">' +
      '<span class="metrics-stage-label">' + escapeHtml(label) + '</span>' +
      '<span class="metrics-stage-track"><span class="metrics-stage-fill" style="width:' + pct + '%"></span></span>' +
      '<span class="metrics-stage-value">' + escapeHtml(formatDuration(sec)) + '</span>' +
      '</div>';
  }

  function renderGroupMetrics(container, metrics) {
    if (!container) { return; }
    if (!metrics) {
      container.innerHTML = '<p class="muted">暂无任务组度量数据。</p>';
      return;
    }
    var html = '<div class="metrics-grid">' +
      metricCard("任务完成率",
        (Number(metrics.total_tasks) || 0) > 0
          ? (Math.round(((Number(metrics.done_tasks) || 0) * 1000) / (Number(metrics.total_tasks) || 1)) / 10) + "%"
          : "—",
        "已完成 " + (Number(metrics.done_tasks) || 0) + " / " + (Number(metrics.total_tasks) || 0)) +
      metricCard("一次通过率", formatPercent(metrics.first_pass_rate),
        "一次通过 " + (Number(metrics.first_pass_tasks) || 0) + " 个任务") +
      metricCard("返工 / 打回 / 抽动",
        (Number(metrics.total_reworks) || 0) + " / " + (Number(metrics.total_rejects) || 0) + " / " + (Number(metrics.total_nudges) || 0),
        "总返工 / 打回 / 抽动次数") +
      metricCard("总耗时 / 平均任务耗时",
        formatDuration(metrics.total_duration_sec) + " / " + formatDuration(metrics.avg_task_sec),
        "total_duration_sec / avg_task_sec") +
      '</div>';
    if (metrics.budget_exceeded) {
      html += '<div class="budget-alert">⚠ 预算告警：' + escapeHtml(metrics.budget_reason || "budget_exceeded") + '</div>';
    } else {
      html += '<div class="budget-ok">✅ 预算未超限</div>';
    }
    html += '<div class="metrics-usage-row">' + usageHtml("任务组 Token 用量", metrics.usage) + '</div>';
    var tasks = Array.isArray(metrics.tasks) ? metrics.tasks : [];
    if (!tasks.length) {
      html += '<p class="muted">组内暂无任务度量。</p>';
    }
    tasks.forEach(function (task) {
      var stages = task.stages || {};
      var maxSeconds = Math.max(
        Number(stages.total_sec) || 0,
        Number(stages.planning_sec) || 0,
        Number(stages.wait_approval_sec) || 0,
        Number(stages.execution_sec) || 0,
        Number(stages.wait_verify_sec) || 0,
        Number(stages.rework_sec) || 0,
        1
      );
      html += '<div class="metrics-task-card">' +
        '<div class="metrics-task-head">' +
        '<span class="task-id">' + escapeHtml(task.task_id || "") + '</span>' +
        '<strong>' + escapeHtml(task.title || task.task_id || "") + '</strong>' +
        '<span class="status-badge">' + escapeHtml(task.status || "") + '</span>' +
        (task.first_pass ? '<span class="tag tag-ok">一次通过</span>' : '<span class="tag tag-fail">非一次通过</span>') +
        '</div>' +
        '<div class="metrics-task-meta">总耗时 ' + escapeHtml(formatDuration(stages.total_sec)) +
        ' · 打回 ' + escapeHtml(Number(task.reject_count) || 0) +
        ' · 返工 ' + escapeHtml(Number(task.rework_count) || 0) +
        ' · 抽动 ' + escapeHtml(Number(task.nudge_count) || 0) +
        ' · Token 输入 ' + escapeHtml(formatNumber((task.usage || {}).input_tokens)) +
        ' / 输出 ' + escapeHtml(formatNumber((task.usage || {}).output_tokens)) +
        ' / 缓存 ' + escapeHtml(formatNumber((task.usage || {}).cached_input_tokens)) +
        '</div>' +
        '<div class="metrics-stages">' +
        stageBar("规划", stages.planning_sec, maxSeconds) +
        stageBar("等审批", stages.wait_approval_sec, maxSeconds) +
        stageBar("施工", stages.execution_sec, maxSeconds) +
        stageBar("等终验", stages.wait_verify_sec, maxSeconds) +
        stageBar("返工", stages.rework_sec, maxSeconds) +
        '</div>' +
        '</div>';
    });
    container.innerHTML = html;
  }

  root.renderOverviewMetrics = renderOverviewMetrics;
  root.renderGroupMetrics = renderGroupMetrics;
})();
