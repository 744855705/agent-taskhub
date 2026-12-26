/**
 * Boundary tests for DSHHelperExecutor and its bridge wiring.
 */
import test from 'node:test';
import assert from 'node:assert/strict';
import http from 'node:http';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';

import {
  apply,
  DSHHelperExecutor as BundledDSHHelperExecutor,
  createDSHHelperExecutor as bundledCreateDSHHelperExecutor,
} from '../lib/index.js';
import { DSHHelperExecutor, createDSHHelperExecutor } from '../src/helper-executor.js';
import { validateHelperExecutor } from '../../../packages/taskhub-executor-sdk/src/index.js';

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

function tempRepo(t) {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'dsh-helper-repo-'));
  t.after(() => fs.rmSync(dir, { recursive: true, force: true }));
  return dir;
}

function createHelperHost({ workspacePath, effect = false } = {}) {
  const listeners = new Map();
  const disposers = [];
  const state = {
    createdSessions: [],
    prompts: [],
    cancels: [],
    selections: [],
    presetSets: [],
    workspaceCreates: [],
    globalSelectCalls: 0,
    sessionIndex: 0,
    onPrompt: null,
  };
  const services = {
    workspaceRegistry: {
      async list() { return [{ id: 'ws-main', path: workspacePath }]; },
      async create(target) {
        state.workspaceCreates.push(target);
        return { id: 'ws-created', path: target };
      },
    },
    sessionController: {
      async create({ workspaceId }) {
        state.sessionIndex += 1;
        const sessionId = 'hs-' + state.sessionIndex;
        state.createdSessions.push({ sessionId, workspaceId });
        return { sessionId };
      },
      async resolveAgent(sessionId) {
        return { agent: { model: { select(selection) { state.selections.push({ sessionId, selection }); } } } };
      },
      selectModel() {
        state.globalSelectCalls += 1;
        throw new Error('sessionController.selectModel must never be called');
      },
      async prompt(request) {
        state.prompts.push(request);
        if (typeof state.onPrompt === 'function') return state.onPrompt(request);
      },
      cancel(request) {
        state.cancels.push(request);
        return { accepted: true };
      },
    },
    permissionPresets: {
      set(session, preset) {
        state.presetSets.push({ sessionId: session?.id, preset });
      },
    },
    sessions: {
      get(sessionId) {
        return { id: sessionId };
      },
    },
    sessionTitle: {
      rename() {},
    },
  };
  function emit(eventName, ...args) {
    const bucket = listeners.get(eventName) ?? [];
    let result;
    for (const fn of bucket) result = fn(...args);
    return result;
  }
  const ctx = {
    logger: {
      info() {},
      warn() {},
      debug() {},
      error() {},
    },
    get(serviceName) {
      return services[serviceName];
    },
    on(eventName, listener) {
      if (!listeners.has(eventName)) listeners.set(eventName, []);
      listeners.get(eventName).push(listener);
      return () => {
        const bucket = listeners.get(eventName) ?? [];
        const index = bucket.indexOf(listener);
        if (index >= 0) bucket.splice(index, 1);
      };
    },
    emitApproval(sessionId, request, next) {
      const bucket = listeners.get('approval/request') ?? [];
      if (bucket.length === 0) return next();
      return bucket[0]({ agent: { id: sessionId }, ...request }, next);
    },
    emitQuestion(sessionId, request, next) {
      const bucket = listeners.get('user-questions/request') ?? [];
      if (bucket.length === 0) return next();
      return bucket[0]({ agent: { id: sessionId }, ...request }, next);
    },
  };
  if (effect) {
    ctx.effect = (callback) => {
      const dispose = callback();
      if (typeof dispose === 'function') disposers.push(dispose);
      return dispose;
    };
    ctx.dispose = async () => {
      for (const dispose of disposers.splice(0)) await dispose();
    };
  }
  return { ctx, state, emit, listeners };
}

