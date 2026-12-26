/**
 * Offline boundary and end-to-end tests for codex-taskhub-bridge.
 *
 * All JSON-RPC and TaskHub HTTP/SSE endpoints are in-memory or loopback mocks;
 * no external OpenAI API request is ever made.
 */
import test from 'node:test';
import assert from 'node:assert/strict';
import http from 'node:http';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { PassThrough } from 'node:stream';
import { spawnSync } from 'node:child_process';
import { fileURLToPath } from 'node:url';

import { createCodexRpcClient, resolveSpawnTarget } from '../src/rpc-client.js';
import { createCodexAdapter, startCodexBridge } from '../src/index.js';
import { resolveAppLaunchCandidates } from '../src/app-launcher.js';
import { validateAdapter } from '../../../packages/taskhub-executor-sdk/src/index.js';

const HERE = path.dirname(fileURLToPath(import.meta.url));
const BIN = path.resolve(HERE, '..', 'bin', 'codex-taskhub-bridge.mjs');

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
      } catch (err) {
        resolve({});
      }
    });
  });
}

function createTempDir(t, prefix = 'codex-bridge-test-') {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), prefix));
  t.after(() => fs.rmSync(dir, { recursive: true, force: true }));
  return dir;
}

function writeToken(t) {
  const dir = createTempDir(t);
  const tokenPath = path.join(dir, 'executor.token');
  fs.writeFileSync(tokenPath, 'test-token\n', 'utf8');
  return tokenPath;
}

function processGone(pid) {
  try {
    process.kill(pid, 0);
    return false;
  } catch (err) {
    return err.code === 'ESRCH';
  }
}

function createRawMock() {
  const stdin = new PassThrough();
  const stdout = new PassThrough();
  const received = [];
  let handler = null;
  let buffer = '';
  let killCalls = 0;
  const send = (obj) => {
    if (!stdout.writableEnded) stdout.write(JSON.stringify(obj) + '\n');
  };
  stdin.on('data', (chunk) => {
    buffer += chunk.toString('utf8');
    let index = buffer.indexOf('\n');
    while (index !== -1) {
      const line = buffer.slice(0, index).trim();
      buffer = buffer.slice(index + 1);
      if (line) {
        let message;
        try { message = JSON.parse(line); } catch (err) { message = null; }
        if (message) {
          received.push(message);
          if (handler) handler(message, send);
        }
      }
      index = buffer.indexOf('\n');
    }
  });
  const transport = {
    stdin,
    stdout,
    kill() {
      killCalls += 1;
      if (!stdin.writableEnded) stdin.end();
      if (!stdout.writableEnded) stdout.end();
    },
  };
  return {
    transport,
    received,
    send,
    onMessage(fn) { handler = fn; },
    get killCalls() { return killCalls; },
  };
}

function createCodexMock(options = {}) {
  const raw = createRawMock();
  const state = {
    threadId: options.threadId || 'thr_test_1',
    activeTurnId: null,
    lastTurnId: null,
    turnSeq: 0,
    interrupts: [],
    steerRequests: [],
    interruptCompletion: options.interruptCompletion || 'immediate',
    interruptError: options.interruptError || null,
    steerError: options.steerError || null,
    emitTurnStarted: options.emitTurnStarted !== false,
    pendingInterruptedTurnId: null,
  };
  raw.onMessage((message, send) => {
    if (message.method === 'initialize') {
      send({ id: message.id, result: { userAgent: 'codex-mock/0.180.0' } });
      return;
    }
    if (message.method === 'initialized') return;
    if (message.method === 'model/list') {
      send({
        id: message.id,
        result: {
          data: [
            {
              id: 'gpt-5.3-codex',
              model: 'gpt-5.3-codex',
              displayName: 'GPT-5.3 Codex',
              hidden: false,
              supportedReasoningEfforts: [{ reasoningEffort: 'low' }, { reasoningEffort: 'high' }],
              defaultReasoningEffort: 'high',
              isDefault: true,
            },
          ],
        },
      });
      return;
    }
    if (message.method === 'thread/start') {
      send({ id: message.id, result: { thread: { id: state.threadId } } });
      return;
    }
    if (message.method === 'turn/start') {
      state.turnSeq += 1;
      const turnId = 'turn_test_' + state.turnSeq;
      state.activeTurnId = turnId;
      state.lastTurnId = turnId;
      send({ id: message.id, result: { turn: { id: turnId, status: 'inProgress' } } });
      if (state.emitTurnStarted) raw.send({ method: 'turn/started', params: { threadId: state.threadId, turnId } });
      return;
    }
    if (message.method === 'turn/steer') {
      state.steerRequests.push(message.params);
      if (state.steerError) {
        send({ id: message.id, error: state.steerError });
        return;
      }
      const expected = (message.params && message.params.expectedTurnId) || state.activeTurnId;
      send({ id: message.id, result: { turnId: expected } });
      return;
    }
    if (message.method === 'turn/interrupt') {
      state.interrupts.push(message.params);
      if (state.interruptError) {
        send({ id: message.id, error: state.interruptError });
        return;
      }
      const turnId = (message.params && message.params.turnId) || state.activeTurnId;
      state.activeTurnId = null;
      send({ id: message.id, result: {} });
      if (state.interruptCompletion === 'immediate') {
        raw.send({ method: 'turn/completed', params: { threadId: state.threadId, turnId, status: 'interrupted' } });
      } else {
        state.pendingInterruptedTurnId = turnId;
      }
      return;
    }
  });
  return {
    transport: raw.transport,
    received: raw.received,
    state,
    send: raw.send,
    get killCalls() { return raw.killCalls; },
    emitNotification(method, params) { raw.send({ method, params }); },
    emitAgentDelta(delta, opts = {}) {
      const turnId = opts.turnId || state.activeTurnId || state.lastTurnId;
      raw.send({ method: 'item/agentMessage/delta', params: { threadId: state.threadId, turnId, itemId: opts.itemId || 'msg_1', delta } });
    },
    emitAgentCompleted(text, opts = {}) {
      const turnId = opts.turnId || state.activeTurnId || state.lastTurnId;
      raw.send({ method: 'item/completed', params: { threadId: state.threadId, turnId, item: { type: 'agentMessage', id: opts.itemId || 'msg_1', text } } });
    },
    completeTurn(status = 'completed', error) {
      const turnId = state.activeTurnId || state.lastTurnId;
      state.activeTurnId = null;
      const params = { threadId: state.threadId, turnId, status };
      if (error !== undefined) params.error = error;
      raw.send({ method: 'turn/completed', params });
      return turnId;
    },
    completeInterruptedTurn() {
      const turnId = state.pendingInterruptedTurnId || state.lastTurnId;
      state.pendingInterruptedTurnId = null;
      raw.send({ method: 'turn/completed', params: { threadId: state.threadId, turnId, status: 'interrupted' } });
      return turnId;
    },
  };
}

