/**
 * Boundary tests for dsh-taskhub-bridge (自补测试).
 *
 * Covered here (beyond the acceptance judge):
 *  1. reconnect after a 401 and after a mid-stream socket drop, with exponential backoff
 *  2. missing executor token tolerance and automatic recovery once the token appears
 *  3. launch_session boundary input (missing task_id/worktree_path) and lost launch lease (409)
 *  4. workspace-write managed-session approval forwarding: allowed-once / rejected / transport failure
 *  5. red line: danger-full-access managed sessions and all unmanaged sessions delegate to next()
 *  6. disposal: closes the stream, stops reconnecting, idempotent, listener detached
 */
import test from 'node:test';
import assert from 'node:assert/strict';
import http from 'node:http';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { apply, inject, name, resolveTokenPath } from '../lib/index.js';

const TOKEN = 'secret-executor-token';

// Host profile env vars must not leak into identity assertions when tests run inside a DSH profile shell.
const PROFILE_ENV_KEYS = ['TASKHUB_EXECUTOR_PROFILE', 'DSH_PROFILE', 'DSH_PROFILE_NAME', 'DSH_PROFILE_DIR'];
const savedProfileEnv = new Map(PROFILE_ENV_KEYS.map((key) => [key, process.env[key]]));
for (const key of PROFILE_ENV_KEYS) delete process.env[key];
process.on('exit', () => {
  for (const key of PROFILE_ENV_KEYS) {
    const value = savedProfileEnv.get(key);
    if (value === undefined) delete process.env[key];
    else process.env[key] = value;
  }
});

function delay(ms) {
  return new Promise((resolve) => setTimeout(resolve, ms));
}

async function waitFor(predicate, { timeout = 3000, interval = 10 } = {}) {
  const startedAt = Date.now();
  while (Date.now() - startedAt < timeout) {
    if (await predicate()) return true;
    await delay(interval);
  }
  return Boolean(await predicate());
}

function createMockHost(options = {}) {
  const listeners = new Map();
  const disposers = [];
  const sessions = new Map();
  const logs = [];
  const state = { createdSessions: [], prompts: [], cancels: [], callOrder: [], presetSets: [], titles: [], workspaceCreates: [] };
  const listedWorkspaces = Array.isArray(options.workspaces) ? options.workspaces : null;

  const services = {
    workspaceRegistry: {
      ...(listedWorkspaces ? { list() { return listedWorkspaces; } } : {}),
      async create(workspacePath) {
        state.workspaceCreates.push(workspacePath);
        return { id: `ws-${state.createdSessions.length + 1}`, path: workspacePath };
      },
    },
    sessionController: {
      async create({ workspaceId }) {
        const sessionId = `sess-${state.createdSessions.length + 1}`;
        sessions.set(sessionId, { id: sessionId, workspaceId });
        state.createdSessions.push({ sessionId, workspaceId });
        return { sessionId };
      },
      ...(options.omitCancel ? {} : {
        cancel(request) {
          state.cancels.push(request);
          state.callOrder.push({ op: 'cancel', sessionId: request.sessionId });
          if (typeof options.onCancel === 'function') return options.onCancel(request);
          return { accepted: true };
        },
      }),
      async prompt(request) {
        state.prompts.push(request);
        state.callOrder.push({ op: 'prompt', sessionId: request.sessionId, mode: request.mode });
      },
    },
    sessions: {
      get(sessionId) {
        return sessions.get(sessionId);
      },
    },
    permissionPresets: {
      set(session, preset) {
        state.presetSets.push({ sessionId: session.id, preset });
      },
    },
    sessionTitle: {
      rename(session, title) {
        state.titles.push({ sessionId: session.id, title });
      },
    },
  };

  const record = (level) => (message) => logs.push({ level, message });
  const ctx = {
    logger: { info: record('info'), warn: record('warn'), debug: record('debug'), error: record('error') },
    get(serviceName) {
      return services[serviceName];
    },
    on(event, listener) {
      if (!listeners.has(event)) listeners.set(event, []);
      listeners.get(event).push(listener);
      return () => {
        const bucket = listeners.get(event) ?? [];
        const index = bucket.indexOf(listener);
        if (index >= 0) bucket.splice(index, 1);
      };
    },
    effect(callback) {
      const dispose = callback();
      if (typeof dispose === 'function') disposers.push(dispose);
      return dispose;
    },
    async dispose() {
      for (const dispose of disposers) await dispose();
    },
    emitApproval(request, next) {
      const bucket = listeners.get('approval/request') ?? [];
      if (bucket.length === 0) return next();
      return bucket[0](request, next);
    },
    emit(event, ...args) {
      const bucket = listeners.get(event) ?? [];
      if (bucket.length === 0) return undefined;
      return bucket[0](...args);
    },
    listenerCount(event) {
      return (listeners.get(event) ?? []).length;
    },
  };
  return { ctx, state, logs, sessions };
}

async function createServer(handler) {
  const sockets = new Set();
  const server = http.createServer(handler);
  server.on('connection', (socket) => {
    sockets.add(socket);
    socket.on('close', () => sockets.delete(socket));
  });
  await new Promise((resolve) => server.listen(0, '127.0.0.1', resolve));
  const { port } = server.address();
  return {
    baseUrl: `http://127.0.0.1:${port}`,
    sockets,
    async close() {
      for (const socket of sockets) socket.destroy();
      await new Promise((resolve) => server.close(resolve));
    },
  };
}

function writeSseHead(res) {
  res.writeHead(200, { 'content-type': 'text/event-stream', 'cache-control': 'no-cache' });
  res.write(': connected\n\n');
}

function writeSseEvent(res, event, payload) {
  res.write(`event: ${event}\ndata: ${JSON.stringify(payload)}\n\n`);
}

function readBody(req) {
  return new Promise((resolve) => {
    let raw = '';
    req.on('data', (chunk) => {
      raw += chunk;
    });
    req.on('end', () => {
      try {
        resolve(raw ? JSON.parse(raw) : {});
      } catch (err) {
        resolve({});
      }
    });
  });
}

function writeToken(dir, value = TOKEN) {
  const tokenPath = path.join(dir, 'executor.token');
  fs.writeFileSync(tokenPath, `${value}\n`, 'utf8');
  return tokenPath;
}

function tempTokenDir(t) {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'dsh-taskhub-bridge-'));
  t.after(() => fs.rmSync(dir, { recursive: true, force: true }));
  return dir;
}

/** Mounts the bridge and guarantees disposal even when an assertion fails mid-test. */
async function mountBridge(t, ctx, config) {
  await apply(ctx, config);
  t.after(() => ctx.dispose());
  return ctx;
}

test('packaging: exports the expected plugin identity and no hard injections', () => {
  assert.equal(name, 'taskhub-bridge');
  assert.deepEqual(inject, []);
  assert.equal(typeof apply, 'function');
});

test('resolveTokenPath expands ~ and rebases the default root onto TASKHUB_HOME', () => {
  const home = os.homedir();
  assert.equal(resolveTokenPath('~/.taskhub/executor.token', {}), path.join(home, '.taskhub', 'executor.token'));
  assert.equal(
    resolveTokenPath('~/.taskhub/executor.token', { TASKHUB_HOME: '/opt/taskhub' }),
    path.resolve('/opt/taskhub', 'executor.token'),
  );
  assert.equal(resolveTokenPath('/tmp/custom.token', { TASKHUB_HOME: '/opt/taskhub' }), path.resolve('/tmp/custom.token'));
});