function createServerHarness(t) {
  const sockets = new Set();
  const state = {
    registrations: [],
    claims: [],
    results: [],
    sse: null,
  };
  const server = http.createServer(async (req, res) => {
    const url = new URL(req.url, 'http://127.0.0.1');
    if (req.method === 'GET' && url.pathname === '/api/v1/events/launcher') {
      res.writeHead(200, { 'content-type': 'text/event-stream', 'cache-control': 'no-cache' });
      res.write(': connected\n\n');
      state.sse = res;
      return;
    }
    if (req.method === 'GET' && url.pathname === '/api/v1/tasks') {
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ ok: true, tasks: [] }));
      return;
    }
    let raw = '';
    for await (const chunk of req) raw += chunk;
    let body = {};
    try {
      body = raw ? JSON.parse(raw) : {};
    } catch (err) {
      body = {};
    }
    if (req.method === 'POST' && url.pathname === '/api/v1/executors/register') {
      state.registrations.push(body);
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ ok: true }));
      return;
    }
    const match = url.pathname.match(/^\/api\/v1\/helper\/runs\/([^/]+)\/(claim|result)$/);
    if (req.method === 'POST' && match) {
      const runId = decodeURIComponent(match[1]);
      if (match[2] === 'claim') {
        state.claims.push({ runId, body });
        res.writeHead(200, { 'content-type': 'application/json' });
        res.end(JSON.stringify({ ok: true }));
        return;
      }
      state.results.push({ runId, body });
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ ok: true }));
      return;
    }
    res.writeHead(200, { 'content-type': 'application/json' });
    res.end(JSON.stringify({ ok: true }));
  });
  server.on('connection', (socket) => {
    sockets.add(socket);
    socket.on('close', () => sockets.delete(socket));
  });
  return {
    state,
    listen: () => new Promise((resolve) => server.listen(0, '127.0.0.1', resolve)),
    baseUrl: () => 'http://127.0.0.1:' + server.address().port,
    close: async () => {
      for (const socket of sockets) socket.destroy();
      await new Promise((resolve) => server.close(resolve));
    },
  };
}

test('DSHHelperExecutor executes readonly inspect with session-local model, full trace and listener cleanup', async (t) => {
  const repoDir = tempRepo(t);
  const host = createHelperHost({ workspacePath: repoDir });
  const helper = createDSHHelperExecutor({ ctx: host.ctx, executorId: 'dsh' });
  assert.equal(helper.id, 'dsh');
  assert.equal(validateHelperExecutor(helper), helper);

  const promise = helper.execute({
    runId: 'hr_1',
    kind: 'inspect',
    execMode: 'readonly',
    prompt: 'Inspect a.js',
    repoPath: repoDir,
    worktreePath: path.join(repoDir, '.worktrees', 'T'),
    model: 'flash',
    modelProvider: 'google',
    reasoningEffort: 'low',
    timeoutMs: 5000,
  }, { signal: new AbortController().signal });

  assert.ok(await waitFor(() => host.state.prompts.length === 1));
  assert.equal(host.state.workspaceCreates.length, 0, 'anchored workspace must be reused');
  assert.equal(host.state.createdSessions[0].workspaceId, 'ws-main');
  assert.deepEqual(host.state.selections, [{
    sessionId: 'hs-1',
    selection: { model: 'flash', provider: 'google', reasoningEffort: 'low' },
  }]);
  assert.equal(host.state.globalSelectCalls, 0, 'must never mutate the global default model');
  assert.equal(host.state.presetSets[0].preset, 'workspace-write');
  assert.equal(helper.isHelperSession('hs-1'), true);
  assert.equal(helper.helperSessions.size, 1);
  assert.match(host.state.prompts[0].content[0].text, /Inspect a\.js/);
  assert.match(host.state.prompts[0].content[0].text, /path:line/);

  host.emit('session/event', { id: 'hs-1' }, {
    type: 'tool/call',
    data: { name: 'read_file', input: { path: 'src/a.js', startLine: 2, endLine: 8 } },
  });
  host.emit('session/event', { id: 'hs-1' }, {
    type: 'tool/result',
    data: { name: 'read_file', output: 'export const x = 1;\n' },
  });
  host.emit('session/event', { id: 'hs-1' }, {
    type: 'assistant/message',
    data: { message: { content: [{ type: 'text', text: 'Found src/a.js:2' }] } },
  });
  host.emit('session/event', { id: 'hs-1' }, { type: 'turn/end', data: { reason: { kind: 'completed' } } });

  const result = await promise;
  assert.equal(result.status, 'ok');
  assert.equal(result.answer, 'Found src/a.js:2');
  assert.equal(result.accessedFiles.length, 1);
  assert.deepEqual(result.accessedFiles[0], {
    path: 'src/a.js',
    root: 'repo',
    operation: 'read',
    lineStart: 2,
    lineEnd: 8,
    rawId: 'raw-1',
  });
  assert.equal(result.rawArtifacts.length, 1);
  assert.equal(result.rawArtifacts[0].id, 'raw-1');
  assert.equal(result.rawArtifacts[0].kind, 'file');
  assert.equal(result.rawArtifacts[0].label, 'src/a.js');
  assert.equal(result.rawArtifacts[0].content, 'export const x = 1;\n');
  assert.deepEqual(result.transcript.map((event) => event.type), ['tool_call', 'tool_result', 'assistant', 'turn_end']);
  assert.equal(result.commands.length, 0);
  assert.ok(result.usage.elapsedMs >= 0);
  assert.equal(helper.isHelperSession('hs-1'), false);
  assert.equal(helper.helperSessions.size, 0);
  for (const eventName of ['session/event', 'agent/status', 'agent/error']) {
    assert.equal(
      (host.listeners.get(eventName) ?? []).length,
      0,
      eventName + ' listener must be disposed after execute',
    );
  }
});

