/**
 * dsh-taskhub-bridge — TaskHub launcher bridge for DeepSeek Harness (Web + Desktop).
 *
 * 1. Subscribe (reverse SSE) to the local TaskHub daemon and open a top-level sibling
 *    conversation per `launch_session`, guarded by an atomic launch lease so Web and
 *    Desktop never open the same task twice.
 * 2. Wake an existing managed conversation on `wake_session`.
 * 3. Forward sandbox approval requests of *managed* sessions only; every ordinary
 *    hand-driven session is passed through untouched via `next()`.
 *
 * Runtime dependencies: Node >= 20 built-ins only (fetch / AbortController / node:fs / node:crypto).
 */
import { randomUUID } from 'node:crypto';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';

/** Plugin id registered in the host. */
export const name = 'taskhub-bridge';

/** No hard injection: every host service is resolved softly through `ctx.get(...)`. */
export const inject = [];

const DEFAULT_TOKEN_PATH = '~/.taskhub/executor.token';
const CLIENT_TIME_ZONE = 'Asia/Shanghai';
const REQUEST_TIMEOUT_MS = 15_000;
const MAX_BACKOFF_EXPONENT = 20;

const DEFAULT_CONFIG = {
  enabled: true,
  serverUrl: 'http://127.0.0.1:7420',
  tokenPath: DEFAULT_TOKEN_PATH,
  permissionPreset: 'danger-full-access',
  reconnectBaseMs: 1000,
  reconnectMaxMs: 30_000,
  heartbeatMs: 30_000,
  questionPollMs: 1000,
  questionTimeoutMs: 300_000,
};

const MAX_EXCERPT_CHARS = 600;
const TERMINAL_TASK_STATUSES = new Set(['done', 'cancelled']);

/**
 * Mount the bridge for one host instance.
 *
 * @param {object} ctx host plugin context (soft-typed: headless compositions may lack services)
 * @param {object} [patch] plugin config supplied by the cordis patch entry
 */
