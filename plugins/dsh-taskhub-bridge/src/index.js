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
};

/**
 * Mount the bridge for one host instance.
 *
 * @param {object} ctx host plugin context (soft-typed: headless compositions may lack services)
 * @param {object} [patch] plugin config supplied by the cordis patch entry
 */
export async function apply(ctx, patch) {
  const config = normalizeConfig(ctx, patch);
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
  async function request(method, pathname, payload) {
    const token = readToken();
    if (!token) return { ok: false, status: 0, body: null };

    const controller = new AbortController();
    const timer = setTimeout(() => controller.abort(new Error('request timeout')), REQUEST_TIMEOUT_MS);
    const onLifetimeAbort = () => controller.abort(new Error('bridge disposed'));
    lifetime.signal.addEventListener('abort', onLifetimeAbort, { once: true });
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
      if (!stopped && !lifetime.signal.aborted) {
        log.debug(`[taskhub-bridge] ${method} ${pathname} failed (${describeError(err)})`);
      }
      return { ok: false, status: 0, body: null };
    } finally {
      clearTimeout(timer);
      lifetime.signal.removeEventListener('abort', onLifetimeAbort);
    }
  }

  async function promptSession(sessionId, text) {
    const sessionController = softService(ctx, 'sessionController', log);
    if (!sessionController || typeof sessionController.prompt !== 'function') {
      log.warn('[taskhub-bridge] sessionController.prompt unavailable, instruction not delivered');
      return false;
    }
    const result = sessionController.prompt(
      {
        requestId: randomUUID(),
        sessionId,
        mode: 'queue',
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
    if (typeof workspaceRegistry?.create !== 'function' || typeof sessionController?.create !== 'function') {
      log.warn('[taskhub-bridge] host lacks workspaceRegistry/sessionController, sibling conversation not opened');
      return;
    }

    const workspace = await workspaceRegistry.create(worktreePath);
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
    await promptSession(sessionId, message);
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
    if (eventName !== 'launch_session' && eventName !== 'wake_session') return;
    let payload;
    try {
      payload = JSON.parse(dataLines.join('\n'));
    } catch (err) {
      log.warn(`[taskhub-bridge] ignored malformed ${eventName} payload`);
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
    const disposeApproval = typeof ctx?.on === 'function'
      ? ctx.on('approval/request', handleApprovalRequest, { prepend: true })
      : undefined;
    runSubscription().catch((err) => {
      log.warn(`[taskhub-bridge] launcher subscription stopped (${describeError(err)})`);
    });
    return () => {
      if (stopped) return;
      stopped = true;
      if (typeof disposeApproval === 'function') {
        try {
          disposeApproval();
        } catch (err) {
          log.debug(`[taskhub-bridge] approval listener disposal failed (${describeError(err)})`);
        }
      }
      managedSessions.clear();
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

function normalizeConfig(ctx, patch) {
  const merged = {
    ...DEFAULT_CONFIG,
    ...readConfigObject(ctx?.config),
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
