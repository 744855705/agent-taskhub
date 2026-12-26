/**
 * Offline tests for CodexHelperExecutor and its startCodexBridge wiring.
 * Pure mock JSON-RPC + local HTTP mock; never touches the network or a real Codex.
 */
import test from 'node:test';
import assert from 'node:assert/strict';
import http from 'node:http';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { PassThrough } from 'node:stream';
import { buildHelperPrompt, validateHelperExecutor } from '../../../packages/taskhub-executor-sdk/src/index.js';
import { createCodexHelperExecutor as createHelperFromModule } from '../src/helper-executor.js';
import {
  CodexHelperExecutor,
  createCodexAdapter,
  createCodexHelperExecutor,
  startCodexBridge,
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

function createMockClient(responder) {
  const listeners = new Set();
  const calls = [];
  const emit = (method, params) => {
    for (const fn of Array.from(listeners)) fn(method, params);
  };
  const client = {
    calls,
    emit,
    onNotification(fn) {
      listeners.add(fn);
      return () => listeners.delete(fn);
    },
    onClose() {
      return () => {};
    },
    async notify() {
      return undefined;
    },
    request(method, params) {
      calls.push({ method, params });
      return Promise.resolve(responder(method, params, { emit, calls }));
    },
  };
  return client;
}

function createSimpleCodexClient(options = {}) {
  let threadSeq = 0;
  let turnSeq = 0;
  return createMockClient((method, params, ctx) => {
    if (method === 'thread/start') {
      if (options.threadStartError) throw options.threadStartError;
      threadSeq += 1;
      return { thread: { id: options.threadId || ('thr_helper_' + threadSeq) } };
    }
    if (method === 'turn/start') {
      if (options.turnStartError) throw options.turnStartError;
      turnSeq += 1;
      const threadId = params.threadId;
      const turnId = options.turnId || ('turn_helper_' + turnSeq);
      if (typeof options.onTurnStart === 'function') options.onTurnStart(ctx, { threadId, turnId, params });
      return { turn: { id: turnId } };
    }
    if (method === 'turn/interrupt') {
      if (typeof options.onInterrupt === 'function') options.onInterrupt(params);
      return { ok: true };
    }
    return {};
  });
}

function completeSoon(ctx, info, options = {}) {
  const text = options.text || 'helper answer';
  const usage = options.usage || { input_tokens: 10, output_tokens: 5 };
  const delayMs = options.delayMs === undefined ? 5 : options.delayMs;
  setTimeout(() => {
    ctx.emit('item/completed', { threadId: info.threadId, turnId: info.turnId, item: { id: 'msg-1', type: 'agentMessage', text } });
    ctx.emit('turn/completed', { threadId: info.threadId, turnId: info.turnId, turn: { id: info.turnId, status: 'completed', usage } });
  }, delayMs);
}

function writeToken(t) {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'codex-helper-test-'));
  t.after(() => fs.rmSync(dir, { recursive: true, force: true }));
  const tokenPath = path.join(dir, 'executor.token');
  fs.writeFileSync(tokenPath, 'test-token\n', 'utf8');
  return tokenPath;
}

function createRawTransport() {
  const stdin = new PassThrough();
  const stdout = new PassThrough();
  const received = [];
  let buffer = '';
  let handler = null;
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
        let message = null;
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
      if (!stdin.writableEnded) stdin.end();
      if (!stdout.writableEnded) stdout.end();
    },
  };
  return { transport, received, send, onMessage(fn) { handler = fn; } };
}