async function createTaskHubMock(t) {
  const state = {
    live: new Set(),
    registrations: [],
    leaseBodies: [],
    boundBodies: [],
    stateReports: [],
    requests: [],
  };
  const sockets = new Set();
  const server = http.createServer(async (req, res) => {
    state.requests.push(req.method + ' ' + req.url);
    if (req.url.startsWith('/api/v1/events/launcher')) {
      res.writeHead(200, { 'content-type': 'text/event-stream', 'cache-control': 'no-cache' });
      res.write(': connected\n\n');
      state.live.add(res);
      req.on('close', () => state.live.delete(res));
      return;
    }
    if (req.method === 'POST' && req.url === '/api/v1/executors/register') {
      state.registrations.push(await readBody(req));
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ ok: true }));
      return;
    }
    if (req.method === 'GET' && req.url.startsWith('/api/v1/executors')) {
      const list = state.registrations.map((r) => ({ ...r, status: 'online' }));
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ ok: true, executors: list }));
      return;
    }
    if (req.method === 'GET' && req.url === '/api/v1/tasks') {
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ ok: true, tasks: [] }));
      return;
    }
    if (req.method === 'POST' && req.url.endsWith('/launch-lease')) {
      state.leaseBodies.push({ url: req.url, body: await readBody(req) });
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ ok: true }));
      return;
    }
    if (req.method === 'POST' && req.url.endsWith('/session-bound')) {
      state.boundBodies.push(await readBody(req));
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ ok: true }));
      return;
    }
    if (req.method === 'POST' && req.url.endsWith('/session-state')) {
      state.stateReports.push(await readBody(req));
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ ok: true }));
      return;
    }
    if (req.method === 'POST') {
      await readBody(req);
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ ok: true }));
      return;
    }
    res.writeHead(404, { 'content-type': 'application/json' });
    res.end('{}');
  });
  server.on('connection', (socket) => {
    sockets.add(socket);
    socket.on('close', () => sockets.delete(socket));
  });
  await new Promise((resolve) => server.listen(0, '127.0.0.1', resolve));
  t.after(async () => {
    for (const res of state.live) res.destroy();
    for (const socket of sockets) socket.destroy();
    await new Promise((resolve) => server.close(resolve));
  });
  return {
    baseUrl: 'http://127.0.0.1:' + server.address().port,
    state,
    sendEvent(event, payload) {
      const frame = 'event: ' + event + '\ndata: ' + JSON.stringify(payload) + '\n\n';
      for (const res of state.live) res.write(frame);
    },
  };
}

test('adapter: defaults satisfy ExecutorAdapter and invalid inputs fail safely', async (t) => {
  const mock = createCodexMock();
  const adapter = createCodexAdapter({ transport: mock.transport });
  t.after(() => adapter.dispose());
  assert.equal(validateAdapter(adapter), adapter);
  assert.equal(adapter.id, 'codex');
  assert.equal(adapter.displayName, 'Codex Client');
  assert.equal(adapter.kind, 'codex');
  assert.deepEqual(adapter.capabilities, { autoSession: true, steer: true, interrupt: true, questionModal: false });
  assert.throws(() => adapter.subscribeEvents(null), TypeError);
  await assert.rejects(() => adapter.createSession({ prompt: 'no workspace' }), /worktreePath or repoPath/);
  assert.equal(await adapter.sendMessage({ sessionId: 'missing', message: 'x' }), false);
  assert.equal(await adapter.sendMessage({ sessionId: 'missing', message: '' }), false);
  assert.equal(await adapter.cancelTurn({ sessionId: 'missing' }), false);
  const custom = createCodexAdapter({ executorId: 'codex-custom', displayName: 'Custom Codex' });
  assert.equal(custom.id, 'codex-custom');
  assert.equal(custom.displayName, 'Custom Codex');
  await custom.dispose();
  await adapter.dispose();
});