export async function apply(ctx, patch) {
  const config = normalizeConfig(patch);
  if (config.enabled === false) return;

  const log = createLogger(ctx);
  if (!config.serverUrl) {
    log.error('[taskhub-bridge] invalid serverUrl in config, bridge stays idle');
    return;
  }

  const instanceId = randomUUID();
  const tokenPath = resolveTokenPath(config.tokenPath);
  /** @type {Map<string, string>} sessionId -> taskId, managed conversations only. */
  const managedSessions = new Map();
  /** @type {Map<string, {runtimeStatus: string, pendingInput: string, excerpt: string, lastError: string}>} */
  const sessionStates = new Map();
  /** Serialize state reports per session so a stale write can never overtake a newer one. */
  const stateQueues = new Map();
  let heartbeatTimer = null;
  const listenerDisposers = [];
  const lifetime = new AbortController();
  let stopped = false;
  let tokenWarned = false;
  /** Serialized handler queue keeps SSE ordering without blocking stream reads. */
  let queue = Promise.resolve();

  function readToken() {
    try {
      const raw = fs.readFileSync(tokenPath, 'utf8').trim();
      if (raw) {
        tokenWarned = false;
        return raw;
      }
      if (!tokenWarned) {
        tokenWarned = true;
        log.warn(`[taskhub-bridge] executor token is empty at ${tokenPath}`);
      }
      return null;
    } catch (err) {
      if (!tokenWarned) {
        tokenWarned = true;
        log.warn(`[taskhub-bridge] cannot read executor token at ${tokenPath} (${err?.code ?? 'error'})`);
      }
      return null;
    }
  }

  /** Abortable delay so disposal never leaves a pending timer behind. */
  function sleep(ms) {
    return new Promise((resolve) => {
      if (lifetime.signal.aborted) {
        resolve();
        return;
      }
      const timer = setTimeout(finish, ms);
      function finish() {
        clearTimeout(timer);
        lifetime.signal.removeEventListener('abort', finish);
        resolve();
      }
      lifetime.signal.addEventListener('abort', finish, { once: true });
    });
  }

  /**
   * Authenticated JSON call against the TaskHub daemon.
   * Never throws: transport failures degrade to `{ ok: false }` so the SSE loop survives.
   */
  async function request(method, pathname, payload, options = {}) {
    const token = readToken();
    if (!token) return { ok: false, status: 0, body: null };

    const optionSignal = options?.signal;
    if (optionSignal?.aborted || lifetime.signal.aborted) {
      return { ok: false, status: 0, body: null, aborted: true };
    }

    const controller = new AbortController();
    const rawTimeout = options?.timeoutMs;
    const timeoutMs = typeof rawTimeout === 'number' && Number.isFinite(rawTimeout) && rawTimeout > 0
      ? Math.max(1, Math.floor(rawTimeout))
      : REQUEST_TIMEOUT_MS;
    const timer = setTimeout(() => controller.abort(new Error('request timeout')), timeoutMs);
    const onLifetimeAbort = () => controller.abort(new Error('bridge disposed'));
    const onOptionAbort = () => controller.abort(new Error('request aborted'));
    lifetime.signal.addEventListener('abort', onLifetimeAbort, { once: true });
    if (optionSignal) optionSignal.addEventListener('abort', onOptionAbort, { once: true });
    try {
      const response = await fetch(`${config.serverUrl}${pathname}`, {
        method,
        headers: {
          authorization: `Bearer ${token}`,
          'content-type': 'application/json',
          accept: 'application/json',
        },
        body: payload === undefined ? undefined : JSON.stringify(payload),
        signal: controller.signal,
      });
      let body = null;
      try {
        body = await response.json();
      } catch (err) {
        // Non-JSON error pages are expected (401/404/HTML); the status code carries the meaning.
        body = null;
      }
      return { ok: response.ok, status: response.status, body };
    } catch (err) {
      if (!stopped && !lifetime.signal.aborted && !optionSignal?.aborted) {
        log.debug(`[taskhub-bridge] ${method} ${pathname} failed (${describeError(err)})`);
      }
      return { ok: false, status: 0, body: null };
    } finally {
      clearTimeout(timer);
      lifetime.signal.removeEventListener('abort', onLifetimeAbort);
      if (optionSignal) optionSignal.removeEventListener('abort', onOptionAbort);
    }
  }

  /** Abortable poll delay honoring both disposal and the question deadline signal. */
  function sleepWithSignal(ms, signal) {
    return new Promise((resolve) => {
      if (lifetime.signal.aborted || signal?.aborted) {
        resolve();
        return;
      }
      let settled = false;
      const finish = () => {
        if (settled) return;
        settled = true;
        clearTimeout(timer);
        lifetime.signal.removeEventListener('abort', finish);
        if (signal) signal.removeEventListener('abort', finish);
        resolve();
      };
      const timer = setTimeout(finish, Math.max(0, ms));
      lifetime.signal.addEventListener('abort', finish, { once: true });
      if (signal) signal.addEventListener('abort', finish, { once: true });
    });
  }

  function ensureSessionState(sessionId) {
    let state = sessionStates.get(sessionId);
    if (!state) {
      state = { runtimeStatus: 'unknown', pendingInput: '', excerpt: '', lastError: '' };
      sessionStates.set(sessionId, state);
    }
    return state;
  }

  /**
   * Update the in-memory runtime snapshot and enqueue a POST /session-state.
   * Reports are serialized per session and never throw; failures stay in debug logs.
   */
  function reportState(sessionId, overrides) {
    const state = ensureSessionState(sessionId);
    if (overrides) {
      if (typeof overrides.runtimeStatus === 'string') state.runtimeStatus = overrides.runtimeStatus;
      if (typeof overrides.pendingInput === 'string') state.pendingInput = overrides.pendingInput;
      if (typeof overrides.excerpt === 'string') state.excerpt = overrides.excerpt;
      if (typeof overrides.lastError === 'string') state.lastError = overrides.lastError;
    }
    if (!managedSessions.has(sessionId)) return Promise.resolve();
    const payload = {
      session_id: sessionId,
      runtime_status: state.runtimeStatus,
      pending_input: state.pendingInput,
      last_assistant_excerpt: state.excerpt,
      last_error: state.lastError,
    };
    const previous = stateQueues.get(sessionId) || Promise.resolve();
    const next = previous.then(async () => {
      if (stopped || lifetime.signal.aborted) return;
      const taskId = managedSessions.get(sessionId);
      if (!taskId) return;
      await request('POST', `/api/v1/tasks/${encodeURIComponent(taskId)}/session-state`, payload);
    }).catch((err) => {
      if (!stopped && !lifetime.signal.aborted) {
        log.debug(`[taskhub-bridge] session-state report for ${sessionId} failed (${describeError(err)})`);
      }
    });
    stateQueues.set(sessionId, next);
    return next;
  }

  function ensureHeartbeat() {
    if (heartbeatTimer || stopped || lifetime.signal.aborted) return;
    heartbeatTimer = setInterval(() => {
      if (stopped || lifetime.signal.aborted) return;
      for (const sessionId of sessionStates.keys()) {
        const state = sessionStates.get(sessionId);
        if (state?.runtimeStatus === 'running' && managedSessions.has(sessionId)) {
          reportState(sessionId);
        }
      }
    }, config.heartbeatMs);
    if (typeof heartbeatTimer.unref === 'function') heartbeatTimer.unref();
  }

  function stopHeartbeat() {
    if (!heartbeatTimer) return;
    clearInterval(heartbeatTimer);
    heartbeatTimer = null;
  }

  async function hydrateManagedSessions() {
    const result = await request('GET', '/api/v1/tasks');
    if (!result.ok) return;
    const tasks = Array.isArray(result.body?.tasks) ? result.body.tasks : [];
    for (const task of tasks) {
      const taskId = readString(task?.task_id);
      const sessionId = readString(task?.session_id);
      if (!taskId || !sessionId) continue;
      const status = readString(task?.status);
      if (status && TERMINAL_TASK_STATUSES.has(status)) continue;
      if (!managedSessions.has(sessionId)) managedSessions.set(sessionId, taskId);
      // Reconnect sync: immediately re-report already-running sessions so stale
      // disconnected/stalled flags clear right away instead of waiting for the next heartbeat.
      const local = sessionStates.get(sessionId);
      if (local && local.runtimeStatus === 'running') {
        void reportState(sessionId, { runtimeStatus: 'running', pendingInput: '', lastError: '' });
      }
    }
  }

  function handleAgentStatus(payload, maybeStatus) {
    const sessionId = extractSessionId(payload?.agent)
      ?? extractSessionId(payload?.session)
      ?? readString(payload?.sessionId)
      ?? readString(payload?.session_id)
      ?? extractSessionId(payload);
    if (!sessionId || !managedSessions.has(sessionId)) return;
    const status = readString(payload?.status)
      ?? (typeof maybeStatus === 'string' ? readString(maybeStatus) : readString(maybeStatus?.status));
    if (status !== 'running' && status !== 'idle') return;
    const overrides = { runtimeStatus: status, pendingInput: '' };
    if (status === 'running') overrides.lastError = '';
    void reportState(sessionId, overrides);
  }

  function handleAgentError(payload, maybeError) {
    const sessionId = extractSessionId(payload?.agent)
      ?? extractSessionId(payload?.session)
      ?? readString(payload?.sessionId)
      ?? readString(payload?.session_id)
      ?? extractSessionId(payload);
    if (!sessionId || !managedSessions.has(sessionId)) return;
    const errorText = summarizeError(payload?.error ?? payload?.message ?? payload?.reason ?? maybeError ?? payload)
      || 'agent error';
    void reportState(sessionId, {
      runtimeStatus: 'error',
      pendingInput: '',
      lastError: truncateText(errorText, MAX_EXCERPT_CHARS),
    });
  }

  function handleSessionEvent(sessionLike, maybeEvent) {
    const sessionId = extractSessionId(sessionLike?.agent)
      ?? extractSessionId(sessionLike?.session)
      ?? extractSessionId(sessionLike)
      ?? readString(sessionLike?.sessionId)
      ?? readString(sessionLike?.session_id)
      ?? extractSessionId(maybeEvent?.session)
      ?? readString(maybeEvent?.sessionId)
      ?? readString(maybeEvent?.session_id);
    if (!sessionId || !managedSessions.has(sessionId)) return;
    const event = maybeEvent && typeof maybeEvent === 'object' ? maybeEvent : sessionLike;
    if (!event || typeof event !== 'object') return;
    const type = readString(event.type);
    const state = ensureSessionState(sessionId);
    if (type === 'assistant/message') {
      const excerpt = extractAssistantText(event?.data?.message?.content);
      const excerptChanged = Boolean(excerpt && excerpt !== state.excerpt);
      if (excerpt) state.excerpt = excerpt;
      // Active assistant output proves the session is live: push running immediately if not yet running
      // or when the excerpt advanced (so any stale disconnected/stalled state clears right away).
      if (state.runtimeStatus !== 'running' || excerptChanged) {
        void reportState(sessionId, { runtimeStatus: 'running', pendingInput: '', lastError: '' });
      }
      return;
    }
    if (type === 'turn/end') {
      const reason = event?.reason ?? event?.data?.reason;
      if (readString(reason?.kind) === 'error') {
        const summary = summarizeError(reason?.error ?? reason?.message ?? reason?.detail ?? reason)
          || 'turn ended with error';
        state.lastError = truncateText(summary, MAX_EXCERPT_CHARS);
      }
      return;
    }
    // Any other live session activity (e.g. turn/start, tool/call, tool/result) after a bridge restart
    // should immediately flip unknown/idle/disconnected sessions back to running.
    if (type && state.runtimeStatus !== 'running' && state.runtimeStatus !== 'waiting_question') {
      void reportState(sessionId, { runtimeStatus: 'running', pendingInput: '', lastError: '' });
    }
  }

  function extractAssistantText(content) {
    if (!Array.isArray(content)) return '';
    const text = content
      .filter((part) => part && part.type === 'text' && typeof part.text === 'string')
      .map((part) => part.text)
      .join('\n');
    return text ? truncateText(text, MAX_EXCERPT_CHARS, true) : '';
  }

  async function handleUserQuestion(userQuestionRequest, next) {
    const passThrough = () => (typeof next === 'function' ? next() : undefined);
    const sessionId = extractSessionId(userQuestionRequest?.agent);
    const taskId = sessionId ? managedSessions.get(sessionId) : undefined;
    // Red line: ordinary hand-driven sessions never touch the bridge.
    if (!sessionId || !taskId) return passThrough();

    const flow = new AbortController();
    const abortFlow = () => {
      if (!flow.signal.aborted) flow.abort(new Error('question wait aborted'));
    };
    if (lifetime.signal.aborted) abortFlow();
    lifetime.signal.addEventListener('abort', abortFlow, { once: true });
    const requestSignal = userQuestionRequest?.signal;
    if (requestSignal && typeof requestSignal.addEventListener === 'function') {
      if (requestSignal.aborted) abortFlow();
      else requestSignal.addEventListener('abort', abortFlow, { once: true });
    }
    const deadlineTimer = setTimeout(abortFlow, config.questionTimeoutMs);
    if (typeof deadlineTimer.unref === 'function') deadlineTimer.unref();

    let restored = false;
    const restoreState = (runtimeStatus) => {
      if (restored) return;
      restored = true;
      const overrides = { pendingInput: '' };
      if (runtimeStatus) overrides.runtimeStatus = runtimeStatus;
      void reportState(sessionId, overrides);
    };
    const delegate = () => {
      restoreState();
      return passThrough();
    };

    try {
      void reportState(sessionId, { runtimeStatus: 'waiting_question', pendingInput: 'question' });
      const created = await request(
        'POST',
        `/api/v1/tasks/${encodeURIComponent(taskId)}/questions`,
        { source: 'bridge_modal', questions: userQuestionRequest?.questions },
        { signal: flow.signal },
      );
      const qid = readString(created?.body?.question?.question_id) ?? readString(created?.body?.question_id);
      if (!created.ok || !qid) return delegate();

      while (!flow.signal.aborted) {
        const fetched = await request(
          'GET',
          `/api/v1/tasks/${encodeURIComponent(taskId)}/questions/${encodeURIComponent(qid)}`,
          undefined,
          { signal: flow.signal },
        );
        if (!fetched.ok) return delegate();
        const question = fetched.body?.question;
        const status = readString(question?.status);
        if (status === 'answered') {
          const answers = answersFromQuestion(question, userQuestionRequest?.questions);
          if (!answers) return delegate();
          restoreState('running');
          return { answers };
        }
        if (status === 'cancelled' || status === 'escalated') return delegate();
        await sleepWithSignal(config.questionPollMs, flow.signal);
      }
      return delegate();
    } catch (err) {
      if (!stopped && !lifetime.signal.aborted) {
        log.debug(`[taskhub-bridge] user-question handling failed (${describeError(err)}), delegating to host`);
      }
      return delegate();
    } finally {
      clearTimeout(deadlineTimer);
      lifetime.signal.removeEventListener('abort', abortFlow);
      if (requestSignal && typeof requestSignal.removeEventListener === 'function') {
        requestSignal.removeEventListener('abort', abortFlow);
      }
      if (!restored) restoreState();
    }
  }

  async function cancelSession(sessionId) {
    const sessionController = softService(ctx, 'sessionController', log);
    if (!sessionController || typeof sessionController.cancel !== 'function') {
      log.warn('[taskhub-bridge] sessionController.cancel unavailable, cannot force-abort active turn');
      return false;
    }
    try {
      const result = sessionController.cancel({ sessionId });
      if (result && typeof result.then === 'function') await result;
      return true;
    } catch (err) {
      // Cold / already-idle sessions may throw session/not-found; log and continue so follow-up prompt still delivers.
      log.debug(`[taskhub-bridge] sessionController.cancel(${sessionId}) skipped (${describeError(err)})`);
      return false;
    }
  }

  async function promptSession(sessionId, text, mode = 'queue') {
    const sessionController = softService(ctx, 'sessionController', log);
    if (!sessionController || typeof sessionController.prompt !== 'function') {
      log.warn('[taskhub-bridge] sessionController.prompt unavailable, instruction not delivered');
      return false;
    }
    const resolvedMode = mode === 'steer' ? 'steer' : 'queue';
    const result = sessionController.prompt(
      {
        requestId: randomUUID(),
        sessionId,
        mode: resolvedMode,
        content: [{ type: 'text', text }],
        clientTimeZone: CLIENT_TIME_ZONE,
      },
      lifetime.signal,
    );
    if (result && typeof result.then === 'function') await result;
    return true;
  }

  async function handleLaunchSession(payload) {
    const taskId = readString(payload?.task_id);
    const worktreePath = readString(payload?.worktree_path);
    const title = readString(payload?.title);
    const prompt = typeof payload?.prompt === 'string' ? payload.prompt : '';
    if (!taskId || !worktreePath) {
      log.warn('[taskhub-bridge] launch_session ignored: task_id or worktree_path missing');
      return;
    }

    const lease = await request(
      'POST',
      `/api/v1/tasks/${encodeURIComponent(taskId)}/launch-lease`,
      { instance_id: instanceId },
    );
    if (!lease.ok) {
      // 409 means another Web/Desktop instance already owns this task: skip silently.
      log.debug(`[taskhub-bridge] launch lease for ${taskId} not acquired (status ${lease.status})`);
      return;
    }
    if (stopped) return;

    const workspaceRegistry = softService(ctx, 'workspaceRegistry', log);
    const sessionController = softService(ctx, 'sessionController', log);
    if (typeof sessionController?.create !== 'function') {
      log.warn('[taskhub-bridge] host lacks workspaceRegistry/sessionController, sibling conversation not opened');
      return;
    }

    // Anchor the sibling conversation to the main repository workspace whenever possible so
    // project memory stays unified; code changes still happen inside the isolated worktree.
    const targetWorkspacePath = readString(payload?.repo_path) || worktreePath;
    const workspace = await resolveLaunchWorkspace(workspaceRegistry, targetWorkspacePath, log);
    if (!workspace) {
      log.warn('[taskhub-bridge] unable to resolve a host workspace, sibling conversation not opened');
      return;
    }
    const created = await sessionController.create({ workspaceId: workspace?.id });
    const sessionId = readString(created?.sessionId);
    if (!sessionId) {
      log.warn(`[taskhub-bridge] host returned no sessionId for ${taskId}`);
      return;
    }

    const session = resolveSessionHandle(ctx, sessionId, log);
    setPermissionPreset(ctx, session, config.permissionPreset, log);
    renameSession(ctx, session, `[${taskId}] ${title}`, log);
    managedSessions.set(sessionId, taskId);

    await request('POST', `/api/v1/tasks/${encodeURIComponent(taskId)}/session-bound`, {
      session_id: sessionId,
      instance_id: instanceId,
    });
    if (stopped) return;
    await promptSession(sessionId, prompt);
  }

  async function handleWakeSession(payload) {
    const sessionId = readString(payload?.session_id);
    const taskId = readString(payload?.task_id);
    const message = typeof payload?.message === 'string' ? payload.message : '';
    if (!sessionId || !message) {
      log.warn('[taskhub-bridge] wake_session ignored: session_id or message missing');
      return;
    }
    if (taskId && !managedSessions.has(sessionId)) managedSessions.set(sessionId, taskId);
    if (!managedSessions.has(sessionId)) {
      log.warn(`[taskhub-bridge] wake_session for ${sessionId} has no task_id; approval forwarding stays off`);
    }
    if (payload?.interrupt === true) {
      // Architect explicitly judged the active turn is deadlocked/stuck: force-abort the current
      // turn first; DSH agent-loop handles wakingAfterAbort cleanly by routing prompt() to next-turn.
      await cancelSession(sessionId);
    }
    // Wake/architect messages must steer into the running turn at the next step boundary
    // instead of queuing behind a long-running turn; when idle, DSH steer starts a turn directly.
    const promptMode = payload?.prompt_mode === 'queue' ? 'queue' : 'steer';
    const sent = await promptSession(sessionId, message, promptMode);
    if (sent && managedSessions.has(sessionId)) {
      void reportState(sessionId, { runtimeStatus: 'running', pendingInput: '', lastError: '' });
    }
  }

  async function handleCancelSession(payload) {
    const sessionId = readString(payload?.session_id);
    if (!sessionId) {
      log.warn('[taskhub-bridge] cancel_session ignored: session_id missing');
      return;
    }
    await cancelSession(sessionId);
    if (payload?.remove_managed === true) {
      managedSessions.delete(sessionId);
      sessionStates.delete(sessionId);
    }
  }

  async function handleApprovalRequest(approvalRequest, next) {
    const passThrough = () => (typeof next === 'function' ? next() : undefined);
    const sessionId = extractSessionId(approvalRequest?.agent);
    const taskId = sessionId ? managedSessions.get(sessionId) : undefined;
    // Red line: never touch approvals of ordinary hand-driven sessions.
    if (!taskId || config.permissionPreset === 'danger-full-access') return passThrough();

    try {
      const result = await request('POST', `/api/v1/tasks/${encodeURIComponent(taskId)}/sandbox-approval`, {
        session_id: sessionId,
        tool_name: readString(approvalRequest?.toolName) ?? readString(approvalRequest?.tool_name) ?? null,
        reason: readString(approvalRequest?.reason) ?? null,
        call_id: readString(approvalRequest?.callId) ?? readString(approvalRequest?.call_id) ?? readString(approvalRequest?.id) ?? null,
      });
      if (!result.ok) return 'rejected';
      return result.body?.decision === 'allowed-once' ? 'allowed-once' : 'rejected';
    } catch (err) {
      log.warn(`[taskhub-bridge] sandbox-approval forwarding failed (${describeError(err)}), rejecting`);
      return 'rejected';
    }
  }

  function enqueue(eventName, payload) {
    queue = queue
      .then(async () => {
        if (stopped) return;
        if (eventName === 'launch_session') await handleLaunchSession(payload);
        else await handleWakeSession(payload);
      })
      .catch((err) => {
        log.warn(`[taskhub-bridge] ${eventName} handler failed (${describeError(err)})`);
      });
  }

  function handleFrame(frame) {
    let eventName = 'message';
    const dataLines = [];
    for (const rawLine of frame.split('\n')) {
      if (!rawLine || rawLine.startsWith(':')) continue;
      const colon = rawLine.indexOf(':');
      const field = colon === -1 ? rawLine : rawLine.slice(0, colon);
      let value = colon === -1 ? '' : rawLine.slice(colon + 1);
      if (value.startsWith(' ')) value = value.slice(1);
      if (field === 'event') eventName = value;
      else if (field === 'data') dataLines.push(value);
    }
    if (dataLines.length === 0) return;
    if (eventName !== 'launch_session' && eventName !== 'wake_session' && eventName !== 'cancel_session') return;
    let payload;
    try {
      payload = JSON.parse(dataLines.join('\n'));
    } catch (err) {
      log.warn(`[taskhub-bridge] ignored malformed ${eventName} payload`);
      return;
    }
    if (eventName === 'cancel_session') {
      // Preempt the serial queue so emergency stops and task cancellations abort runaway turns immediately.
      void handleCancelSession(payload).catch((err) => {
        log.warn(`[taskhub-bridge] cancel_session handler failed (${describeError(err)})`);
      });
      return;
    }
    enqueue(eventName, payload);
  }

  async function consumeStream(stream) {
    if (!stream || typeof stream.getReader !== 'function') return;
    const reader = stream.getReader();
    const decoder = new TextDecoder();
    let buffer = '';
    try {
      while (!stopped) {
        const { done, value } = await reader.read();
        if (done) break;
        buffer = (buffer + decoder.decode(value, { stream: true })).replace(/\r\n/g, '\n');
        let boundary = buffer.indexOf('\n\n');
        while (boundary !== -1) {
          const frame = buffer.slice(0, boundary);
          buffer = buffer.slice(boundary + 2);
          handleFrame(frame);
          boundary = buffer.indexOf('\n\n');
        }
      }
    } finally {
      try {
        await reader.cancel();
      } catch (err) {
        // Already aborted by disposal or by the peer: nothing left to release.
      }
    }
  }

  async function subscribeOnce() {
    const token = readToken();
    if (!token) return false;

    const controller = new AbortController();
    const onLifetimeAbort = () => controller.abort(new Error('bridge disposed'));
    lifetime.signal.addEventListener('abort', onLifetimeAbort, { once: true });
    let established = false;
    try {
      const response = await fetch(`${config.serverUrl}/api/v1/events/launcher`, {
        method: 'GET',
        headers: {
          authorization: `Bearer ${token}`,
          accept: 'text/event-stream',
          'cache-control': 'no-cache',
        },
        signal: controller.signal,
      });
      if (!response.ok) {
        await drain(response);
        log.debug(`[taskhub-bridge] launcher stream rejected with status ${response.status}`);
        return false;
      }
      established = true;
      log.info('[taskhub-bridge] subscribed to TaskHub launcher stream');
      await hydrateManagedSessions();
      await consumeStream(response.body);
      return established;
    } catch (err) {
      if (!stopped && !lifetime.signal.aborted && !controller.signal.aborted) {
        log.debug(`[taskhub-bridge] launcher stream error (${describeError(err)})`);
      }
      return established;
    } finally {
      lifetime.signal.removeEventListener('abort', onLifetimeAbort);
      if (!controller.signal.aborted) controller.abort(new Error('stream closed'));
    }
  }

  async function runSubscription() {
    let attempt = 0;
    while (!stopped && !lifetime.signal.aborted) {
      const connected = await subscribeOnce();
      if (stopped || lifetime.signal.aborted) return;
      const delay = Math.min(
        config.reconnectMaxMs,
        config.reconnectBaseMs * 2 ** Math.min(attempt, MAX_BACKOFF_EXPONENT),
      );
      attempt = connected ? 0 : attempt + 1;
      if (delay > 0) {
        log.debug(`[taskhub-bridge] reconnecting launcher stream in ${delay}ms`);
        await sleep(delay);
      }
    }
  }

  function start() {
    const registerListener = (eventName, handler, options) => {
      if (typeof ctx?.on !== 'function') return;
      try {
        const dispose = options ? ctx.on(eventName, handler, options) : ctx.on(eventName, handler);
        if (typeof dispose === 'function') listenerDisposers.push(dispose);
      } catch (err) {
        log.debug(`[taskhub-bridge] ${eventName} listener registration failed (${describeError(err)})`);
      }
    };
    registerListener('approval/request', handleApprovalRequest, { prepend: true });
    registerListener('user-questions/request', handleUserQuestion, { prepend: true });
    registerListener('agent/status', handleAgentStatus);
    registerListener('agent/error', handleAgentError);
    registerListener('session/event', handleSessionEvent);
    ensureHeartbeat();
    runSubscription().catch((err) => {
      log.warn(`[taskhub-bridge] launcher subscription stopped (${describeError(err)})`);
    });
    return () => {
      if (stopped) return;
      stopped = true;
      for (const dispose of listenerDisposers.splice(0)) {
        try {
          dispose();
        } catch (err) {
          log.debug(`[taskhub-bridge] listener disposal failed (${describeError(err)})`);
        }
      }
      stopHeartbeat();
      managedSessions.clear();
      sessionStates.clear();
      stateQueues.clear();
      lifetime.abort(new Error('bridge disposed'));
    };
  }

  if (typeof ctx?.effect === 'function') {
    ctx.effect(start);
  } else {
    start();
    log.warn('[taskhub-bridge] host has no ctx.effect(); resources are released on process exit only');
  }
}

