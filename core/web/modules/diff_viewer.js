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

  function fileListHtml(label, files) {
    if (!Array.isArray(files) || !files.length) { return ""; }
    return '<div class="scope-list"><strong>' + escapeHtml(label) + '：</strong>' +
      files.map(function (file) { return '<code>' + escapeHtml(file) + '</code>'; }).join("、") +
      '</div>';
  }

  function scopeBadgeHtml(scopeCheck) {
    if (!scopeCheck || !scopeCheck.checked) { return ""; }
    var outOfScope = Array.isArray(scopeCheck.out_of_scope_files) ? scopeCheck.out_of_scope_files : [];
    var guardrails = Array.isArray(scopeCheck.guardrail_violations) ? scopeCheck.guardrail_violations : [];
    var passed = scopeCheck.passed !== false && !outOfScope.length && !guardrails.length;
    if (passed) {
      return '<div class="scope-badge scope-pass">✅ Scope &amp; Guardrail 校验通过</div>';
    }
    return '<div class="scope-badge scope-fail">⚠ Scope &amp; Guardrail 校验未通过' +
      fileListHtml("越界文件", outOfScope) +
      fileListHtml("护栏违规路径", guardrails) +
      '</div>';
  }

  function lineClass(line) {
    if (line.indexOf("+++") === 0 || line.indexOf("---") === 0) { return "diff-line diff-meta"; }
    if (line.charAt(0) === "+") { return "diff-line diff-add-line"; }
    if (line.charAt(0) === "-") { return "diff-line diff-del-line"; }
    if (line.indexOf("@@") === 0) { return "diff-line diff-hunk"; }
    if (line.indexOf("diff --git") === 0 || line.indexOf("index ") === 0 ||
        line.indexOf("new file mode") === 0 || line.indexOf("deleted file mode") === 0 ||
        line.indexOf("rename ") === 0 || line.indexOf("similarity index") === 0) {
      return "diff-line diff-meta";
    }
    return "diff-line";
  }

  function renderPatchDiff(container, diffReport, scopeCheck) {
    if (!container) { return; }
    var html = scopeBadgeHtml(scopeCheck);
    var report = diffReport || {};
    if (!report.available) {
      html += '<p class="muted">暂无可用 Patch Diff（仓库或基线不可用）。</p>';
      container.innerHTML = html;
      return;
    }
    var baseRef = report.base_ref || "HEAD";
    var targetRef = report.target_ref || "工作树";
    var totalFiles = Number(report.total_files) || 0;
    var totalAdded = Number(report.total_added) || 0;
    var totalDeleted = Number(report.total_deleted) || 0;
    html += '<div class="diff-summary">' +
      '<span class="diff-refs"><code>' + escapeHtml(baseRef) + '</code> → <code>' + escapeHtml(targetRef) + '</code></span>' +
      '<span>' + escapeHtml(totalFiles) + ' 个文件</span>' +
      '<span class="diff-add">+' + escapeHtml(totalAdded) + '</span>' +
      '<span class="diff-del">-' + escapeHtml(totalDeleted) + '</span>' +
      (report.truncated ? '<span class="diff-trunc">补丁已截断</span>' : '') +
      '</div>';
    var files = Array.isArray(report.files) ? report.files : [];
    if (!files.length) {
      html += '<p class="muted">本次无文件变更。</p>';
    }
    files.forEach(function (file) {
      var patch = String(file.patch == null ? "" : file.patch);
      var lines = patch ? patch.split("\n") : [];
      var lineHtml = "";
      lines.forEach(function (line) {
        lineHtml += '<span class="' + lineClass(line) + '">' + escapeHtml(line || " ") + '</span>';
      });
      var openAttr = files.length <= 4 ? " open" : "";
      html += '<details class="diff-file"' + openAttr + '>' +
        '<summary>' +
        '<span class="diff-path">' + escapeHtml(file.path || "（未命名文件）") + '</span>' +
        '<span class="diff-status diff-status-' + escapeHtml(String(file.status || "unknown").toLowerCase()) + '">' + escapeHtml(file.status || "?") + '</span>' +
        '<span class="diff-count diff-add">+' + escapeHtml(Number(file.additions) || 0) + '</span>' +
        '<span class="diff-count diff-del">-' + escapeHtml(Number(file.deletions) || 0) + '</span>' +
        (file.truncated ? '<span class="diff-trunc">已截断</span>' : '') +
        '</summary>' +
        '<pre class="diff-lines">' + (lineHtml || '<span class="diff-line muted">（无具体行级补丁）</span>') + '</pre>' +
        '</details>';
    });
    container.innerHTML = html;
  }

  root.renderPatchDiff = renderPatchDiff;
})();
