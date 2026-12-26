/**
 * codex-taskhub-bridge — CodexExecutorAdapter over the shared taskhub-executor-sdk.
 *
 * The shared SDK owns TaskHub registration, targeted launcher SSE, leases,
 * telemetry, heartbeats and disposal. This adapter only maps the Codex
 * app-server JSON-RPC protocol (initialize, thread/start, turn/start, turn/steer,
 * turn/interrupt and turn/item notifications) to the ExecutorAdapter contract.
 *
 * Runtime dependencies: Node >= 20 built-ins only.
 */
import { createBridgeRuntime, resolveTokenPath, validateAdapter } from '../../../packages/taskhub-executor-sdk/src/index.js';
import { createCodexRpcClient } from './rpc-client.js';
import {
  CodexHelperExecutor,
  createCodexHelperExecutor,
  createCodexHelperSessionArchiver,
} from './helper-executor.js';

export { resolveTokenPath };
export { CodexHelperExecutor, createCodexHelperExecutor, createCodexHelperSessionArchiver };

const DEFAULT_EXECUTOR_ID = 'codex';
const DEFAULT_DISPLAY_NAME = 'Codex Client';
const DEFAULT_APPROVAL_POLICY = 'never';
const DEFAULT_SANDBOX = 'danger-full-access';
const DEFAULT_REQUEST_TIMEOUT_MS = 30_000;
const DEFAULT_INTERRUPT_SETTLE_MS = 500;
const DEFAULT_QUEUE_WAIT_TIMEOUT_MS = 120_000;
const MAX_EXCERPT_CHARS = 10_000;

const DEFAULT_CLIENT_INFO = {
  name: 'codex-taskhub-bridge',
  title: 'Codex TaskHub Bridge',
  version: '0.1.0',
};

/**
 * Create the Codex implementation of the shared ExecutorAdapter contract.
 *
 * @param {object} [options]
 * @param {string} [options.executorId] registered executor id, default codex
 * @param {string} [options.displayName] display name, default Codex Client
 * @param {string} [options.approvalPolicy] thread/start approvalPolicy, default never
 * @param {string|null} [options.sandbox] thread/start sandbox mode, default danger-full-access
 * @param {string} [options.codexBin] codex executable, default codex (app-server over stdio)
 * @param {string} [options.command] explicit command; disables default app-server args
 * @param {string[]} [options.args] explicit arguments for command
 * @param {{stdin:any, stdout:any, kill?:()=>void}} [options.transport] injected mock transport
 * @param {object} [options.rpcClient] injected RPC client
 * @param {Record<string,string|undefined>} [options.env] child environment
 * @param {number} [options.requestTimeoutMs] per-request JSON-RPC timeout
 * @param {number} [options.interruptSettleMs] max wait for turn/completed after interrupt
 * @param {number} [options.queueWaitTimeoutMs] max wait for an active turn in queue mode
 * @param {object} [options.logger] logger
 */
export function createCodexAdapter(options = {}) {
  const adapter = new CodexExecutorAdapter(options);
  return validateAdapter(adapter);
}

/**
 * Start the Codex adapter together with the shared TaskHub bridge runtime.
 * Returns the runtime surface plus { adapter, stop, dispose }; dispose closes both
 * the TaskHub SSE connection and the Codex JSON-RPC child process.
 */
