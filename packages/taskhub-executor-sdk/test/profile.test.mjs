import test from 'node:test';
import assert from 'node:assert/strict';
import http from 'node:http';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';

import { createBridgeRuntime, validateAdapter } from '../src/index.js';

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

function readBody(req) {
  return new Promise((resolve) => {
    const chunks = [];
    req.on('data', (chunk) => chunks.push(chunk));
    req.on('end', () => {
      try {
        resolve(JSON.parse(Buffer.concat(chunks).toString('utf8') || '{}'));
      } catch {
        resolve({});
      }
    });
  });
}

async function createServer(handler) {
  const sockets = new Set();
  const server = http.createServer(handler);
  server.on('connection', (socket) => {
    sockets.add(socket);
    socket.on('close', () => sockets.delete(socket));
  });
  await new Promise((resolve) => server.listen(0, '127.0.0.1', resolve));
  return {
    baseUrl: `http://127.0.0.1:${server.address().port}`,
    async close() {
      for (const socket of sockets) socket.destroy();
      await new Promise((resolve) => server.close(resolve));
    },
  };
}

function tempTokenDir(t) {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'taskhub-sdk-profile-'));
  t.after(() => fs.rmSync(dir, { recursive: true, force: true }));
  return dir;
}

function writeToken(t) {
  const tokenPath = path.join(tempTokenDir(t), 'executor.token');
  fs.writeFileSync(tokenPath, 'profile-test-token', 'utf8');
  return tokenPath;
}

function makeAdapter(options = {}) {
  const adapter = {
    id: options.id ?? 'dsh-web',
    displayName: options.displayName ?? 'DeepSeek Harness (web)',
    kind: 'dsh',
    capabilities: { autoSession: true, steer: true, interrupt: true, questionModal: true },
    async createSession() { return { sessionId: 'sess-profile-1' }; },
    async sendMessage() { return true; },
    async cancelTurn() { return true; },
    subscribeEvents() { return () => {}; },
  };
  if (options.profile !== undefined) adapter.profile = options.profile;
  return adapter;
}

async function createTaskHubMock(t, options = {}) {
  const state = {
    live: new Set(),
    connections: [],
    registrations: [],
    registerAttempts: 0,
    tasksFetches: 0,
  };
  const server = await createServer(async (req, res) => {
    if (req.url.startsWith('/api/v1/events/launcher')) {
      res.writeHead(200, { 'content-type': 'text/event-stream', 'cache-control': 'no-cache' });
      res.write(': connected\n\n');
      state.live.add(res);
      state.connections.push(res);
      req.on('close', () => state.live.delete(res));
      return;
    }
    if (req.method === 'POST' && req.url === '/api/v1/executors/register') {
      state.registerAttempts += 1;
      const body = await readBody(req);
      const status = typeof options.registerStatus === 'function'
        ? options.registerStatus(state.registerAttempts)
        : (options.registerStatus ?? 200);
      if (status >= 400) {
        res.writeHead(status, { 'content-type': 'application/json' });
        res.end(JSON.stringify({ ok: false }));
        return;
      }
      state.registrations.push(body);
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ ok: true }));
      return;
    }
    if (req.method === 'GET' && req.url === '/api/v1/tasks') {
      state.tasksFetches += 1;
      const tasks = typeof options.tasks === 'function' ? options.tasks(state.tasksFetches) : (options.tasks ?? []);
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ ok: true, tasks }));
      return;
    }
    res.writeHead(404, { 'content-type': 'application/json' });
    res.end('{}');
  });
  t.after(() => server.close());
  return { baseUrl: server.baseUrl, state };
}

function mountRuntime(t, adapter, config) {
  const runtime = createBridgeRuntime(adapter, {
    reconnectBaseMs: 10,
    reconnectMaxMs: 20,
    heartbeatMs: 60_000,
    ...config,
  });
  t.after(() => runtime.dispose());
  runtime.start();
  return runtime;
}

test('validateAdapter accepts optional string profile and rejects non-string profiles', () => {
  const withoutProfile = makeAdapter();
  assert.equal(validateAdapter(withoutProfile), withoutProfile);
  for (const profile of ['web', '', '  Web  ']) {
    const adapter = makeAdapter({ profile });
    assert.equal(validateAdapter(adapter), adapter);
  }
  for (const profile of [123, null, {}, ['web'], true]) {
    assert.throws(
      () => validateAdapter(makeAdapter({ profile })),
      (err) => err instanceof TypeError && /ExecutorAdapter\.profile must be a string when provided/.test(err.message),
    );
  }
});

