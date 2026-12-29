(function () {
  "use strict";

  // 集群鉴权与节点管理面板：Admin Key 登录弹层、接入节点筛选、
  // 一键授权 / 一次性 Pairing Code / 轮换 / 吊销，全部复用宿主提供的 api() 与 CSRF 会话。
  var root = (window.TaskHubModules = window.TaskHubModules || {});
  var env = null;
  var auth = { initialized: true, authenticated: false, adminId: "admin", csrfToken: "" };
  var nodes = [];
  var filters = { status: "", role: "", online: "", q: "" };
  var requestSeq = 0;
  var searchTimer = null;
  var busyNodeId = "";
  var lastSecret = null;
  var bound = false;

  function byId(id) {
    return document.getElementById(id);
  }

  function esc(value) {
    if (env && typeof env.escapeHtml === "function") { return env.escapeHtml(value); }
    return String(value == null ? "" : value)
      .split("&").join("&amp;")
      .split("<").join("&lt;")
      .split(">").join("&gt;");
  }

  function api(path, options) {
    if (!env || typeof env.api !== "function") {
      return Promise.reject(new Error("API 未初始化"));
    }
    return env.api(path, options);
  }

  function toast(message, kind) {
    if (env && typeof env.showToast === "function") {
      env.showToast(message, kind || "ok");
    }
  }

  function timeText(value) {
    if (env && typeof env.formatTime === "function") { return env.formatTime(value); }
    return String(value == null ? "" : value) || "—";
  }

  function copyText(text) {
    if (env && typeof env.copyText === "function") {
      return env.copyText(text);
    }
    if (navigator.clipboard && navigator.clipboard.writeText) {
      return navigator.clipboard.writeText(text).then(function () { return true; }, function () { return false; });
    }
    return Promise.resolve(false);
  }

  function setAuth(payload) {
    auth.initialized = payload && typeof payload.initialized === "boolean" ? payload.initialized : true;
    auth.authenticated = !!(payload && payload.authenticated !== false && (payload.session_id || payload.csrf_token || payload.authenticated === true));
    auth.adminId = String((payload && payload.admin_id) || "admin");
    auth.csrfToken = String((payload && payload.csrf_token) || "");
    renderAuthState();
  }

  function clearAuth() {
    auth.authenticated = false;
    auth.csrfToken = "";
    renderAuthState();
  }

  function notifyHostAuth() {
    if (env && typeof env.onAuthChanged === "function") {
      env.onAuthChanged({
        initialized: auth.initialized,
        authenticated: auth.authenticated,
        adminId: auth.adminId,
        csrfToken: auth.csrfToken
      });
    }
  }

  function renderAuthState() {
    var pill = byId("admin-auth-pill");
    if (pill) {
      pill.textContent = auth.authenticated ? "admin 已登录" : "未登录";
      pill.classList.toggle("status-live", auth.authenticated);
      pill.classList.toggle("status-wait", !auth.authenticated);
    }
    var loginBtn = byId("admin-login-btn");
    if (loginBtn) { loginBtn.classList.toggle("hidden", auth.authenticated); }
    var logoutBtn = byId("admin-logout-btn");
    if (logoutBtn) { logoutBtn.classList.toggle("hidden", !auth.authenticated); }
    var nodesLoginBtn = byId("nodes-login-btn");
    if (nodesLoginBtn) { nodesLoginBtn.classList.toggle("hidden", auth.authenticated); }
    var nodesAuthState = byId("nodes-auth-state");
    if (nodesAuthState) {
      nodesAuthState.textContent = auth.authenticated
        ? ("当前管理员：" + (auth.adminId || "admin"))
        : "管理员未登录（节点操作不可用）";
    }
  }

  function openLogin(message) {
    var modal = byId("admin-login-modal");
    if (!modal) { return; }
    var isSetup = !auth.initialized;
    var titleEl = byId("admin-login-title");
    if (titleEl) {
      titleEl.textContent = isSetup ? "首次初始化管理员密码" : "TaskHub 管理员登录";
    }
    var descEl = byId("admin-login-desc");
    if (descEl) {
      descEl.innerHTML = isSetup
        ? "首次使用 TaskHub，请为唯一管理员账号 <code>admin</code> 设置登录密码（至少 6 位）；设置完成后自动登录，即可为接入的执行器与架构师授权。"
        : "请使用唯一管理员账号 <code>admin</code> 登录控制台，登录后即可管理任务组并为接入的执行器与架构师节点授权。";
    }
    var confirmRow = byId("admin-confirm-row");
    if (confirmRow) { confirmRow.classList.toggle("hidden", !isSetup); }
    var submitBtn = byId("admin-login-submit");
    if (submitBtn) { submitBtn.textContent = isSetup ? "设置密码并登录" : "登录"; }
    var cancelBtn = byId("admin-login-cancel");
    if (cancelBtn) { cancelBtn.classList.toggle("hidden", !auth.authenticated); }

    modal.classList.remove("hidden");
    var errorBox = byId("admin-login-error");
    if (errorBox) {
      if (message) {
        errorBox.textContent = message;
        errorBox.classList.remove("hidden");
      } else {
        errorBox.classList.add("hidden");
        errorBox.textContent = "";
      }
    }
    var input = byId("admin-key-input");
    var confirmInput = byId("admin-confirm-input");
    if (confirmInput) { confirmInput.value = ""; }
    if (input) {
      input.value = "";
      input.placeholder = isSetup ? "设置管理员密码（至少 6 位）" : "输入管理员密码";
      input.focus();
    }
  }

  function closeLogin() {
    if (!auth.authenticated) { return; }
    var modal = byId("admin-login-modal");
    if (modal) { modal.classList.add("hidden"); }
    var input = byId("admin-key-input");
    if (input) { input.value = ""; }
    var confirmInput = byId("admin-confirm-input");
    if (confirmInput) { confirmInput.value = ""; }
    var errorBox = byId("admin-login-error");
    if (errorBox) {
      errorBox.classList.add("hidden");
      errorBox.textContent = "";
    }
  }

  async function submitLogin(event) {
    if (event) { event.preventDefault(); }
    var input = byId("admin-key-input");
    var confirmInput = byId("admin-confirm-input");
    var errorBox = byId("admin-login-error");
    var submitBtn = byId("admin-login-submit");
    var secret = input ? String(input.value || "").trim() : "";
    var isSetup = !auth.initialized;
    if (!secret) {
      if (errorBox) {
        errorBox.textContent = isSetup ? "请设置管理员密码（至少 6 位）" : "请输入管理员密码";
        errorBox.classList.remove("hidden");
      }
      return;
    }
    if (isSetup) {
      if (secret.length < 6) {
        if (errorBox) {
          errorBox.textContent = "密码长度至少需要 6 位";
          errorBox.classList.remove("hidden");
        }
        return;
      }
      var confirmSecret = confirmInput ? String(confirmInput.value || "").trim() : "";
      if (confirmSecret !== secret) {
        if (errorBox) {
          errorBox.textContent = "两次输入的密码不一致";
          errorBox.classList.remove("hidden");
        }
        return;
      }
    }
    if (submitBtn) { submitBtn.disabled = true; }
    try {
      var endpoint = isSetup ? "/api/v1/auth/setup" : "/api/v1/auth/login";
      var body = isSetup
        ? { username: "admin", password: secret, confirm_password: secret }
        : { username: "admin", password: secret };
      var payload = await api(endpoint, { method: "POST", body: body });
      payload.initialized = true;
      payload.authenticated = true;
      setAuth(payload);
      closeLogin();
      toast(isSetup ? "管理员密码已初始化并登录成功" : "管理员登录成功", "ok");
      notifyHostAuth();
      await loadNodes();
    } catch (err) {
      if (errorBox) {
        errorBox.textContent = (isSetup ? "初始化失败：" : "登录失败：") + (err && err.message ? err.message : "未知错误");
        errorBox.classList.remove("hidden");
      }
      if (input) { input.value = ""; }
      if (confirmInput) { confirmInput.value = ""; }
    } finally {
      if (submitBtn) { submitBtn.disabled = false; }
    }
  }

  async function logout() {
    if (!auth.authenticated) { return; }
    try {
      await api("/api/v1/auth/logout", {
        method: "POST",
        headers: { "X-CSRF-Token": auth.csrfToken },
        body: {}
      });
    } catch (err) {
      if (!err || err.status !== 401) {
        toast("登出失败：" + (err && err.message ? err.message : "未知错误"), "error");
        return;
      }
    }
    clearAuth();
    nodes = [];
    lastSecret = null;
    renderSecret();
    renderNodes();
    notifyHostAuth();
    openLogin("");
    toast("已退出登录", "ok");
  }

  function syncAuthStatus(status) {
    auth.initialized = !!(status && status.initialized);
    if (status && status.authenticated) {
      setAuth(status);
      closeLogin();
      void loadNodes();
    } else {
      clearAuth();
      openLogin("");
    }
  }

  async function refreshAuth() {
    try {
      var me = await api("/api/v1/auth/me");
      if (me && me.authenticated) {
        setAuth(me);
      } else {
        clearAuth();
      }
    } catch (err) {
      clearAuth();
      if (err && err.status !== 401) {
        toast("管理员会话检查失败：" + (err && err.message ? err.message : "未知错误"), "error");
      }
    }
  }

  function readFilters() {
    var status = byId("nodes-filter-status");
    var role = byId("nodes-filter-role");
    var online = byId("nodes-filter-online");
    var q = byId("nodes-filter-q");
    filters.status = status ? String(status.value || "") : "";
    filters.role = role ? String(role.value || "") : "";
    filters.online = online ? String(online.value || "") : "";
    filters.q = q ? String(q.value || "").trim() : "";
  }

  function nodesQuery() {
    var params = [];
    if (filters.status) { params.push("status=" + encodeURIComponent(filters.status)); }
    if (filters.role) { params.push("role=" + encodeURIComponent(filters.role)); }
    if (filters.online) { params.push("online=" + encodeURIComponent(filters.online)); }
    if (filters.q) { params.push("q=" + encodeURIComponent(filters.q)); }
    return params.length ? "?" + params.join("&") : "";
  }

  async function loadNodes() {
    if (!auth.authenticated) {
      nodes = [];
      renderNodes();
      return;
    }
    readFilters();
    var seq = ++requestSeq;
    var box = byId("nodes-list");
    if (box && !nodes.length) { box.innerHTML = '<p class="muted">加载接入节点列表…</p>'; }
    try {
      var payload = await api("/api/v1/auth/nodes" + nodesQuery());
      if (seq !== requestSeq) { return; }
      nodes = Array.isArray(payload && payload.nodes) ? payload.nodes : [];
      renderNodes();
    } catch (err) {
      if (seq !== requestSeq) { return; }
      if (err && err.status === 401) {
        clearAuth();
        renderNodes();
        openLogin("管理员会话已失效，请重新登录");
        return;
      }
      if (box) {
        box.innerHTML = '<div class="notice error">节点列表加载失败：' + esc(err && err.message ? err.message : "未知错误") + '</div>';
      }
    }
  }

  function nodeStatusLabel(status) {
    if (status === "authorized") { return "已鉴权"; }
    if (status === "pending") { return "未鉴权"; }
    if (status === "revoked") { return "已吊销"; }
    return status || "未知";
  }

  function nodeActionsHtml(node) {
    var id = esc(node.node_id || "");
    var disabled = busyNodeId === node.node_id ? " disabled" : "";
    var status = String(node.status || "");
    var buttons = [];
    if (status !== "authorized") {
      buttons.push('<button class="btn btn-ok btn-sm" type="button" data-node-action="approve" data-node-id="' + id + '"' + disabled + '>一键授权</button>');
    }
    if (status !== "revoked") {
      buttons.push('<button class="btn btn-sm" type="button" data-node-action="pairing-code" data-node-id="' + id + '"' + disabled + '>生成 Pairing Code</button>');
    }
    if (status === "authorized") {
      buttons.push('<button class="btn btn-warning btn-sm" type="button" data-node-action="rotate" data-node-id="' + id + '"' + disabled + '>轮换令牌</button>');
      buttons.push('<button class="btn btn-danger btn-sm" type="button" data-node-action="revoke" data-node-id="' + id + '"' + disabled + '>吊销</button>');
    }
    return buttons.join("");
  }

  function renderNodes() {
    var box = byId("nodes-list");
    if (!box) { return; }
    if (!auth.authenticated) {
      box.innerHTML = '<p class="muted">使用 Admin Key 登录后可查看接入节点，并按状态 / 角色 / 在线情况筛选、授权与管理。</p>';
      return;
    }
    if (!nodes.length) {
      box.innerHTML = '<p class="muted">没有匹配的接入节点。节点执行 <code>taskhub-agent</code> 注册后会出现在这里。</p>';
      return;
    }
    var rows = nodes.map(function (node) {
      var status = String(node.status || "");
      var online = !!node.online;
      var caps = "";
      try {
        var parsed = JSON.parse(String(node.capabilities_json || "[]"));
        if (Array.isArray(parsed) && parsed.length) { caps = parsed.join("、"); }
      } catch (err) {
        caps = "";
      }
      return '<tr class="node-row">' +
        '<td><div class="node-id-cell"><code>' + esc(node.node_id || "—") + '</code>' +
          (node.agent_id ? '<small class="muted">' + esc(node.agent_id) + '</small>' : "") +
          (caps ? '<small class="muted">能力：' + esc(caps) + '</small>' : "") +
        '</div></td>' +
        '<td><span class="node-role-badge node-role-' + esc(String(node.role || "").toLowerCase()) + '">' + esc(node.role || "—") + '</span>' +
          '<small class="muted">' + esc(node.host_app || "—") + '</small></td>' +
        '<td><div class="node-host-cell"><code>' + esc(node.hostname || "—") + '</code>' +
          (node.agent_cli_version ? '<small class="muted">CLI ' + esc(node.agent_cli_version) + '</small>' : "") +
          (node.git_version ? '<small class="muted">Git ' + esc(node.git_version) + '</small>' : "") +
        '</div></td>' +
        '<td><span class="status-badge node-status node-status-' + esc(status) + '">' + esc(nodeStatusLabel(status)) + '</span></td>' +
        '<td><span class="node-online-dot ' + (online ? "is-online" : "is-offline") + '"></span>' + (online ? "在线" : "离线") + '</td>' +
        '<td><span class="muted">' + esc(timeText(node.last_seen_at)) + '</span></td>' +
        '<td><div class="node-action-cell">' + nodeActionsHtml(node) + '</div></td>' +
      '</tr>';
    }).join("");
    box.innerHTML = '<div class="table-wrap"><table class="nodes-table">' +
      '<thead><tr><th>节点</th><th>角色 / 宿主</th><th>主机</th><th>状态</th><th>在线</th><th>最近心跳</th><th>操作</th></tr></thead>' +
      '<tbody>' + rows + '</tbody></table></div>' +
      '<p class="muted nodes-count">共 ' + nodes.length + ' 个节点</p>';
  }

  function renderSecret() {
    var area = byId("nodes-secret-area");
    if (!area) { return; }
    if (!lastSecret || !lastSecret.value) {
      area.classList.add("hidden");
      area.innerHTML = "";
      return;
    }
    area.classList.remove("hidden");
    area.innerHTML = '<div class="auth-secret-head"><strong>' + esc(lastSecret.title) + '</strong>' +
      '<span class="auth-secret-warn">仅显示一次</span></div>' +
      '<p class="muted">' + esc(lastSecret.hint || "") + '</p>' +
      '<div class="auth-secret-row"><code class="auth-secret-value">' + esc(lastSecret.value) + '</code>' +
      '<button class="btn btn-sm" type="button" data-nodes-secret-copy>复制</button>' +
      '<button class="btn btn-ghost btn-sm" type="button" data-nodes-secret-dismiss>关闭</button></div>';
  }

  async function adminRequest(path, options) {
    if (!auth.authenticated) {
      openLogin("该操作需要管理员登录");
      var needErr = new Error("需要管理员登录后执行该操作");
      needErr.code = "login_required";
      throw needErr;
    }
    var opts = Object.assign({}, options || {});
    var headers = Object.assign({}, opts.headers || {});
    if (auth.csrfToken) { headers["X-CSRF-Token"] = auth.csrfToken; }
    opts.headers = headers;
    try {
      return await api(path, opts);
    } catch (err) {
      if (err && err.status === 401) {
        clearAuth();
        openLogin("管理员会话已失效，请重新登录");
        var authErr = new Error("管理员会话已失效，请重新登录");
        authErr.status = 401;
        throw authErr;
      }
      throw err;
    }
  }

  async function handleNodeAction(action, nodeId) {
    if (!nodeId || busyNodeId) { return; }
    var node = nodes.find(function (item) { return item.node_id === nodeId; });
    if (!node) { return; }
    var base = "/api/v1/auth/nodes/" + encodeURIComponent(nodeId);
    if (action === "revoke" && !window.confirm("确认吊销节点 " + nodeId + " 及其全部令牌？吊销后该节点需重新授权。")) {
      return;
    }
    if (action === "rotate" && !window.confirm("确认轮换节点 " + nodeId + " 的令牌？旧令牌会立即失效。")) {
      return;
    }
    busyNodeId = nodeId;
    renderNodes();
    try {
      if (action === "approve") {
        var approved = await adminRequest(base + "/approve", { method: "POST", body: {} });
        if (approved && approved.node_token) {
          lastSecret = {
            title: "节点 " + nodeId + " 已授权（Node Token）",
            value: String(approved.node_token),
            hint: approved.pushed
              ? "令牌已通过长连接推送给节点；请妥善保管，仅显示这一次。"
              : "节点当前不在线，令牌未推送；请改用一次性 Pairing Code，或等节点重新上线。"
          };
          renderSecret();
        }
        toast("节点 " + nodeId + " 已授权", "ok");
      } else if (action === "pairing-code") {
        var paired = await adminRequest(base + "/pairing-code", { method: "POST", body: { role: node.role || "" } });
        if (paired && paired.pairing_code) {
          lastSecret = {
            title: "节点 " + nodeId + " 一次性 Pairing Code",
            value: String(paired.pairing_code),
            hint: "过期时间：" + timeText(paired.expires_at) + "；请在 taskhub-agent 中兑换，仅显示一次。"
          };
          renderSecret();
        }
        toast("已生成一次性 Pairing Code", "ok");
      } else if (action === "rotate") {
        var rotated = await adminRequest(base + "/rotate", { method: "POST", body: {} });
        if (rotated && rotated.node_token) {
          lastSecret = {
            title: "节点 " + nodeId + " 令牌已轮换",
            value: String(rotated.node_token),
            hint: "旧令牌已立即失效；新令牌仅显示一次，请妥善保管。"
          };
          renderSecret();
        }
        toast("节点令牌已轮换", "ok");
      } else if (action === "revoke") {
        await adminRequest(base + "/revoke", { method: "POST", body: {} });
        lastSecret = null;
        renderSecret();
        toast("节点 " + nodeId + " 已吊销", "ok");
      } else {
        toast("未知节点操作", "error");
      }
      await loadNodes();
    } catch (err) {
      toast("节点操作失败：" + (err && err.message ? err.message : "未知错误"), "error");
    } finally {
      busyNodeId = "";
      renderNodes();
    }
  }

  function bind() {
    if (bound) { return; }
    bound = true;
    var loginBtn = byId("admin-login-btn");
    if (loginBtn) { loginBtn.addEventListener("click", function () { openLogin(""); }); }
    var nodesLoginBtn = byId("nodes-login-btn");
    if (nodesLoginBtn) { nodesLoginBtn.addEventListener("click", function () { openLogin(""); }); }
    var logoutBtn = byId("admin-logout-btn");
    if (logoutBtn) { logoutBtn.addEventListener("click", function () { void logout(); }); }
    var form = byId("admin-login-form");
    if (form) { form.addEventListener("submit", function (event) { void submitLogin(event); }); }
    var cancelBtn = byId("admin-login-cancel");
    if (cancelBtn) { cancelBtn.addEventListener("click", closeLogin); }
    var modal = byId("admin-login-modal");
    if (modal) {
      modal.addEventListener("click", function (event) {
        if (event.target === modal) { closeLogin(); }
      });
    }
    window.addEventListener("keydown", function (event) {
      if (event.key === "Escape" && modal && !modal.classList.contains("hidden")) { closeLogin(); }
    });
    var refreshBtn = byId("nodes-refresh-btn");
    if (refreshBtn) { refreshBtn.addEventListener("click", function () { void loadNodes(); }); }
    ["nodes-filter-status", "nodes-filter-role", "nodes-filter-online"].forEach(function (id) {
      var el = byId(id);
      if (el) { el.addEventListener("change", function () { void loadNodes(); }); }
    });
    var qInput = byId("nodes-filter-q");
    if (qInput) {
      qInput.addEventListener("input", function () {
        if (searchTimer) { window.clearTimeout(searchTimer); }
        searchTimer = window.setTimeout(function () {
          searchTimer = null;
          void loadNodes();
        }, 260);
      });
    }
    var list = byId("nodes-list");
    if (list) {
      list.addEventListener("click", function (event) {
        var btn = event.target.closest("button[data-node-action]");
        if (!btn) { return; }
        void handleNodeAction(btn.getAttribute("data-node-action"), btn.getAttribute("data-node-id"));
      });
    }
    var secretArea = byId("nodes-secret-area");
    if (secretArea) {
      secretArea.addEventListener("click", function (event) {
        var copyBtn = event.target.closest("button[data-nodes-secret-copy]");
        if (copyBtn) {
          if (lastSecret && lastSecret.value) {
            void copyText(lastSecret.value).then(function (ok) {
              toast(ok ? "已复制到剪贴板" : "复制失败，请手动选择复制", ok ? "ok" : "error");
            });
          }
          return;
        }
        var dismissBtn = event.target.closest("button[data-nodes-secret-dismiss]");
        if (dismissBtn) {
          lastSecret = null;
          renderSecret();
        }
      });
    }
  }

  function init(options) {
    env = options || {};
    bind();
    renderAuthState();
    renderSecret();
    renderNodes();
    return Promise.resolve();
  }

  function onShow() {
    renderAuthState();
    if (!auth.authenticated) {
      openLogin("");
      return Promise.resolve();
    }
    return loadNodes();
  }

  root.authNodesPanel = {
    init: init,
    onShow: onShow,
    load: loadNodes,
    reload: loadNodes,
    refreshAuth: refreshAuth,
    syncAuthStatus: syncAuthStatus,
    openLogin: openLogin,
    closeLogin: closeLogin,
    adminRequest: adminRequest,
    isAuthenticated: function () { return auth.authenticated; },
    csrfToken: function () { return auth.csrfToken; },
    adminId: function () { return auth.adminId; }
  };
})();