export function startCodexBridge(options = {}) {
  const raw = options && typeof options === 'object' && !Array.isArray(options) ? options : {};
  const logger = createLogger(raw.logger);
  const adapter = raw.adapter && typeof raw.adapter.subscribeEvents === 'function'
    ? raw.adapter
    : createCodexAdapter({ ...raw, logger });
  const helperExecutor = resolveHelperExecutor(raw, adapter, logger);
  const runtime = createBridgeRuntime(adapter, {
    serverUrl: raw.serverUrl,
    tokenPath: raw.tokenPath,
    reconnectBaseMs: raw.reconnectBaseMs,
    reconnectMaxMs: raw.reconnectMaxMs,
    heartbeatMs: raw.heartbeatMs,
    questionPollMs: raw.questionPollMs,
    questionTimeoutMs: raw.questionTimeoutMs,
    logger,
    instanceId: raw.instanceId,
    env: raw.env,
    helperExecutor,
  });
  const stop = runtime.start();
  let disposePromise = null;
  const dispose = () => {
    if (!disposePromise) {
      disposePromise = (async () => {
        try {
          await runtime.dispose();
        } finally {
          if (typeof adapter.dispose === 'function') await adapter.dispose();
        }
      })();
    }
    return disposePromise;
  };
  return {
    adapter,
    runtime,
    helperExecutor,
    stop,
    dispose,
    handleQuestion: runtime.handleQuestion,
    request: runtime.request,
    isManagedSession: runtime.isManagedSession,
    getManagedTaskId: runtime.getManagedTaskId,
  };
}

class CodexExecutorAdapter {
  constructor(options) {
    const config = normalizeAdapterOptions(options);
    this.id = config.executorId;
    this.displayName = config.displayName;
    this.kind = 'codex';
    this.capabilities = { autoSession: true, steer: true, interrupt: true, questionModal: false };
    this._config = config;
    this._log = config.logger;
    this._sessions = new Map();
    this._emitters = new Set();
    this._client = null;
    this._clientPromise = null;
    this._initResult = null;
    this._unsubscribeNotifications = null;
    this._unsubscribeClose = null;
    this._disposePromise = null;
    this._disposed = false;
  }

  onManagedSessionChange(sessionId, taskId) {
    if (!taskId) return;
    const state = this._sessions.get(sessionId);
    if (!state) return;
    // Events emitted during createSession (before session-bound) are ignored by the SDK;
    // replay the latest snapshot once the session becomes managed.
    if (state.activeTurnId) {
      if (state.excerpt) this._emit({ type: 'excerpt', sessionId, text: state.excerpt });
      this._emit({ type: 'status', sessionId, status: 'running' });
    } else {
      this._emit({ type: 'status', sessionId, status: 'idle' });
    }
  }

  async preflight() {
    await this._ensureClient();
    const res = this._initResult && typeof this._initResult === 'object' ? this._initResult : {};
    return {
      ok: true,
      userAgent: readString(res.userAgent) ?? null,
      codexHome: readString(res.codexHome) ?? null,
    };
  }

  async listModels() {
    let client;
    try {
      client = await this._ensureClient();
    } catch (err) {
      this._log.debug(`[codex-taskhub-bridge] listModels skipped (${describeError(err)})`);
      return [];
    }
    let timeoutTimer = null;
    try {
      const result = await Promise.race([
        client.request('model/list', {}),
        new Promise((_, reject) => {
          timeoutTimer = setTimeout(() => reject(new Error('model/list timeout')), Math.min(this._config.requestTimeoutMs, 1500));
          if (typeof timeoutTimer.unref === 'function') timeoutTimer.unref();
        }),
      ]);
      const list = Array.isArray(result?.data) ? result.data : (Array.isArray(result?.models) ? result.models : []);
      const models = [];
      for (const item of list) {
        if (!item || typeof item !== 'object' || item.hidden === true) continue;
        const id = readString(item.model) ?? readString(item.id);
        if (!id) continue;
        const rawEfforts = Array.isArray(item.supportedReasoningEfforts)
          ? item.supportedReasoningEfforts
          : (Array.isArray(item.reasoningEfforts) ? item.reasoningEfforts : []);
        const efforts = rawEfforts
          .map((e) => (typeof e === 'string' ? readString(e) : readString(e?.reasoningEffort ?? e?.id)))
          .filter(Boolean);
        models.push({
          id,
          provider: readString(item.modelProvider ?? item.provider) ?? '',
          display_name: readString(item.displayName) ?? id,
          reasoning_efforts: efforts,
          default_effort: readString(item.defaultReasoningEffort ?? item.defaultEffort) ?? '',
          is_default: Boolean(item.isDefault),
        });
      }
      return models;
    } catch (err) {
      this._log.debug(`[codex-taskhub-bridge] model/list failed (${describeError(err)})`);
      return [];
    } finally {
      if (timeoutTimer) clearTimeout(timeoutTimer);
    }
  }