test('DSHHelperExecutor approval guards enforce readonly/test modes and non-blocking questions', async (t) => {
  const repoDir = tempRepo(t);
  const host = createHelperHost({ workspacePath: repoDir });
  const helper = createDSHHelperExecutor({ ctx: host.ctx, executorId: 'dsh' });

  const readonlyPromise = helper.execute({
    runId: 'hr_readonly',
    kind: 'inspect',
    execMode: 'readonly',
    prompt: 'readonly check',
    repoPath: repoDir,
  }, { signal: new AbortController().signal });
  assert.ok(await waitFor(() => host.state.prompts.length === 1));

  assert.equal(helper.isHelperSession('hs-1'), true);
  assert.equal(helper.isHelperSession('unmanaged'), false);
  assert.equal(helper.handleApprovalRequest({ agent: { id: 'hs-1' }, toolName: 'read_file', input: { path: 'README.md' } }), 'allowed-once');
  assert.equal(helper.handleApprovalRequest({ agent: { id: 'hs-1' }, toolName: 'grep', input: { pattern: 'foo' } }), 'allowed-once');
  assert.equal(helper.handleApprovalRequest({ agent: { id: 'hs-1' }, toolName: 'write_file', input: { path: 'src/a.js' } }), 'rejected');
  assert.equal(helper.handleApprovalRequest({ agent: { id: 'hs-1' }, toolName: 'edit_file', input: { path: 'src/a.js' } }), 'rejected');
  assert.equal(helper.handleApprovalRequest({ agent: { id: 'hs-1' }, toolName: 'run_command', input: { command: 'ls' } }), 'rejected');
  assert.equal(helper.handleApprovalRequest({ agent: { id: 'hs-1' }, toolName: 'read_file', input: { path: '.env' } }), 'rejected');
  assert.equal(helper.handleApprovalRequest({ agent: { id: 'unmanaged' }, toolName: 'read_file' }), undefined);
  assert.deepEqual(
    helper.handleQuestionRequest({ agent: { id: 'hs-1' }, questions: [{ id: 'q1', question: 'Which?' }] }),
    { answers: [] },
  );
  assert.equal(helper.handleQuestionRequest({ agent: { id: 'unmanaged' } }), undefined);

  host.emit('session/event', { id: 'hs-1' }, { type: 'assistant/message', data: { message: { content: [{ type: 'text', text: 'readonly done' }] } } });
  host.emit('session/event', { id: 'hs-1' }, { type: 'turn/end', data: { reason: { kind: 'completed' } } });
  assert.equal((await readonlyPromise).status, 'ok');

  const testPromise = helper.execute({
    runId: 'hr_test',
    kind: 'test',
    execMode: 'test',
    prompt: 'run tests',
    repoPath: repoDir,
    testCommands: ['go test ./...'],
  }, { signal: new AbortController().signal });
  assert.ok(await waitFor(() => host.state.prompts.length === 2));
  assert.equal(helper.isHelperSession('hs-2'), true);

  assert.equal(helper.handleApprovalRequest({ agent: { id: 'hs-2' }, toolName: 'read_file', input: { path: 'README.md' } }), 'allowed-once');
  assert.equal(helper.handleApprovalRequest({ agent: { id: 'hs-2' }, toolName: 'run_command', input: { command: 'node --test' } }), 'allowed-once');
  assert.equal(helper.handleApprovalRequest({ agent: { id: 'hs-2' }, toolName: 'run_command', input: { command: 'go test ./...' } }), 'allowed-once');
  assert.equal(helper.handleApprovalRequest({ agent: { id: 'hs-2' }, toolName: 'run_command', input: { command: 'npm test' } }), 'allowed-once');
  assert.equal(helper.handleApprovalRequest({ agent: { id: 'hs-2' }, toolName: 'run_command', input: { command: 'rm -rf dist' } }), 'rejected');
  assert.equal(helper.handleApprovalRequest({ agent: { id: 'hs-2' }, toolName: 'run_command', input: { command: 'go test ./... && rm -rf dist' } }), 'rejected');
  assert.equal(helper.handleApprovalRequest({ agent: { id: 'hs-2' }, toolName: 'run_command', input: { command: 'go test ./... > out.txt' } }), 'rejected');
  assert.equal(helper.handleApprovalRequest({ agent: { id: 'hs-2' }, toolName: 'write_file', input: { path: 'src/a.js' } }), 'rejected');
  assert.equal(helper.handleApprovalRequest({ agent: { id: 'hs-2' }, toolName: 'apply_patch', input: { patch: '...' } }), 'rejected');
  assert.equal(helper.handleApprovalRequest({ agent: { id: 'hs-2' }, toolName: 'read_file', input: { path: 'secrets/service.key' } }), 'rejected');

  host.emit('session/event', { id: 'hs-2' }, {
    type: 'tool/call',
    data: { name: 'run_command', input: { command: 'go test ./...' } },
  });
  host.emit('session/event', { id: 'hs-2' }, {
    type: 'tool/result',
    data: { name: 'run_command', stdout: 'ok all tests\n', exitCode: 0, durationMs: 42 },
  });
  host.emit('session/event', { id: 'hs-2' }, {
    type: 'assistant/message',
    data: { message: { content: [{ type: 'text', text: 'Passed core/internal/server:10' }] } },
  });
  host.emit('session/event', { id: 'hs-2' }, { type: 'turn/end', data: { reason: { kind: 'completed' } } });

  const testResult = await testPromise;
  assert.equal(testResult.status, 'ok');
  assert.equal(testResult.answer, 'Passed core/internal/server:10');
  assert.equal(testResult.commands.length, 1);
  assert.equal(testResult.commands[0].command, 'go test ./...');
  assert.equal(testResult.commands[0].exitCode, 0);
  assert.equal(testResult.commands[0].durationMs, 42);
  assert.equal(testResult.commands[0].output, 'ok all tests\n');
  assert.equal(testResult.rawArtifacts.length, 1);
  assert.equal(testResult.rawArtifacts[0].kind, 'command');
  assert.deepEqual(testResult.transcript.map((event) => event.type), ['tool_call', 'tool_result', 'assistant', 'turn_end']);
});