test('rpc-client: fragmented and coalesced JSONL frames deliver notifications and ignore malformed lines', async (t) => {
  const raw = createRawMock();
  const warnings = [];
  const client = createCodexRpcClient({ transport: raw.transport, requestTimeoutMs: 1000, logger: { warn: (message) => warnings.push(message) } });
  t.after(() => client.close());
  const notices = [];
  client.onNotification((method, params) => notices.push({ method, params }));
  raw.onMessage((message) => {
    if (message.method !== 'test/fragment') return;
    const response = JSON.stringify({ id: message.id, result: { ok: true } }) + '\n';
    const noticeA = JSON.stringify({ method: 'test/notice', params: { n: 1 } }) + '\n';
    const malformed = '{not-json\n';
    const noticeB = JSON.stringify({ method: 'test/notice', params: { n: 2 } }) + '\n';
    raw.transport.stdout.write(response.slice(0, 7));
    setImmediate(() => {
      raw.transport.stdout.write(response.slice(7) + noticeA + malformed + noticeB);
    });
  });
  const result = await client.request('test/fragment', { value: 1 });
  assert.deepEqual(result, { ok: true });
  assert.ok(await waitFor(() => notices.length === 2));
  assert.deepEqual(notices.map((item) => item.params.n), [1, 2]);
  assert.equal(warnings.length, 1);
  assert.match(warnings[0], /ignored malformed JSONL frame/);
});

test('rpc-client: timeout, JSON-RPC error, late response and unsupported server request are isolated', async (t) => {
  const raw = createRawMock();
  const client = createCodexRpcClient({ transport: raw.transport, requestTimeoutMs: 40 });
  t.after(() => client.close());
  raw.onMessage((message, send) => {
    if (message.method === 'slow') return;
    if (message.method === 'fail') {
      send({ id: message.id, error: { code: -32602, message: 'bad params' } });
      return;
    }
    if (message.method === 'ping') send({ id: message.id, result: { pong: true } });
  });
  await assert.rejects(() => client.request('slow', {}), (err) => err.code === 'ETIMEDOUT' && err.method === 'slow');
  await assert.rejects(() => client.request('fail', {}), (err) => err.name === 'CodexRpcError' && err.code === -32602 && /bad params/.test(err.message));
  const slowRequest = raw.received.find((message) => message.method === 'slow');
  raw.send({ id: slowRequest.id, result: { late: true } });
  raw.send({ id: 'srv-1', method: 'item/commandExecution/requestApproval', params: {} });
  assert.ok(await waitFor(() => raw.received.some((message) => message.id === 'srv-1' && message.error && message.error.code === -32601)));
  assert.deepEqual(await client.request('ping', {}), { pong: true });
});

test('rpc-client: close rejects pending requests, rejects new ones, and only kills once', async () => {
  const raw = createRawMock();
  const client = createCodexRpcClient({ transport: raw.transport, requestTimeoutMs: 5000 });
  const pending = client.request('never');
  const firstClose = client.close();
  const secondClose = client.close();
  assert.equal(firstClose, secondClose);
  assert.equal(client.isClosed(), true);
  await firstClose;
  await assert.rejects(pending, (err) => err.code === 'ECODEX_CLOSED');
  await assert.rejects(() => client.request('after-close'), (err) => err.code === 'ECODEX_CLOSED');
  assert.equal(raw.killCalls, 1);
});

test('rpc-client: real child process handshake works and close removes the process', async (t) => {
  const script = [
    "const readline = require('node:readline');",
    "const rl = readline.createInterface({ input: process.stdin });",
    "const send = (obj) => process.stdout.write(JSON.stringify(obj) + '\\n');",
    "rl.on('line', (line) => {",
    "  if (!line.trim()) return;",
    "  const msg = JSON.parse(line);",
    "  if (msg.method === 'initialize') send({ id: msg.id, result: { userAgent: 'fake-codex/0.1' } });",
    "  else if (msg.method === 'ping') send({ id: msg.id, result: { pong: true } });",
    "});",
    "rl.on('close', () => process.exit(0));",
  ].join('\n');
  const client = createCodexRpcClient({ command: process.execPath, args: ['-e', script], requestTimeoutMs: 3000 });
  t.after(() => client.close());
  const init = await client.initialize({ name: 'test-client', title: 'Test', version: '0.0.1' });
  assert.equal(init.userAgent, 'fake-codex/0.1');
  assert.deepEqual(await client.request('ping', {}), { pong: true });
  const pid = client.pid;
  assert.ok(Number.isInteger(pid) && pid > 0);
  await client.close();
  assert.equal(client.isClosed(), true);
  assert.ok(await waitFor(() => processGone(pid), { timeout: 3000 }), 'child process should exit after close');
});