test('sse: retries after 401 and after a mid-stream drop, then disposal closes the stream', async (t) => {
  const dir = tempTokenDir(t);
  const tokenPath = writeToken(dir);
  let attempts = 0;
  const live = new Set();
  const server = await createServer((req, res) => {
    if (req.url.startsWith('/api/v1/events/launcher')) {
      attempts += 1;
      if (attempts === 1) {
        res.writeHead(401, { 'content-type': 'text/plain' });
        res.end('unauthorized');
        return;
      }
      if (attempts === 2) {
        writeSseHead(res);
        setTimeout(() => res.destroy(), 20);
        return;
      }
      writeSseHead(res);
      live.add(res);
      req.on('close', () => live.delete(res));
      return;
    }
    res.writeHead(404);
    res.end();
  });
  t.after(() => server.close());

  const host = createMockHost();
  await mountBridge(t, host.ctx, { serverUrl: server.baseUrl, tokenPath, reconnectBaseMs: 20, reconnectMaxMs: 60 });

  assert.ok(await waitFor(() => live.size === 1, { timeout: 4000 }), 'bridge should reconnect after 401 and a dropped stream');
  assert.ok(attempts >= 3, `expected at least 3 connection attempts, got ${attempts}`);

  await host.ctx.dispose();
  assert.ok(await waitFor(() => live.size === 0, { timeout: 2000 }), 'disposal must close the open SSE stream');
});

test('sse: a missing token keeps retrying quietly and connects once the token appears', async (t) => {
  const dir = tempTokenDir(t);
  const tokenPath = path.join(dir, 'executor.token');
  let unauthorisedAttempts = 0;
  const live = new Set();
  const server = await createServer((req, res) => {
    if (req.url.startsWith('/api/v1/events/launcher')) {
      if (req.headers.authorization !== `Bearer ${TOKEN}`) {
        unauthorisedAttempts += 1;
        res.writeHead(401);
        res.end('unauthorized');
        return;
      }
      writeSseHead(res);
      live.add(res);
      req.on('close', () => live.delete(res));
      return;
    }
    res.writeHead(404);
    res.end();
  });
  t.after(() => server.close());

  const host = createMockHost();
  await mountBridge(t, host.ctx, { serverUrl: server.baseUrl, tokenPath, reconnectBaseMs: 20, reconnectMaxMs: 40 });

  await delay(120);
  assert.equal(unauthorisedAttempts, 0, 'no request may be sent while the token file is missing');

  writeToken(dir);
  assert.ok(await waitFor(() => live.size === 1, { timeout: 3000 }), 'bridge should pick the token up on a later retry');

  const warnings = host.logs.filter((entry) => entry.level === 'warn').map((entry) => entry.message);
  assert.ok(warnings.some((line) => line.includes(tokenPath)), 'operator should be told where the token is expected');
  assert.ok(host.logs.every((entry) => !entry.message.includes(TOKEN)), 'executor token must never be logged');

  await host.ctx.dispose();
});

test('launch: ignores incomplete payloads, skips silently on a lost lease, and opens one sibling session on success', async (t) => {
  const dir = tempTokenDir(t);
  const tokenPath = writeToken(dir);
  const requests = [];
  const live = new Set();
  const server = await createServer(async (req, res) => {
    if (req.url.startsWith('/api/v1/events/launcher')) {
      writeSseHead(res);
      live.add(res);
      req.on('close', () => live.delete(res));
      return;
    }
    const body = await readBody(req);
    requests.push({ method: req.method, url: req.url, body });
    if (req.url.endsWith('/launch-lease')) {
      const leased = req.url.includes('G001-T06');
      res.writeHead(leased ? 409 : 200, { 'content-type': 'application/json' });
      res.end(JSON.stringify(leased ? { error: 'already leased' } : { ok: true }));
      return;
    }
    res.writeHead(200, { 'content-type': 'application/json' });
    res.end(JSON.stringify({ ok: true }));
  });
  t.after(() => server.close());

  const host = createMockHost();
  await mountBridge(t, host.ctx, {
    serverUrl: server.baseUrl,
    tokenPath,
    permissionPreset: 'workspace-write',
    reconnectBaseMs: 20,
    reconnectMaxMs: 40,
  });
  assert.ok(await waitFor(() => live.size === 1), 'bridge should subscribe');

  for (const res of live) writeSseEvent(res, 'launch_session', { task_id: '', worktree_path: '', title: 'x', prompt: 'x' });
  await delay(150);
  const launchRequests = requests.filter((entry) =>
    !(entry.method === 'GET' && entry.url === '/api/v1/tasks')
    && !(entry.method === 'POST' && entry.url === '/api/v1/executors/register'));
  assert.equal(launchRequests.length, 0, 'malformed payloads must not reach the daemon');

  for (const res of live) {
    writeSseEvent(res, 'launch_session', { task_id: 'G001-T06', worktree_path: '/tmp/wt', title: 'lost', prompt: 'go' });
  }
  assert.ok(
    await waitFor(() => requests.some((entry) => entry.url.endsWith('/launch-lease'))),
    'a well-formed launch must attempt the lease',
  );
  await delay(120);
  assert.equal(host.state.createdSessions.length, 0, 'a lost lease must not create a session');
  assert.ok(
    !requests.some((entry) => entry.url.endsWith('/session-bound')),
    'a lost lease must never report session-bound',
  );

  for (const res of live) {
    writeSseEvent(res, 'launch_session', {
      task_id: 'G001-T07',
      group_id: 'G001',
      title: 'Bridge',
      worktree_path: '/tmp/wt-T07',
      prompt: 'implement the bridge',
    });
  }
  assert.ok(await waitFor(() => host.state.prompts.length === 1), 'successful launch must deliver the first prompt');

  assert.equal(host.state.createdSessions.length, 1);
  assert.equal(host.state.presetSets[0].preset, 'workspace-write');
  assert.equal(host.state.titles[0].title, '[G001-T07] Bridge');
  assert.deepEqual(
    host.state.prompts[0].content,
    [{ type: 'text', text: 'implement the bridge' }],
  );
  assert.equal(host.state.prompts[0].mode, 'queue');
  assert.equal(host.state.prompts[0].clientTimeZone, 'Asia/Shanghai');

  const leaseIndex = requests.findIndex((entry) => entry.url.includes('G001-T07') && entry.url.endsWith('/launch-lease'));
  const boundIndex = requests.findIndex((entry) => entry.url.includes('G001-T07') && entry.url.endsWith('/session-bound'));
  assert.ok(leaseIndex >= 0 && boundIndex > leaseIndex, 'lease must be taken before session-bound is reported');
  assert.equal(requests[boundIndex].body.session_id, host.state.createdSessions[0].sessionId);
  assert.ok(requests[boundIndex].body.instance_id, 'session-bound must carry the instance id');

  await host.ctx.dispose();
});

