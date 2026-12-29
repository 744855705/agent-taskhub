/**
 * taskhub-executor-sdk — shared TaskHub executor protocol engine.
 *
 * One interface (ExecutorAdapter) drives the whole generic TaskHub client side:
 *   token read -> executor registration -> targeted launcher SSE -> launch/wake/cancel
 *   -> session-state telemetry/heartbeat -> managed question polling -> idempotent dispose.
 *
 * Runtime dependencies: Node >= 20 built-ins only.
 */
import { execFileSync } from 'node:child_process';
import { randomUUID } from 'node:crypto';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';

import {
  MAX_HELPER_CALLBACK_BYTES,
  archiveHelperSession,
  buildHelperPrompt,
  formatHelperSessionTitle,
  isSensitivePath,
  normalizeHelperResult,
  validateHelperExecutor,
  validateHelperSessionArchiver,
} from './helper.js';

export {
  archiveHelperSession,
  buildHelperPrompt,
  formatHelperSessionTitle,
  isSensitivePath,
  normalizeHelperResult,
  validateHelperExecutor,
  validateHelperSessionArchiver,
};

/** Default TaskHub daemon origin. */
export const DEFAULT_SERVER_URL = 'http://127.0.0.1:7420';

/** Default session-state heartbeat interval in milliseconds. */
export const DEFAULT_HEARTBEAT_MS = 30_000;

const DEFAULT_TOKEN_PATH = '~/.taskhub-agent/credentials/bridge-executor.json';
const DEFAULT_RECONNECT_BASE_MS = 1000;
const DEFAULT_RECONNECT_MAX_MS = 5_000;
const DEFAULT_QUESTION_POLL_MS = 1000;
const DEFAULT_QUESTION_TIMEOUT_MS = 300_000;
const REQUEST_TIMEOUT_MS = 15_000;
const MAX_BACKOFF_EXPONENT = 20;
const MAX_EXCERPT_CHARS = 600;
const TERMINAL_TASK_STATUSES = new Set(['done', 'cancelled']);

/**
 * Probe the executor host's git commit identity (user.name / user.email) from
 * TASKHUB_GIT_USER_NAME / TASKHUB_GIT_USER_EMAIL or `git config --get`.
 * Never synthesizes a fake fallback identity.
 */
export function detectHostGitIdentity(env = process.env) {
  const sourceEnv = env && typeof env === 'object' ? env : process.env;
  const envName = readString(sourceEnv.TASKHUB_GIT_USER_NAME) ?? '';
  const envEmail = readString(sourceEnv.TASKHUB_GIT_USER_EMAIL) ?? '';
  const readGitConfig = (key) => {
    try {
      const out = execFileSync('git', ['config', '--get', key], {
        encoding: 'utf8',
        timeout: 2000,
        stdio: ['ignore', 'pipe', 'ignore'],
        env: sourceEnv,
      });
      return readString(out) ?? '';
    } catch {
      return '';
    }
  };
  const cfgName = readGitConfig('user.name');
  const cfgEmail = readGitConfig('user.email');
  const name = envName || cfgName;
  const email = envEmail || cfgEmail;
  const configured = Boolean(name && email);
  const source = configured ? (envName || envEmail ? 'env' : 'git_config') : '';
  return { configured, name, email, source };
}

function normalizeGitIdentity(raw) {
  if (!raw || typeof raw !== 'object') return null;
  const name = readString(raw.name) ?? '';
  const email = readString(raw.email) ?? '';
  const configured = Boolean((raw.configured !== false) && name && email);
  const source = configured ? (readString(raw.source) ?? 'override') : '';
  return { configured, name, email, source };
}

/**
 * Validate an ExecutorAdapter at the contract boundary.
 * Throws TypeError on missing/malformed required fields; returns the same adapter when valid.
 */
export function validateAdapter(adapter) {
  if (!adapter || typeof adapter !== 'object' || Array.isArray(adapter)) {
    throw new TypeError('ExecutorAdapter must be an object');
  }
  for (const field of ['id', 'displayName', 'kind']) {
    if (typeof adapter[field] !== 'string' || !adapter[field].trim()) {
      throw new TypeError(`ExecutorAdapter.${field} must be a non-empty string`);
    }
  }
  if (adapter.profile !== undefined && typeof adapter.profile !== 'string') {
    throw new TypeError('ExecutorAdapter.profile must be a string when provided');
  }
  const capabilities = adapter.capabilities;
  if (!capabilities || typeof capabilities !== 'object' || Array.isArray(capabilities)) {
    throw new TypeError('ExecutorAdapter.capabilities must be an object');
  }
  for (const field of ['autoSession', 'steer', 'interrupt', 'questionModal']) {
    if (typeof capabilities[field] !== 'boolean') {
      throw new TypeError(`ExecutorAdapter.capabilities.${field} must be a boolean`);
    }
  }
  for (const field of ['createSession', 'sendMessage', 'cancelTurn', 'subscribeEvents']) {
    if (typeof adapter[field] !== 'function') {
      throw new TypeError(`ExecutorAdapter.${field} must be a function`);
    }
  }
  for (const field of ['disposeSession', 'handleQuestion', 'onManagedSessionChange']) {
    if (adapter[field] !== undefined && typeof adapter[field] !== 'function') {
      throw new TypeError(`ExecutorAdapter.${field} must be a function when provided`);
    }
  }
  return adapter;
}

/**
 * Create the generic TaskHub bridge runtime backed by one ExecutorAdapter.
 */