test('adapter: createSession maps initialize/thread/start/turn/start and steer/idle paths', async (t) => {
  const mock = createCodexMock();
  const events = [];
  const adapter = createCodexAdapter({ transport: mock.transport, approvalPolicy: 'on-request' });
  t.after(() => adapter.dispose());
  const unsubscribe = adapter.subscribeEvents((event) => events.push(event));
  t.after(unsubscribe);
  const created = await adapter.createSession({ taskId: 'T04', groupId: 'G1', title: 'Codex Task', repoPath: '/tmp/repo', worktreePath: '/tmp/repo/.worktrees/T04', prompt: 'implement feature' });
  assert.equal(created.sessionId, 'thr_test_1');
  const methods = mock.received.slice(0, 4).map((message) => message.method);
  assert.deepEqual(methods, ['initialize', 'initialized', 'thread/start', 'turn/start']);
  const init = mock.received.find((message) => message.method === 'initialize');
  assert.equal(init.params.clientInfo.name, 'codex-taskhub-bridge');
  assert.equal(init.params.clientInfo.title, 'Codex TaskHub Bridge');
  assert.equal(typeof init.params.clientInfo.version, 'string');
  const threadStart = mock.received.find((message) => message.method === 'thread/start');
  assert.deepEqual(threadStart.params, { cwd: '/tmp/repo', approvalPolicy: 'on-request', sandbox: 'danger-full-access' });
  const turnStart = mock.received.find((message) => message.method === 'turn/start');
  assert.deepEqual(turnStart.params, { threadId: 'thr_test_1', input: [{ type: 'text', text: 'implement feature' }] });
  assert.ok(events.some((event) => event.type === 'status' && event.status === 'running'));
  assert.equal(await adapter.sendMessage({ sessionId: 'thr_test_1', message: 'small adjustment', mode: 'steer' }), true);
  const steer = mock.received.find((message) => message.method === 'turn/steer');
  assert.deepEqual(steer.params, { threadId: 'thr_test_1', input: [{ type: 'text', text: 'small adjustment' }], expectedTurnId: 'turn_test_1' });
  assert.equal(mock.received.filter((message) => message.method === 'turn/start').length, 1);
  mock.completeTurn('completed');
  assert.ok(await waitFor(() => events.some((event) => event.type === 'status' && event.status === 'idle')));
  assert.equal(await adapter.sendMessage({ sessionId: 'thr_test_1', message: 'next', mode: 'steer' }), true);
  assert.equal(mock.received.filter((message) => message.method === 'turn/start').length, 2);
});

test('adapter: turn/steer no-active-turn error falls back to a fresh turn/start', async (t) => {
  const mock = createCodexMock({ steerError: { code: -32600, message: 'no active turn' } });
  const adapter = createCodexAdapter({ transport: mock.transport });
  t.after(() => adapter.dispose());
  await adapter.createSession({ worktreePath: '/tmp/worktree', prompt: 'first' });
  assert.equal(await adapter.sendMessage({ sessionId: 'thr_test_1', message: 'second', mode: 'steer' }), true);
  const methods = mock.received.map((message) => message.method);
  const steerIndex = methods.indexOf('turn/steer');
  const startIndex = methods.lastIndexOf('turn/start');
  assert.ok(steerIndex >= 0 && startIndex > steerIndex);
  assert.equal(methods.filter((method) => method === 'turn/start').length, 2);
});

test('adapter: cancelTurn waits for interrupted completion, clears turn id, and is safe when idle', async (t) => {
  const mock = createCodexMock({ interruptCompletion: 'manual' });
  const events = [];
  const adapter = createCodexAdapter({ transport: mock.transport, interruptSettleMs: 800 });
  t.after(() => adapter.dispose());
  adapter.subscribeEvents((event) => events.push(event));
  await adapter.createSession({ worktreePath: '/tmp/worktree', prompt: 'first' });
  let settled = false;
  const cancelPromise = adapter.cancelTurn({ sessionId: 'thr_test_1' }).then((value) => { settled = true; return value; });
  assert.ok(await waitFor(() => mock.state.interrupts.length === 1));
  assert.equal(settled, false);
  mock.completeInterruptedTurn();
  assert.equal(await cancelPromise, true);
  assert.equal(settled, true);
  assert.ok(await waitFor(() => events.some((event) => event.type === 'status' && event.status === 'idle')));
  assert.equal(await adapter.sendMessage({ sessionId: 'thr_test_1', message: 'after cancel', mode: 'steer' }), true);
  const methods = mock.received.map((message) => message.method);
  assert.equal(methods.filter((method) => method === 'turn/steer').length, 0);
  assert.equal(methods.filter((method) => method === 'turn/start').length, 2);
  mock.completeTurn('completed');
  assert.ok(await waitFor(() => events.filter((event) => event.type === 'status' && event.status === 'idle').length >= 2));
  const interruptsBefore = mock.state.interrupts.length;
  assert.equal(await adapter.cancelTurn({ sessionId: 'thr_test_1' }), false);
  assert.equal(mock.state.interrupts.length, interruptsBefore);
});