test('approval: forwards managed workspace-write sessions and degrades to rejected on failure', async (t) => {
  const dir = tempTokenDir(t);
  const tokenPath = writeToken(dir);
  const live = new Set();
  const approvalCalls = [];
  let nextDecision = 'allowed-once';
  let serverStatus = 200;
  const server = await createServer(async (req, res) => {
    if (req.url.startsWith('/api/v1/events/launcher')) {
      writeSseHead(res);
      live.add(res);
      req.on('close', () => live.delete(res));
      return;
    }
    const body = await readBody(req);
    if (req.url.endsWith('/sandbox-approval')) {
      approvalCalls.push(body);
      res.writeHead(serverStatus, { 'content-type': 'application/json' });
      res.end(JSON.stringify(serverStatus === 200 ? { decision: nextDecision } : { error: 'boom' }));
      return;
    }
    res.writeHead(200, { 'content-type': 'application/json' });
    res.end(JSON.stringify({ ok: true }));
  });
  t.after(() => server.close());

  const host = createMockHost();
  await mountBridge(t, host.ctx, {
    serverUrl: server.baseUrl,
    tokenPath,
    permissionPreset: 'workspace-write',
    reconnectBaseMs: 20,
    reconnectMaxMs: 40,
  });
  assert.ok(await waitFor(() => live.size === 1));
  for (const res of live) {
    writeSseEvent(res, 'launch_session', { task_id: 'G001-T05', title: 'Server', worktree_path: '/tmp/wt-T05', prompt: 'go' });
  }
  assert.ok(await waitFor(() => host.state.createdSessions.length === 1));
  const sessionId = host.state.createdSessions[0].sessionId;

  let nextCalled = 0;
  const request = { agent: { id: sessionId }, toolName: 'bash', reason: 'write outside worktree', callId: 'call-1' };
  const allowed = await host.ctx.emitApproval(request, () => {
    nextCalled += 1;
    return 'host-next';
  });
  assert.equal(allowed, 'allowed-once');
  assert.equal(nextCalled, 0, 'a managed workspace-write session must be decided by the bridge');
  assert.deepEqual(approvalCalls[0], {
    session_id: sessionId,
    tool_name: 'bash',
    reason: 'write outside worktree',
    call_id: 'call-1',
  });

  nextDecision = 'rejected';
  assert.equal(await host.ctx.emitApproval(request, () => 'host-next'), 'rejected');

  serverStatus = 500;
  assert.equal(await host.ctx.emitApproval(request, () => 'host-next'), 'rejected', 'transport failure must fall back to rejected');
  assert.equal(approvalCalls.length, 3);

  await host.ctx.dispose();
});

test('approval: danger-full-access and every unmanaged session delegate to next() untouched', async (t) => {
  const dir = tempTokenDir(t);
  const tokenPath = writeToken(dir);
  const live = new Set();
  let approvalCalls = 0;
  const server = await createServer(async (req, res) => {
    if (req.url.startsWith('/api/v1/events/launcher')) {
      writeSseHead(res);
      live.add(res);
      req.on('close', () => live.delete(res));
      return;
    }
    await readBody(req);
    if (req.url.endsWith('/sandbox-approval')) approvalCalls += 1;
    res.writeHead(200, { 'content-type': 'application/json' });
    res.end(JSON.stringify({ ok: true }));
  });
  t.after(() => server.close());

  const host = createMockHost();
  await mountBridge(t, host.ctx, {
    serverUrl: server.baseUrl,
    tokenPath,
    permissionPreset: 'danger-full-access',
    reconnectBaseMs: 20,
    reconnectMaxMs: 40,
  });
  assert.ok(await waitFor(() => live.size === 1));
  for (const res of live) {
    writeSseEvent(res, 'launch_session', { task_id: 'G001-T03', title: 'Notify', worktree_path: '/tmp/wt-T03', prompt: 'go' });
  }
  assert.ok(await waitFor(() => host.state.createdSessions.length === 1));
  const sessionId = host.state.createdSessions[0].sessionId;
  assert.equal(host.state.presetSets[0].preset, 'danger-full-access');

  let nextCalled = 0;
  const managed = await host.ctx.emitApproval({ agent: { id: sessionId }, toolName: 'bash' }, () => {
    nextCalled += 1;
    return 'host-next';
  });
  assert.equal(managed, 'host-next', 'danger-full-access managed sessions keep the host default');

  const unmanaged = await host.ctx.emitApproval(
    { agent: { session: { header: { id: 'manual-session' } } }, toolName: 'bash' },
    () => {
      nextCalled += 1;
      return 'manual-next';
    },
  );
  assert.equal(unmanaged, 'manual-next', 'ordinary hand-driven sessions must pass through');
  assert.equal(nextCalled, 2);
  assert.equal(approvalCalls, 0, 'the bridge must never call /sandbox-approval for these sessions');

  await host.ctx.dispose();
});

test('dispose: idempotent, detaches the approval listener and stops all retries', async (t) => {
  const dir = tempTokenDir(t);
  const tokenPath = writeToken(dir);
  let attempts = 0;
  const live = new Set();
  const server = await createServer((req, res) => {
    if (req.url.startsWith('/api/v1/events/launcher')) {
      attempts += 1;
      writeSseHead(res);
      live.add(res);
      req.on('close', () => live.delete(res));
      return;
    }
    res.writeHead(404);
    res.end();
  });
  t.after(() => server.close());

  const host = createMockHost();
  await mountBridge(t, host.ctx, { serverUrl: server.baseUrl, tokenPath, reconnectBaseMs: 20, reconnectMaxMs: 40 });
  assert.ok(await waitFor(() => live.size === 1));
  assert.equal(host.ctx.listenerCount('approval/request'), 1);
  assert.equal(host.ctx.listenerCount('user-questions/request'), 1);
  assert.equal(host.ctx.listenerCount('agent/status'), 1);
  assert.equal(host.ctx.listenerCount('agent/error'), 1);
  assert.equal(host.ctx.listenerCount('session/event'), 1);

  await host.ctx.dispose();
  assert.equal(host.ctx.listenerCount('approval/request'), 0, 'the approval listener must be detached');
  assert.equal(host.ctx.listenerCount('user-questions/request'), 0, 'the question listener must be detached');
  assert.equal(host.ctx.listenerCount('agent/status'), 0, 'the agent/status listener must be detached');
  assert.equal(host.ctx.listenerCount('agent/error'), 0, 'the agent/error listener must be detached');
  assert.equal(host.ctx.listenerCount('session/event'), 0, 'the session/event listener must be detached');
  assert.ok(await waitFor(() => live.size === 0, { timeout: 2000 }), 'the stream must be closed on disposal');

  const attemptsAfterDispose = attempts;
  await host.ctx.dispose();
  await delay(150);
  assert.equal(attempts, attemptsAfterDispose, 'a disposed bridge must never reconnect');

  const forwarded = await host.ctx.emitApproval({ agent: { id: 'sess-1' }, toolName: 'bash' }, () => 'next-after-dispose');
  assert.equal(forwarded, 'next-after-dispose', 'disposal must also stop approval forwarding');
});