/**
 * Soft host-service lookup: headless compositions and mocked hosts may lack any service.
 */
function softService(ctx, serviceName, log) {
  if (!ctx || typeof ctx.get !== 'function') return undefined;
  try {
    return ctx.get(serviceName) ?? undefined;
  } catch (err) {
    log.debug(`[taskhub-bridge] ctx.get(${serviceName}) failed (${describeError(err)})`);
    return undefined;
  }
}

function softCall(label, fn, log) {
  try {
    return fn();
  } catch (err) {
    log.debug(`[taskhub-bridge] ${label} failed (${describeError(err)})`);
    return undefined;
  }
}

function settle(value, label, log) {
  if (value && typeof value.then === 'function') {
    value.then(undefined, (err) => {
      log.debug(`[taskhub-bridge] ${label} rejected (${describeError(err)})`);
    });
  }
  return value;
}

function resolveSessionHandle(ctx, sessionId, log) {
  const sessions = softService(ctx, 'sessions', log);
  if (typeof sessions?.get === 'function') {
    const found = softCall('sessions.get', () => sessions.get(sessionId), log);
    if (found) return found;
  }
  const agents = softService(ctx, 'agents', log);
  if (typeof agents?.get === 'function') {
    const agent = softCall('agents.get', () => agents.get(sessionId), log);
    if (agent?.session) return agent.session;
  }
  return { id: sessionId };
}