test('adapter: events map running/idle, incremental excerpt, interrupted idle, failed error, and retry errors', async (t) => {
  const mock = createCodexMock();
  const events = [];
  const adapter = createCodexAdapter({ transport: mock.transport });
  t.after(() => adapter.dispose());
  adapter.subscribeEvents((event) => events.push(event));
  await adapter.createSession({ worktreePath: '/tmp/worktree', prompt: 'go' });
  mock.emitNotification('item/agentMessage/delta', { threadId: 'other_thread', turnId: 'other_turn', itemId: 'other_msg', delta: 'wrong thread' });
  mock.emitAgentDelta('Hel', { itemId: 'msg_1' });
  mock.emitAgentDelta('lo', { itemId: 'msg_1' });
  assert.ok(await waitFor(() => events.filter((event) => event.type === 'excerpt').length >= 2));
  assert.deepEqual(events.filter((event) => event.type === 'excerpt').map((event) => event.text), ['Hel', 'Hello']);
  assert.equal(events.some((event) => event.type === 'excerpt' && event.text.includes('wrong thread')), false);
  mock.emitAgentCompleted('Hello world', { itemId: 'msg_1' });
  assert.ok(await waitFor(() => events.some((event) => event.type === 'excerpt' && event.text === 'Hello world')));
  mock.completeTurn('interrupted');
  assert.ok(await waitFor(() => events.some((event) => event.type === 'status' && event.status === 'idle')));
  assert.equal(events.some((event) => event.type === 'error'), false);
  assert.equal(await adapter.sendMessage({ sessionId: 'thr_test_1', message: 'again', mode: 'steer' }), true);
  mock.emitNotification('error', { threadId: 'thr_test_1', turnId: 'turn_test_2', willRetry: true, error: { message: 'transient' } });
  assert.ok(await waitFor(() => events.some((event) => event.type === 'turn_error' && event.message === 'transient')));
  assert.equal(events.some((event) => event.type === 'error'), false);
  mock.completeTurn('failed', { message: 'boom' });
  assert.ok(await waitFor(() => events.some((event) => event.type === 'error' && /boom/.test(event.message))));
  assert.equal(events[events.length - 1].type, 'error');
});

test('adapter: cancelTurn resolves via settle timeout and clears the stale turn id', async (t) => {
  const mock = createCodexMock({ interruptCompletion: 'manual' });
  const adapter = createCodexAdapter({ transport: mock.transport, interruptSettleMs: 25 });
  t.after(() => adapter.dispose());
  await adapter.createSession({ worktreePath: '/tmp/worktree', prompt: 'first' });
  assert.equal(await adapter.cancelTurn({ sessionId: 'thr_test_1' }), true);
  assert.equal(await adapter.sendMessage({ sessionId: 'thr_test_1', message: 'next', mode: 'steer' }), true);
  const methods = mock.received.map((message) => message.method);
  assert.equal(methods.filter((method) => method === 'turn/steer').length, 0);
  assert.equal(methods.filter((method) => method === 'turn/start').length, 2);
  assert.ok(methods.lastIndexOf('turn/start') > methods.indexOf('turn/interrupt'));
});