test('DSHHelperExecutor filters sensitive paths and commands from accessed files and raw artifacts', async (t) => {
  const repoDir = tempRepo(t);
  const host = createHelperHost({ workspacePath: repoDir });
  const helper = createDSHHelperExecutor({ ctx: host.ctx, executorId: 'dsh' });
  const promise = helper.execute({
    runId: 'hr_secret',
    kind: 'inspect',
    execMode: 'test',
    prompt: 'inspect config',
    repoPath: repoDir,
  }, { signal: new AbortController().signal });
  assert.ok(await waitFor(() => host.state.prompts.length === 1));

  host.emit('session/event', { id: 'hs-1' }, { type: 'tool/call', data: { name: 'read_file', input: { path: '.env' } } });
  host.emit('session/event', { id: 'hs-1' }, { type: 'tool/result', data: { name: 'read_file', output: 'SECRET_READ=top' } });
  host.emit('session/event', { id: 'hs-1' }, { type: 'tool/call', data: { name: 'run_command', input: { command: 'cat .env' } } });
  host.emit('session/event', { id: 'hs-1' }, { type: 'tool/result', data: { name: 'run_command', output: 'SECRET_CMD=bad', exitCode: 0 } });
  host.emit('session/event', { id: 'hs-1' }, { type: 'assistant/message', data: { message: { content: [{ type: 'text', text: 'Sensitive files were skipped' }] } } });
  host.emit('session/event', { id: 'hs-1' }, { type: 'turn/end', data: { reason: { kind: 'completed' } } });

  const result = await promise;
  assert.equal(result.status, 'ok');
  assert.equal(result.accessedFiles.length, 0, 'sensitive paths must not be recorded as accessed files');
  assert.equal(result.rawArtifacts.length, 0, 'sensitive outputs must not be stored as raw artifacts');
  assert.equal(JSON.stringify(result).includes('SECRET_READ=top'), false);
  assert.equal(JSON.stringify(result).includes('SECRET_CMD=bad'), false);
  const toolResults = result.transcript.filter((event) => event.type === 'tool_result');
  assert.equal(toolResults.length, 2);
  assert.ok(toolResults.every((event) => event.output === '[redacted: sensitive path]'));
});