  getRpcClient() {
    return this._ensureClient();
  }

  async createSession(req) {
    const worktreePath = readString(req?.worktreePath);
    const repoPath = readString(req?.repoPath);
    // Anchor thread cwd to the main workspace repoPath (matching dsh-taskhub-bridge)
    // so Codex Desktop App (`project_roots` exact cwd match) and `codex resume`
    // display TaskHub-spawned sessions under the user's project. Code edits still
    // run inside worktreePath per the TaskHub prompt.
    const cwd = repoPath ?? worktreePath;
    if (!cwd) throw new Error('codex-taskhub-bridge: worktreePath or repoPath is required');
    const prompt = typeof req?.prompt === 'string' ? req.prompt : '';
    const model = readString(req?.model);
    const modelProvider = readString(req?.modelProvider);
    const reasoningEffort = readString(req?.reasoningEffort);
    const client = await this._ensureClient();
    const threadStartParams = {
      cwd,
      approvalPolicy: this._config.approvalPolicy,
    };
    if (this._config.sandbox) threadStartParams.sandbox = this._config.sandbox;
    if (model) threadStartParams.model = model;
    if (modelProvider) threadStartParams.modelProvider = modelProvider;
    const result = await client.request('thread/start', threadStartParams);
    const threadId = extractThreadIdFromResult(result);
    if (!threadId) throw new Error('codex-taskhub-bridge: thread/start returned no thread id');
    const state = createSessionState(threadId);
    state.reasoningEffort = reasoningEffort ?? null;
    this._sessions.set(threadId, state);
    try {
      if (prompt) await this._startTurn(client, state, prompt);
    } catch (err) {
      this._sessions.delete(threadId);
      throw err;
    }
    return { sessionId: threadId };
  }

  async sendMessage(req) {
    const sessionId = readString(req?.sessionId);
    const message = typeof req?.message === 'string' ? req.message : '';
    if (!sessionId || !message) {
      this._log.warn('[codex-taskhub-bridge] sendMessage ignored: sessionId or message missing');
      return false;
    }
    const state = this._sessions.get(sessionId);
    if (!state) {
      this._log.warn(`[codex-taskhub-bridge] sendMessage ignored: unknown session ${sessionId}`);
      return false;
    }
    const mode = req?.mode === 'queue' ? 'queue' : 'steer';
    const client = await this._ensureClient();
    if (!this._sessions.has(sessionId)) return false;

    if (mode === 'queue' && state.activeTurnId) {
      const activeTurnId = state.activeTurnId;
      const waiter = this._registerCompletionWaiter(sessionId, activeTurnId);
      const completed = await waitWithTimeout(waiter.promise, this._config.queueWaitTimeoutMs);
      waiter.cancel();
      if (!completed && state.activeTurnId === activeTurnId) {
        this._log.warn(`[codex-taskhub-bridge] queued message for ${sessionId} timed out waiting for ${activeTurnId}`);
        return false;
      }
    }

    if (mode === 'steer' && state.activeTurnId) {
      const expectedTurnId = state.activeTurnId;
      try {
        const result = await client.request('turn/steer', {
          threadId: state.threadId,
          input: [{ type: 'text', text: message }],
          expectedTurnId,
        });
        const acceptedTurnId = extractTurnIdFromResponse(result);
        if (acceptedTurnId) {
          state.activeTurnId = acceptedTurnId;
          state.lastTurnId = acceptedTurnId;
        }
        return true;
      } catch (err) {
        // Codex rejects turn/steer with an invalid request when the turn has already finished.
        // Clear the stale turn id and fall back to a fresh turn/start so wake messages still land.
        this._log.debug(`[codex-taskhub-bridge] turn/steer for ${sessionId} failed (${describeError(err)}), falling back to turn/start`);
        if (state.activeTurnId === expectedTurnId) state.activeTurnId = null;
      }
    }

    await this._startTurn(client, state, message);
    return true;
  }

