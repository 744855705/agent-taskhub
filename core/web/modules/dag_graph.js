(function () {
  "use strict";

  var root = (window.TaskHubModules = window.TaskHubModules || {});
  var STATUS_LABELS = {
    staged: "已登记", blocked: "阻塞", ready: "就绪", planning: "规划中",
    pending_approval: "待审批", plan_rejected: "计划被驳回", approved: "已授权",
    in_progress: "执行中", pending_verify: "待验收", rework: "返工中",
    merging: "合并中", done: "已完成", escalated: "需人工处理", cancelled: "已终止"
  };
  var STATUS_COLORS = {
    staged: "#6b7f95", blocked: "#8a6f3a", ready: "#4f8cff", planning: "#4f8cff",
    pending_approval: "#f0b429", plan_rejected: "#f0b429", approved: "#4f8cff",
    in_progress: "#38bdf8", pending_verify: "#f0b429", rework: "#f0b429",
    merging: "#38bdf8", done: "#2f9e6f", escalated: "#e5534b", cancelled: "#6b7f95"
  };

  function escapeHtml(value) {
    return String(value == null ? "" : value)
      .split("&").join("&amp;")
      .split("<").join("&lt;")
      .split(">").join("&gt;")
      .split(String.fromCharCode(34)).join("&quot;")
      .split(String.fromCharCode(39)).join("&#39;");
  }

  function truncate(text, max) {
    var value = String(text == null ? "" : text);
    if (value.length <= max) { return value; }
    return value.slice(0, max) + "…";
  }

  function statusLabel(status) {
    return STATUS_LABELS[status] || status || "未知";
  }

  function renderGroupDagSvg(container, group, tasks, onSelectTask) {
    if (!container) { return; }
    var list = Array.isArray(tasks) ? tasks.slice() : [];
    if (!list.length) {
      container.innerHTML = '<p class="muted">暂无子任务可绘制依赖拓扑。</p>';
      return;
    }
    var byId = {};
    list.forEach(function (task) {
      if (task && task.task_id) { byId[String(task.task_id)] = task; }
    });
    var ids = Object.keys(byId).sort();
    var deps = {};
    var children = {};
    var indegree = {};
    ids.forEach(function (id) {
      deps[id] = [];
      children[id] = [];
      indegree[id] = 0;
    });
    ids.forEach(function (id) {
      var raw = Array.isArray(byId[id].depends_on) ? byId[id].depends_on : [];
      raw.forEach(function (depRaw) {
        var dep = String(depRaw == null ? "" : depRaw);
        if (!dep || dep === id || !byId[dep]) { return; }
        if (deps[id].indexOf(dep) >= 0) { return; }
        deps[id].push(dep);
        children[dep].push(id);
        indegree[id] += 1;
      });
    });

    // Kahn 分层：缺失依赖忽略、环上节点最后兜底分配到末层，保证不崩溃。
    var level = {};
    var queue = [];
    ids.forEach(function (id) {
      if (indegree[id] === 0) {
        level[id] = 0;
        queue.push(id);
      }
    });
    var queueIndex = 0;
    while (queueIndex < queue.length) {
      var current = queue[queueIndex];
      queueIndex += 1;
      children[current].forEach(function (child) {
        var candidate = (level[current] || 0) + 1;
        if (level[child] === undefined || level[child] < candidate) {
          level[child] = candidate;
        }
        indegree[child] -= 1;
        if (indegree[child] === 0) { queue.push(child); }
      });
    }
    var maxLevel = 0;
    ids.forEach(function (id) {
      if (level[id] !== undefined && level[id] > maxLevel) { maxLevel = level[id]; }
    });
    ids.forEach(function (id) {
      if (level[id] === undefined) { level[id] = maxLevel + 1; }
    });

    var columns = {};
    ids.forEach(function (id) {
      var lv = level[id];
      if (!columns[lv]) { columns[lv] = []; }
      columns[lv].push(id);
    });
    var levels = Object.keys(columns).map(Number).sort(function (a, b) { return a - b; });
    var maxRows = 0;
    levels.forEach(function (lv) {
      if (columns[lv].length > maxRows) { maxRows = columns[lv].length; }
    });
    var NODE_W = 212;
    var NODE_H = 60;
    var GAP_X = 72;
    var GAP_Y = 24;
    var PAD_X = 26;
    var PAD_Y = 24;
    var width = PAD_X * 2 + levels.length * NODE_W + Math.max(0, levels.length - 1) * GAP_X;
    var height = PAD_Y * 2 + maxRows * NODE_H + Math.max(0, maxRows - 1) * GAP_Y;
    var position = {};
    levels.forEach(function (lv, columnIndex) {
      columns[lv].forEach(function (id, rowIndex) {
        position[id] = {
          x: PAD_X + columnIndex * (NODE_W + GAP_X),
          y: PAD_Y + rowIndex * (NODE_H + GAP_Y)
        };
      });
    });

    var markerId = "dag-arrowhead";
    var parts = [];
    parts.push('<div class="dag-legend">' +
      '<span><i class="dag-dot" style="background:#4f8cff"></i>就绪/执行</span>' +
      '<span><i class="dag-dot" style="background:#f0b429"></i>待审批/待验收/返工</span>' +
      '<span><i class="dag-dot" style="background:#2f9e6f"></i>已完成</span>' +
      '<span><i class="dag-dot" style="background:#e5534b"></i>需人工处理</span>' +
      '<span><i class="dag-dot" style="background:#6b7f95"></i>已登记/阻塞/已终止</span>' +
      '<span class="muted">悬停节点高亮上下游依赖链，点击节点进入子任务详情</span>' +
      '</div>');
    parts.push('<svg class="dag-svg" role="img" aria-label="任务组依赖拓扑图" viewBox="0 0 ' + width + ' ' + height + '" width="100%" preserveAspectRatio="xMidYMid meet">');
    parts.push('<defs><marker id="' + markerId + '" viewBox="0 0 10 10" refX="9" refY="5" markerWidth="7" markerHeight="7" orient="auto-start-reverse"><path d="M0,0 L10,5 L0,10 z" fill="#8aa0b6"></path></marker></defs>');
    ids.forEach(function (id) {
      deps[id].forEach(function (dep) {
        var from = position[dep];
        var to = position[id];
        if (!from || !to) { return; }
        var x1 = from.x + NODE_W;
        var y1 = from.y + NODE_H / 2;
        var x2 = to.x;
        var y2 = to.y + NODE_H / 2;
        var bend = Math.max(42, Math.abs(x2 - x1) / 2);
        var path = "M" + x1 + "," + y1 + " C" + (x1 + bend) + "," + y1 + " " + (x2 - bend) + "," + y2 + " " + x2 + "," + y2;
        parts.push('<path class="dag-svg-edge" data-from="' + escapeHtml(dep) + '" data-to="' + escapeHtml(id) + '" d="' + path + '" fill="none" stroke="#8aa0b6" stroke-width="1.6" marker-end="url(#' + markerId + ')"></path>');
      });
    });
    ids.forEach(function (id) {
      var task = byId[id];
      var point = position[id];
      var status = String(task.status || "");
      var color = STATUS_COLORS[status] || "#6b7f95";
      var held = !!task.manual_hold;
      var escalated = status === "escalated";
      var titleText = truncate(task.title || id, 24);
      var aria = id + " " + (task.title || "") + " " + statusLabel(status);
      parts.push('<g class="dag-node dag-status-' + escapeHtml(status) + '" data-task-id="' + escapeHtml(id) + '" tabindex="0" role="button" aria-label="' + escapeHtml(aria) + '" transform="translate(' + point.x + ',' + point.y + ')">');
      parts.push('<rect class="dag-node-box" rx="10" ry="10" width="' + NODE_W + '" height="' + NODE_H + '" fill="#141b24" stroke="' + color + '" stroke-width="1.8"></rect>');
      parts.push('<rect x="0" y="0" width="6" height="' + NODE_H + '" rx="3" fill="' + color + '"></rect>');
      parts.push('<text class="dag-node-id" x="16" y="21" fill="#e6edf3" font-size="12" font-family="ui-monospace,SFMono-Regular,Menlo,monospace">' + escapeHtml(truncate(id, 26)) + '</text>');
      parts.push('<text class="dag-node-title" x="16" y="42" fill="#9fb0c3" font-size="11">' + escapeHtml(titleText) + '</text>');
      parts.push('<text class="dag-node-status" x="' + (NODE_W - 10) + '" y="18" text-anchor="end" fill="' + color + '" font-size="10">' + escapeHtml(statusLabel(status)) + '</text>');
      var badge = "";
      if (held) { badge += "✋"; }
      if (escalated) { badge += "⚠"; }
      if (badge) {
        parts.push('<text x="' + (NODE_W - 10) + '" y="49" text-anchor="end" fill="#f0b429" font-size="13">' + escapeHtml(badge) + '</text>');
      }
      parts.push('</g>');
    });
    parts.push('</svg>');
    container.innerHTML = parts.join("");

    var svg = container.querySelector("svg.dag-svg");
    if (!svg) { return; }
    function relatedSet(kind, startId) {
      var seen = {};
      var stack = [startId];
      while (stack.length) {
        var current = stack.pop();
        var next = kind === "up" ? deps[current] : children[current];
        (next || []).forEach(function (neighbor) {
          if (!neighbor || neighbor === startId || seen[neighbor]) { return; }
          seen[neighbor] = true;
          stack.push(neighbor);
        });
      }
      return seen;
    }
    function clearHighlight() {
      var dimmed = svg.querySelectorAll(".dag-dim, .dag-active");
      Array.prototype.forEach.call(dimmed, function (node) {
        node.classList.remove("dag-dim", "dag-active");
      });
    }
    function highlight(startId) {
      clearHighlight();
      var up = relatedSet("up", startId);
      var down = relatedSet("down", startId);
      var related = {};
      related[startId] = true;
      Object.keys(up).forEach(function (id) { related[id] = true; });
      Object.keys(down).forEach(function (id) { related[id] = true; });
      var nodes = svg.querySelectorAll("g.dag-node");
      Array.prototype.forEach.call(nodes, function (node) {
        var id = node.getAttribute("data-task-id");
        if (related[id]) {
          node.classList.add("dag-active");
        } else {
          node.classList.add("dag-dim");
        }
      });
      var edges = svg.querySelectorAll("path.dag-svg-edge");
      Array.prototype.forEach.call(edges, function (edge) {
        var from = edge.getAttribute("data-from");
        var to = edge.getAttribute("data-to");
        if (related[from] && related[to]) {
          edge.classList.add("dag-active");
        } else {
          edge.classList.add("dag-dim");
        }
      });
    }
    var nodeEls = svg.querySelectorAll("g.dag-node");
    Array.prototype.forEach.call(nodeEls, function (node) {
      var id = node.getAttribute("data-task-id");
      node.addEventListener("mouseenter", function () { highlight(id); });
      node.addEventListener("mouseleave", clearHighlight);
      node.addEventListener("focus", function () { highlight(id); });
      node.addEventListener("blur", clearHighlight);
      node.addEventListener("click", function () {
        if (typeof onSelectTask === "function") { onSelectTask(id); }
      });
      node.addEventListener("keydown", function (event) {
        if (event.key !== "Enter" && event.key !== " ") { return; }
        event.preventDefault();
        if (typeof onSelectTask === "function") { onSelectTask(id); }
      });
    });
  }

  root.renderGroupDagSvg = renderGroupDagSvg;
})();