test('startCodexBridge: launch, steer, interrupt wake, cancel, telemetry and dispose work end-to-end offline', async (t) => {
  const tokenPath = writeToken(t);
  const server = await createTaskHubMock(t);
  const mock = createCodexMock();
  const bridge = startCodexBridge({
    serverUrl: server.baseUrl,
    tokenPath,
    executorId: 'codex',
    transport: mock.transport,
    reconnectBaseMs: 10,
    reconnectMaxMs: 20,
    heartbeatMs: 5000,
    interruptSettleMs: 300,
  });
  t.after(async () => { await bridge.dispose(); });
  assert.ok(await waitFor(() => server.state.live.size === 1 && server.state.registrations.length >= 1));
  assert.equal(server.state.registrations[0].executor_id, 'codex');
  assert.equal(server.state.registrations[0].kind, 'codex');
  assert.equal(server.state.registrations[0].capabilities.steer, true);
  server.sendEvent('launch_session', { task_id: 'G261226-001-T04', group_id: 'G261226-001', title: 'Codex Task', repo_path: '/tmp/repo', worktree_path: '/tmp/repo/.worktrees/T04', prompt: 'implement feature' });
  assert.ok(await waitFor(() => server.state.boundBodies.length === 1 && mock.received.some((message) => message.method === 'turn/start')));
  assert.equal(server.state.boundBodies[0].session_id, 'thr_test_1');
  assert.ok(await waitFor(() => server.state.stateReports.some((report) => report.session_id === 'thr_test_1' && report.runtime_status === 'running')));
  mock.emitAgentDelta('partial', { itemId: 'msg_1' });
  assert.ok(await waitFor(() => server.state.stateReports.some((report) => report.last_assistant_excerpt === 'partial')));
  server.sendEvent('wake_session', { task_id: 'G261226-001-T04', session_id: 'thr_test_1', prompt_mode: 'steer', message: 'small adjustment' });
  assert.ok(await waitFor(() => mock.state.steerRequests.length === 1));
  assert.equal(mock.state.steerRequests[0].expectedTurnId, 'turn_test_1');
  assert.equal(mock.state.interrupts.length, 0);
  const startsBeforeWake = mock.received.filter((message) => message.method === 'turn/start').length;
  server.sendEvent('wake_session', { task_id: 'G261226-001-T04', session_id: 'thr_test_1', interrupt: true, message: 'deadlock break' });
  assert.ok(await waitFor(() => mock.state.interrupts.length === 1 && mock.received.filter((message) => message.method === 'turn/start').length > startsBeforeWake));
  const methods = mock.received.map((message) => message.method);
  assert.ok(methods.lastIndexOf('turn/start') > methods.indexOf('turn/interrupt'));
  mock.emitAgentDelta('new turn text', { itemId: 'msg_2' });
  assert.ok(await waitFor(() => server.state.stateReports.some((report) => report.last_assistant_excerpt === 'new turn text')));
  mock.emitAgentCompleted('final answer', { itemId: 'msg_2' });
  mock.completeTurn('completed');
  assert.ok(await waitFor(() => server.state.stateReports.some((report) => report.runtime_status === 'idle')));
  const startsBeforeNewTurn = mock.received.filter((message) => message.method === 'turn/start').length;
  server.sendEvent('wake_session', { task_id: 'G261226-001-T04', session_id: 'thr_test_1', prompt_mode: 'steer', message: 'another turn' });
  assert.ok(await waitFor(() => mock.received.filter((message) => message.method === 'turn/start').length > startsBeforeNewTurn));
  const startsBeforeCancel = mock.received.filter((message) => message.method === 'turn/start').length;
  const interruptsBeforeCancel = mock.state.interrupts.length;
  server.sendEvent('cancel_session', { task_id: 'G261226-001-T04', session_id: 'thr_test_1', reason: 'hard stop', remove_managed: true });
  assert.ok(await waitFor(() => mock.state.interrupts.length > interruptsBeforeCancel));
  await delay(80);
  assert.equal(mock.received.filter((message) => message.method === 'turn/start').length, startsBeforeCancel);
  await bridge.dispose();
  assert.ok(await waitFor(() => server.state.live.size === 0));
  assert.ok(mock.killCalls >= 1);
  await bridge.dispose();
});

test('CLI: --help exits 0, --dry-run prints resolved options, and invalid flags fail', () => {
  const help = spawnSync(process.execPath, [BIN, '--help'], { encoding: 'utf8' });
  assert.equal(help.status, 0, help.stderr);
  for (const flag of ['--executor-id', '--display-name', '--server-url', '--token-path', '--codex-bin', '--approval-policy', '--sandbox', '--launch-app', '--app-cmd', '--no-preflight', '--dry-run', '--help']) {
    assert.ok(help.stdout.includes(flag), 'help should document ' + flag);
  }
  const dry = spawnSync(process.execPath, [BIN, '--dry-run', '--executor-id', 'codex-test', '--display-name', 'Test Codex', '--server-url', 'http://127.0.0.1:9999', '--token-path', '/tmp/codex-token', '--codex-bin', '/tmp/fake-codex', '--approval-policy', 'on-request', '--sandbox', 'workspace-write', '--launch-app', '--app-cmd', '/opt/Codex'], { encoding: 'utf8' });
  assert.equal(dry.status, 0, dry.stderr);
  const parsed = JSON.parse(dry.stdout);
  assert.equal(parsed.ok, true);
  assert.equal(parsed.dry_run, true);
  assert.equal(parsed.executor_id, 'codex-test');
  assert.equal(parsed.display_name, 'Test Codex');
  assert.equal(parsed.server_url, 'http://127.0.0.1:9999');
  assert.equal(parsed.token_path, '/tmp/codex-token');
  assert.equal(parsed.codex_bin, '/tmp/fake-codex');
  assert.equal(parsed.approval_policy, 'on-request');
  assert.equal(parsed.sandbox, 'workspace-write');
  assert.equal(parsed.launch_app, true);
  assert.equal(parsed.app_cmd, '/opt/Codex');
  assert.equal(parsed.preflight, true);
  const unknown = spawnSync(process.execPath, [BIN, '--unknown'], { encoding: 'utf8' });
  assert.equal(unknown.status, 2);
  assert.match(unknown.stderr, /unknown option/);
  const badUrl = spawnSync(process.execPath, [BIN, '--dry-run', '--server-url', 'ftp://x'], { encoding: 'utf8' });
  assert.equal(badUrl.status, 2);
  assert.match(badUrl.stderr, /http\(s\) URL/);
  const badSandbox = spawnSync(process.execPath, [BIN, '--dry-run', '--sandbox', 'invalid'], { encoding: 'utf8' });
  assert.equal(badSandbox.status, 2);
  assert.match(badSandbox.stderr, /--sandbox/);
});