  async cancelTurn(req) {
    const sessionId = readString(req?.sessionId);
    const state = sessionId ? this._sessions.get(sessionId) : undefined;
    if (!state) {
      this._log.debug(`[codex-taskhub-bridge] cancelTurn ignored: unknown session ${sessionId ?? '(missing)'}`);
      return false;
    }
    const activeTurnId = state.activeTurnId;
    if (!activeTurnId) {
      this._log.debug(`[codex-taskhub-bridge] cancelTurn(${sessionId}) has no active turn; nothing to interrupt`);
      return false;
    }

    let client;
    try {
      client = await this._ensureClient();
    } catch (err) {
      this._log.debug(`[codex-taskhub-bridge] cancelTurn(${sessionId}) cannot reach app-server (${describeError(err)})`);
      return false;
    }

    // Register the completion waiter before sending the request: the server may emit
    // turn/completed in the same stdout chunk as the turn/interrupt response.
    const waiter = this._registerCompletionWaiter(sessionId, activeTurnId);
    let accepted = false;
    try {
      await client.request('turn/interrupt', { threadId: state.threadId, turnId: activeTurnId });
      accepted = true;
    } catch (err) {
      this._log.debug(`[codex-taskhub-bridge] turn/interrupt for ${sessionId} failed (${describeError(err)})`);
      waiter.cancel();
      if (state.activeTurnId === activeTurnId) state.activeTurnId = null;
      this._resolveWaiters(state, activeTurnId);
      return false;
    }

    const completed = await waitWithTimeout(waiter.promise, this._config.interruptSettleMs);
    if (!completed) {
      this._log.debug(`[codex-taskhub-bridge] turn/interrupt(${sessionId}, ${activeTurnId}) timed out waiting for turn/completed; clearing turn id`);
      waiter.cancel();
      if (state.activeTurnId === activeTurnId) {
        state.activeTurnId = null;
        this._emit({ type: 'status', sessionId: state.threadId, status: 'idle' });
      }
    }
    if (state.activeTurnId === activeTurnId) state.activeTurnId = null;
    state.lastTurnId = activeTurnId;
    return accepted;
  }

  subscribeEvents(emit) {
    if (typeof emit !== 'function') throw new TypeError('subscribeEvents(emit) requires a function');
    this._emitters.add(emit);
    return () => { this._emitters.delete(emit); };
  }

  async disposeSession(req) {
    const sessionId = readString(req?.sessionId);
    if (!sessionId) return;
    const state = this._sessions.get(sessionId);
    if (state) this._resolveWaiters(state, null);
    this._sessions.delete(sessionId);
  }

  async dispose() {
    if (this._disposePromise) return this._disposePromise;
    this._disposed = true;
    this._disposePromise = (async () => {
      for (const state of this._sessions.values()) this._resolveWaiters(state, null);
      this._sessions.clear();
      if (this._unsubscribeNotifications) {
        try { this._unsubscribeNotifications(); } catch (err) { this._log.debug(`[codex-taskhub-bridge] notification disposal failed (${describeError(err)})`); }
        this._unsubscribeNotifications = null;
      }
      if (this._unsubscribeClose) {
        try { this._unsubscribeClose(); } catch (err) { this._log.debug(`[codex-taskhub-bridge] close handler disposal failed (${describeError(err)})`); }
        this._unsubscribeClose = null;
      }
      let client = this._client;
      if (!client && this._clientPromise) {
        try { client = await this._clientPromise; } catch (err) { client = null; }
      }
      if (client) {
        try {
          if (typeof client.close === 'function') await client.close();
          else if (typeof client.dispose === 'function') await client.dispose();
        } catch (err) {
          this._log.debug(`[codex-taskhub-bridge] RPC client disposal failed (${describeError(err)})`);
        }
      }
      this._client = null;
      this._clientPromise = null;
      this._emitters.clear();
    })();
    return this._disposePromise;
  }

