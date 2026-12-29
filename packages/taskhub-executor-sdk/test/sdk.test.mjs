import test from 'node:test';
import assert from 'node:assert/strict';
import http from 'node:http';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';

import {
  createBridgeRuntime,
  resolveTokenPath,
  validateAdapter,
} from '../src/index.js';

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

function writeSseHead(res) {
  res.writeHead(200, { 'content-type': 'text/event-stream', 'cache-control': 'no-cache' });
  res.write(': connected\n\n');
}

function writeSseEvent(res, event, payload) {
  res.write(`event: ${event}\ndata: ${JSON.stringify(payload)}\n\n`);
}

function tempTokenDir(t) {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'taskhub-executor-sdk-'));
  t.after(() => fs.rmSync(dir, { recursive: true, force: true }));
  return dir;
}

function writeToken(dir, value = 'sdk-test-token') {
  const tokenPath = path.join(dir, 'executor.token');
  fs.writeFileSync(tokenPath, `${value}\n`, 'utf8');
  return tokenPath;
}

function makeAdapter(options = {}) {
  const calls = { create: [], send: [], cancel: [], disposeSession: [], managed: [], order: [] };
  const emitter = { emit: null, unsubscribed: 0 };
  const adapter = {
    id: options.id ?? 'mock-exec',
    displayName: options.displayName ?? 'Mock Executor',
    kind: options.kind ?? 'mock',
    capabilities: options.capabilities ?? { autoSession: true, steer: true, interrupt: true, questionModal: false },
    async createSession(req) {
      calls.create.push(req);
      calls.order.push('create');
      if (options.createSession) return options.createSession(req);
      return { sessionId: options.sessionId ?? 'sess-mock-1' };
    },
    async sendMessage(req) {
      calls.send.push(req);
      calls.order.push('send');
      if (options.sendMessage) return options.sendMessage(req);
      return true;
    },
    async cancelTurn(req) {
      calls.cancel.push(req);
      calls.order.push('cancel');
      if (options.cancelTurn) return options.cancelTurn(req);
      return true;
    },
    subscribeEvents(emit) {
      emitter.emit = emit;
      return () => {
        emitter.emit = null;
        emitter.unsubscribed += 1;
      };
    },
    onManagedSessionChange(sessionId, taskId) {
      calls.managed.push([sessionId, taskId]);
    },
  };
  if (options.disposeSession) {
    adapter.disposeSession = async (req) => {
      calls.disposeSession.push(req);
      return options.disposeSession(req);
    };
  }
  return { adapter, calls, emitter };
}

async function createTaskHubMock(t, options = {}) {
  const state = {
    live: new Set(),
    connections: [],
    registrations: [],
    launcherUrls: [],
    tasksFetches: 0,
    stateReports: [],
    leaseBodies: [],
    boundBodies: [],
    registerAttempts: 0,
  };
  const server = await createServer(async (req, res) => {
    if (req.url.startsWith('/api/v1/events/launcher')) {
      state.launcherUrls.push(req.url);
      writeSseHead(res);
      state.live.add(res);
      state.connections.push(res);
      req.on('close', () => state.live.delete(res));
      return;
    }
    if (req.method === 'POST' && req.url === '/api/v1/executors/register') {
      state.registerAttempts += 1;
      if (options.registerStatus) {
        res.writeHead(options.registerStatus, { 'content-type': 'application/json' });
        res.end(JSON.stringify({ ok: false }));
        return;
      }
      const body = await readBody(req);
      state.registrations.push(body);
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ ok: true }));
      return;
    }
    if (req.method === 'GET' && req.url === '/api/v1/tasks') {
      state.tasksFetches += 1;
      const tasks = typeof options.tasks === 'function' ? options.tasks() : (options.tasks ?? []);
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ ok: true, tasks }));
      return;
    }
    if (req.method === 'POST' && req.url.endsWith('/launch-lease')) {
      const body = await readBody(req);
      state.leaseBodies.push({ url: req.url, body });
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ ok: true, acquired: true }));
      return;
    }
    if (req.method === 'POST' && req.url.endsWith('/session-bound')) {
      const body = await readBody(req);
      state.boundBodies.push(body);
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ ok: true }));
      return;
    }
    if (req.method === 'POST' && req.url.endsWith('/session-state')) {
      const body = await readBody(req);
      state.stateReports.push(body);
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ ok: true }));
      return;
    }
    if (options.onRequest) {
      const body = req.method === 'POST' ? await readBody(req) : undefined;
      if (await options.onRequest(req, res, body, state)) return;
    }
    res.writeHead(404, { 'content-type': 'application/json' });
    res.end('{}');
  });
  t.after(() => server.close());
  return { baseUrl: server.baseUrl, state };
}