function setPermissionPreset(ctx, session, preset, log) {
  const permissionPresets = softService(ctx, 'permissionPresets', log);
  if (typeof permissionPresets?.set !== 'function') {
    log.warn('[taskhub-bridge] permissionPresets unavailable, host default sandbox policy applies');
    return;
  }
  settle(
    softCall('permissionPresets.set', () => permissionPresets.set(session, preset), log),
    'permissionPresets.set',
    log,
  );
}

function renameSession(ctx, session, title, log) {
  const sessionTitle = softService(ctx, 'sessionTitle', log);
  if (typeof sessionTitle?.rename !== 'function') return;
  settle(
    softCall('sessionTitle.rename', () => sessionTitle.rename(session, title), log),
    'sessionTitle.rename',
    log,
  );
}

/** Mirrors the three host shapes of a session handle: agent id, session id, or session header id. */
function extractSessionId(agent) {
  const candidates = [agent?.id, agent?.session?.id, agent?.session?.header?.id];
  for (const candidate of candidates) {
    const value = readString(candidate);
    if (value) return value;
  }
  return undefined;
}

/** Untrusted-input guard: only non-empty strings survive. */
function readString(value) {
  if (typeof value !== 'string') return undefined;
  const trimmed = value.trim();
  return trimmed ? trimmed : undefined;
}