test('registerExecutor passes non-empty profile and omits the key when absent or blank', async (t) => {
  const tokenPath = writeToken(t);
  const mock = await createTaskHubMock(t, { tasks: [] });
  const runtime = mountRuntime(t, makeAdapter({ id: 'dsh-web', profile: ' web ' }), {
    serverUrl: mock.baseUrl,
    tokenPath,
  });
  assert.ok(await waitFor(() => mock.state.live.size === 1 && mock.state.registrations.length >= 1));
  await delay(30);
  assert.equal(mock.state.registerAttempts, 1, 'a successful first registration must not be duplicated');
  assert.equal(mock.state.registrations[0].profile, 'web');
  await runtime.dispose();

  for (const profile of [undefined, '   ']) {
    const before = mock.state.registrations.length;
    const adapter = makeAdapter({ profile });
    const second = mountRuntime(t, adapter, { serverUrl: mock.baseUrl, tokenPath });
    assert.ok(await waitFor(() => mock.state.registrations.length > before));
    const payload = mock.state.registrations[before];
    assert.equal(Object.prototype.hasOwnProperty.call(payload, 'profile'), false);
    const { git_identity: gitIdentity, ...rest } = payload;
    assert.equal(typeof gitIdentity?.configured, 'boolean');
    assert.deepEqual(rest, {
      executor_id: 'dsh-web',
      display_name: 'DeepSeek Harness (web)',
      kind: 'dsh',
      capabilities: { auto_session: true, steer: true, interrupt: true, question_modal: true },
    });
    await second.dispose();
  }
});

test('subscribeOnce only re-registers after SSE connect when the first registration failed', async (t) => {
  const tokenPath = writeToken(t);
  const mock = await createTaskHubMock(t, {
    tasks: [],
    registerStatus: (attempt) => (attempt === 1 ? 500 : 200),
  });
  mountRuntime(t, makeAdapter({ profile: 'web' }), { serverUrl: mock.baseUrl, tokenPath });
  assert.ok(await waitFor(() => mock.state.live.size === 1 && mock.state.registrations.length === 1));
  assert.equal(mock.state.registerAttempts, 2, 'failed first registration must be retried once SSE is live');
  assert.equal(mock.state.registrations[0].profile, 'web');
});

test('hydrateManagedSessions filters tasks by target_executor and executor but keeps legacy tasks', async (t) => {
  const tokenPath = writeToken(t);
  const mock = await createTaskHubMock(t, {
    tasks: [
      { task_id: 'T-TARGET-MATCH', status: 'in_progress', session_id: 'sess-a', target_executor: 'dsh-web' },
      { task_id: 'T-EXEC-MATCH', status: 'in_progress', session_id: 'sess-b', executor: 'dsh-web' },
      { task_id: 'T-TARGET-OTHER', status: 'in_progress', session_id: 'sess-c', target_executor: 'dsh-desktop' },
      { task_id: 'T-EXEC-OTHER', status: 'in_progress', session_id: 'sess-d', executor: 'codex' },
      { task_id: 'T-MIXED-OTHER', status: 'in_progress', session_id: 'sess-e', target_executor: 'dsh-web', executor: 'dsh-desktop' },
      { task_id: 'T-LEGACY', status: 'in_progress', session_id: 'sess-f' },
    ],
  });
  const runtime = mountRuntime(t, makeAdapter(), { serverUrl: mock.baseUrl, tokenPath });
  assert.ok(await waitFor(() => mock.state.tasksFetches >= 1));
  assert.ok(await waitFor(() => runtime.isManagedSession('sess-a') && runtime.isManagedSession('sess-b') && runtime.isManagedSession('sess-f')));
  assert.equal(runtime.isManagedSession('sess-c'), false);
  assert.equal(runtime.isManagedSession('sess-d'), false);
  assert.equal(runtime.isManagedSession('sess-e'), false);
  assert.equal(runtime.getManagedTaskId('sess-a'), 'T-TARGET-MATCH');
  assert.equal(runtime.getManagedTaskId('sess-f'), 'T-LEGACY');
});

test('reconnect re-hydrates only tasks belonging to this executor', async (t) => {
  const tokenPath = writeToken(t);
  const mock = await createTaskHubMock(t, {
    tasks: (fetchCount) => (fetchCount === 1
      ? [{ task_id: 'T-OTHER-FIRST', status: 'in_progress', session_id: 'sess-other-1', target_executor: 'dsh-desktop' }]
      : [
          { task_id: 'T-MINE', status: 'in_progress', session_id: 'sess-mine', target_executor: 'dsh-web' },
          { task_id: 'T-OTHER', status: 'in_progress', session_id: 'sess-other-2', executor: 'dsh-desktop' },
        ]),
  });
  const runtime = mountRuntime(t, makeAdapter(), { serverUrl: mock.baseUrl, tokenPath });
  assert.ok(await waitFor(() => mock.state.tasksFetches === 1 && mock.state.live.size === 1));
  assert.equal(runtime.isManagedSession('sess-other-1'), false);

  mock.state.connections[0].destroy();
  assert.ok(await waitFor(() => mock.state.tasksFetches >= 2 && mock.state.connections.length >= 2));
  assert.ok(await waitFor(() => runtime.isManagedSession('sess-mine')));
  assert.equal(runtime.isManagedSession('sess-other-2'), false);
  assert.equal(runtime.isManagedSession('sess-other-1'), false);
});