test('adapter: default codexBin spawns app-server stdio and respawns cleanly after unexpected exit', { skip: process.platform === 'win32' }, async (t) => {
  const dir = createTempDir(t);
  const marker = path.join(dir, 'marker.txt');
  const fakeBin = path.join(dir, 'fake-codex');
  const script = [
    '#!/usr/bin/env node',
    "const fs = require('node:fs');",
    "const args = process.argv.slice(2);",
    "const marker = process.env.CODEX_T04_MARKER;",
    "const writeMarker = (kind) => { if (marker) fs.appendFileSync(marker, kind + '\\n'); };",
    "if (args.length === 1 && args[0] === 'app-server') {",
    "  writeMarker('app-server');",
    "  const readline = require('node:readline');",
    "  const rl = readline.createInterface({ input: process.stdin });",
    "  const send = (obj) => process.stdout.write(JSON.stringify(obj) + '\\n');",
    "  let count = 0;",
    "  rl.on('line', (line) => {",
    "    if (!line.trim()) return;",
    "    const msg = JSON.parse(line);",
    "    if (msg.method === 'initialize') send({ id: msg.id, result: { userAgent: 'fake-codex/0.1' } });",
    "    else if (msg.method === 'thread/start') { count += 1; send({ id: msg.id, result: { thread: { id: 'thr_stdio_' + process.pid + '_' + count } } }); }",
    "    else if (msg.method === 'turn/start') {",
    "      send({ id: msg.id, result: { turn: { id: 'turn_stdio_1', status: 'inProgress' } } });",
    "      if (msg.params?.input?.[0]?.text === 'crash-after-start') setTimeout(() => process.exit(1), 20);",
    "    }",
    "  });",
    "  rl.on('close', () => process.exit(0));",
    "  return;",
    "}",
    "process.exit(1);",
  ].join('\n');
  fs.writeFileSync(fakeBin, script, { mode: 0o755 });
  const adapter = createCodexAdapter({
    codexBin: fakeBin,
    env: { ...process.env, CODEX_T04_MARKER: marker },
    requestTimeoutMs: 3000,
    interruptSettleMs: 200,
  });
  t.after(() => adapter.dispose());
  const first = await adapter.createSession({ worktreePath: '/tmp/codex-stdio-test', prompt: 'crash-after-start' });
  assert.match(first.sessionId, /^thr_stdio_/);
  await delay(80);
  const second = await adapter.createSession({ worktreePath: '/tmp/codex-stdio-test', prompt: 'recovered' });
  assert.match(second.sessionId, /^thr_stdio_/);
  assert.notEqual(second.sessionId, first.sessionId);
  const markerLines = fs.readFileSync(marker, 'utf8').trim().split('\n');
  assert.deepEqual(markerLines, ['app-server', 'app-server']);
  await adapter.dispose();
});

test('cross-platform: resolveSpawnTarget and resolveAppLaunchCandidates cover win32/darwin/linux', () => {
  assert.deepEqual(resolveSpawnTarget('codex', ['app-server'], 'linux'), { command: 'codex', args: ['app-server'], shell: false });
  assert.deepEqual(resolveSpawnTarget('codex', ['app-server'], 'darwin'), { command: 'codex', args: ['app-server'], shell: false });
  const winCmd = resolveSpawnTarget('codex', ['app-server'], 'win32', { PATH: 'C:\\npm' }, (p) => p === 'C:\\npm\\codex.cmd');
  assert.deepEqual(winCmd, { command: 'C:\\npm\\codex.cmd', args: ['app-server'], shell: true });
  const winExe = resolveSpawnTarget('codex', ['app-server'], 'win32', { PATH: 'C:\\bin' }, (p) => p === 'C:\\bin\\codex.exe');
  assert.deepEqual(winExe, { command: 'C:\\bin\\codex.exe', args: ['app-server'], shell: false });

  const macPlan = resolveAppLaunchCandidates({ platform: 'darwin' });
  assert.equal(macPlan[0].command, 'open');
  assert.deepEqual(macPlan[0].args, ['-a', 'Codex']);

  const winPlan = resolveAppLaunchCandidates({
    platform: 'win32',
    env: { LOCALAPPDATA: 'C:\\Users\\demo\\AppData\\Local' },
    existsSync: (p) => p.endsWith('\\Programs\\Codex\\Codex.exe'),
  });
  assert.equal(winPlan[0].command, 'C:\\Users\\demo\\AppData\\Local\\Programs\\Codex\\Codex.exe');

  const linuxPlan = resolveAppLaunchCandidates({
    platform: 'linux',
    existsSync: (p) => p === '/usr/lib/chatgpt/ChatGPT',
  });
  assert.equal(linuxPlan[0].command, '/usr/lib/chatgpt/ChatGPT');

  const customPlan = resolveAppLaunchCandidates({ platform: 'linux', appCmd: '/custom/codex-gui' });
  assert.equal(customPlan[0].command, '/custom/codex-gui');
  assert.equal(customPlan[0].shell, true);
});