test('v1.2 telemetry: hydration, managed-only state reports, excerpt tail, errors and heartbeat', async (t) => {
  const dir = tempTokenDir(t);
  const tokenPath = writeToken(dir);
  const live = new Set();
  const stateReports = [];
  let tasksFetched = false;
  const server = await createServer((req, res) => {
    if (req.url.startsWith('/api/v1/events/launcher')) {
      writeSseHead(res);
      live.add(res);
      req.on('close', () => live.delete(res));
      return;
    }
    if (req.method === 'GET' && req.url === '/api/v1/tasks') {
      tasksFetched = true;
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({
        ok: true,
        tasks: [
          { task_id: 'G900-T01', status: 'in_progress', session_id: 'sess-managed' },
          { task_id: 'G900-T02', status: 'done', session_id: 'sess-done' },
          { task_id: 'G900-T03', status: 'in_progress', session_id: '' },
        ],
      }));
      return;
    }
    if (req.method === 'POST' && req.url === '/api/v1/tasks/G900-T01/session-state') {
      readBody(req).then((body) => {
        stateReports.push(body);
        res.writeHead(200, { 'content-type': 'application/json' });
        res.end(JSON.stringify({ ok: true }));
      });
      return;
    }
    res.writeHead(404);
    res.end('{}');
  });
  t.after(() => server.close());

  const host = createMockHost();
  await mountBridge(t, host.ctx, {
    serverUrl: server.baseUrl,
    tokenPath,
    heartbeatMs: 35,
    reconnectBaseMs: 10,
    reconnectMaxMs: 20,
  });
  assert.ok(await waitFor(() => live.size === 1 && tasksFetched, { timeout: 3000 }), 'bridge should subscribe and hydrate');
  await delay(50);

  const longText = 'abcd'.repeat(170) + 'TAIL-END';
  const expectedExcerpt = ['prefix', longText].join('\n').slice(-600);
  host.ctx.emit('session/event', { id: 'sess-managed' }, {
    type: 'assistant/message',
    data: { message: { content: [{ type: 'text', text: 'prefix' }, { type: 'text', text: longText }, { type: 'image' }] } },
  });
  host.ctx.emit('agent/status', { agent: { id: 'sess-managed' }, status: 'running' });
  assert.ok(await waitFor(() => stateReports.some((s) => s.runtime_status === 'running')), 'running status should be reported');
  assert.ok(stateReports.every((s) => s.session_id === 'sess-managed'), 'manual/terminal sessions must not leak telemetry');
  assert.ok(
    stateReports.some((s) => s.runtime_status === 'running' && s.last_assistant_excerpt === expectedExcerpt),
    'assistant excerpt must keep the tail <=600 chars',
  );

  const runningBefore = stateReports.filter((s) => s.runtime_status === 'running').length;
  assert.ok(
    await waitFor(() => stateReports.filter((s) => s.runtime_status === 'running').length > runningBefore, { timeout: 1000 }),
    'running state should keep sending heartbeats',
  );

  host.ctx.emit('session/event', { id: 'sess-managed' }, {
    type: 'turn/end',
    reason: { kind: 'error', message: 'turn exploded' },
  });
  host.ctx.emit('agent/status', { agent: { id: 'sess-managed' }, status: 'idle' });
  assert.ok(
    await waitFor(() => stateReports.some((s) => s.runtime_status === 'idle' && (s.last_error || '').includes('turn exploded'))),
    'idle report must carry the cached turn/end error',
  );
  const stableCount = stateReports.length;
  await delay(120);
  assert.equal(stateReports.length, stableCount, 'idle state must stop heartbeats');

  host.ctx.emit('agent/error', { agent: { id: 'sess-managed' }, error: { code: 'E_RATE', message: 'rate limited' } });
  assert.ok(
    await waitFor(() => stateReports.some((s) => s.runtime_status === 'error' && (s.last_error || '').includes('rate limited'))),
    'agent/error must report runtime_status error with last_error',
  );

  const beforeManual = stateReports.length;
  host.ctx.emit('session/event', { id: 'sess-manual' }, {
    type: 'assistant/message',
    data: { message: { content: [{ type: 'text', text: 'manual text' }] } },
  });
  host.ctx.emit('agent/status', { agent: { id: 'sess-manual' }, status: 'idle' });
  host.ctx.emit('agent/error', { agent: { id: 'sess-manual' }, error: 'manual boom' });
  host.ctx.emit('agent/status', { agent: { id: 'sess-done' }, status: 'idle' });
  await delay(80);
  assert.equal(stateReports.length, beforeManual, 'unmanaged and terminal sessions must be ignored by telemetry');
});

test('v1.2 questions: managed interception answers without next, manual passes through, answer_text fallback', async (t) => {
  const dir = tempTokenDir(t);
  const tokenPath = writeToken(dir);
  const live = new Set();
  const stateReports = [];
  const questionPosts = [];
  let questionMode = 'json';
  let pollCount = 0;
  const server = await createServer(async (req, res) => {
    if (req.url.startsWith('/api/v1/events/launcher')) {
      writeSseHead(res);
      live.add(res);
      req.on('close', () => live.delete(res));
      return;
    }
    if (req.method === 'GET' && req.url === '/api/v1/tasks') {
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ ok: true, tasks: [{ task_id: 'G900-T01', status: 'in_progress', session_id: 'sess-managed' }] }));
      return;
    }
    const body = req.method === 'POST' ? await readBody(req) : {};
    if (req.method === 'POST' && req.url === '/api/v1/tasks/G900-T01/session-state') {
      stateReports.push(body);
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ ok: true }));
      return;
    }
    if (req.method === 'POST' && req.url === '/api/v1/tasks/G900-T01/questions') {
      questionPosts.push(body);
      res.writeHead(201, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ ok: true, question: { question_id: 'Q-01', status: 'pending' } }));
      return;
    }
    if (req.method === 'GET' && req.url === '/api/v1/tasks/G900-T01/questions/Q-01') {
      pollCount += 1;
      res.writeHead(200, { 'content-type': 'application/json' });
      if (pollCount < 2) {
        res.end(JSON.stringify({ ok: true, question: { question_id: 'Q-01', status: 'pending' } }));
        return;
      }
      if (questionMode === 'text') {
        res.end(JSON.stringify({ ok: true, question: { question_id: 'Q-01', status: 'answered', answers_json: '', answer_text: 'do it' } }));
        return;
      }
      res.end(JSON.stringify({
        ok: true,
        question: {
          question_id: 'Q-01',
          status: 'answered',
          answers_json: JSON.stringify([{ id: 'q1', selected: ['A'], custom: 'confirmed' }]),
          answer_text: 'confirmed',
        },
      }));
      return;
    }
    res.writeHead(404);
    res.end('{}');
  });
  t.after(() => server.close());

  const host = createMockHost();
  await mountBridge(t, host.ctx, {
    serverUrl: server.baseUrl,
    tokenPath,
    questionPollMs: 10,
    questionTimeoutMs: 500,
    reconnectBaseMs: 10,
    reconnectMaxMs: 20,
  });
  assert.ok(await waitFor(() => live.size === 1, { timeout: 3000 }));
  await delay(50);

  let manualNextCalled = false;
  const manual = await host.ctx.emit(
    'user-questions/request',
    { agent: { id: 'sess-manual' }, questions: [{ id: 'm1', question: 'Manual?' }] },
    async () => { manualNextCalled = true; return { answers: [{ id: 'm1', selected: ['No'] }] }; },
  );
  assert.equal(manualNextCalled, true, 'manual sessions must delegate to next()');
  assert.equal(manual.answers[0].selected[0], 'No');
  assert.equal(questionPosts.length, 0, 'manual sessions must not post questions');
  assert.equal(stateReports.length, 0, 'manual sessions must not report state');

  let managedNextCalled = false;
  const questions = [{ id: 'q1', question: 'Use A?', options: [{ label: 'A' }, { label: 'B' }] }];
  const managed = await host.ctx.emit(
    'user-questions/request',
    { agent: { id: 'sess-managed' }, questions },
    async () => { managedNextCalled = true; return { answers: [{ id: 'q1', selected: ['B'] }] }; },
  );
  assert.equal(managedNextCalled, false, 'managed interception must not delegate when the architect answers');
  assert.equal(questionPosts.length, 1);
  assert.equal(questionPosts[0].source, 'bridge_modal');
  assert.deepEqual(questionPosts[0].questions, questions);
  assert.equal(managed.answers[0].id, 'q1');
  assert.equal(managed.answers[0].selected[0], 'A');
  assert.ok(await waitFor(() => stateReports.some((s) => s.runtime_status === 'waiting_question' && s.pending_input === 'question')));
  assert.ok(await waitFor(() => stateReports.some((s) => s.runtime_status === 'running' && s.pending_input === '')));

  questionMode = 'text';
  pollCount = 0;
  const fallbackQuestions = [{ id: 'a1', question: 'First?' }, { id: 'a2', question: 'Second?' }];
  const textAnswered = await host.ctx.emit(
    'user-questions/request',
    { agent: { id: 'sess-managed' }, questions: fallbackQuestions },
    async () => ({ answers: [{ id: 'a1', selected: ['X'] }] }),
  );
  assert.equal(textAnswered.answers.length, 2, 'answer_text fallback must cover every question id');
  assert.deepEqual(textAnswered.answers[0], { id: 'a1', selected: [], custom: 'do it' });
  assert.deepEqual(textAnswered.answers[1], { id: 'a2', selected: [], custom: 'do it' });
});