async function drain(response) {
  try {
    await response.text();
  } catch (err) {
    // Body already closed by the peer: the connection is released either way.
  }
}

function describeError(err) {
  const code = err?.code ?? err?.name ?? 'Error';
  const message = typeof err?.message === 'string' ? err.message : '';
  return message ? `${code}: ${message}` : String(code);
}

/** Keep at most `max` UTF-16 chars, optionally keeping the tail (assistant excerpt). */
function truncateText(value, max, fromTail = false) {
  const text = typeof value === 'string' ? value : '';
  if (text.length <= max) return text;
  return fromTail ? text.slice(-max) : text.slice(0, max);
}

/** Flatten host error values into one bounded human-readable line. */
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

/** Parse `answers_json` (array or JSON string) into host AskUserQuestionAnswer items. */
function answersFromQuestion(question, rawQuestions) {
  const parsed = parseAnswersJson(question?.answers_json);
  if (parsed) return parsed;
  const answerText = readString(question?.answer_text);
  if (!answerText) return null;
  const questions = Array.isArray(rawQuestions) ? rawQuestions : [];
  const answers = [];
  questions.forEach((item, index) => {
    const id = readString(item?.id) ?? `q${index + 1}`;
    answers.push({ id, selected: [], custom: answerText });
  });
  if (!answers.length) answers.push({ id: 'q1', selected: [], custom: answerText });
  return answers;
}