  async _ensureClient() {
    if (this._disposed) throw new Error('codex-taskhub-bridge: adapter is disposed');
    if (this._clientPromise) return this._clientPromise;
    this._clientPromise = (async () => {
      let client = this._config.rpcClient;
      const ownsClient = !client;
      try {
        if (!client) {
          client = createCodexRpcClient({
            transport: this._config.transport ?? undefined,
            command: this._config.command,
            args: this._config.args,
            env: this._config.env,
            cwd: this._config.cwd,
            requestTimeoutMs: this._config.requestTimeoutMs,
            logger: this._log,
            onServerRequest: this._config.onServerRequest,
          });
        }
        if (this._disposed) throw new Error('codex-taskhub-bridge: adapter is disposed');
        this._client = client;
        if (typeof client.onNotification === 'function') {
          this._unsubscribeNotifications = client.onNotification((method, params) => this._handleNotification(method, params));
        }
        if (typeof client.onClose === 'function') {
          this._unsubscribeClose = client.onClose((err) => this._handleClientClose(err));
        }
        let initResult = null;
        if (typeof client.initialize === 'function') {
          initResult = await client.initialize(this._config.clientInfo);
        } else {
          initResult = await client.request('initialize', { clientInfo: this._config.clientInfo });
          await client.notify('initialized');
        }
        this._initResult = initResult;
        return client;
      } catch (err) {
        this._client = null;
        this._clientPromise = null;
        if (ownsClient && client) {
          try {
            if (typeof client.close === 'function') await client.close();
            else if (typeof client.dispose === 'function') await client.dispose();
          } catch (closeErr) { /* preserve the original initialization failure */ }
        }
        throw err;
      }
    })();
    return this._clientPromise;
  }

  async _startTurn(client, state, message) {
    resetAssistantState(state);
    const params = {
      threadId: state.threadId,
      input: [{ type: 'text', text: message }],
    };
    const effort = readString(state.reasoningEffort);
    if (effort && effort !== 'default' && effort !== 'none') {
      params.effort = effort;
    }
    const result = await client.request('turn/start', params);
    const turnId = extractTurnIdFromResponse(result);
    if (turnId) {
      state.activeTurnId = turnId;
      state.lastTurnId = turnId;
    }
    return turnId;
  }

  _handleClientClose(err) {
    if (this._disposed) return;
    this._log.warn(`[codex-taskhub-bridge] Codex RPC client closed (${describeError(err)}); will respawn on next session`);
    if (this._unsubscribeNotifications) {
      try { this._unsubscribeNotifications(); } catch (unsubErr) { /* ignore */ }
      this._unsubscribeNotifications = null;
    }
    if (this._unsubscribeClose) {
      try { this._unsubscribeClose(); } catch (unsubErr) { /* ignore */ }
      this._unsubscribeClose = null;
    }
    this._client = null;
    this._clientPromise = null;
    this._initResult = null;
    for (const state of this._sessions.values()) this._resolveWaiters(state, null);
  }