test('v1.2 questions: failures, cancelled/escalated, timeout and request abort safely delegate to next()', async (t) => {
  const dir = tempTokenDir(t);
  const tokenPath = writeToken(dir);
  const live = new Set();
  const stateReports = [];
  let postFail = false;
  let pollFail = false;
  let statusMode = 'pending';
  const server = await createServer(async (req, res) => {
    if (req.url.startsWith('/api/v1/events/launcher')) {
      writeSseHead(res);
      live.add(res);
      req.on('close', () => live.delete(res));
      return;
    }
    if (req.method === 'GET' && req.url === '/api/v1/tasks') {
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ ok: true, tasks: [{ task_id: 'G900-T01', status: 'in_progress', session_id: 'sess-managed' }] }));
      return;
    }
    const body = req.method === 'POST' ? await readBody(req) : {};
    if (req.method === 'POST' && req.url === '/api/v1/tasks/G900-T01/session-state') {
      stateReports.push(body);
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ ok: true }));
      return;
    }
    if (req.method === 'POST' && req.url === '/api/v1/tasks/G900-T01/questions') {
      if (postFail) {
        res.writeHead(503, { 'content-type': 'application/json' });
        res.end(JSON.stringify({ ok: false }));
        return;
      }
      res.writeHead(201, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ ok: true, question: { question_id: 'Q-09', status: 'pending' } }));
      return;
    }
    if (req.method === 'GET' && req.url === '/api/v1/tasks/G900-T01/questions/Q-09') {
      if (pollFail) {
        res.writeHead(503, { 'content-type': 'application/json' });
        res.end(JSON.stringify({ ok: false }));
        return;
      }
      res.writeHead(200, { 'content-type': 'application/json' });
      const status = statusMode === 'pending' ? 'pending' : statusMode;
      res.end(JSON.stringify({ ok: true, question: { question_id: 'Q-09', status } }));
      return;
    }
    res.writeHead(404);
    res.end('{}');
  });
  t.after(() => server.close());

  const host = createMockHost();
  await mountBridge(t, host.ctx, {
    serverUrl: server.baseUrl,
    tokenPath,
    questionPollMs: 10,
    questionTimeoutMs: 150,
    reconnectBaseMs: 10,
    reconnectMaxMs: 20,
  });
  assert.ok(await waitFor(() => live.size === 1, { timeout: 3000 }));
  await delay(50);

  const managedRequest = (id, extra = {}) => ({
    agent: { id: 'sess-managed' },
    questions: [{ id, question: 'Fallback ' + id + '?' }],
    ...extra,
  });
  const expectDelegate = async (label, request, expected) => {
    let nextCalls = 0;
    const result = await host.ctx.emit('user-questions/request', request, async () => {
      nextCalls += 1;
      return expected;
    });
    assert.equal(nextCalls, 1, label + ' must call next() exactly once');
    assert.equal(result, expected, label + ' must return the next() result');
  };

  postFail = true;
  await expectDelegate('POST failure', managedRequest('q1'), 'next-post');
  postFail = false;
  pollFail = true;
  await expectDelegate('poll failure', managedRequest('q2'), 'next-poll');
  pollFail = false;
  statusMode = 'cancelled';
  await expectDelegate('cancelled', managedRequest('q3'), 'next-cancelled');
  statusMode = 'escalated';
  await expectDelegate('escalated', managedRequest('q4'), 'next-escalated');
  statusMode = 'pending';
  const timeoutStarted = Date.now();
  await expectDelegate('timeout', managedRequest('q5'), 'next-timeout');
  assert.ok(Date.now() - timeoutStarted < 1500, 'question timeout must delegate promptly');

  const abortController = new AbortController();
  setTimeout(() => abortController.abort(), 20);
  await expectDelegate('request abort', managedRequest('q6', { signal: abortController.signal }), 'next-abort');

  assert.ok(
    await waitFor(() => stateReports.filter((s) => s.runtime_status === 'waiting_question' && s.pending_input === 'question').length >= 6, { timeout: 2000 }),
    'every intercepted question should report waiting_question/pending_input=question',
  );
  assert.ok(
    await waitFor(() => stateReports.filter((s) => s.pending_input === '').length >= 6, { timeout: 2000 }),
    'every fallback path must restore pending_input',
  );
  assert.ok(stateReports.every((s) => s.session_id === 'sess-managed'), 'only the managed session may report');
});

test('v1.2 workspace anchor: launch reuses the existing main-repo workspace and only creates when unmatched', async (t) => {
  const dir = tempTokenDir(t);
  const tokenPath = writeToken(dir);
  const live = new Set();
  const server = await createServer(async (req, res) => {
    if (req.url.startsWith('/api/v1/events/launcher')) {
      writeSseHead(res);
      live.add(res);
      req.on('close', () => live.delete(res));
      return;
    }
    const body = await readBody(req);
    if (req.method === 'GET' && req.url === '/api/v1/tasks') {
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ ok: true, tasks: [] }));
      return;
    }
    if (req.method === 'POST' && req.url.endsWith('/launch-lease')) {
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ ok: true, acquired: true }));
      return;
    }
    if (req.method === 'POST' && req.url.endsWith('/session-bound')) {
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ ok: true, session_id: body.session_id }));
      return;
    }
    res.writeHead(404);
    res.end('{}');
  });
  t.after(() => server.close());

  const anchoredHost = createMockHost({ workspaces: [{ id: 'ws-anchored-main', path: '/tmp/anchored-repo' }] });
  await mountBridge(t, anchoredHost.ctx, {
    serverUrl: server.baseUrl,
    tokenPath,
    reconnectBaseMs: 10,
    reconnectMaxMs: 20,
  });
  assert.ok(await waitFor(() => live.size === 1, { timeout: 3000 }));
  for (const res of live) {
    writeSseEvent(res, 'launch_session', {
      task_id: 'G900-T02',
      group_id: 'G900',
      title: 'Anchored',
      repo_path: '/tmp/anchored-repo/',
      worktree_path: '/tmp/anchored-repo/.worktrees/G900-T02',
      prompt: 'worktree prompt',
    });
  }
  assert.ok(await waitFor(() => anchoredHost.state.createdSessions.length === 1, { timeout: 3000 }));
  assert.equal(anchoredHost.state.workspaceCreates.length, 0, 'must not create a worktree workspace when the main workspace is anchored');
  assert.equal(anchoredHost.state.createdSessions[0].workspaceId, 'ws-anchored-main');
  assert.equal(anchoredHost.state.prompts.length, 1);
  assert.deepEqual(anchoredHost.state.prompts[0].content, [{ type: 'text', text: 'worktree prompt' }]);
  await anchoredHost.ctx.dispose();
  assert.ok(await waitFor(() => live.size === 0, { timeout: 2000 }), 'anchored host stream must close on disposal');

  const fallbackHost = createMockHost({ workspaces: [{ id: 'ws-other', path: '/tmp/other-repo' }] });
  await mountBridge(t, fallbackHost.ctx, {
    serverUrl: server.baseUrl,
    tokenPath,
    reconnectBaseMs: 10,
    reconnectMaxMs: 20,
  });
  assert.ok(await waitFor(() => live.size === 1, { timeout: 3000 }), 'second host should subscribe');
  for (const res of live) {
    writeSseEvent(res, 'launch_session', {
      task_id: 'G900-T03',
      group_id: 'G900',
      title: 'Fallback',
      repo_path: '/tmp/new-repo',
      worktree_path: '/tmp/new-repo/.worktrees/G900-T03',
      prompt: 'fallback prompt',
    });
  }
  assert.ok(await waitFor(() => fallbackHost.state.createdSessions.length === 1, { timeout: 3000 }));
  assert.equal(fallbackHost.state.workspaceCreates.length, 1);
  assert.equal(fallbackHost.state.workspaceCreates[0], '/tmp/new-repo', 'unmatched workspace must create at repo_path, not worktree_path');
});

