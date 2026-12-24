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

function createMockHost() {
  const listeners = new Map();
  const disposers = [];
  const sessions = new Map();
  const logs = [];
  const state = { createdSessions: [], prompts: [], presetSets: [], titles: [] };

  const services = {
    workspaceRegistry: {
      async create(workspacePath) {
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
      async prompt(request) {
        state.prompts.push(request);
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
  assert.equal(requests.length, 0, 'malformed payloads must not reach the daemon');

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

  await host.ctx.dispose();
  assert.equal(host.ctx.listenerCount('approval/request'), 0, 'the approval listener must be detached');
  assert.ok(await waitFor(() => live.size === 0, { timeout: 2000 }), 'the stream must be closed on disposal');

  const attemptsAfterDispose = attempts;
  await host.ctx.dispose();
  await delay(150);
  assert.equal(attempts, attemptsAfterDispose, 'a disposed bridge must never reconnect');

  const forwarded = await host.ctx.emitApproval({ agent: { id: 'sess-1' }, toolName: 'bash' }, () => 'next-after-dispose');
  assert.equal(forwarded, 'next-after-dispose', 'disposal must also stop approval forwarding');
});