export function createBridgeRuntime(adapter, config = {}) {
  validateAdapter(adapter);
  const runtimeConfig = normalizeRuntimeConfig(config, adapter);
  const log = createLogger(runtimeConfig.logger);
  const instanceId = runtimeConfig.instanceId;
  const managedSessions = new Map();
  const sessionStates = new Map();
  const stateQueues = new Map();
  let heartbeatTimer = null;
  let modelSyncTimer = null;
  let lastRegisteredModelsKey = null;
  let registerInFlight = null;
  const lifetime = new AbortController();
  let stopped = false;
  let started = false;
  let stopFn = null;
  let tokenWarned = false;
  let queue = Promise.resolve();
  let adapterUnsubscribe = null;
  let subscriptionTask = null;
  let disposePromise = null;
  const helperExecutor = runtimeConfig.helperExecutor;
  const helperMaxConcurrency = runtimeConfig.helperMaxConcurrency;
  const helperRuns = new Map();
  const activeHelperTasks = new Set();

  function readToken() {
    try {
      const raw = fs.readFileSync(runtimeConfig.tokenPath, 'utf8').trim();
      if (!raw) {
        return null;
      }
      if (raw.startsWith('{')) {
        const parsed = JSON.parse(raw);
        const tok = readString(parsed?.node_token ?? parsed?.token);
        if (tok) {
          tokenWarned = false;
          return tok;
        }
        return null;
      }
      tokenWarned = false;
      return raw;
    } catch {
      return null;
    }
  }

  function writeNodeToken(token, nodeId) {
    try {
      fs.mkdirSync(path.dirname(runtimeConfig.tokenPath), { recursive: true, mode: 0o700 });
      const payload = JSON.stringify({
        node_id: nodeId,
        agent_id: adapter.id,
        role: 'executor',
        server_url: runtimeConfig.serverUrl,
        node_token: token,
        updated_at: new Date().toISOString(),
      }, null, 2) + '\n';
      fs.writeFileSync(runtimeConfig.tokenPath, payload, { mode: 0o600 });
      tokenWarned = false;
    } catch (err) {
      log.warn(`[taskhub-bridge] failed to persist node token to ${runtimeConfig.tokenPath}: ${describeError(err)}`);
    }
  }

  function clearStoredToken() {
    try {
      fs.rmSync(runtimeConfig.tokenPath, { force: true });
    } catch {
      // ignore
    }
  }

  /**
   * Register this executor as an unauthorized node via POST /api/v1/nodes/hello
   * and wait on Channel A SSE (/api/v1/nodes/pending/stream) until an admin
   * clicks Approve in the TaskHub console (or issues a Node Token).
   */
  async function waitForNodeAuthorization() {
    const nodeId = `node-${adapter.id}`;
    const helloBody = {
      node_id: nodeId,
      role: 'executor',
      host_app: adapter.kind || 'executor',
      agent_id: adapter.id,
      hostname: os.hostname(),
      protocol_version: 'v1',
    };
    let pendingToken = '';
    try {
      const res = await fetch(`${runtimeConfig.serverUrl}/api/v1/nodes/hello`, {
        method: 'POST',
        headers: { 'content-type': 'application/json' },
        body: JSON.stringify(helloBody),
        signal: lifetime.signal,
      });
      if (!res.ok) {
        await drain(res);
        return false;
      }
      const data = await res.json();
      pendingToken = readString(data?.pending_token) ?? '';
      if (!pendingToken) return false;
      log.info(`[taskhub-bridge] node ${nodeId} registered as pending; waiting for admin approval in TaskHub console`);
    } catch (err) {
      if (!stopped && !lifetime.signal.aborted) {
        log.debug(`[taskhub-bridge] nodes/hello failed (${describeError(err)})`);
      }
      return false;
    }

    const controller = new AbortController();
    const onLifetimeAbort = () => controller.abort(new Error('bridge disposed'));
    lifetime.signal.addEventListener('abort', onLifetimeAbort, { once: true });
    try {
      const streamRes = await fetch(
        `${runtimeConfig.serverUrl}/api/v1/nodes/pending/stream?node_id=${encodeURIComponent(nodeId)}`,
        {
          method: 'GET',
          headers: {
            authorization: `Bearer ${pendingToken}`,
            accept: 'text/event-stream',
            'cache-control': 'no-cache',
          },
          signal: controller.signal,
        },
      );
      if (!streamRes.ok || !streamRes.body) {
        await drain(streamRes);
        return false;
      }
      const reader = streamRes.body.getReader();
      const decoder = new TextDecoder();
      let buf = '';
      try {
        while (!stopped && !lifetime.signal.aborted) {
          const { done, value } = await reader.read();
          if (done) break;
          buf = (buf + decoder.decode(value, { stream: true })).replace(/\r\n/g, '\n');
          let sep = buf.indexOf('\n\n');
          while (sep !== -1) {
            const frame = buf.slice(0, sep);
            buf = buf.slice(sep + 2);
            let eventName = '';
            const dataLines = [];
            for (const line of frame.split('\n')) {
              if (line.startsWith('event:')) eventName = line.slice(6).trim();
              else if (line.startsWith('data:')) dataLines.push(line.slice(5).trim());
            }
            if (eventName === 'node_authorized' && dataLines.length > 0) {
              const payload = JSON.parse(dataLines.join('\n'));
              const tok = readString(payload?.node_token ?? payload?.token);
              if (tok) {
                writeNodeToken(tok, nodeId);
                try {
                  await fetch(`${runtimeConfig.serverUrl}/api/v1/nodes/${encodeURIComponent(nodeId)}/confirm`, {
                    method: 'POST',
                    headers: {
                      authorization: `Bearer ${tok}`,
                      'content-type': 'application/json',
                    },
                    body: JSON.stringify({ fingerprint: payload?.fingerprint || '' }),
                    signal: lifetime.signal,
                  });
                } catch {
                  // best effort confirm
                }
                log.info(`[taskhub-bridge] node ${nodeId} authorized; connecting with Node Token`);
                return true;
              }
            }
            sep = buf.indexOf('\n\n');
          }
        }
      } finally {
        try { await reader.cancel(); } catch {}
      }
      return false;
    } catch (err) {
      if (!stopped && !lifetime.signal.aborted && !controller.signal.aborted) {
        log.debug(`[taskhub-bridge] pending/stream closed (${describeError(err)})`);
      }
      return false;
    } finally {
      lifetime.signal.removeEventListener('abort', onLifetimeAbort);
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

  /**
   * Authenticated JSON call against the TaskHub daemon.
   * Never throws: transport failures degrade to { ok: false } so callers stay alive.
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
      const response = await fetch(`${runtimeConfig.serverUrl}${pathname}`, {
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

  function ensureSessionState(sessionId) {
    let state = sessionStates.get(sessionId);
    if (!state) {
      state = { runtimeStatus: 'unknown', pendingInput: '', excerpt: '', lastError: '', usage: null };
      sessionStates.set(sessionId, state);
    }
    return state;
  }

  /**
   * Update the in-memory runtime snapshot and enqueue POST /session-state.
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
    if (state.usage) {
      payload.usage = {
        input_tokens: state.usage.inputTokens,
        output_tokens: state.usage.outputTokens,
        cached_input_tokens: state.usage.cachedInputTokens,
      };
    }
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
          void reportState(sessionId);
        }
      }
      if (typeof adapter.listModels === 'function') {
        void refreshRegistration({ onlyIfChanged: true });
      }
    }, runtimeConfig.heartbeatMs);
    if (typeof heartbeatTimer.unref === 'function') heartbeatTimer.unref();
  }

  function stopHeartbeat() {
    if (modelSyncTimer) {
      clearTimeout(modelSyncTimer);
      modelSyncTimer = null;
    }
    if (!heartbeatTimer) return;
    clearInterval(heartbeatTimer);
    heartbeatTimer = null;
  }

  function scheduleDelayedModelSync() {
    if (stopped || lifetime.signal.aborted || typeof adapter.listModels !== 'function') return;
    if (modelSyncTimer) clearTimeout(modelSyncTimer);
    modelSyncTimer = setTimeout(() => {
      modelSyncTimer = null;
      if (stopped || lifetime.signal.aborted) return;
      void refreshRegistration({ onlyIfChanged: true });
    }, 1500);
    if (typeof modelSyncTimer.unref === 'function') modelSyncTimer.unref();
  }

  function notifyManaged(sessionId, taskId) {
    const hook = adapter.onManagedSessionChange;
    if (typeof hook !== 'function') return;
    try {
      const result = hook.call(adapter, sessionId, taskId);
      if (result && typeof result.then === 'function') {
        result.catch((err) => log.debug(`[taskhub-bridge] onManagedSessionChange(${sessionId}) failed (${describeError(err)})`));
      }
    } catch (err) {
      log.debug(`[taskhub-bridge] onManagedSessionChange(${sessionId}) failed (${describeError(err)})`);
    }
  }

  function setManagedSession(sessionId, taskId) {
    const previous = managedSessions.get(sessionId);
    managedSessions.set(sessionId, taskId);
    return previous !== taskId;
  }

  function markManaged(sessionId, taskId) {
    if (!sessionId || !taskId) return;
    if (setManagedSession(sessionId, taskId)) notifyManaged(sessionId, taskId);
  }

  function unmarkManaged(sessionId) {
    const had = managedSessions.delete(sessionId);
    sessionStates.delete(sessionId);
    if (had) notifyManaged(sessionId, null);
  }

  async function hydrateManagedSessions() {
    const result = await request('GET', '/api/v1/tasks');
    if (!result.ok) return;
    const tasks = Array.isArray(result.body?.tasks) ? result.body.tasks : [];
    for (const task of tasks) {
      const taskId = readString(task?.task_id);
      const sessionId = readString(task?.session_id);
      if (!taskId || !sessionId) continue;
      const targetExecutor = readString(task?.target_executor);
      const assignedExecutor = readString(task?.executor);
      if (targetExecutor && targetExecutor !== adapter.id) continue;
      if (assignedExecutor && assignedExecutor !== adapter.id) continue;
      const status = readString(task?.status);
      if (status && TERMINAL_TASK_STATUSES.has(status)) continue;
      if (!managedSessions.has(sessionId)) markManaged(sessionId, taskId);
      // Reconnect sync: immediately re-report already-running sessions so stale
      // disconnected/stalled flags clear right away instead of waiting for the next heartbeat.
      const local = sessionStates.get(sessionId);
      if (local && local.runtimeStatus === 'running') {
        void reportState(sessionId, { runtimeStatus: 'running', pendingInput: '', lastError: '' });
      }
    }
  }

  function handleAdapterEvent(event) {
    if (stopped || lifetime.signal.aborted) return;
    if (!event || typeof event !== 'object') return;
    const sessionId = readString(event.sessionId) ?? readString(event.session_id);
    if (!sessionId || !managedSessions.has(sessionId)) return;
    switch (event.type) {
      case 'status': {
        const status = event.status === 'running' || event.status === 'idle' ? event.status : null;
        if (!status) return;
        const overrides = { runtimeStatus: status, pendingInput: '' };
        if (status === 'running') overrides.lastError = '';
        void reportState(sessionId, overrides);
        return;
      }
      case 'excerpt': {
        const state = ensureSessionState(sessionId);
        const raw = typeof event.text === 'string' ? event.text : '';
        const excerpt = raw ? truncateText(raw, MAX_EXCERPT_CHARS, true) : '';
        const excerptChanged = Boolean(excerpt && excerpt !== state.excerpt);
        if (excerpt) state.excerpt = excerpt;
        if (state.runtimeStatus !== 'running' || excerptChanged) {
          void reportState(sessionId, { runtimeStatus: 'running', pendingInput: '', lastError: '' });
        }
        return;
      }
      case 'error': {
        const raw = typeof event.message === 'string' && event.message.trim()
          ? event.message.trim()
          : summarizeError(event.error ?? event);
        const errorText = truncateText(raw || 'agent error', MAX_EXCERPT_CHARS);
        void reportState(sessionId, { runtimeStatus: 'error', pendingInput: '', lastError: errorText });
        return;
      }
      case 'turn_error': {
        const raw = typeof event.message === 'string' && event.message.trim()
          ? event.message.trim()
          : summarizeError(event.error ?? event);
        if (!raw) return;
        ensureSessionState(sessionId).lastError = truncateText(raw, MAX_EXCERPT_CHARS);
        return;
      }
      case 'question': {
        void reportState(sessionId, { runtimeStatus: 'waiting_question', pendingInput: 'question' });
        return;
      }
      case 'usage': {
        const usage = normalizeUsageEvent(event);
        if (!usage) return;
        ensureSessionState(sessionId).usage = usage;
        void reportState(sessionId);
        return;
      }
      default:
        return;
    }
  }

  /**
   * Intercept one host question request for a managed session and poll the TaskHub question.
   * Unmanaged sessions pass straight through to next() without telemetry.
   */
  async function handleQuestion(userQuestionRequest, next) {
    const passThrough = () => (typeof next === 'function' ? next() : undefined);
    const sessionId = extractSessionId(userQuestionRequest?.agent)
      ?? readString(userQuestionRequest?.sessionId)
      ?? readString(userQuestionRequest?.session_id);
    const taskId = sessionId ? managedSessions.get(sessionId) : undefined;
    // Red line: ordinary hand-driven sessions never touch TaskHub.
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
    const deadlineTimer = setTimeout(abortFlow, runtimeConfig.questionTimeoutMs);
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
        await sleepWithSignal(runtimeConfig.questionPollMs, flow.signal);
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

  async function collectAdapterModels() {
    if (typeof adapter.listModels !== 'function') return [];
    try {
      const raw = await adapter.listModels();
      if (!Array.isArray(raw)) return [];
      return raw
        .filter((item) => item && typeof item === 'object' && readString(item.id))
        .map((item) => ({
          id: readString(item.id),
          provider: readString(item.provider) ?? '',
          display_name: readString(item.display_name ?? item.displayName) ?? readString(item.id),
          reasoning_efforts: Array.isArray(item.reasoning_efforts ?? item.reasoningEfforts)
            ? (item.reasoning_efforts ?? item.reasoningEfforts).map((e) => readString(e)).filter(Boolean)
            : [],
          default_effort: readString(item.default_effort ?? item.defaultEffort) ?? '',
          is_default: Boolean(item.is_default ?? item.isDefault),
        }));
    } catch (err) {
      log.debug(`[taskhub-bridge] adapter.listModels failed (${describeError(err)})`);
      return [];
    }
  }

  async function resolveGitIdentity() {
    if (config && config.gitIdentity !== undefined) {
      if (config.gitIdentity === null) return null;
      return normalizeGitIdentity(config.gitIdentity);
    }
    if (typeof adapter.getGitIdentity === 'function') {
      try {
        const custom = await adapter.getGitIdentity();
        return normalizeGitIdentity(custom);
      } catch (err) {
        log.debug(`[taskhub-bridge] adapter.getGitIdentity failed (${describeError(err)})`);
      }
    }
    return detectHostGitIdentity(runtimeConfig.env);
  }

  async function registerExecutor(options = {}) {
    if (stopped || lifetime.signal.aborted) return false;
    const onlyIfChanged = options?.onlyIfChanged === true;
    const models = await collectAdapterModels();
    const gitIdentity = await resolveGitIdentity();
    const modelsKey = JSON.stringify({ models, gitIdentity });
    if (onlyIfChanged && lastRegisteredModelsKey !== null && modelsKey === lastRegisteredModelsKey) {
      return true;
    }
    const capabilities = {
      auto_session: adapter.capabilities.autoSession,
      steer: adapter.capabilities.steer,
      interrupt: adapter.capabilities.interrupt,
      question_modal: adapter.capabilities.questionModal,
    };
    if (helperExecutor) capabilities.helper = true;
    const profile = readString(adapter.profile);
    const regPayload = {
      executor_id: adapter.id,
      display_name: adapter.displayName,
      kind: adapter.kind,
      capabilities,
    };
    if (profile) {
      regPayload.profile = profile;
    }
    if (models.length > 0) {
      regPayload.models = models;
    }
    if (gitIdentity) {
      regPayload.git_identity = gitIdentity;
    }
    const result = await request('POST', '/api/v1/executors/register', regPayload);
    if (result.status === 404) return true;
    if (result.ok) {
      if (models.length > 0) {
        lastRegisteredModelsKey = modelsKey;
      } else {
        // Keep lastRegisteredModelsKey cleared while empty so delayed mounts or later heartbeats retry.
        lastRegisteredModelsKey = null;
        if (typeof adapter.listModels === 'function' && !onlyIfChanged) {
          // Async host providers (e.g. DSH llm adapters) often finish mounting shortly after bridge startup.
          scheduleDelayedModelSync();
        }
      }
      return true;
    }
    lastRegisteredModelsKey = null;
    if (result.status !== 0) {
      log.debug(`[taskhub-bridge] executor registration failed with status ${result.status}`);
    }
    return false;
  }

  function refreshRegistration(options = {}) {
    if (stopped || lifetime.signal.aborted) return Promise.resolve();
    if (registerInFlight) {
      return registerInFlight.then(() => registerExecutor(options), () => registerExecutor(options));
    }
    registerInFlight = registerExecutor(options).finally(() => {
      registerInFlight = null;
    });
    return registerInFlight;
  }

  async function handleLaunchSession(payload) {
    const taskId = readString(payload?.task_id);
    const worktreePath = readString(payload?.worktree_path);
    const title = readString(payload?.title) ?? '';
    const prompt = typeof payload?.prompt === 'string' ? payload.prompt : '';
    if (!taskId || !worktreePath) {
      log.warn('[taskhub-bridge] launch_session ignored: task_id or worktree_path missing');
      return;
    }

    const lease = await request(
      'POST',
      `/api/v1/tasks/${encodeURIComponent(taskId)}/launch-lease`,
      { instance_id: instanceId, executor_id: adapter.id },
    );
    if (!lease.ok) {
      // 409 means another Web/Desktop instance already owns this task: skip silently.
      log.debug(`[taskhub-bridge] launch lease for ${taskId} not acquired (status ${lease.status})`);
      return;
    }
    if (stopped) return;

    let created;
    try {
      const createReq = {
        taskId,
        groupId: readString(payload?.group_id) ?? '',
        title,
        repoPath: readString(payload?.repo_path) ?? worktreePath,
        worktreePath,
        prompt,
      };
      const targetModel = readString(payload?.target_model);
      const targetProvider = readString(payload?.target_model_provider);
      const targetEffort = readString(payload?.target_reasoning_effort);
      const gitUserName = readString(payload?.git_user_name);
      const gitUserEmail = readString(payload?.git_user_email);
      if (targetModel) createReq.model = targetModel;
      if (targetProvider) createReq.modelProvider = targetProvider;
      if (targetEffort) createReq.reasoningEffort = targetEffort;
      if (gitUserName) createReq.gitUserName = gitUserName;
      if (gitUserEmail) createReq.gitUserEmail = gitUserEmail;
      created = await adapter.createSession(createReq);
    } catch (err) {
      log.warn(`[taskhub-bridge] adapter.createSession for ${taskId} failed (${describeError(err)}), sibling conversation not opened`);
      return;
    }
    const sessionId = readString(created?.sessionId);
    if (!sessionId) {
      log.warn(`[taskhub-bridge] adapter.createSession returned no sessionId for ${taskId}`);
      return;
    }
    if (stopped) return;

    const managedChanged = setManagedSession(sessionId, taskId);
    await request('POST', `/api/v1/tasks/${encodeURIComponent(taskId)}/session-bound`, {
      session_id: sessionId,
      instance_id: instanceId,
    });
    if (managedChanged && !stopped) notifyManaged(sessionId, taskId);
  }

  async function handleWakeSession(payload) {
    const sessionId = readString(payload?.session_id);
    const taskId = readString(payload?.task_id);
    const message = typeof payload?.message === 'string' ? payload.message : '';
    if (!sessionId || !message) {
      log.warn('[taskhub-bridge] wake_session ignored: session_id or message missing');
      return;
    }
    if (taskId && !managedSessions.has(sessionId)) markManaged(sessionId, taskId);
    if (!managedSessions.has(sessionId)) {
      log.warn(`[taskhub-bridge] wake_session for ${sessionId} has no task_id; approval forwarding stays off`);
    }
    if (payload?.interrupt === true) {
      // Architect explicitly judged the active turn is deadlocked/stuck: force-abort the current
      // turn first; a cold/already-idle session is tolerated so the follow-up prompt still delivers.
      try {
        await adapter.cancelTurn({ sessionId });
      } catch (err) {
        log.debug(`[taskhub-bridge] adapter.cancelTurn(${sessionId}) failed (${describeError(err)})`);
      }
    }
    // Wake/architect messages must steer into the running turn at the next step boundary
    // instead of queuing behind a long-running turn; when idle, steer starts a turn directly.
    const mode = payload?.prompt_mode === 'queue' ? 'queue' : 'steer';
    let sent;
    try {
      sent = await adapter.sendMessage({ sessionId, message, mode });
    } catch (err) {
      log.warn(`[taskhub-bridge] adapter.sendMessage(${sessionId}) failed (${describeError(err)})`);
      return;
    }
    if (sent !== false && managedSessions.has(sessionId)) {
      void reportState(sessionId, { runtimeStatus: 'running', pendingInput: '', lastError: '' });
    }
  }

  async function handleCancelSession(payload) {
    const sessionId = readString(payload?.session_id);
    if (!sessionId) {
      log.warn('[taskhub-bridge] cancel_session ignored: session_id missing');
      return;
    }
    try {
      await adapter.cancelTurn({ sessionId });
    } catch (err) {
      log.debug(`[taskhub-bridge] adapter.cancelTurn(${sessionId}) failed (${describeError(err)})`);
    }
    if (payload?.remove_managed === true) {
      unmarkManaged(sessionId);
      if (typeof adapter.disposeSession === 'function') {
        try {
          await adapter.disposeSession({ sessionId });
        } catch (err) {
          log.debug(`[taskhub-bridge] adapter.disposeSession(${sessionId}) failed (${describeError(err)})`);
        }
      }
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

  function normalizeHelperFrameRequest(payload) {
    if (!payload || typeof payload !== 'object' || Array.isArray(payload)) return null;
    const runId = readString(payload.run_id) ?? readString(payload.runId);
    if (!runId) return null;
    const model = readString(payload.model) ?? readString(payload.model_id) ?? readString(payload.modelId) ?? '';
    const provider = readString(payload.model_provider) ?? readString(payload.provider) ?? readString(payload.providerId) ?? '';
    const timeoutSec = positiveNumber(payload.timeout_sec ?? payload.timeoutSec);
    const timeoutMs = positiveNumber(payload.timeout_ms ?? payload.timeoutMs)
      ?? (timeoutSec ? Math.floor(timeoutSec * 1000) : undefined);
    const helperRequest = {
      runId,
      kind: readString(payload.kind) ?? 'inspect',
      execMode: readString(payload.exec_mode) ?? readString(payload.execMode) ?? 'readonly',
      prompt: typeof payload.prompt === 'string' ? payload.prompt : '',
      repoPath: readString(payload.repo_path) ?? readString(payload.repoPath) ?? '',
      worktreePath: readString(payload.worktree_path) ?? readString(payload.worktreePath) ?? '',
    };
    const architectId = readString(payload.architect_id) ?? readString(payload.architectId);
    if (architectId) helperRequest.architectId = architectId;
    const executorId = readString(payload.executor_id) ?? readString(payload.executorId);
    if (executorId) helperRequest.executorId = executorId;
    if (model) {
      helperRequest.model = model;
      helperRequest.modelId = readString(payload.model_id) ?? readString(payload.modelId) ?? model;
    }
    if (provider) {
      helperRequest.provider = provider;
      helperRequest.modelProvider = provider;
    }
    const reasoningEffort = readString(payload.reasoning_effort) ?? readString(payload.reasoningEffort);
    if (reasoningEffort) helperRequest.reasoningEffort = reasoningEffort;
    if (timeoutSec) helperRequest.timeoutSec = timeoutSec;
    if (timeoutMs) helperRequest.timeoutMs = timeoutMs;
    const claimTimeoutMs = positiveNumber(payload.claim_timeout_ms ?? payload.claimTimeoutMs);
    if (claimTimeoutMs) helperRequest.claimTimeoutMs = claimTimeoutMs;
    const groupId = readString(payload.group_id) ?? readString(payload.groupId);
    if (groupId) helperRequest.groupId = groupId;
    const taskId = readString(payload.task_id) ?? readString(payload.taskId);
    if (taskId) helperRequest.taskId = taskId;
    const createdAt = readString(payload.created_at) ?? readString(payload.createdAt);
    if (createdAt) helperRequest.createdAt = createdAt;
    const contextPaths = readStringList(
      payload.context_paths ?? payload.contextPaths ?? payload.focus_paths ?? payload.focusPaths,
    );
    if (contextPaths.length > 0) helperRequest.contextPaths = contextPaths;
    const testCommands = readStringList(payload.test_commands ?? payload.testCommands);
    if (testCommands.length > 0) helperRequest.testCommands = testCommands;
    return helperRequest;
  }

  function helperCallbackPayload(result) {
    const payload = {
      status: result.status,
      answer: result.answer,
      transcript: result.transcript.map((event) => {
        const item = { seq: event.seq, type: event.type };
        if (event.timestamp) item.timestamp = event.timestamp;
        if (event.toolName) item.tool_name = event.toolName;
        if (event.input !== undefined) item.input = event.input;
        if (event.output) item.output = event.output;
        if (event.text) item.text = event.text;
        return item;
      }),
      accessed_files: result.accessedFiles.map((file) => {
        const item = { path: file.path, root: file.root, operation: file.operation };
        if (file.lineStart) item.line_start = file.lineStart;
        if (file.lineEnd) item.line_end = file.lineEnd;
        if (file.query) item.query = file.query;
        if (file.rawId) item.raw_id = file.rawId;
        if (file.contentHash) item.content_hash = file.contentHash;
        if (file.excerpt) item.excerpt = file.excerpt;
        if (file.truncated) item.truncated = true;
        if (file.originalBytes) item.original_bytes = file.originalBytes;
        return item;
      }),
      commands: result.commands.map((command) => {
        const item = { command: command.command, exit_code: command.exitCode };
        if (command.cwd) item.cwd = command.cwd;
        if (command.durationMs) item.duration_ms = command.durationMs;
        if (command.output) item.output = command.output;
        if (command.stdout) item.stdout = command.stdout;
        if (command.stderr) item.stderr = command.stderr;
        if (command.truncated) item.truncated = true;
        if (command.rawId) item.raw_id = command.rawId;
        if (command.originalBytes) item.original_bytes = command.originalBytes;
        return item;
      }),
      raw_artifacts: result.rawArtifacts.map((artifact) => {
        const item = { id: artifact.id };
        if (artifact.kind) item.kind = artifact.kind;
        if (artifact.label) item.label = artifact.label;
        if (artifact.content) item.content = artifact.content;
        if (artifact.truncated) item.truncated = true;
        if (artifact.originalBytes) item.original_bytes = artifact.originalBytes;
        return item;
      }),
      usage: result.usage ? {
        input_tokens: result.usage.inputTokens,
        output_tokens: result.usage.outputTokens,
        cached_input_tokens: result.usage.cachedInputTokens,
        elapsed_ms: result.usage.elapsedMs,
      } : null,
      error_code: result.errorCode || '',
      error_message: result.errorMessage || '',
    };
    if (result.thinking) payload.thinking = result.thinking;
    return payload;
  }

  async function postHelperResult(runId, normalized) {
    if (stopped || lifetime.signal.aborted) return;
    const posted = await request(
      'POST',
      `/api/v1/helper/runs/${encodeURIComponent(runId)}/result`,
      helperCallbackPayload(normalized),
    );
    if (!posted.ok && posted.status !== 0) {
      log.debug(`[taskhub-bridge] helper result for ${runId} rejected with status ${posted.status}`);
    }
  }

  async function handleHelperRequest(payload) {
    if (stopped || lifetime.signal.aborted || !helperExecutor) return;
    const helperRequest = normalizeHelperFrameRequest(payload);
    if (!helperRequest) {
      log.warn('[taskhub-bridge] helper_request ignored: run_id missing');
      return;
    }
    const runId = helperRequest.runId;
    if (helperRuns.has(runId)) return;
    if (helperRuns.size >= helperMaxConcurrency) {
      const busy = normalizeHelperResult({
        status: 'error',
        answer: '',
        errorCode: 'helper_busy',
        errorMessage: `helper concurrency limit ${helperMaxConcurrency} reached`,
      });
      await postHelperResult(runId, busy);
      return;
    }
    const controller = new AbortController();
    helperRuns.set(runId, { runId, controller });
    try {
      const claim = await request(
        'POST',
        `/api/v1/helper/runs/${encodeURIComponent(runId)}/claim`,
        { instance_id: instanceId, executor_id: adapter.id },
      );
      if (claim.status === 409) {
        log.debug(`[taskhub-bridge] helper run ${runId} already claimed, skipping`);
        return;
      }
      if (!claim.ok) {
        log.debug(`[taskhub-bridge] helper claim for ${runId} failed (status ${claim.status})`);
        return;
      }
      let rawResult;
      try {
        rawResult = await helperExecutor.execute(helperRequest, {
          signal: controller.signal,
          emitEvent: (event) => {
            if (event && typeof event === 'object') {
              log.debug(`[taskhub-bridge] helper ${runId} event ${readString(event.type) ?? 'progress'}`);
            }
          },
        });
      } catch (err) {
        if (controller.signal.aborted) {
          rawResult = {
            status: 'cancelled',
            answer: '',
            errorCode: 'helper_cancelled',
            errorMessage: abortReasonText(controller.signal.reason) || 'helper cancelled',
          };
        } else {
          rawResult = {
            status: 'error',
            answer: '',
            errorCode: 'helper_runner_error',
            errorMessage: describeError(err),
          };
        }
      }
      if (
        controller.signal.aborted
        && rawResult
        && (rawResult.status === 'ok' || rawResult.status === 'needs_clarification' || !rawResult.status)
      ) {
        rawResult = {
          ...rawResult,
          status: 'cancelled',
          errorCode: rawResult.errorCode || 'helper_cancelled',
          errorMessage: rawResult.errorMessage || abortReasonText(controller.signal.reason) || 'helper cancelled',
        };
      }
      const normalized = normalizeHelperResult(rawResult, { maxTotalBytes: MAX_HELPER_CALLBACK_BYTES });
      await postHelperResult(runId, normalized);
    } finally {
      helperRuns.delete(runId);
    }
  }

  function handleHelperCancel(payload) {
    if (!payload || typeof payload !== 'object') return;
    const runId = readString(payload.run_id) ?? readString(payload.runId);
    if (!runId) return;
    const record = helperRuns.get(runId);
    if (!record) return;
    if (!record.controller.signal.aborted) {
      record.controller.abort(new Error(readString(payload.reason) ?? 'helper cancelled'));
    }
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
    const isHelperFrame = eventName === 'helper_request' || eventName === 'helper_cancel';
    if (!isHelperFrame && eventName !== 'launch_session' && eventName !== 'wake_session' && eventName !== 'cancel_session') return;
    let payload;
    try {
      payload = JSON.parse(dataLines.join('\n'));
    } catch (err) {
      log.warn(`[taskhub-bridge] ignored malformed ${eventName} payload`);
      return;
    }
    if (eventName === 'helper_cancel') {
      handleHelperCancel(payload);
      return;
    }
    if (eventName === 'helper_request') {
      const task = handleHelperRequest(payload)
        .catch((err) => {
          log.warn(`[taskhub-bridge] helper_request handler failed (${describeError(err)})`);
        })
        .finally(() => {
          activeHelperTasks.delete(task);
        });
      activeHelperTasks.add(task);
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
    let token = readToken();
    if (!token) {
      const authorized = await waitForNodeAuthorization();
      if (!authorized || stopped || lifetime.signal.aborted) return false;
      token = readToken();
      if (!token) return false;
    }

    const registered = await registerExecutor();
    if (stopped || lifetime.signal.aborted) return false;

    const controller = new AbortController();
    const onLifetimeAbort = () => controller.abort(new Error('bridge disposed'));
    lifetime.signal.addEventListener('abort', onLifetimeAbort, { once: true });
    let established = false;
    try {
      const response = await fetch(`${runtimeConfig.serverUrl}/api/v1/events/launcher?executor_id=${encodeURIComponent(adapter.id)}`, {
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
        if (response.status === 401) {
          log.warn('[taskhub-bridge] node token rejected (401/revoked); clearing stored token and re-requesting approval');
          clearStoredToken();
        } else {
          log.debug(`[taskhub-bridge] launcher stream rejected with status ${response.status}`);
        }
        return false;
      }
      established = true;
      log.info('[taskhub-bridge] subscribed to TaskHub launcher stream');
      // Only force a second registration after the SSE stream is live when the first attempt
      // did not get a server response (transient drop or restarted TaskHub). A successful first
      // registration (including legacy 404 servers) must not be duplicated.
      if (!registered) {
        lastRegisteredModelsKey = null;
        await refreshRegistration({ onlyIfChanged: false });
      }
      await hydrateManagedSessions();
      await consumeStream(response.body);
      return established;
    } catch (err) {
      if (!stopped && !lifetime.signal.aborted && !controller.signal.aborted) {
        log.debug(`[taskhub-bridge] launcher stream error (${describeError(err)})`);
      }
      return established;
    } finally {
      lastRegisteredModelsKey = null;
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
        runtimeConfig.reconnectMaxMs,
        runtimeConfig.reconnectBaseMs * 2 ** Math.min(attempt, MAX_BACKOFF_EXPONENT),
      );
      attempt = connected ? 0 : attempt + 1;
      if (delay > 0) {
        log.debug(`[taskhub-bridge] reconnecting launcher stream in ${delay}ms`);
        await sleep(delay);
      }
    }
  }

  function start() {
    if (stopped || started) return stopFn ?? (() => {});
    started = true;
    try {
      const maybeUnsubscribe = adapter.subscribeEvents(handleAdapterEvent);
      if (typeof maybeUnsubscribe === 'function') adapterUnsubscribe = maybeUnsubscribe;
    } catch (err) {
      log.debug(`[taskhub-bridge] adapter.subscribeEvents failed (${describeError(err)})`);
    }
    ensureHeartbeat();
    subscriptionTask = runSubscription().catch((err) => {
      log.warn(`[taskhub-bridge] launcher subscription stopped (${describeError(err)})`);
    });
    stopFn = () => {
      void dispose();
    };
    return stopFn;
  }

  function dispose() {
    if (disposePromise) return disposePromise;
    stopped = true;
    if (adapterUnsubscribe) {
      const unsubscribe = adapterUnsubscribe;
      adapterUnsubscribe = null;
      try {
        unsubscribe();
      } catch (err) {
        log.debug(`[taskhub-bridge] adapter event disposal failed (${describeError(err)})`);
      }
    }
    stopHeartbeat();
    const pendingQueues = Array.from(stateQueues.values());
    for (const record of helperRuns.values()) {
      if (record.controller && !record.controller.signal.aborted) {
        record.controller.abort(new Error('bridge disposed'));
      }
    }
    for (const sessionId of Array.from(managedSessions.keys())) notifyManaged(sessionId, null);
    managedSessions.clear();
    sessionStates.clear();
    stateQueues.clear();
    lifetime.abort(new Error('bridge disposed'));
    disposePromise = (async () => {
      try {
        if (subscriptionTask) await subscriptionTask;
      } catch (err) {
        // Subscription shutdown errors are already logged; disposal stays idempotent.
      }
      await Promise.allSettled(pendingQueues);
      if (helperExecutor && typeof helperExecutor.dispose === 'function') {
        try {
          await helperExecutor.dispose();
        } catch (err) {
          log.debug(`[taskhub-bridge] helperExecutor.dispose failed (${describeError(err)})`);
        }
      }
      if (activeHelperTasks.size > 0) {
        await Promise.allSettled(Array.from(activeHelperTasks));
      }
      helperRuns.clear();
    })();
    return disposePromise;
  }

  return {
    start,
    dispose,
    refreshRegistration,
    handleQuestion,
    request,
    isManagedSession: (sessionId) => managedSessions.has(sessionId),
    getManagedTaskId: (sessionId) => managedSessions.get(sessionId),
  };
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

function normalizeRuntimeConfig(config, adapter) {
  const raw = readConfigObject(config);
  const env = raw.env && typeof raw.env === 'object' ? raw.env : process.env;
  const serverUrl = normalizeServerUrl(raw.serverUrl ?? DEFAULT_SERVER_URL);
  if (!serverUrl) throw new TypeError('taskhub-executor-sdk: invalid serverUrl');
  const reconnectBaseMs = positiveInteger(raw.reconnectBaseMs, DEFAULT_RECONNECT_BASE_MS);
  const reconnectMaxMs = Math.max(reconnectBaseMs, positiveInteger(raw.reconnectMaxMs, DEFAULT_RECONNECT_MAX_MS));
  const adapterId = readString(adapter?.id) ?? 'executor';
  const tokenPath = readString(raw.tokenPath) ?? `~/.taskhub-agent/credentials/bridge-${adapterId}.json`;
  const rawHelperExecutor = raw.helperExecutor;
  const helperExecutor = rawHelperExecutor === undefined || rawHelperExecutor === null
    ? null
    : validateHelperExecutor(rawHelperExecutor);
  return {
    serverUrl,
    tokenPath: resolveTokenPath(tokenPath, env),
    reconnectBaseMs,
    reconnectMaxMs,
    heartbeatMs: positiveInteger(raw.heartbeatMs, DEFAULT_HEARTBEAT_MS),
    questionPollMs: positiveInteger(raw.questionPollMs, DEFAULT_QUESTION_POLL_MS),
    questionTimeoutMs: positiveInteger(raw.questionTimeoutMs, DEFAULT_QUESTION_TIMEOUT_MS),
    logger: raw.logger,
    instanceId: readString(raw.instanceId) ?? randomUUID(),
    helperExecutor,
    helperMaxConcurrency: positiveInteger(raw.helperMaxConcurrency, 3),
  };
}

function readConfigObject(value) {
  return value && typeof value === 'object' && !Array.isArray(value) ? value : {};
}

function positiveInteger(value, fallback) {
  return typeof value === 'number' && Number.isFinite(value) && value > 0 ? Math.floor(value) : fallback;
}

function positiveNumber(value) {
  return typeof value === 'number' && Number.isFinite(value) && value > 0 ? value : undefined;
}

function readStringList(value) {
  if (!Array.isArray(value)) return [];
  const seen = new Set();
  const out = [];
  for (const entry of value) {
    const text = readString(entry);
    if (!text || seen.has(text)) continue;
    seen.add(text);
    out.push(text);
  }
  return out;
}

function abortReasonText(reason) {
  if (typeof reason === 'string') return reason.trim();
  if (reason && typeof reason === 'object' && typeof reason.message === 'string') return reason.message.trim();
  return '';
}

function normalizeServerUrl(raw) {
  if (typeof raw !== 'string') return null;
  const trimmed = raw.trim().replace(/\/+$/, '');
  if (!/^https?:\/\/[^\s]+$/i.test(trimmed)) return null;
  return trimmed;
}

function createLogger(logger) {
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

/** Untrusted-input guard for token counts: only finite, non-negative numbers survive. */
function readTokenCount(value) {
  if (typeof value !== 'number' || !Number.isFinite(value) || value < 0) return null;
  return Math.trunc(value);
}

/** Normalize an adapter usage event into the three tracked token counters, or null when absent/invalid. */
function normalizeUsageEvent(event) {
  const input = readTokenCount(event.inputTokens ?? event.input_tokens);
  const output = readTokenCount(event.outputTokens ?? event.output_tokens);
  const cached = readTokenCount(event.cachedInputTokens ?? event.cached_input_tokens);
  if (input === null && output === null && cached === null) return null;
  return {
    inputTokens: input ?? 0,
    outputTokens: output ?? 0,
    cachedInputTokens: cached ?? 0,
  };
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