function mountRuntime(t, adapter, config = {}) {
  const runtime = createBridgeRuntime(adapter, {
    reconnectBaseMs: 10,
    reconnectMaxMs: 20,
    heartbeatMs: 5000,
    ...config,
  });
  t.after(() => runtime.dispose());
  runtime.start();
  return runtime;
}

test('validateAdapter rejects malformed contracts and accepts a complete adapter', () => {
  const { adapter } = makeAdapter();
  assert.equal(validateAdapter(adapter), adapter);
  const cases = [
    [null, /must be an object/],
    [42, /must be an object/],
    [{ ...adapter, id: '' }, /id must be a non-empty string/],
    [{ ...adapter, displayName: '   ' }, /displayName must be a non-empty string/],
    [{ ...adapter, kind: 7 }, /kind must be a non-empty string/],
    [{ ...adapter, capabilities: null }, /capabilities must be an object/],
    [{ ...adapter, capabilities: { ...adapter.capabilities, steer: 'yes' } }, /capabilities.steer must be a boolean/],
    [{ ...adapter, createSession: undefined }, /createSession must be a function/],
    [{ ...adapter, sendMessage: 'nope' }, /sendMessage must be a function/],
    [{ ...adapter, cancelTurn: null }, /cancelTurn must be a function/],
    [{ ...adapter, subscribeEvents: {} }, /subscribeEvents must be a function/],
    [{ ...adapter, disposeSession: 'nope' }, /disposeSession must be a function when provided/],
    [{ ...adapter, handleQuestion: 'nope' }, /handleQuestion must be a function when provided/],
    [{ ...adapter, onManagedSessionChange: 'nope' }, /onManagedSessionChange must be a function when provided/],
  ];
  for (const [candidate, pattern] of cases) {
    assert.throws(() => validateAdapter(candidate), pattern);
  }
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

test('runtime registers executor first, subscribes with executor_id and exposes capabilities', async (t) => {
  const dir = tempTokenDir(t);
  const tokenPath = writeToken(dir);
  const mock = await createTaskHubMock(t);
  const { adapter } = makeAdapter({
    id: 'mock-exec',
    displayName: 'Mock Executor',
    kind: 'mock',
    capabilities: { autoSession: true, steer: true, interrupt: false, questionModal: true },
  });
  const runtime = mountRuntime(t, adapter, { serverUrl: mock.baseUrl, tokenPath });

  assert.ok(await waitFor(() => mock.state.live.size === 1 && mock.state.registrations.length >= 1 && mock.state.tasksFetches >= 1));
  const { git_identity: gitIdentity, ...registered } = mock.state.registrations[0];
  assert.equal(typeof gitIdentity?.configured, 'boolean');
  assert.deepEqual(registered, {
    executor_id: 'mock-exec',
    display_name: 'Mock Executor',
    kind: 'mock',
    capabilities: { auto_session: true, steer: true, interrupt: false, question_modal: true },
  });
  assert.equal(mock.state.launcherUrls[0], '/api/v1/events/launcher?executor_id=mock-exec');
  assert.equal(mock.state.tasksFetches, 1);
  assert.equal(runtime.isManagedSession('anything'), false);
});

test('legacy servers returning 404 on executor registration are tolerated silently', async (t) => {
  const dir = tempTokenDir(t);
  const tokenPath = writeToken(dir);
  const warnings = [];
  const mock = await createTaskHubMock(t, { registerStatus: 404 });
  const { adapter } = makeAdapter();
  mountRuntime(t, adapter, {
    serverUrl: mock.baseUrl,
    tokenPath,
    logger: { warn: (message) => warnings.push(message) },
  });
  assert.ok(await waitFor(() => mock.state.live.size === 1 && mock.state.tasksFetches === 1));
  assert.equal(mock.state.registerAttempts, 1);
  assert.ok(warnings.every((line) => !line.includes('registration')), '404 registration must not surface as a warning');
});

test('launch_session leases with executor_id, creates the session and posts session-bound', async (t) => {
  const dir = tempTokenDir(t);
  const tokenPath = writeToken(dir);
  const mock = await createTaskHubMock(t);
  const { adapter, calls } = makeAdapter({ sessionId: 'sess-launched-1' });
  mountRuntime(t, adapter, { serverUrl: mock.baseUrl, tokenPath });
  assert.ok(await waitFor(() => mock.state.live.size === 1 && mock.state.tasksFetches === 1));

  for (const res of mock.state.live) {
    writeSseEvent(res, 'launch_session', {
      task_id: 'T-LAUNCH',
      group_id: 'G-LAUNCH',
      title: 'Launch Test',
      repo_path: '/tmp/repo',
      worktree_path: '/tmp/repo/.worktrees/T-LAUNCH',
      prompt: 'do the work',
    });
  }
  assert.ok(await waitFor(() => mock.state.leaseBodies.length === 1 && mock.state.boundBodies.length === 1 && calls.managed.length === 1));

  const lease = mock.state.leaseBodies[0];
  assert.equal(lease.url, '/api/v1/tasks/T-LAUNCH/launch-lease');
  assert.equal(lease.body.executor_id, 'mock-exec');
  assert.ok(typeof lease.body.instance_id === 'string' && lease.body.instance_id.length > 0);
  assert.deepEqual(calls.create[0], {
    taskId: 'T-LAUNCH',
    groupId: 'G-LAUNCH',
    title: 'Launch Test',
    repoPath: '/tmp/repo',
    worktreePath: '/tmp/repo/.worktrees/T-LAUNCH',
    prompt: 'do the work',
  });
  assert.deepEqual(mock.state.boundBodies[0], {
    session_id: 'sess-launched-1',
    instance_id: lease.body.instance_id,
  });
  assert.deepEqual(calls.managed, [['sess-launched-1', 'T-LAUNCH']]);
  assert.equal(calls.send.length, 0, 'createSession owns the initial prompt; runtime only delivers wake messages');
});

test('wake_session uses steer normally, cancels before send on interrupt, and tolerates a cold cancel error', async (t) => {
  const dir = tempTokenDir(t);
  const tokenPath = writeToken(dir);
  const mock = await createTaskHubMock(t);
  let cancelThrows = false;
  const { adapter, calls } = makeAdapter({
    cancelTurn: () => {
      if (cancelThrows) throw new Error('session/not-found');
    },
  });
  mountRuntime(t, adapter, { serverUrl: mock.baseUrl, tokenPath });
  assert.ok(await waitFor(() => mock.state.live.size === 1 && mock.state.tasksFetches === 1));

  for (const res of mock.state.live) {
    writeSseEvent(res, 'wake_session', {
      task_id: 'T-WAKE',
      session_id: 'sess-wake-1',
      message: 'adjust now',
    });
  }
  assert.ok(await waitFor(() => calls.send.length === 1));
  assert.deepEqual(calls.send[0], { sessionId: 'sess-wake-1', message: 'adjust now', mode: 'steer' });
  assert.equal(calls.cancel.length, 0, 'ordinary steer wake must not cancel an active turn');

  const orderBeforeInterrupt = calls.order.length;
  for (const res of mock.state.live) {
    writeSseEvent(res, 'wake_session', {
      task_id: 'T-WAKE',
      session_id: 'sess-wake-1',
      interrupt: true,
      message: 'stop and fix',
    });
  }
  assert.ok(await waitFor(() => calls.send.length === 2));
  assert.deepEqual(calls.order.slice(orderBeforeInterrupt), ['cancel', 'send']);
  assert.deepEqual(calls.send[1], { sessionId: 'sess-wake-1', message: 'stop and fix', mode: 'steer' });

  cancelThrows = true;
  for (const res of mock.state.live) {
    writeSseEvent(res, 'wake_session', {
      task_id: 'T-WAKE',
      session_id: 'sess-wake-1',
      interrupt: true,
      prompt_mode: 'queue',
      message: 'cold interrupt still prompts',
    });
  }
  assert.ok(await waitFor(() => calls.send.length === 3));
  assert.deepEqual(calls.send[2], { sessionId: 'sess-wake-1', message: 'cold interrupt still prompts', mode: 'queue' });
  assert.equal(calls.cancel.length, 2);
});

test('cancel_session preempts the serial launch queue without prompting', async (t) => {
  const dir = tempTokenDir(t);
  const tokenPath = writeToken(dir);
  const mock = await createTaskHubMock(t);
  let releaseCreate;
  const createGate = new Promise((resolve) => {
    releaseCreate = resolve;
  });
  t.after(() => releaseCreate());
  const { adapter, calls } = makeAdapter({
    async createSession() {
      await createGate;
      return { sessionId: 'sess-late' };
    },
  });
  mountRuntime(t, adapter, { serverUrl: mock.baseUrl, tokenPath });
  assert.ok(await waitFor(() => mock.state.live.size === 1 && mock.state.tasksFetches === 1));

  for (const res of mock.state.live) {
    writeSseEvent(res, 'launch_session', {
      task_id: 'T-BLOCKED',
      worktree_path: '/tmp/wt-blocked',
      title: 'Blocked',
      prompt: 'go',
    });
  }
  assert.ok(await waitFor(() => calls.create.length === 1), 'launch handler should be blocked inside createSession');

  for (const res of mock.state.live) {
    writeSseEvent(res, 'cancel_session', { session_id: 'sess-preempt', reason: 'emergency' });
  }
  assert.ok(await waitFor(() => calls.cancel.length === 1));
  assert.deepEqual(calls.cancel[0], { sessionId: 'sess-preempt' });
  assert.equal(calls.send.length, 0, 'cancel_session must never send a prompt');
  assert.equal(mock.state.boundBodies.length, 0, 'blocked launch must not bind a session before createSession resolves');

  releaseCreate();
  assert.ok(await waitFor(() => mock.state.boundBodies.length === 1));
});

test('remove_managed detaches the session, stops heartbeats and disposes the session', async (t) => {
  const dir = tempTokenDir(t);
  const tokenPath = writeToken(dir);
  const mock = await createTaskHubMock(t, {
    tasks: () => [{ task_id: 'T-HB', status: 'in_progress', session_id: 'sess-hb' }],
  });
  const { adapter, calls, emitter } = makeAdapter({
    disposeSession: async () => {},
  });
  const runtime = mountRuntime(t, adapter, { serverUrl: mock.baseUrl, tokenPath, heartbeatMs: 25 });
  assert.ok(await waitFor(() => mock.state.live.size === 1 && mock.state.tasksFetches === 1));
  assert.ok(await waitFor(() => runtime.isManagedSession('sess-hb')));

  emitter.emit({ type: 'status', sessionId: 'sess-hb', status: 'running' });
  assert.ok(await waitFor(() => mock.state.stateReports.length >= 1));
  assert.ok(await waitFor(() => calls.managed.some(([sid]) => sid === 'sess-hb')));

  for (const res of mock.state.live) {
    writeSseEvent(res, 'cancel_session', {
      task_id: 'T-HB',
      session_id: 'sess-hb',
      reason: 'task cancelled',
      remove_managed: true,
    });
  }
  assert.ok(await waitFor(() => calls.managed.some(([sid, taskId]) => sid === 'sess-hb' && taskId === null)));
  assert.ok(await waitFor(() => calls.disposeSession.length === 1));
  assert.equal(runtime.isManagedSession('sess-hb'), false);
  await delay(20);
  const stableCount = mock.state.stateReports.length;
  await delay(110);
  assert.equal(mock.state.stateReports.length, stableCount, 'remove_managed must stop heartbeat reports immediately');
});

test('reconnect re-registers and immediately re-reports already-running sessions', async (t) => {
  const dir = tempTokenDir(t);
  const tokenPath = writeToken(dir);
  const mock = await createTaskHubMock(t, {
    tasks: () => [{ task_id: 'T-RECONNECT', status: 'in_progress', session_id: 'sess-reconnect' }],
  });
  const { adapter, emitter } = makeAdapter();
  const runtime = mountRuntime(t, adapter, {
    serverUrl: mock.baseUrl,
    tokenPath,
    heartbeatMs: 60000,
  });

  assert.ok(await waitFor(() => mock.state.live.size === 1 && mock.state.tasksFetches === 1));
  assert.ok(await waitFor(() => runtime.isManagedSession('sess-reconnect')));
  emitter.emit({ type: 'status', sessionId: 'sess-reconnect', status: 'running' });
  assert.ok(await waitFor(() => mock.state.stateReports.length >= 1));
  const beforeReconnect = mock.state.stateReports.length;

  mock.state.connections[0].destroy();
  assert.ok(await waitFor(() => mock.state.live.size === 1 && mock.state.connections.length >= 2 && mock.state.tasksFetches >= 2));
  assert.ok(
    await waitFor(
      () => mock.state.stateReports.slice(beforeReconnect).some((report) => report.session_id === 'sess-reconnect' && report.runtime_status === 'running'),
      { timeout: 2000 },
    ),
    'reconnect must re-report running sessions without waiting for the 60s heartbeat',
  );
  assert.ok(mock.state.registrations.length >= 2, 'each subscription attempt registers before connecting');
});

test('question interception polls managed sessions and passes unmanaged sessions through without telemetry', async (t) => {
  const dir = tempTokenDir(t);
  const tokenPath = writeToken(dir);
  let questionMode = 'json';
  let pollCount = 0;
  const questions = [{ id: 'q1', question: 'Use A?' }];
  const mock = await createTaskHubMock(t, {
    tasks: () => [{ task_id: 'T-QUESTIONS', status: 'in_progress', session_id: 'sess-q' }],
    async onRequest(req, res, body, state) {
      if (req.method === 'POST' && req.url === '/api/v1/tasks/T-QUESTIONS/questions') {
        state.questionPosts = state.questionPosts ?? [];
        state.questionPosts.push(body);
        res.writeHead(201, { 'content-type': 'application/json' });
        res.end(JSON.stringify({ ok: true, question: { question_id: 'Q-1', status: 'pending' } }));
        return true;
      }
      if (req.method === 'GET' && req.url === '/api/v1/tasks/T-QUESTIONS/questions/Q-1') {
        pollCount += 1;
        if (questionMode === 'fail') {
          res.writeHead(503, { 'content-type': 'application/json' });
          res.end(JSON.stringify({ ok: false }));
          return true;
        }
        res.writeHead(200, { 'content-type': 'application/json' });
        if (pollCount < 2) {
          res.end(JSON.stringify({ ok: true, question: { question_id: 'Q-1', status: 'pending' } }));
          return true;
        }
        res.end(JSON.stringify({
          ok: true,
          question: {
            question_id: 'Q-1',
            status: 'answered',
            answers_json: JSON.stringify([{ id: 'q1', selected: ['A'], custom: 'confirmed' }]),
          },
        }));
        return true;
      }
      return false;
    },
  });
  const { adapter } = makeAdapter();
  const runtime = mountRuntime(t, adapter, { serverUrl: mock.baseUrl, tokenPath, questionPollMs: 10, questionTimeoutMs: 500 });
  assert.ok(await waitFor(() => mock.state.live.size === 1 && mock.state.tasksFetches === 1));
  assert.ok(await waitFor(() => runtime.isManagedSession('sess-q')));

  const unmanaged = await runtime.handleQuestion(
    { agent: { id: 'manual-session' }, questions },
    async () => 'manual-next',
  );
  assert.equal(unmanaged, 'manual-next');
  assert.equal(mock.state.questionPosts?.length ?? 0, 0);
  assert.equal(mock.state.stateReports.length, 0);

  const managed = await runtime.handleQuestion(
    { agent: { id: 'sess-q' }, questions },
    async () => 'managed-next',
  );
  assert.deepEqual(managed, { answers: [{ id: 'q1', selected: ['A'], custom: 'confirmed' }] });
  assert.equal(mock.state.questionPosts.length, 1);
  assert.equal(mock.state.questionPosts[0].source, 'bridge_modal');
  assert.deepEqual(mock.state.questionPosts[0].questions, questions);
  assert.ok(await waitFor(() => mock.state.stateReports.some((report) => report.runtime_status === 'waiting_question' && report.pending_input === 'question')));
  assert.ok(await waitFor(() => mock.state.stateReports.some((report) => report.runtime_status === 'running' && report.pending_input === '')));
  assert.ok(mock.state.stateReports.every((report) => report.session_id === 'sess-q'));

  questionMode = 'fail';
  pollCount = 0;
  let nextCalls = 0;
  const fallback = await runtime.handleQuestion(
    { agent: { id: 'sess-q' }, questions },
    async () => {
      nextCalls += 1;
      return 'fallback-next';
    },
  );
  assert.equal(nextCalls, 1);
  assert.equal(fallback, 'fallback-next');
});

test('adapter events for unmanaged sessions never leak telemetry', async (t) => {
  const dir = tempTokenDir(t);
  const tokenPath = writeToken(dir);
  const mock = await createTaskHubMock(t);
  const { adapter, emitter } = makeAdapter();
  mountRuntime(t, adapter, { serverUrl: mock.baseUrl, tokenPath, heartbeatMs: 25 });
  assert.ok(await waitFor(() => mock.state.live.size === 1 && mock.state.tasksFetches === 1));

  emitter.emit({ type: 'status', sessionId: 'manual-session', status: 'running' });
  emitter.emit({ type: 'excerpt', sessionId: 'manual-session', text: 'secret' });
  emitter.emit({ type: 'error', sessionId: 'manual-session', message: 'boom' });
  emitter.emit({ type: 'turn_error', sessionId: 'manual-session', message: 'turn boom' });
  emitter.emit({ type: 'usage', sessionId: 'manual-session', inputTokens: 10, outputTokens: 5 });
  await delay(90);
  assert.equal(mock.state.stateReports.length, 0);
});

test('usage events forward token counters in session-state payloads and are omitted when absent', async (t) => {
  const dir = tempTokenDir(t);
  const tokenPath = writeToken(dir);
  const mock = await createTaskHubMock(t, {
    tasks: () => [{ task_id: 'T-USAGE', status: 'in_progress', session_id: 'sess-usage' }],
  });
  const { adapter, emitter } = makeAdapter();
  const runtime = mountRuntime(t, adapter, { serverUrl: mock.baseUrl, tokenPath, heartbeatMs: 60000 });
  assert.ok(await waitFor(() => mock.state.live.size === 1 && mock.state.tasksFetches === 1));
  assert.ok(await waitFor(() => runtime.isManagedSession('sess-usage')));

  emitter.emit({ type: 'status', sessionId: 'sess-usage', status: 'running' });
  assert.ok(await waitFor(() => mock.state.stateReports.length >= 1));
  assert.ok(
    mock.state.stateReports.every((report) => !('usage' in report)),
    'session-state reports must omit usage when no usage event has been seen',
  );

  emitter.emit({
    type: 'usage',
    sessionId: 'sess-usage',
    inputTokens: 120,
    outputTokens: 45,
    cachedInputTokens: 30,
  });
  assert.ok(
    await waitFor(() =>
      mock.state.stateReports.some(
        (report) =>
          report.session_id === 'sess-usage' &&
          report.usage &&
          report.usage.input_tokens === 120 &&
          report.usage.output_tokens === 45 &&
          report.usage.cached_input_tokens === 30,
      ),
    ),
  );

  const beforeInvalid = mock.state.stateReports.length;
  emitter.emit({ type: 'usage', sessionId: 'sess-usage', inputTokens: -1, outputTokens: 'many' });
  await delay(40);
  assert.equal(mock.state.stateReports.length, beforeInvalid, 'invalid usage must not trigger a report');
});

test('dispose is idempotent, unsubscribes adapter events and stops reconnecting', async (t) => {
  const dir = tempTokenDir(t);
  const tokenPath = writeToken(dir);
  const mock = await createTaskHubMock(t);
  const { adapter, emitter } = makeAdapter();
  const runtime = mountRuntime(t, adapter, { serverUrl: mock.baseUrl, tokenPath });
  assert.ok(await waitFor(() => mock.state.live.size === 1 && mock.state.tasksFetches === 1));

  const p1 = runtime.dispose();
  const p2 = runtime.dispose();
  assert.equal(p1, p2);
  await p1;
  assert.equal(emitter.unsubscribed, 1);
  assert.ok(await waitFor(() => mock.state.live.size === 0, { timeout: 2000 }));

  const attemptsAfterDispose = mock.state.registerAttempts;
  const launcherAfterDispose = mock.state.launcherUrls.length;
  await delay(90);
  assert.equal(mock.state.registerAttempts, attemptsAfterDispose, 'disposed runtime must never register again');
  assert.equal(mock.state.launcherUrls.length, launcherAfterDispose, 'disposed runtime must never reconnect');
});

test('listModels catalog is reported on register and launch_session forwards model/provider/reasoningEffort', async (t) => {
  const dir = tempTokenDir(t);
  const tokenPath = writeToken(dir);
  const mock = await createTaskHubMock(t);
  const { adapter, calls } = makeAdapter();
  adapter.listModels = async () => [
    { id: 'deepseek-r1', provider: 'deepseek', display_name: 'DeepSeek R1', reasoning_efforts: ['low', 'high'], default_effort: 'high', is_default: true },
  ];
  mountRuntime(t, adapter, { serverUrl: mock.baseUrl, tokenPath });
  assert.ok(await waitFor(() => mock.state.registrations.length >= 1 && mock.state.live.size === 1));
  assert.deepEqual(mock.state.registrations[0].models, [
    { id: 'deepseek-r1', provider: 'deepseek', display_name: 'DeepSeek R1', reasoning_efforts: ['low', 'high'], default_effort: 'high', is_default: true },
  ]);

  for (const res of mock.state.live) {
    writeSseEvent(res, 'launch_session', {
      task_id: 'T-MODEL',
      group_id: 'G-MODEL',
      title: 'Model Test',
      repo_path: '/tmp/repo',
      worktree_path: '/tmp/repo/.wt/T-MODEL',
      target_model: 'deepseek-r1',
      target_model_provider: 'deepseek',
      target_reasoning_effort: 'high',
      prompt: 'go',
    });
  }
  assert.ok(await waitFor(() => calls.create.length === 1));
  assert.equal(calls.create[0].model, 'deepseek-r1');
  assert.equal(calls.create[0].modelProvider, 'deepseek');
  assert.equal(calls.create[0].reasoningEffort, 'high');
});


test('detectHostGitIdentity reads env override and returns configured=false when unset', async () => {
  const { detectHostGitIdentity } = await import('../src/index.js');
  const fromEnv = detectHostGitIdentity({
    PATH: process.env.PATH,
    TASKHUB_GIT_USER_NAME: 'Remote Bot',
    TASKHUB_GIT_USER_EMAIL: 'remote@example.com',
  });
  assert.equal(fromEnv.configured, true);
  assert.equal(fromEnv.name, 'Remote Bot');
  assert.equal(fromEnv.email, 'remote@example.com');
  assert.equal(fromEnv.source, 'env');

  const emptyCfg = path.join(os.tmpdir(), `taskhub-empty-git-${Date.now()}.gitconfig`);
  const missing = detectHostGitIdentity({
    PATH: process.env.PATH,
    GIT_CONFIG_GLOBAL: emptyCfg,
    GIT_CONFIG_NOSYSTEM: '1',
    TASKHUB_GIT_USER_NAME: '',
    TASKHUB_GIT_USER_EMAIL: '',
  });
  assert.equal(missing.configured, false);
});

test('registerExecutor reports git_identity and launch_session forwards temporary git override', async () => {
  const { createBridgeRuntime } = await import('../src/index.js');
  const tokenDir = fs.mkdtempSync(path.join(os.tmpdir(), 'taskhub-sdk-gitid-'));
  const tokenPath = path.join(tokenDir, 'executor.token');
  fs.writeFileSync(tokenPath, 'exec-token-gitid\n', 'utf8');
  let registeredBody = null;
  let createdReq = null;
  let sseRes = null;
  const server = http.createServer((req, res) => {
    const url = new URL(req.url, 'http://127.0.0.1');
    if (req.method === 'POST' && url.pathname === '/api/v1/executors/register') {
      let raw = '';
      req.on('data', (c) => { raw += c; });
      req.on('end', () => {
        registeredBody = JSON.parse(raw);
        res.writeHead(200, { 'Content-Type': 'application/json' });
        res.end(JSON.stringify({ ok: true }));
      });
      return;
    }
    if (req.method === 'GET' && url.pathname === '/api/v1/events/launcher') {
      sseRes = res;
      res.writeHead(200, { 'Content-Type': 'text/event-stream' });
      res.write(': connected\n\n');
      return;
    }
    if (req.method === 'GET' && url.pathname === '/api/v1/tasks') {
      res.writeHead(200, { 'Content-Type': 'application/json' });
      res.end(JSON.stringify({ ok: true, tasks: [] }));
      return;
    }
    if (req.method === 'POST' && url.pathname.endsWith('/launch-lease')) {
      res.writeHead(200, { 'Content-Type': 'application/json' });
      res.end(JSON.stringify({ ok: true, acquired: true }));
      return;
    }
    if (req.method === 'POST' && url.pathname.endsWith('/session-bound')) {
      res.writeHead(200, { 'Content-Type': 'application/json' });
      res.end(JSON.stringify({ ok: true }));
      return;
    }
    res.writeHead(200, { 'Content-Type': 'application/json' });
    res.end(JSON.stringify({ ok: true }));
  });
  await new Promise((resolve) => server.listen(0, '127.0.0.1', resolve));
  const { port } = server.address();
  const runtime = createBridgeRuntime(
    {
      id: 'remote-git-test',
      displayName: 'Remote Git Test',
      kind: 'test',
      capabilities: { autoSession: true, steer: true, interrupt: false, questionModal: false },
      createSession: async (req) => {
        createdReq = req;
        return { sessionId: 'sess-git-1' };
      },
      sendMessage: async () => true,
      cancelTurn: async () => true,
      subscribeEvents: () => () => {},
    },
    {
      serverUrl: `http://127.0.0.1:${port}`,
      tokenPath,
      gitIdentity: { configured: true, name: 'Remote Dev', email: 'remote@dev.io', source: 'git_config' },
    },
  );
  runtime.start();
  try {
    for (let i = 0; i < 40 && (!registeredBody || !sseRes); i++) {
      await new Promise((r) => setTimeout(r, 25));
    }
    assert.ok(registeredBody, 'expected executor registration');
    assert.deepEqual(registeredBody.git_identity, {
      configured: true,
      name: 'Remote Dev',
      email: 'remote@dev.io',
      source: 'git_config',
    });
    sseRes.write(`event: launch_session\ndata: ${JSON.stringify({
      task_id: 'G99-T01',
      group_id: 'G99',
      title: 'T',
      repo_path: '/tmp/repo',
      worktree_path: '/tmp/repo/.worktrees/G99-T01',
      prompt: 'hi',
      git_user_name: 'Temp Name',
      git_user_email: 'temp@dev.io',
    })}\n\n`);
    for (let i = 0; i < 40 && !createdReq; i++) {
      await new Promise((r) => setTimeout(r, 25));
    }
    assert.ok(createdReq, 'expected createSession call');
    assert.equal(createdReq.gitUserName, 'Temp Name');
    assert.equal(createdReq.gitUserEmail, 'temp@dev.io');
  } finally {
    await runtime.dispose();
    if (sseRes) sseRes.end();
    await new Promise((resolve) => server.close(resolve));
    fs.rmSync(tokenDir, { recursive: true, force: true });
  }
});