test('cordis strict proxy: apply() never reads undeclared properties like ctx.config', async (t) => {
  const dir = tempTokenDir(t);
  const tokenPath = writeToken(dir);
  const live = new Set();
  const server = await createServer((req, res) => {
    if (req.url.startsWith('/api/v1/events/launcher')) {
      writeSseHead(res);
      live.add(res);
      req.on('close', () => live.delete(res));
      return;
    }
    if (req.method === 'GET' && req.url === '/api/v1/tasks') {
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ ok: true, tasks: [] }));
      return;
    }
    res.writeHead(404);
    res.end('{}');
  });
  t.after(() => server.close());

  const host = createMockHost();
  const allowedProps = new Set(['logger', 'get', 'on', 'effect', 'dispose', 'then']);
  const strictProxy = new Proxy(host.ctx, {
    get(target, prop, receiver) {
      if (typeof prop === 'symbol' || allowedProps.has(prop)) {
        return Reflect.get(target, prop, receiver);
      }
      throw new Error(`cannot get property "${String(prop)}" without inject`);
    },
  });

  await mountBridge(t, strictProxy, {
    enabled: true,
    serverUrl: server.baseUrl,
    tokenPath,
    reconnectBaseMs: 10,
    reconnectMaxMs: 20,
  });
  assert.ok(await waitFor(() => live.size === 1, { timeout: 3000 }), 'bridge must mount and subscribe under strict Cordis Proxy');
});

test('wake_session delivers architect adjustments via mode=steer so running turns interject immediately', async (t) => {
  const dir = tempTokenDir(t);
  const tokenPath = writeToken(dir);
  const live = new Set();
  const server = await createServer((req, res) => {
    if (req.url.startsWith('/api/v1/events/launcher')) {
      writeSseHead(res);
      live.add(res);
      req.on('close', () => live.delete(res));
      return;
    }
    if (req.method === 'GET' && req.url === '/api/v1/tasks') {
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ ok: true, tasks: [] }));
      return;
    }
    res.writeHead(404);
    res.end('{}');
  });
  t.after(() => server.close());

  const host = createMockHost();
  await mountBridge(t, host.ctx, { serverUrl: server.baseUrl, tokenPath, reconnectBaseMs: 10, reconnectMaxMs: 20 });
  assert.ok(await waitFor(() => live.size === 1, { timeout: 3000 }));

  for (const res of live) {
    writeSseEvent(res, 'wake_session', {
      task_id: 'G261225-001-T02',
      session_id: 'sess-running-1',
      event_type: 'architect_message',
      message: '[Architect 指示] 调整下载源为本地缓存',
    });
  }
  assert.ok(await waitFor(() => host.state.prompts.length === 1, { timeout: 3000 }));
  assert.equal(host.state.prompts[0].sessionId, 'sess-running-1');
  assert.equal(host.state.prompts[0].mode, 'steer', 'wake_session must use mode=steer for immediate interjection');
  assert.equal(host.state.cancels.length, 0, 'ordinary steer wake_session must NOT call cancel()');
});

test('wake_session with interrupt=true cancels active turn strictly before prompting, and tolerates cold cancel error', async (t) => {
  const dir = tempTokenDir(t);
  const tokenPath = writeToken(dir);
  const live = new Set();
  const server = await createServer((req, res) => {
    if (req.url.startsWith('/api/v1/events/launcher')) {
      writeSseHead(res);
      live.add(res);
      req.on('close', () => live.delete(res));
      return;
    }
    if (req.method === 'GET' && req.url === '/api/v1/tasks') {
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ ok: true, tasks: [] }));
      return;
    }
    res.writeHead(404);
    res.end('{}');
  });
  t.after(() => server.close());

  const host = createMockHost();
  await mountBridge(t, host.ctx, { serverUrl: server.baseUrl, tokenPath, reconnectBaseMs: 10, reconnectMaxMs: 20 });
  assert.ok(await waitFor(() => live.size === 1, { timeout: 3000 }));

  for (const res of live) {
    writeSseEvent(res, 'wake_session', {
      task_id: 'G261226-001-T01',
      session_id: 'sess-deadlocked-1',
      interrupt: true,
      prompt_mode: 'steer',
      message: '[Architect 强制打断指示] 立刻中止死锁命令并改用单线程构建',
    });
  }
  assert.ok(await waitFor(() => host.state.prompts.length === 1, { timeout: 3000 }));
  assert.equal(host.state.cancels.length, 1);
  assert.deepEqual(host.state.callOrder.slice(0, 2), [
    { op: 'cancel', sessionId: 'sess-deadlocked-1' },
    { op: 'prompt', sessionId: 'sess-deadlocked-1', mode: 'steer' },
  ]);
  await host.ctx.dispose();
  assert.ok(await waitFor(() => live.size === 0, { timeout: 2000 }), 'first stream must close before mounting coldHost');

  // Even if cancel() throws session/not-found (cold/idle session), prompt must still be delivered.
  const coldHost = createMockHost({
    onCancel() {
      throw new Error('session/not-found');
    },
  });
  await mountBridge(t, coldHost.ctx, { serverUrl: server.baseUrl, tokenPath, reconnectBaseMs: 10, reconnectMaxMs: 20 });
  assert.ok(await waitFor(() => live.size === 1, { timeout: 3000 }));
  for (const res of live) {
    writeSseEvent(res, 'wake_session', {
      task_id: 'G261226-001-T02',
      session_id: 'sess-cold-1',
      interrupt: true,
      message: 'cold interrupt still prompts',
    });
  }
  assert.ok(await waitFor(() => coldHost.state.prompts.length === 1, { timeout: 3000 }));
  assert.equal(coldHost.state.cancels.length, 1);
  assert.equal(coldHost.state.prompts[0].sessionId, 'sess-cold-1');
});