function parseAnswersJson(raw) {
  let list = raw;
  if (typeof raw === 'string') {
    if (!raw.trim()) return null;
    try {
      list = JSON.parse(raw);
    } catch (err) {
      return null;
    }
  }
  if (!Array.isArray(list) || !list.length) return null;
  const normalized = [];
  for (const item of list) {
    if (!item || typeof item !== 'object') continue;
    const id = readString(item.id);
    if (!id) continue;
    const selected = Array.isArray(item.selected)
      ? item.selected.filter((value) => typeof value === 'string')
      : [];
    const custom = typeof item.custom === 'string' && item.custom ? item.custom : '';
    normalized.push(custom ? { id, selected, custom } : { id, selected });
  }
  return normalized.length ? normalized : null;
}

function normalizeWorkspacePath(raw) {
  const text = readString(raw);
  if (!text) return '';
  try {
    return path.resolve(text);
  } catch (err) {
    return text;
  }
}

function canonicalWorkspacePath(raw) {
  const resolved = normalizeWorkspacePath(raw);
  if (!resolved) return '';
  try {
    return fs.realpathSync(resolved);
  } catch (err) {
    return resolved;
  }
}

function workspacePathMatches(left, right, platform = process.platform) {
  if (!left || !right) return false;
  const fold = (value) => {
    const trimmed = value.replace(/[\\/]+$/, '') || value;
    return platform === 'win32' ? trimmed.toLowerCase() : trimmed;
  };
  const normalizedLeft = normalizeWorkspacePath(left);
  const normalizedRight = normalizeWorkspacePath(right);
  if (fold(normalizedLeft) === fold(normalizedRight)) return true;
  return fold(canonicalWorkspacePath(normalizedLeft)) === fold(canonicalWorkspacePath(normalizedRight));
}