test('DSHHelperExecutor abort signal cancels the host session and cleans up listeners', async (t) => {
  const repoDir = tempRepo(t);
  const host = createHelperHost({ workspacePath: repoDir });
  const helper = createDSHHelperExecutor({ ctx: host.ctx, executorId: 'dsh' });
  const controller = new AbortController();
  const promise = helper.execute({
    runId: 'hr_cancel',
    kind: 'inspect',
    execMode: 'readonly',
    prompt: 'slow task',
    repoPath: repoDir,
  }, { signal: controller.signal });
  assert.ok(await waitFor(() => host.state.prompts.length === 1));
  assert.equal(helper.isHelperSession('hs-1'), true);
  controller.abort(new Error('stop now'));
  const result = await promise;
  assert.equal(result.status, 'cancelled');
  assert.equal(result.errorCode, 'helper_cancelled');
  assert.equal(result.errorMessage, 'stop now');
  assert.ok(host.state.cancels.some((entry) => entry.sessionId === 'hs-1'));
  assert.equal(helper.isHelperSession('hs-1'), false);
  assert.equal(helper.helperSessions.size, 0);
  for (const eventName of ['session/event', 'agent/status', 'agent/error']) {
    assert.equal((host.listeners.get(eventName) ?? []).length, 0, eventName + ' listener must be disposed after abort');
  }
});

test('DSHHelperExecutor dispose cancels active runs and agent/error maps to error status', async (t) => {
  const repoDir = tempRepo(t);
  const host = createHelperHost({ workspacePath: repoDir });
  const helper = createDSHHelperExecutor({ ctx: host.ctx, executorId: 'dsh' });
  const promise = helper.execute({
    runId: 'hr_dispose',
    kind: 'inspect',
    execMode: 'readonly',
    prompt: 'dispose me',
    repoPath: repoDir,
  }, { signal: new AbortController().signal });
  assert.ok(await waitFor(() => host.state.prompts.length === 1));
  helper.dispose();
  const result = await promise;
  assert.equal(result.status, 'cancelled');
  assert.equal(result.errorCode, 'helper_cancelled');
  assert.ok(host.state.cancels.some((entry) => entry.sessionId === 'hs-1'));
  assert.equal(helper.helperSessions.size, 0);
  assert.equal(helper.isHelperSession('hs-1'), false);

  const errorHost = createHelperHost({ workspacePath: repoDir });
  const errorHelper = createDSHHelperExecutor({ ctx: errorHost.ctx, executorId: 'dsh' });
  const errorPromise = errorHelper.execute({
    runId: 'hr_error',
    kind: 'inspect',
    execMode: 'readonly',
    prompt: 'fail',
    repoPath: repoDir,
  }, { signal: new AbortController().signal });
  assert.ok(await waitFor(() => errorHost.state.prompts.length === 1));
  errorHost.emit('agent/error', { sessionId: 'hs-1', error: { code: 'E_RATE', message: 'rate limited' } });
  const errorResult = await errorPromise;
  assert.equal(errorResult.status, 'error');
  assert.equal(errorResult.errorCode, 'helper_runner_error');
  assert.match(errorResult.errorMessage, /rate limited/);
  assert.equal(errorHelper.helperSessions.size, 0);
});