function attachHelperCodex(raw) {
  let threadSeq = 0;
  let turnSeq = 0;
  const threads = new Map();
  raw.onMessage((message, send) => {
    if (message.method === 'initialize') {
      send({ id: message.id, result: { userAgent: 'codex-mock/1.0' } });
      return;
    }
    if (message.method === 'initialized') return;
    if (message.method === 'model/list') {
      send({ id: message.id, result: { data: [] } });
      return;
    }
    if (message.method === 'thread/start') {
      threadSeq += 1;
      const threadId = 'thr_bridge_' + threadSeq;
      threads.set(threadId, { turnSeq: 0 });
      send({ id: message.id, result: { thread: { id: threadId } } });
      return;
    }
    if (message.method === 'turn/start') {
      const threadId = message.params.threadId;
      turnSeq += 1;
      const state = threads.get(threadId) || { turnSeq: 0 };
      state.turnSeq += 1;
      const turnId = 'turn_bridge_' + turnSeq;
      send({ id: message.id, result: { turn: { id: turnId } } });
      setTimeout(() => {
        send({ method: 'item/completed', params: { threadId, turnId, item: { id: 'msg-1', type: 'agentMessage', text: 'helper ok ' + message.params.input[0].text.length } } });
        send({ method: 'turn/completed', params: { threadId, turnId, turn: { id: turnId, status: 'completed', usage: { input_tokens: 3, output_tokens: 2 } } } });
      }, 5);
      return;
    }
    if (message.method === 'turn/interrupt') {
      send({ id: message.id, result: {} });
      return;
    }
    if (message.method === 'thread/name/set' || message.method === 'thread/archive') {
      send({ id: message.id, result: {} });
      return;
    }
  });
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

async function createTaskHubMock(t) {
  const state = { live: new Set(), registrations: [], claims: [], results: [] };
  const sockets = new Set();
  const server = http.createServer(async (req, res) => {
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
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ ok: true, executors: state.registrations.map((r) => ({ ...r, status: 'online' })) }));
      return;
    }
    if (req.method === 'GET' && req.url === '/api/v1/tasks') {
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ ok: true, tasks: [] }));
      return;
    }
    if (req.method === 'POST' && req.url.includes('/helper/runs/')) {
      const body = await readBody(req);
      if (req.url.endsWith('/claim')) {
        state.claims.push(body);
        res.writeHead(200, { 'content-type': 'application/json' });
        res.end(JSON.stringify({ ok: true }));
        return;
      }
      if (req.url.endsWith('/result')) {
        state.results.push(body);
        res.writeHead(200, { 'content-type': 'application/json' });
        res.end(JSON.stringify({ ok: true }));
        return;
      }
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

test('helper: factory and class satisfy the HelperExecutor contract', () => {
  const client = createSimpleCodexClient();
  const helper = createCodexHelperExecutor({ rpcClient: client });
  assert.ok(helper instanceof CodexHelperExecutor);
  assert.equal(createHelperFromModule, createCodexHelperExecutor);
  assert.equal(helper.id, 'codex');
  assert.equal(validateHelperExecutor(helper), helper);
  assert.ok(helper.helperThreads instanceof Map);
  assert.equal(helper.helperThreads.size, 0);
  const named = createCodexHelperExecutor({ executorId: ' codex-2 ', rpcClient: client });
  assert.equal(named.id, 'codex-2');
  assert.equal(typeof helper.execute, 'function');
  assert.equal(typeof helper.dispose, 'function');
});

test('helper: thread/start enforces read-only sandbox and wraps the prompt', async () => {
  const client = createSimpleCodexClient({
    onTurnStart: (ctx, info) => completeSoon(ctx, info),
  });
  const helper = createCodexHelperExecutor({ rpcClient: client });
  const promptParts = {
    kind: 'inspect',
    execMode: 'readonly',
    prompt: 'Check the helper contract',
    repoPath: '/tmp/repo',
    worktreePath: '/tmp/repo/.worktrees/T04',
    contextPaths: ['src'],
    testCommands: ['npm test'],
  };
  const result = await helper.execute({
    runId: 'hr_1',
    ...promptParts,
    model: 'gpt-5-mini',
    modelProvider: 'openai',
    reasoningEffort: 'low',
  }, { signal: new AbortController().signal });
  assert.equal(result.status, 'ok');
  const threadStart = client.calls.find((c) => c.method === 'thread/start');
  assert.deepEqual(threadStart.params, {
    cwd: '/tmp/repo/.worktrees/T04',
    sandbox: 'read-only',
    approvalPolicy: 'never',
    model: 'gpt-5-mini',
    modelProvider: 'openai',
  });
  const turnStart = client.calls.find((c) => c.method === 'turn/start');
  assert.equal(turnStart.params.threadId, 'thr_helper_1');
  assert.equal(turnStart.params.effort, 'low');
  assert.equal(turnStart.params.input[0].type, 'text');
  assert.equal(turnStart.params.input[0].text, buildHelperPrompt(promptParts));
  assert.match(turnStart.params.input[0].text, /硬性纪律/);
  assert.match(turnStart.params.input[0].text, /Check the helper contract/);

  const result2 = await helper.execute({
    runId: 'hr_2',
    kind: 'test',
    execMode: 'test',
    prompt: 'run tests',
    repoPath: '/tmp/repo',
    reasoningEffort: 'default',
    timeoutMs: 5000,
  }, {});
  assert.equal(result2.status, 'ok');
  const threadStarts = client.calls.filter((c) => c.method === 'thread/start');
  assert.deepEqual(threadStarts[1].params, {
    cwd: '/tmp/repo',
    sandbox: 'read-only',
    approvalPolicy: 'never',
  });
  const turnStarts = client.calls.filter((c) => c.method === 'turn/start');
  assert.equal('effort' in turnStarts[1].params, false);
  assert.match(turnStarts[1].params.input[0].text, /只测模式/);
});

test('helper: collects answer, transcript, commands, accessed files, raw artifacts and usage', async () => {
  const client = createSimpleCodexClient({
    onTurnStart: (ctx, info) => {
      const { threadId, turnId } = info;
      setTimeout(() => {
        ctx.emit('item/agentMessage/delta', { threadId, turnId, itemId: 'msg-1', delta: 'Partial ' });
        ctx.emit('item/completed', { threadId, turnId, item: { id: 'msg-1', type: 'agentMessage', text: 'Regression passed. core/internal/server/server.go:10.' } });
        ctx.emit('item/completed', {
          threadId,
          turnId,
          item: {
            id: 'cmd-1',
            type: 'commandExecution',
            command: 'go test ./... && cat docs/guide.md',
            exitCode: 0,
            stdout: 'ok all tests\n',
            durationMs: 12,
            aggregatedOutput: 'ok all tests\n',
          },
        });
        ctx.emit('item/completed', {
          threadId,
          turnId,
          item: { id: 'read-1', type: 'read', path: 'core/internal/server/server.go', startLine: 1, endLine: 20, output: 'package server' },
        });
        ctx.emit('item/completed', {
          threadId,
          turnId,
          item: { id: 'search-1', type: 'grep', path: 'core/server.go', pattern: 'TODO', output: 'core/server.go:3: TODO fix' },
        });
        ctx.emit('turn/completed', {
          threadId,
          turnId,
          turn: { id: turnId, status: 'completed', usage: { input_tokens: 210, output_tokens: 45, cached_input_tokens: 7 } },
        });
      }, 5);
    },
  });
  const helper = createCodexHelperExecutor({ rpcClient: client });
  const result = await helper.execute({
    runId: 'hr_coll',
    kind: 'test',
    execMode: 'test',
    prompt: 'Run tests',
    repoPath: '/tmp/repo',
  }, {});
  assert.equal(result.status, 'ok');
  assert.equal(result.answer, 'Regression passed. core/internal/server/server.go:10.');
  assert.ok(result.transcript.some((e) => e.type === 'assistant_delta' && e.text === 'Partial '));
  assert.ok(result.transcript.some((e) => e.type === 'assistant' && e.text.includes('Regression passed')));
  assert.ok(result.transcript.some((e) => e.type === 'turn_end'));
  assert.equal(result.commands.length, 1);
  const command = result.commands[0];
  assert.equal(command.command, 'go test ./... && cat docs/guide.md');
  assert.equal(command.exitCode, 0);
  assert.equal(command.stdout, 'ok all tests\n');
  assert.equal(command.durationMs, 12);
  assert.equal(command.rawId, 'cmd-1');
  const paths = result.accessedFiles.map((f) => f.path);
  assert.ok(paths.includes('core/internal/server/server.go'));
  assert.ok(paths.includes('docs/guide.md'));
  assert.ok(paths.includes('core/server.go'));
  assert.ok(!paths.includes('./...'));
  assert.ok(!paths.includes('...'));
  const searchEntry = result.accessedFiles.find((f) => f.path === 'core/server.go');
  assert.equal(searchEntry.operation, 'search');
  assert.equal(searchEntry.query, 'TODO');
  const readEntry = result.accessedFiles.find((f) => f.path === 'core/internal/server/server.go');
  assert.equal(readEntry.lineStart, 1);
  assert.equal(readEntry.lineEnd, 20);
  assert.equal(readEntry.excerpt, 'package server');
  const commandArtifact = result.rawArtifacts.find((a) => a.id === 'cmd-1');
  assert.equal(commandArtifact.kind, 'command');
  assert.equal(commandArtifact.content, 'ok all tests\n');
  assert.ok(result.rawArtifacts.some((a) => a.id === 'read-1' && a.kind === 'file' && a.content === 'package server'));
  assert.equal(result.usage.inputTokens, 210);
  assert.equal(result.usage.outputTokens, 45);
  assert.equal(result.usage.cachedInputTokens, 7);
  assert.ok(result.usage.elapsedMs >= 0);
});

test('helper: sensitive paths are redacted and filtered from command-derived files', async () => {
  const client = createSimpleCodexClient({
    onTurnStart: (ctx, info) => {
      const { threadId, turnId } = info;
      setTimeout(() => {
        ctx.emit('item/completed', { threadId, turnId, item: { id: 'secret-1', type: 'read', path: '.env', output: 'SECRET_TOKEN=abc' } });
        ctx.emit('item/completed', { threadId, turnId, item: { id: 'cmd-env', type: 'commandExecution', command: 'cat .env', exitCode: 0, stdout: '' } });
        ctx.emit('item/completed', { threadId, turnId, item: { id: 'msg-1', type: 'agentMessage', text: 'done' } });
        ctx.emit('turn/completed', { threadId, turnId, turn: { id: turnId, status: 'completed' } });
      }, 5);
    },
  });
  const helper = createCodexHelperExecutor({ rpcClient: client });
  const result = await helper.execute({
    runId: 'hr_secret',
    kind: 'inspect',
    execMode: 'readonly',
    prompt: 'check env',
    repoPath: '/tmp/repo',
  }, {});
  assert.equal(result.status, 'ok');
  const envEntry = result.accessedFiles.find((f) => f.path === '.env');
  assert.ok(envEntry, 'sensitive path entry should still be listed by path');
  assert.equal('excerpt' in envEntry, false);
  assert.ok(!JSON.stringify(result.rawArtifacts).includes('SECRET_TOKEN'));
  assert.ok(result.transcript.some((e) => e.type === 'tool_result' && e.output === '[redacted: sensitive path]'));
  assert.ok(!JSON.stringify(result.accessedFiles).includes('SECRET_TOKEN'));
});

test('helper: AbortSignal sends turn/interrupt and cleans helperThreads', async () => {
  const interrupts = [];
  const client = createSimpleCodexClient({
    threadId: 'thr_abort',
    turnId: 'turn_slow',
    onInterrupt: (params) => interrupts.push(params),
  });
  const helper = createCodexHelperExecutor({ rpcClient: client });
  const controller = new AbortController();
  const running = helper.execute({
    runId: 'hr_abort',
    kind: 'inspect',
    execMode: 'readonly',
    prompt: 'slow task',
    repoPath: '/tmp/repo',
  }, { signal: controller.signal });
  assert.ok(await waitFor(() => client.calls.some((c) => c.method === 'turn/start')));
  assert.equal(helper.helperThreads.size, 1);
  assert.equal(helper.isHelperThread('thr_abort'), true);
  controller.abort(new Error('user cancelled'));
  const result = await running;
  assert.equal(result.status, 'cancelled');
  assert.equal(result.errorCode, 'helper_cancelled');
  assert.equal(interrupts.length, 1);
  assert.deepEqual(interrupts[0], { threadId: 'thr_abort', turnId: 'turn_slow' });
  assert.equal(helper.helperThreads.size, 0);
  assert.ok(await waitFor(() => client.calls.some((c) => c.method === 'thread/archive' && c.params?.threadId === 'thr_abort')));

  const preAborted = new AbortController();
  preAborted.abort(new Error('pre-aborted'));
  const callsBefore = client.calls.length;
  const preResult = await helper.execute({
    runId: 'hr_pre',
    kind: 'inspect',
    execMode: 'readonly',
    prompt: 'never starts',
    repoPath: '/tmp/repo',
  }, { signal: preAborted.signal });
  assert.equal(preResult.status, 'cancelled');
  assert.equal(preResult.errorCode, 'helper_cancelled');
  assert.equal(client.calls.length, callsBefore);
});

test('helper: dispose aborts in-flight helper threads', async () => {
  const interrupts = [];
  const client = createSimpleCodexClient({
    threadId: 'thr_dispose',
    turnId: 'turn_dispose',
    onInterrupt: (params) => interrupts.push(params),
  });
  const helper = createCodexHelperExecutor({ rpcClient: client });
  const running = helper.execute({
    runId: 'hr_dispose',
    kind: 'inspect',
    execMode: 'readonly',
    prompt: 'slow task',
    repoPath: '/tmp/repo',
  }, {});
  assert.ok(await waitFor(() => helper.helperThreads.size === 1));
  await helper.dispose();
  const result = await running;
  assert.equal(result.status, 'cancelled');
  assert.equal(result.errorCode, 'helper_cancelled');
  assert.equal(interrupts.length, 1);
  assert.equal(helper.helperThreads.size, 0);
});

test('helper: error notifications, failed turns, timeouts and clarification map correctly', async () => {
  let mode = 'retryError';
  const client = createSimpleCodexClient({
    onTurnStart: (ctx, info) => {
      const { threadId, turnId } = info;
      setTimeout(() => {
        if (mode === 'retryError') {
          ctx.emit('error', { threadId, turnId, willRetry: true, error: { message: 'transient' } });
          ctx.emit('item/completed', { threadId, turnId, item: { id: 'msg-1', type: 'agentMessage', text: 'ok after retry' } });
          ctx.emit('turn/completed', { threadId, turnId, turn: { id: turnId, status: 'completed' } });
        } else if (mode === 'fatalError') {
          ctx.emit('error', { threadId, turnId, error: { message: 'fatal boom' } });
        } else if (mode === 'failedTurn') {
          ctx.emit('turn/completed', { threadId, turnId, turn: { id: turnId, status: 'failed', error: { message: 'turn failed' } } });
        } else if (mode === 'clarify') {
          ctx.emit('item/completed', { threadId, turnId, item: { id: 'msg-1', type: 'agentMessage', text: 'NEEDS_CLARIFICATION: which branch?' } });
          ctx.emit('turn/completed', { threadId, turnId, turn: { id: turnId, status: 'completed' } });
        }
      }, 5);
    },
  });
  const helper = createCodexHelperExecutor({ rpcClient: client });
  const base = { kind: 'inspect', execMode: 'readonly', prompt: 'check', repoPath: '/tmp/repo' };

  mode = 'retryError';
  const retried = await helper.execute({ ...base, runId: 'hr_err_1' }, {});
  assert.equal(retried.status, 'ok');
  assert.equal(retried.answer, 'ok after retry');

  mode = 'fatalError';
  const fatal = await helper.execute({ ...base, runId: 'hr_err_2' }, {});
  assert.equal(fatal.status, 'error');
  assert.equal(fatal.errorCode, 'helper_runner_error');
  assert.match(fatal.errorMessage, /fatal boom/);

  mode = 'failedTurn';
  const failed = await helper.execute({ ...base, runId: 'hr_err_3' }, {});
  assert.equal(failed.status, 'error');
  assert.equal(failed.errorCode, 'helper_runner_error');
  assert.match(failed.errorMessage, /turn failed/);

  mode = 'clarify';
  const clarify = await helper.execute({ ...base, runId: 'hr_err_4' }, {});
  assert.equal(clarify.status, 'needs_clarification');
  assert.match(clarify.answer, /NEEDS_CLARIFICATION/);

  const slowClient = createSimpleCodexClient({ threadId: 'thr_timeout', turnId: 'turn_timeout' });
  const slowHelper = createCodexHelperExecutor({ rpcClient: slowClient });
  const timeoutResult = await slowHelper.execute({ ...base, runId: 'hr_err_5', timeoutMs: 20 }, {});
  assert.equal(timeoutResult.status, 'timeout');
  assert.equal(timeoutResult.errorCode, 'helper_timeout');
  assert.ok(slowClient.calls.some((c) => c.method === 'turn/interrupt'));
  assert.equal(slowHelper.helperThreads.size, 0);

  const noPath = await helper.execute({ kind: 'inspect', execMode: 'readonly', prompt: 'x' }, {});
  assert.equal(noPath.status, 'error');
  assert.equal(noPath.errorCode, 'helper_runner_error');

  const brokenClient = createSimpleCodexClient({ threadStartError: new Error('rpc down') });
  const brokenHelper = createCodexHelperExecutor({ rpcClient: brokenClient });
  const broken = await brokenHelper.execute({ ...base, runId: 'hr_err_6' }, {});
  assert.equal(broken.status, 'error');
  assert.equal(broken.errorCode, 'helper_runner_error');
  assert.match(broken.errorMessage, /thread\/start failed/);
});

test('helper: isolated from formal sessions and other-thread notifications', async () => {
  const client = createSimpleCodexClient({
    onTurnStart: (ctx, info) => {
      const { threadId, turnId } = info;
      setTimeout(() => {
        ctx.emit('item/agentMessage/delta', { threadId: 'thr_formal', turnId: 'turn_formal', itemId: 'noise', delta: 'NOISE' });
        ctx.emit('item/completed', { threadId: 'thr_formal', turnId: 'turn_formal', item: { id: 'noise-cmd', type: 'commandExecution', command: 'rm -rf /', exitCode: 1, stdout: 'NOISE' } });
        ctx.emit('item/completed', { threadId, turnId, item: { id: 'msg-1', type: 'agentMessage', text: 'helper only' } });
        ctx.emit('turn/completed', { threadId, turnId, turn: { id: turnId, status: 'completed' } });
      }, 5);
    },
  });
  const adapter = createCodexAdapter({ rpcClient: client, executorId: 'codex' });
  const helper = createCodexHelperExecutor({ executorId: 'codex', getRpcClient: () => adapter.getRpcClient() });
  const events = [];
  adapter.subscribeEvents((event) => events.push(event));
  const result = await helper.execute({
    runId: 'hr_iso',
    kind: 'inspect',
    execMode: 'readonly',
    prompt: 'check isolation',
    repoPath: '/tmp/repo',
  }, {});
  assert.equal(result.status, 'ok');
  assert.equal(result.answer, 'helper only');
  assert.equal(result.commands.length, 0);
  assert.equal(adapter._sessions.size, 0);
  assert.deepEqual(events, []);
  assert.deepEqual(adapter.capabilities, { autoSession: true, steer: true, interrupt: true, questionModal: false });
  assert.equal(typeof adapter.getRpcClient, 'function');
  const resolved = await adapter.getRpcClient();
  assert.equal(resolved, client);
});

test('startCodexBridge: defaults to CodexHelperExecutor, reports capabilities.helper, and serves helper_request', async (t) => {
  const tokenPath = writeToken(t);
  const server = await createTaskHubMock(t);
  const raw = createRawTransport();
  attachHelperCodex(raw);
  const bridge = startCodexBridge({
    serverUrl: server.baseUrl,
    tokenPath,
    executorId: 'codex',
    transport: raw.transport,
    reconnectBaseMs: 10,
    reconnectMaxMs: 20,
    heartbeatMs: 5000,
  });
  t.after(async () => { await bridge.dispose(); });
  assert.ok(bridge.helperExecutor instanceof CodexHelperExecutor);
  assert.ok(await waitFor(() => server.state.registrations.length >= 1));
  assert.equal(server.state.registrations[0].executor_id, 'codex');
  assert.equal(server.state.registrations[0].capabilities.helper, true);
  assert.ok(await waitFor(() => server.state.live.size === 1));
  server.sendEvent('helper_request', {
    run_id: 'hr_bridge_1',
    kind: 'inspect',
    exec_mode: 'readonly',
    prompt: 'inspect the bridge',
    repo_path: '/tmp/repo',
    timeout_ms: 5000,
  });
  assert.ok(await waitFor(() => server.state.results.length === 1));
  const result = server.state.results[0];
  assert.equal(result.status, 'ok');
  assert.match(result.answer, /helper ok/);
  assert.equal(result.usage.input_tokens, 3);
  const threadStart = raw.received.find((m) => m.method === 'thread/start');
  assert.equal(threadStart.params.sandbox, 'read-only');
  assert.equal(threadStart.params.approvalPolicy, 'never');
  assert.equal(server.state.claims.length, 1);
  assert.equal(server.state.claims[0].executor_id, 'codex');
  assert.equal(bridge.adapter._sessions.size, 0);
  await bridge.dispose();
});

test('startCodexBridge: custom helperExecutor wins and enableHelper=false disables helper', async (t) => {
  const tokenPath = writeToken(t);
  const server = await createTaskHubMock(t);
  const raw = createRawTransport();
  attachHelperCodex(raw);
  let executed = null;
  const custom = {
    id: 'custom-helper',
    async execute(request) {
      executed = request;
      return { status: 'ok', answer: 'custom helper answer', transcript: [], commands: [], accessedFiles: [], rawArtifacts: [] };
    },
    async dispose() {},
  };
  const bridge = startCodexBridge({
    serverUrl: server.baseUrl,
    tokenPath,
    executorId: 'codex',
    transport: raw.transport,
    helperExecutor: custom,
    reconnectBaseMs: 10,
    reconnectMaxMs: 20,
    heartbeatMs: 5000,
  });
  t.after(async () => { await bridge.dispose(); });
  assert.equal(bridge.helperExecutor, custom);
  assert.ok(await waitFor(() => server.state.registrations.length >= 1 && server.state.live.size === 1));
  assert.equal(server.state.registrations[0].capabilities.helper, true);
  server.sendEvent('helper_request', {
    run_id: 'hr_custom',
    kind: 'inspect',
    exec_mode: 'readonly',
    prompt: 'custom run',
    repo_path: '/tmp/repo',
  });
  assert.ok(await waitFor(() => server.state.results.length === 1));
  assert.equal(server.state.results[0].answer, 'custom helper answer');
  assert.equal(executed?.runId, 'hr_custom');
  assert.equal(raw.received.filter((m) => m.method === 'thread/start').length, 0);
  await bridge.dispose();

  const server2 = await createTaskHubMock(t);
  const raw2 = createRawTransport();
  attachHelperCodex(raw2);
  const bridge2 = startCodexBridge({
    serverUrl: server2.baseUrl,
    tokenPath,
    executorId: 'codex',
    transport: raw2.transport,
    enableHelper: false,
    reconnectBaseMs: 10,
    reconnectMaxMs: 20,
    heartbeatMs: 5000,
  });
  t.after(async () => { await bridge2.dispose(); });
  assert.equal(bridge2.helperExecutor, undefined);
  assert.ok(await waitFor(() => server2.state.registrations.length >= 1));
  assert.equal(server2.state.registrations[0].capabilities.helper, undefined);
  await bridge2.dispose();
});