test('cancel_session immediately aborts active turn without prompting and detaches when remove_managed=true', async (t) => {
  const dir = tempTokenDir(t);
  const tokenPath = writeToken(dir);
  const live = new Set();
  const stateReports = [];
  const server = await createServer(async (req, res) => {
    if (req.url.startsWith('/api/v1/events/launcher')) {
      writeSseHead(res);
      live.add(res);
      req.on('close', () => live.delete(res));
      return;
    }
    if (req.method === 'GET' && req.url === '/api/v1/tasks') {
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ ok: true, tasks: [{ task_id: 'G261226-002-T01', status: 'in_progress', session_id: 'sess-runaway' }] }));
      return;
    }
    if (req.method === 'POST' && req.url === '/api/v1/tasks/G261226-002-T01/session-state') {
      stateReports.push(await readBody(req));
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ ok: true }));
      return;
    }
    res.writeHead(404);
    res.end('{}');
  });
  t.after(() => server.close());

  const host = createMockHost();
  await mountBridge(t, host.ctx, { serverUrl: server.baseUrl, tokenPath, heartbeatMs: 40, reconnectBaseMs: 10, reconnectMaxMs: 20 });
  assert.ok(await waitFor(() => live.size === 1, { timeout: 3000 }));
  await delay(40);

  host.ctx.emit('agent/status', { agent: { id: 'sess-runaway' }, status: 'running' });
  assert.ok(await waitFor(() => stateReports.length >= 1, { timeout: 2000 }));

  for (const res of live) {
    writeSseEvent(res, 'cancel_session', {
      task_id: 'G261226-002-T01',
      session_id: 'sess-runaway',
      reason: 'task cancelled',
      remove_managed: true,
    });
  }
  assert.ok(await waitFor(() => host.state.cancels.length === 1, { timeout: 3000 }));
  assert.equal(host.state.cancels[0].sessionId, 'sess-runaway');
  assert.equal(host.state.prompts.length, 0, 'cancel_session must NOT prompt the session');

  const countAfterCancel = stateReports.length;
  await delay(120);
  assert.equal(stateReports.length, countAfterCancel, 'remove_managed=true must stop heartbeats immediately');
});

test('reconnect & live session/event immediately push running and clear stale last_error', async (t) => {
  const dir = tempTokenDir(t);
  const tokenPath = writeToken(dir);
  const live = new Set();
  const stateReports = [];
  const server = await createServer(async (req, res) => {
    if (req.url.startsWith('/api/v1/events/launcher')) {
      writeSseHead(res);
      live.add(res);
      req.on('close', () => live.delete(res));
      return;
    }
    if (req.method === 'GET' && req.url === '/api/v1/tasks') {
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ ok: true, tasks: [{ task_id: 'G261226-004-T01', status: 'in_progress', session_id: 'sess-resumed' }] }));
      return;
    }
    if (req.method === 'POST' && req.url === '/api/v1/tasks/G261226-004-T01/session-state') {
      stateReports.push(await readBody(req));
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ ok: true }));
      return;
    }
    res.writeHead(404);
    res.end('{}');
  });
  t.after(() => server.close());

  const host = createMockHost();
  await mountBridge(t, host.ctx, { serverUrl: server.baseUrl, tokenPath, heartbeatMs: 60_000, reconnectBaseMs: 10, reconnectMaxMs: 20 });
  assert.ok(await waitFor(() => live.size === 1, { timeout: 3000 }));
  await delay(40);

  // Even without a fresh agent/status event, a live tool/call or assistant/message immediately reports running.
  host.ctx.emit('session/event', { id: 'sess-resumed' }, { type: 'tool/call', data: { name: 'run_command' } });
  assert.ok(
    await waitFor(() => stateReports.some((r) => r.runtime_status === 'running' && r.last_error === ''), { timeout: 2000 }),
    'live session/event must immediately report running',
  );

  // Simulate an error followed by recovery to running: last_error must be cleared.
  host.ctx.emit('agent/error', { agent: { id: 'sess-resumed' }, error: 'transient boom' });
  assert.ok(await waitFor(() => stateReports.some((r) => r.runtime_status === 'error' && r.last_error.includes('transient boom')), { timeout: 2000 }));

  const beforeRecover = stateReports.length;
  host.ctx.emit('agent/status', { agent: { id: 'sess-resumed' }, status: 'running' });
  assert.ok(
    await waitFor(() => stateReports.slice(beforeRecover).some((r) => r.runtime_status === 'running' && r.last_error === ''), { timeout: 2000 }),
    'returning to running must clear stale last_error',
  );
});

test('v2.0 registration: registers metadata, subscribes with executor_id and sends executor_id on launch-lease', async (t) => {
  const dir = tempTokenDir(t);
  const tokenPath = writeToken(dir);
  const live = new Set();
  const registrations = [];
  const launcherUrls = [];
  const leaseBodies = [];
  const boundBodies = [];
  const server = await createServer(async (req, res) => {
    if (req.url.startsWith('/api/v1/events/launcher')) {
      launcherUrls.push(req.url);
      writeSseHead(res);
      live.add(res);
      req.on('close', () => live.delete(res));
      return;
    }
    const body = await readBody(req);
    if (req.method === 'POST' && req.url === '/api/v1/executors/register') {
      registrations.push(body);
    }
    if (req.method === 'GET' && req.url === '/api/v1/tasks') {
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ ok: true, tasks: [] }));
      return;
    }
    if (req.method === 'POST' && req.url.endsWith('/launch-lease')) {
      leaseBodies.push({ url: req.url, body });
    }
    if (req.method === 'POST' && req.url.endsWith('/session-bound')) {
      boundBodies.push(body);
    }
    res.writeHead(200, { 'content-type': 'application/json' });
    res.end(JSON.stringify({ ok: true, acquired: true }));
  });
  t.after(() => server.close());

  const host = createMockHost();
  await mountBridge(t, host.ctx, {
    serverUrl: server.baseUrl,
    tokenPath,
    executorId: 'dsh-web',
    reconnectBaseMs: 10,
    reconnectMaxMs: 20,
  });
  assert.ok(
    await waitFor(() => live.size === 1 && registrations.length >= 1, { timeout: 3000 }),
    'bridge should register and then subscribe to the launcher stream',
  );
  const { git_identity: gitIdentity, ...registered } = registrations[0];
  assert.equal(typeof gitIdentity?.configured, 'boolean');
  assert.deepEqual(registered, {
    executor_id: 'dsh-web',
    display_name: 'DeepSeek Harness',
    kind: 'dsh',
    capabilities: { auto_session: true, steer: true, interrupt: true, question_modal: true, helper: true },
  });
  assert.equal(launcherUrls[0], '/api/v1/events/launcher?executor_id=dsh-web');

  for (const res of live) {
    writeSseEvent(res, 'launch_session', {
      task_id: 'G900-T11',
      group_id: 'G900',
      title: 'Registered',
      repo_path: '/tmp/repo',
      worktree_path: '/tmp/repo/.worktrees/G900-T11',
      prompt: 'go',
    });
  }
  assert.ok(await waitFor(() => host.state.prompts.length === 1 && boundBodies.length === 1, { timeout: 3000 }));
  assert.equal(leaseBodies.length, 1);
  assert.equal(leaseBodies[0].body.executor_id, 'dsh-web');
  assert.ok(leaseBodies[0].body.instance_id, 'launch-lease must carry instance_id');
  assert.equal(boundBodies[0].session_id, host.state.createdSessions[0].sessionId);
  assert.equal(boundBodies[0].instance_id, leaseBodies[0].body.instance_id);
});