  _handleNotification(method, params) {
    const threadId = extractThreadId(params);
    const turnId = extractTurnId(params);
    const found = this._findSession(threadId, turnId);
    if (!found) return;
    const [sessionId, state] = found;

    if (method === 'turn/started') {
      if (turnId) {
        state.activeTurnId = turnId;
        state.lastTurnId = turnId;
      }
      resetAssistantState(state);
      this._emit({ type: 'status', sessionId, status: 'running' });
      return;
    }

    if (method === 'turn/completed') {
      this._handleTurnCompleted(sessionId, state, params, turnId);
      return;
    }

    if (method === 'item/agentMessage/delta' || method === 'item/agent_message/delta') {
      const delta = typeof params?.delta === 'string' ? params.delta : '';
      if (delta) this._appendAssistantText(sessionId, state, extractItemId(params), delta, '');
      return;
    }

    if (method === 'item/started' || method === 'item/completed' || method === 'item/updated' || method === 'item/delta') {
      const item = params?.item && typeof params.item === 'object' ? params.item : null;
      const itemType = readString(item?.type) ?? readString(params?.itemType) ?? '';
      if (!isAgentItemType(itemType) && !(method === 'item/delta' && !itemType)) return;
      const itemId = extractItemId(params);
      const delta = typeof params?.delta === 'string' ? params.delta : '';
      const full = (method === 'item/completed' || method === 'item/updated' || method === 'item/started')
        ? (typeof item?.text === 'string' ? item.text : (typeof params?.text === 'string' ? params.text : ''))
        : '';
      if (delta || full) this._appendAssistantText(sessionId, state, itemId, delta, full);
      return;
    }

    if (method === 'error') {
      const raw = summarizeError(params?.error ?? params?.message ?? params) || 'codex turn error';
      const message = truncateText(raw, MAX_EXCERPT_CHARS);
      if (params?.willRetry === true) {
        this._emit({ type: 'turn_error', sessionId, message });
      } else {
        this._emit({ type: 'error', sessionId, message });
      }
    }
  }

  _handleTurnCompleted(sessionId, state, params, turnId) {
    const turn = params?.turn && typeof params.turn === 'object' ? params.turn : {};
    const effectiveTurnId = turnId ?? readString(turn.id);
    const status = readString(turn.status) ?? readString(params?.status) ?? '';
    const errorValue = turn.error ?? params?.error ?? null;
    if (effectiveTurnId) state.lastTurnId = effectiveTurnId;
    if (state.activeTurnId && (!effectiveTurnId || state.activeTurnId === effectiveTurnId)) {
      state.activeTurnId = null;
    }
    this._resolveWaiters(state, effectiveTurnId);
    if (status === 'inProgress' || status === 'running') return;
    const failed = status === 'failed' || status === 'error' || (!status && Boolean(errorValue));
    if (failed) {
      const raw = summarizeError(errorValue) || `codex turn ${effectiveTurnId ?? ''} failed`;
      this._emit({ type: 'error', sessionId, message: truncateText(raw, MAX_EXCERPT_CHARS) });
      return;
    }
    this._emit({ type: 'status', sessionId, status: 'idle' });
  }

  _appendAssistantText(sessionId, state, itemId, delta, full) {
    const key = itemId || '__default__';
    if (!state.assistantParts.has(key)) {
      state.assistantParts.set(key, '');
      state.assistantOrder.push(key);
    }
    let text = state.assistantParts.get(key) || '';
    if (typeof full === 'string' && full.length > 0) {
      text = full;
    } else if (typeof delta === 'string' && delta.length > 0) {
      text += delta;
    }
    state.assistantParts.set(key, text);
    const joined = state.assistantOrder.map((partKey) => state.assistantParts.get(partKey) || '').filter(Boolean).join('\n');
    if (joined && joined !== state.excerpt) {
      state.excerpt = joined;
      this._emit({ type: 'excerpt', sessionId, text: joined });
    }
  }

  _findSession(threadId, turnId) {
    if (threadId) {
      const state = this._sessions.get(threadId);
      return state ? [threadId, state] : null;
    }
    if (turnId) {
      for (const [sessionId, state] of this._sessions.entries()) {
        if (state.activeTurnId === turnId || state.lastTurnId === turnId) return [sessionId, state];
      }
      return null;
    }
    if (this._sessions.size === 1) {
      const [sessionId, state] = this._sessions.entries().next().value;
      return [sessionId, state];
    }
    return null;
  }