test('bridge apply wires DSHHelperExecutor into runtime and routes helper hooks', async (t) => {
  const repoDir = tempRepo(t);
  const server = createServerHarness(t);
  await server.listen();
  t.after(() => server.close());
  const tokenDir = fs.mkdtempSync(path.join(os.tmpdir(), 'dsh-helper-token-'));
  const tokenPath = path.join(tokenDir, 'executor.token');
  fs.writeFileSync(tokenPath, 'bridge-helper-token\n', 'utf8');
  t.after(() => fs.rmSync(tokenDir, { recursive: true, force: true }));

  assert.equal(typeof BundledDSHHelperExecutor, 'function');
  assert.equal(typeof bundledCreateDSHHelperExecutor, 'function');

  const host = createHelperHost({ workspacePath: repoDir, effect: true });
  await apply(host.ctx, {
    serverUrl: server.baseUrl(),
    tokenPath,
    reconnectBaseMs: 10,
    reconnectMaxMs: 20,
  });
  t.after(() => host.ctx.dispose());
  assert.ok(await waitFor(() => server.state.sse && server.state.registrations.length >= 1));
  assert.equal(server.state.registrations[0].capabilities.helper, true);

  let nextCalls = 0;
  server.state.sse.write('event: helper_request\ndata: ' + JSON.stringify({
    run_id: 'hr_bridge',
    kind: 'review',
    exec_mode: 'readonly',
    prompt: 'Review README',
    repo_path: repoDir,
    model: 'flash',
    model_provider: 'google',
    reasoning_effort: 'low',
    timeout_ms: 5000,
  }) + '\n\n');
  assert.ok(await waitFor(() => host.state.prompts.length === 1));
  assert.ok(server.state.claims.some((entry) => entry.runId === 'hr_bridge'));
  assert.equal(host.state.workspaceCreates.length, 0);
  assert.equal(host.state.selections[0].selection.model, 'flash');
  assert.equal(host.state.selections[0].selection.provider, 'google');
  assert.equal(host.state.selections[0].selection.reasoningEffort, 'low');
  assert.equal(host.state.globalSelectCalls, 0);

  assert.equal(await host.ctx.emitApproval('hs-1', { toolName: 'write_file', input: { path: 'src/a.js' } }, () => 'host-next'), 'rejected');
  assert.equal(await host.ctx.emitApproval('hs-1', { toolName: 'read_file', input: { path: 'README.md' } }, () => 'host-next'), 'allowed-once');
  const helperQuestion = host.ctx.emitQuestion(
    'hs-1',
    { questions: [{ id: 'q1', question: 'Which?' }] },
    () => { nextCalls += 1; return 'host-next'; },
  );
  assert.deepEqual(helperQuestion, { answers: [] });
  assert.equal(nextCalls, 0, 'helper session questions must not delegate to next()');
  assert.equal(await host.ctx.emitApproval('manual-session', { toolName: 'read_file' }, () => 'host-next'), 'host-next');
  assert.equal(nextCalls, 0);

  host.emit('session/event', { id: 'hs-1' }, {
    type: 'tool/call',
    data: { name: 'read_file', input: { path: 'README.md', startLine: 1, endLine: 20 } },
  });
  host.emit('session/event', { id: 'hs-1' }, {
    type: 'tool/result',
    data: { name: 'read_file', output: '# TaskHub\n' },
  });
  host.emit('session/event', { id: 'hs-1' }, {
    type: 'assistant/message',
    data: { message: { content: [{ type: 'text', text: 'Reviewed README.md:1' }] } },
  });
  host.emit('session/event', { id: 'hs-1' }, { type: 'turn/end', data: { reason: { kind: 'completed' } } });

  assert.ok(await waitFor(() => server.state.results.some((entry) => entry.runId === 'hr_bridge')));
  const result = server.state.results.find((entry) => entry.runId === 'hr_bridge').body;
  assert.equal(result.status, 'ok');
  assert.match(result.answer, /Reviewed README\.md:1/);
  assert.equal(result.accessed_files.length, 1);
  assert.equal(result.accessed_files[0].path, 'README.md');
  assert.equal(result.raw_artifacts.length, 1);
  assert.equal(result.raw_artifacts[0].content, '# TaskHub\n');
  assert.equal(result.usage.elapsed_ms >= 0, true);
});