test('CLI daemon: up fails fast without registering online when codex preflight fails', { skip: process.platform === 'win32' }, async (t) => {
  const dir = createTempDir(t);
  const home = path.join(dir, 'taskhub-home');
  fs.mkdirSync(home, { recursive: true });
  const tokenPath = path.join(home, 'executor.token');
  fs.writeFileSync(tokenPath, 'codex-test-token\n', 'utf8');
  const server = await createTaskHubMock(t);
  const env = { ...process.env, TASKHUB_HOME: home };

  const up = spawnSync(process.execPath, [
    BIN, 'up',
    '--executor-id', 'codex-bad',
    '--server-url', server.baseUrl,
    '--token-path', tokenPath,
    '--codex-bin', path.join(dir, 'does-not-exist-codex'),
  ], { encoding: 'utf8', env });
  assert.notEqual(up.status, 0, 'up must exit non-zero when codex preflight fails');
  assert.match(up.stderr, /preflight|exited early/i);
  assert.equal(server.state.registrations.length, 0, 'must never register online if codex preflight fails');
});

test('CLI daemon: up -> status -> down passes preflight and manages detached process', { skip: process.platform === 'win32' }, async (t) => {
  const dir = createTempDir(t);
  const home = path.join(dir, 'taskhub-home');
  fs.mkdirSync(home, { recursive: true });
  const tokenPath = path.join(home, 'executor.token');
  fs.writeFileSync(tokenPath, 'codex-test-token\n', 'utf8');
  const fakeCodex = path.join(dir, 'fake-codex-ok');
  fs.writeFileSync(fakeCodex, [
    '#!/usr/bin/env node',
    "const rl = require('node:readline').createInterface({ input: process.stdin });",
    "rl.on('line', (line) => {",
    "  if (!line.trim()) return;",
    "  const msg = JSON.parse(line);",
    "  if (msg.method === 'initialize') process.stdout.write(JSON.stringify({ id: msg.id, result: { userAgent: 'fake-codex/0.180.0' } }) + '\\n');",
    "  else if (msg.method === 'model/list') process.stdout.write(JSON.stringify({ id: msg.id, result: { data: [{ id: 'gpt-5.3-codex', model: 'gpt-5.3-codex', displayName: 'GPT-5.3 Codex', supportedReasoningEfforts: [{ reasoningEffort: 'high' }], defaultReasoningEffort: 'high', isDefault: true }] } }) + '\\n');",
    '});',
  ].join('\n'), { mode: 0o755 });
  const server = await createTaskHubMock(t);
  const env = { ...process.env, TASKHUB_HOME: home };

  const up = spawnSync(process.execPath, [
    BIN, 'up',
    '--executor-id', 'codex-bg',
    '--server-url', server.baseUrl,
    '--token-path', tokenPath,
    '--codex-bin', fakeCodex,
  ], { encoding: 'utf8', env });
  assert.equal(up.status, 0, up.stderr);
  const upData = JSON.parse(up.stdout);
  assert.equal(upData.ok, true);
  assert.equal(upData.started, true);
  assert.equal(upData.running, true);
  assert.ok(upData.pid > 0);
  t.after(() => {
    spawnSync(process.execPath, [BIN, 'down', '--executor-id', 'codex-bg'], { encoding: 'utf8', env });
  });

  assert.ok(await waitFor(() => server.state.registrations.some((r) => r.executor_id === 'codex-bg')), 'daemon must register executor');

  const st = spawnSync(process.execPath, [
    BIN, 'status',
    '--executor-id', 'codex-bg',
    '--server-url', server.baseUrl,
    '--token-path', tokenPath,
  ], { encoding: 'utf8', env });
  assert.equal(st.status, 0, st.stderr);
  const stData = JSON.parse(st.stdout);
  assert.equal(stData.running, true);
  assert.equal(stData.pid, upData.pid);

  const down = spawnSync(process.execPath, [BIN, 'down', '--executor-id', 'codex-bg'], { encoding: 'utf8', env });
  assert.equal(down.status, 0, down.stderr);
  const downData = JSON.parse(down.stdout);
  assert.equal(downData.ok, true);
  assert.equal(downData.stopped, true);
  assert.equal(downData.running, false);
});

test('adapter: listModels maps model/list and createSession forwards model + reasoningEffort', async (t) => {
  const mock = createCodexMock();
  const adapter = createCodexAdapter({ transport: mock.transport });
  t.after(() => adapter.dispose());
  const models = await adapter.listModels();
  assert.equal(models.length, 1);
  assert.equal(models[0].id, 'gpt-5.3-codex');
  assert.deepEqual(models[0].reasoning_efforts, ['low', 'high']);
  assert.equal(models[0].default_effort, 'high');

  await adapter.createSession({
    repoPath: '/tmp/repo',
    worktreePath: '/tmp/repo/.wt/T1',
    model: 'gpt-5.3-codex',
    modelProvider: 'openai',
    reasoningEffort: 'high',
    prompt: 'implement',
  });
  const ts = mock.received.find((m) => m.method === 'thread/start');
  assert.equal(ts.params.model, 'gpt-5.3-codex');
  assert.equal(ts.params.modelProvider, 'openai');
  const turn = mock.received.find((m) => m.method === 'turn/start');
  assert.equal(turn.params.effort, 'high');
});