  _registerCompletionWaiter(sessionId, turnId) {
    const state = this._sessions.get(sessionId);
    if (!state || !turnId || state.activeTurnId !== turnId) {
      return { promise: Promise.resolve(), cancel() {} };
    }
    let resolveFn;
    const promise = new Promise((resolve) => { resolveFn = resolve; });
    const waiter = { turnId, resolve: resolveFn };
    state.completionWaiters.add(waiter);
    return { promise, cancel: () => { state.completionWaiters.delete(waiter); } };
  }

  _resolveWaiters(state, turnId) {
    for (const waiter of Array.from(state.completionWaiters)) {
      if (!turnId || !waiter.turnId || waiter.turnId === turnId) {
        state.completionWaiters.delete(waiter);
        waiter.resolve();
      }
    }
  }

  _emit(event) {
    for (const emit of Array.from(this._emitters)) {
      try {
        emit(event);
      } catch (err) {
        this._log.debug(`[codex-taskhub-bridge] event listener failed (${describeError(err)})`);
      }
    }
  }
}

function resolveHelperExecutor(raw, adapter, logger) {
  if (raw.helperExecutor !== undefined && raw.helperExecutor !== null) return raw.helperExecutor;
  if (raw.enableHelper === false) return undefined;
  const getRpcClient = typeof adapter.getRpcClient === 'function'
    ? () => adapter.getRpcClient()
    : undefined;
  return createCodexHelperExecutor({
    executorId: readString(adapter.id) ?? DEFAULT_EXECUTOR_ID,
    getRpcClient,
    requestTimeoutMs: positiveInteger(raw.requestTimeoutMs, DEFAULT_REQUEST_TIMEOUT_MS),
    logger,
  });
}

function createSessionState(threadId) {
  return {
    threadId,
    activeTurnId: null,
    lastTurnId: null,
    reasoningEffort: null,
    excerpt: '',
    assistantParts: new Map(),
    assistantOrder: [],
    completionWaiters: new Set(),
  };
}

function resetAssistantState(state) {
  state.excerpt = '';
  state.assistantParts = new Map();
  state.assistantOrder = [];
}

function normalizeAdapterOptions(options) {
  const raw = options && typeof options === 'object' && !Array.isArray(options) ? options : {};
  const explicitCommand = readString(raw.command);
  const codexBin = readString(raw.codexBin) ?? explicitCommand ?? 'codex';
  const hasExplicitArgs = Array.isArray(raw.args);
  const hasTransport = Boolean(raw.transport && typeof raw.transport === 'object');
  const hasRpcClient = Boolean(raw.rpcClient && typeof raw.rpcClient.request === 'function');
  const args = hasExplicitArgs
    ? raw.args.map((item) => String(item))
    : (explicitCommand ? [] : ['app-server']);
  const sandbox = raw.sandbox === null || raw.sandbox === ''
    ? null
    : (readString(raw.sandbox) ?? DEFAULT_SANDBOX);
  const clientInfo = { ...DEFAULT_CLIENT_INFO };
  if (raw.clientInfo && typeof raw.clientInfo === 'object') {
    for (const key of ['name', 'title', 'version']) {
      const value = readString(raw.clientInfo[key]);
      if (value) clientInfo[key] = value;
    }
  }
  return {
    executorId: readString(raw.executorId) ?? DEFAULT_EXECUTOR_ID,
    displayName: readString(raw.displayName) ?? DEFAULT_DISPLAY_NAME,
    approvalPolicy: readString(raw.approvalPolicy) ?? DEFAULT_APPROVAL_POLICY,
    sandbox,
    command: codexBin,
    args,
    transport: hasTransport ? raw.transport : null,
    rpcClient: hasRpcClient ? raw.rpcClient : null,
    env: raw.env && typeof raw.env === 'object' ? raw.env : process.env,
    cwd: readString(raw.cwd),
    requestTimeoutMs: positiveInteger(raw.requestTimeoutMs, DEFAULT_REQUEST_TIMEOUT_MS),
    interruptSettleMs: positiveInteger(raw.interruptSettleMs, DEFAULT_INTERRUPT_SETTLE_MS),
    queueWaitTimeoutMs: positiveInteger(raw.queueWaitTimeoutMs, DEFAULT_QUEUE_WAIT_TIMEOUT_MS),
    clientInfo,
    logger: createLogger(raw.logger),
    onServerRequest: typeof raw.onServerRequest === 'function' ? raw.onServerRequest : null,
  };
}