/**
 * Reuse an existing host workspace anchored to the main repository; only create a new one
 * when no matching anchor exists (or the host has no workspaceRegistry.list).
 */
async function resolveLaunchWorkspace(registry, targetPath, log) {
  if (registry && typeof registry.list === 'function') {
    let listed;
    try {
      listed = await registry.list();
    } catch (err) {
      log.debug(`[taskhub-bridge] workspaceRegistry.list failed (${describeError(err)})`);
      listed = null;
    }
    const items = Array.isArray(listed)
      ? listed
      : (Array.isArray(listed?.workspaces) ? listed.workspaces : []);
    for (const item of items) {
      const candidate = readString(item?.path) ?? readString(item?.root) ?? readString(item?.cwd);
      if (candidate && workspacePathMatches(candidate, targetPath)) return item;
    }
  }
  if (typeof registry?.create !== 'function') {
    log.warn('[taskhub-bridge] workspaceRegistry.create unavailable, sibling conversation not opened');
    return null;
  }
  return registry.create(targetPath);
}

/**
 * `~` expansion plus `TASKHUB_HOME` override of the default `~/.taskhub` root.
 */
export function resolveTokenPath(rawPath, env = process.env) {
  const homeDir = os.homedir();
  const raw = typeof rawPath === 'string' && rawPath.trim() ? rawPath.trim() : DEFAULT_TOKEN_PATH;
  const taskhubHome = typeof env?.TASKHUB_HOME === 'string' ? env.TASKHUB_HOME.trim() : '';
  const isDefaultRoot = raw === DEFAULT_TOKEN_PATH || raw === '~/.taskhub' || raw.startsWith('~/.taskhub/') || raw.startsWith('~/.taskhub\\');
  if (taskhubHome && isDefaultRoot) {
    const relative = raw.replace(/^~[\\/]\.taskhub[\\/]?/, '');
    return path.resolve(taskhubHome, relative || 'executor.token');
  }
  if (raw === '~') return homeDir;
  if (raw.startsWith('~/') || raw.startsWith('~\\')) return path.resolve(homeDir, raw.slice(2));
  return path.resolve(raw);
}