test('v2.0 executorId: defaults to dsh, honors config, and lets TASKHUB_EXECUTOR_ID override', async (t) => {
  const dir = tempTokenDir(t);
  const tokenPath = writeToken(dir);
  const live = new Set();
  const registrations = [];
  const previousEnv = process.env.TASKHUB_EXECUTOR_ID;
  t.after(() => {
    if (previousEnv === undefined) delete process.env.TASKHUB_EXECUTOR_ID;
    else process.env.TASKHUB_EXECUTOR_ID = previousEnv;
  });
  const server = await createServer(async (req, res) => {
    if (req.url.startsWith('/api/v1/events/launcher')) {
      writeSseHead(res);
      live.add(res);
      req.on('close', () => live.delete(res));
      return;
    }
    const body = await readBody(req);
    if (req.method === 'POST' && req.url === '/api/v1/executors/register') {
      registrations.push(body);
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ ok: true }));
      return;
    }
    if (req.method === 'GET' && req.url === '/api/v1/tasks') {
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ ok: true, tasks: [] }));
      return;
    }
    res.writeHead(404);
    res.end('{}');
  });
  t.after(() => server.close());

  const baseConfig = { serverUrl: server.baseUrl, tokenPath, reconnectBaseMs: 10, reconnectMaxMs: 20 };
  const runCase = async (envValue, config, expectedId) => {
    if (envValue === undefined) delete process.env.TASKHUB_EXECUTOR_ID;
    else process.env.TASKHUB_EXECUTOR_ID = envValue;
    const before = registrations.length;
    const host = createMockHost();
    await mountBridge(t, host.ctx, { ...baseConfig, ...config });
    assert.ok(await waitFor(() => registrations.length > before, { timeout: 3000 }));
    assert.equal(registrations[before].executor_id, expectedId);
    await host.ctx.dispose();
    assert.ok(await waitFor(() => live.size === 0, { timeout: 2000 }));
  };

  await runCase(undefined, {}, 'dsh');
  await runCase(undefined, { executorId: 'dsh-desktop' }, 'dsh-desktop');
  await runCase('dsh-env-override', { executorId: 'dsh-desktop' }, 'dsh-env-override');
});

test('v2.1 model catalog and session-local model: reports resolveModelInfo efforts and locks model without mutating global default', async (t) => {
  const dir = tempTokenDir(t);
  const tokenPath = writeToken(dir);
  const live = new Set();
  const registrations = [];
  const server = await createServer(async (req, res) => {
    if (req.url.startsWith('/api/v1/events/launcher')) {
      writeSseHead(res);
      live.add(res);
      req.on('close', () => live.delete(res));
      return;
    }
    const body = await readBody(req);
    if (req.method === 'POST' && req.url === '/api/v1/executors/register') {
      registrations.push(body);
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ ok: true }));
      return;
    }
    if (req.method === 'GET' && req.url === '/api/v1/tasks') {
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ ok: true, tasks: [] }));
      return;
    }
    if (req.method === 'POST' && req.url.endsWith('/launch-lease')) {
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ ok: true, acquired: true }));
      return;
    }
    if (req.method === 'POST' && req.url.endsWith('/session-bound')) {
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ ok: true }));
      return;
    }
    res.writeHead(404);
    res.end('{}');
  });
  t.after(() => server.close());

  const host = createMockHost();
  const sessionLocalSelections = [];
  let globalSelectCalls = 0;
  const origGet = host.ctx.get.bind(host.ctx);
  const llmService = {
    listProviders: () => [{ id: 'openkodo' }],
    listModels: async (providerId) => (providerId === 'openkodo' ? [{ id: 'deepseek-v4.1-flash-1214', name: 'DeepSeek V4.1 Flash' }] : []),
    resolveModelInfo: async () => ({
      reasoning: {
        efforts: [{ id: 'low' }, { id: 'high' }],
        defaultEffort: 'high',
      },
    }),
    resolveCallConfig: async () => ({}),
  };
  const sc = origGet('sessionController');
  sc.selectModel = async () => {
    globalSelectCalls += 1;
    throw new Error('must never call sessionController.selectModel which mutates global default');
  };
  sc.resolveAgent = async () => ({
    agent: {
      model: {
        select: (sel) => sessionLocalSelections.push(sel),
      },
    },
  });
  host.ctx.get = (name) => (name === 'llm' ? llmService : origGet(name));

  await mountBridge(t, host.ctx, {
    serverUrl: server.baseUrl,
    tokenPath,
    reconnectBaseMs: 10,
    reconnectMaxMs: 20,
  });
  assert.ok(await waitFor(() => registrations.length >= 1 && live.size === 1, { timeout: 3000 }));
  assert.deepEqual(registrations[0].models, [
    {
      id: 'deepseek-v4.1-flash-1214',
      provider: 'openkodo',
      display_name: 'DeepSeek V4.1 Flash',
      reasoning_efforts: ['low', 'high'],
      default_effort: 'high',
      is_default: false,
    },
  ]);

  for (const res of live) {
    writeSseEvent(res, 'launch_session', {
      task_id: 'G261226-003-T01',
      group_id: 'G261226-003',
      title: 'Money',
      repo_path: '/tmp/repo',
      worktree_path: '/tmp/repo/.worktrees/T01',
      target_executor: 'dsh',
      target_model: 'deepseek-v4.1-flash-1214',
      target_model_provider: 'openkodo',
      target_reasoning_effort: 'low',
      prompt: 'implement',
    });
  }
  assert.ok(await waitFor(() => sessionLocalSelections.length === 1, { timeout: 3000 }));
  assert.equal(globalSelectCalls, 0, 'global default model must NEVER be mutated');
  assert.equal(sessionLocalSelections[0].provider, 'openkodo');
  assert.equal(sessionLocalSelections[0].model, 'deepseek-v4.1-flash-1214');
  assert.equal(sessionLocalSelections[0].reasoningEffort, 'low');
});

test('v2.1 late llm/adapters-updated refreshes DSH model catalog after initial empty boot', async (t) => {
  const dir = tempTokenDir(t);
  const tokenPath = writeToken(dir);
  const live = new Set();
  const registrations = [];
  const server = await createServer(async (req, res) => {
    if (req.url.startsWith('/api/v1/events/launcher')) {
      writeSseHead(res);
      live.add(res);
      req.on('close', () => live.delete(res));
      return;
    }
    const body = await readBody(req);
    if (req.method === 'POST' && req.url === '/api/v1/executors/register') {
      registrations.push(body);
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ ok: true }));
      return;
    }
    if (req.method === 'GET' && req.url === '/api/v1/tasks') {
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ ok: true, tasks: [] }));
      return;
    }
    res.writeHead(404);
    res.end('{}');
  });
  t.after(() => server.close());

  const host = createMockHost();
  const origGet = host.ctx.get.bind(host.ctx);
  let providersReady = false;
  const llmService = {
    listProviders: () => (providersReady ? [{ id: 'openkodo' }] : []),
    listModels: async () => (providersReady ? [{ id: 'deepseek-v4.1-flash-1214', name: 'DeepSeek Flash' }] : []),
    resolveModelInfo: async () => ({ reasoning: { efforts: [{ id: 'low' }, { id: 'high' }], defaultEffort: 'high' } }),
  };
  host.ctx.get = (name) => (name === 'llm' ? llmService : origGet(name));

  await mountBridge(t, host.ctx, {
    serverUrl: server.baseUrl,
    tokenPath,
    reconnectBaseMs: 10,
    reconnectMaxMs: 20,
  });
  assert.ok(await waitFor(() => registrations.length === 1 && live.size === 1, { timeout: 3000 }));
  assert.equal(registrations[0].models, undefined);

  // Now simulate DSH llm providers finishing async mount and publishing llm/adapters-updated.
  providersReady = true;
  await host.ctx.emit('llm/adapters-updated');
  assert.ok(await waitFor(() => registrations.length >= 2 && Array.isArray(registrations[registrations.length - 1].models) && registrations[registrations.length - 1].models.length === 1, { timeout: 3000 }));
  assert.equal(registrations[registrations.length - 1].models[0].provider, 'openkodo');
  assert.equal(registrations[registrations.length - 1].models[0].id, 'deepseek-v4.1-flash-1214');
});