async function waitWithTimeout(promise, timeoutMs) {
  if (!(timeoutMs > 0)) return false;
  let timer;
  try {
    return await Promise.race([
      promise.then(() => true, () => false),
      new Promise((resolve) => { timer = setTimeout(() => resolve(false), timeoutMs); }),
    ]);
  } finally {
    clearTimeout(timer);
  }
}

function extractThreadIdFromResult(result) {
  return readString(result?.thread?.id)
    ?? readString(result?.threadId)
    ?? readString(result?.thread_id)
    ?? readString(result?.id);
}

function extractTurnIdFromResponse(result) {
  return readString(result?.turn?.id)
    ?? readString(result?.turnId)
    ?? readString(result?.turn_id)
    ?? readString(result?.id);
}

function extractThreadId(params) {
  return readString(params?.threadId)
    ?? readString(params?.thread_id)
    ?? readString(params?.thread?.id)
    ?? readString(params?.turn?.threadId)
    ?? readString(params?.turn?.thread_id);
}

function extractTurnId(params) {
  return readString(params?.turnId)
    ?? readString(params?.turn_id)
    ?? readString(params?.turn?.id)
    ?? readString(params?.item?.turnId)
    ?? readString(params?.item?.turn_id);
}

function extractItemId(params) {
  return readString(params?.itemId)
    ?? readString(params?.item_id)
    ?? readString(params?.item?.id);
}

function isAgentItemType(type) {
  return type === 'agentMessage' || type === 'agent_message' || type === 'agent-message';
}

function truncateText(value, max) {
  const text = typeof value === 'string' ? value : '';
  return text.length <= max ? text : text.slice(-max);
}

function summarizeError(value) {
  if (typeof value === 'string') return value.trim();
  if (value && typeof value === 'object') {
    const parts = [
      readString(value.code),
      readString(value.name),
      readString(value.message),
      readString(value.detail),
    ].filter(Boolean);
    if (parts.length) return parts.join(': ');
    try {
      const encoded = JSON.stringify(value);
      return encoded && encoded !== '{}' ? encoded : '';
    } catch (err) {
      return '';
    }
  }
  return '';
}

function positiveInteger(value, fallback) {
  return typeof value === 'number' && Number.isFinite(value) && value > 0 ? Math.floor(value) : fallback;
}

function readString(value) {
  if (typeof value !== 'string') return undefined;
  const trimmed = value.trim();
  return trimmed || undefined;
}

function describeError(err) {
  const code = err?.code ?? err?.name ?? 'Error';
  const message = typeof err?.message === 'string' ? err.message : '';
  return message ? `${code}: ${message}` : String(code);
}

function createLogger(logger) {
  const emit = (level, message) => {
    try {
      const fn = logger?.[level];
      if (typeof fn === 'function') fn.call(logger, message);
    } catch (err) { /* logging must never break the bridge */ }
  };
  return {
    info: (message) => emit('info', message),
    warn: (message) => emit('warn', message),
    debug: (message) => emit('debug', message),
    error: (message) => emit('error', message),
  };
}