function normalizeConfig(patch) {
  const merged = {
    ...DEFAULT_CONFIG,
    ...readConfigObject(patch),
  };
  const preset = typeof merged.permissionPreset === 'string' && merged.permissionPreset.trim()
    ? merged.permissionPreset.trim()
    : DEFAULT_CONFIG.permissionPreset;
  const base = positiveInteger(merged.reconnectBaseMs, DEFAULT_CONFIG.reconnectBaseMs);
  const max = Math.max(base, positiveInteger(merged.reconnectMaxMs, DEFAULT_CONFIG.reconnectMaxMs));
  return {
    enabled: merged.enabled !== false,
    serverUrl: normalizeServerUrl(merged.serverUrl),
    tokenPath: typeof merged.tokenPath === 'string' && merged.tokenPath.trim() ? merged.tokenPath.trim() : DEFAULT_TOKEN_PATH,
    permissionPreset: preset,
    reconnectBaseMs: base,
    reconnectMaxMs: max,
    heartbeatMs: positiveInteger(merged.heartbeatMs, DEFAULT_CONFIG.heartbeatMs),
    questionPollMs: positiveInteger(merged.questionPollMs, DEFAULT_CONFIG.questionPollMs),
    questionTimeoutMs: positiveInteger(merged.questionTimeoutMs, DEFAULT_CONFIG.questionTimeoutMs),
  };
}

function readConfigObject(value) {
  return value && typeof value === 'object' && !Array.isArray(value) ? value : {};
}

function positiveInteger(value, fallback) {
  return typeof value === 'number' && Number.isFinite(value) && value > 0 ? Math.floor(value) : fallback;
}

function normalizeServerUrl(raw) {
  if (typeof raw !== 'string') return null;
  const trimmed = raw.trim().replace(/\/+$/, '');
  if (!/^https?:\/\/[^\s]+$/i.test(trimmed)) return null;
  return trimmed;
}

function createLogger(ctx) {
  const logger = ctx?.logger;
  const emit = (level, message) => {
    try {
      const fn = logger?.[level];
      if (typeof fn === 'function') fn.call(logger, message);
    } catch (err) {
      // Logging must never break the bridge.
    }
  };
  return {
    info: (message) => emit('info', message),
    warn: (message) => emit('warn', message),
    debug: (message) => emit('debug', message),
    error: (message) => emit('error', message),
  };
}
