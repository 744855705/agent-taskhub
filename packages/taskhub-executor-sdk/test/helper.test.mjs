/**
 * Boundary tests for the independent HelperExecutor SDK contract/runtime.
 */
import test from 'node:test';
import assert from 'node:assert/strict';
import http from 'node:http';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';

import {
  createBridgeRuntime,
  validateHelperExecutor,
  buildHelperPrompt,
  normalizeHelperResult,
  isSensitivePath,
} from '../src/index.js';
import {
  HELPER_CLARIFICATION_MARKER,
  MAX_RAW_ARTIFACT_BYTES,
} from '../src/helper.js';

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

function writeJson(res, status, payload) {
  res.writeHead(status, { 'content-type': 'application/json' });
  res.end(JSON.stringify(payload));
}

async function createHarness(t) {
  const sockets = new Set();
  const state = {
    registrations: [],
    claims: [],
    results: [],
    claimStatus: {},
    sse: null,
    leaseCalls: 0,
    boundCalls: 0,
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
      writeJson(res, 200, { ok: true, tasks: [] });
      return;
    }
    const body = await readBody(req);
    if (req.method === 'POST' && url.pathname === '/api/v1/executors/register') {
      state.registrations.push(body);
      writeJson(res, 200, { ok: true });
      return;
    }
    const helperMatch = url.pathname.match(/^\/api\/v1\/helper\/runs\/([^/]+)\/(claim|result)$/);
    if (req.method === 'POST' && helperMatch) {
      const runId = decodeURIComponent(helperMatch[1]);
      if (helperMatch[2] === 'claim') {
        state.claims.push({ runId, body });
        const status = state.claimStatus[runId] ?? 200;
        writeJson(res, status, { ok: status === 200 });
        return;
      }
      state.results.push({ runId, body });
      writeJson(res, 200, { ok: true });
      return;
    }
    if (req.method === 'POST' && url.pathname.endsWith('/launch-lease')) {
      state.leaseCalls += 1;
      writeJson(res, 200, { ok: true, acquired: true });
      return;
    }
    if (req.method === 'POST' && url.pathname.endsWith('/session-bound')) {
      state.boundCalls += 1;
      writeJson(res, 200, { ok: true });
      return;
    }
    writeJson(res, 200, { ok: true });
  });
  server.on('connection', (socket) => {
    sockets.add(socket);
    socket.on('close', () => sockets.delete(socket));
  });
  await new Promise((resolve) => server.listen(0, '127.0.0.1', resolve));
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'taskhub-sdk-helper-'));
  const tokenPath = path.join(dir, 'executor.token');
  fs.writeFileSync(tokenPath, 'test-helper-token\n', 'utf8');
  t.after(async () => {
    for (const socket of sockets) socket.destroy();
    await new Promise((resolve) => server.close(resolve));
    fs.rmSync(dir, { recursive: true, force: true });
  });
  const baseUrl = 'http://127.0.0.1:' + server.address().port;
  const sendHelperRequest = (payload) => {
    assert.ok(state.sse, 'launcher SSE must be connected before sending frames');
    state.sse.write('event: helper_request\ndata: ' + JSON.stringify(payload) + '\n\n');
  };
  const sendHelperCancel = (payload) => {
    assert.ok(state.sse, 'launcher SSE must be connected before sending frames');
    state.sse.write('event: helper_cancel\ndata: ' + JSON.stringify(payload) + '\n\n');
  };
  return { state, baseUrl, tokenPath, sendHelperRequest, sendHelperCancel };
}

function makeAdapter(overrides = {}) {
  return {
    id: 'dsh',
    displayName: 'DSH',
    kind: 'dsh',
    capabilities: { autoSession: true, steer: true, interrupt: true, questionModal: true },
    async createSession() { return { sessionId: 'sess-1' }; },
    async sendMessage() { return true; },
    async cancelTurn() { return true; },
    subscribeEvents() { return () => {}; },
    ...overrides,
  };
}

function startRuntime(t, harness, adapter, config) {
  const runtime = createBridgeRuntime(adapter, {
    serverUrl: harness.baseUrl,
    tokenPath: harness.tokenPath,
    reconnectBaseMs: 10,
    reconnectMaxMs: 20,
    ...config,
  });
  runtime.start();
  t.after(async () => {
    await runtime.dispose();
  });
  return runtime;
}

async function waitConnected(harness) {
  assert.ok(
    await waitFor(() => harness.state.sse && harness.state.registrations.length >= 1),
    'runtime must register and subscribe to the launcher stream',
  );
}

test('validateHelperExecutor accepts valid executors and rejects malformed contracts', () => {
  const valid = { id: 'mock', execute: async () => ({}) };
  assert.equal(validateHelperExecutor(valid), valid);
  const withDispose = { id: 'mock', execute: () => ({}), dispose: () => {} };
  assert.equal(validateHelperExecutor(withDispose), withDispose);
  const badSamples = [
    null,
    undefined,
    'helper',
    [],
    { id: 'mock' },
    { id: '', execute: () => {} },
    { id: '   ', execute: () => {} },
    { id: 'mock', execute: 'not-a-function' },
    { id: 'mock', execute: () => {}, dispose: 'not-a-function' },
  ];
  for (const bad of badSamples) {
    assert.throws(() => validateHelperExecutor(bad), TypeError);
  }
});

test('isSensitivePath classifies credential files and allows ordinary source paths', () => {
  const sensitive = [
    '.env',
    '.env.local',
    'config/.env.production',
    'secrets/service.key',
    'certs/tls.pem',
    '/home/user/.ssh/id_rsa',
    '~/.aws/credentials',
    'home/user/.gnupg/secring.gpg',
    '~/.taskhub/executor.token',
    '/home/user/.taskhub/architect.token',
  ];
  for (const candidate of sensitive) {
    assert.equal(isSensitivePath(candidate), true, candidate + ' must be sensitive');
  }
  const allowed = [
    '',
    'src/a.js',
    'README.md',
    'docs/env.md',
    'notes/keyboard.txt',
    'package.json',
  ];
  for (const candidate of allowed) {
    assert.equal(isSensitivePath(candidate), false, candidate + ' must not be sensitive');
  }
  assert.equal(isSensitivePath(null), false);
  assert.equal(isSensitivePath(42), false);
});

test('buildHelperPrompt wraps every kind and exec mode with the shared discipline', () => {
  for (const kind of ['inspect', 'review', 'test', 'triage']) {
    const prompt = buildHelperPrompt({
      kind,
      execMode: 'readonly',
      prompt: 'CHECK_' + kind,
      repoPath: '/repo',
      worktreePath: '/repo/.worktrees/T',
      contextPaths: ['src/a.js'],
    });
    assert.match(prompt, /严禁修改任何仓库源码/);
    assert.match(prompt, /path:line/);
    assert.match(prompt, /\.env\*/);
    assert.match(prompt, /\*\.key/);
    assert.match(prompt, /\*\.pem/);
    assert.match(prompt, /\.ssh/);
    assert.match(prompt, /\.aws/);
    assert.match(prompt, /\.gnupg/);
    assert.match(prompt, /~\/\.taskhub\/\*\.token/);
    assert.match(prompt, /只读模式/);
    assert.match(prompt, new RegExp(HELPER_CLARIFICATION_MARKER + ':'));
    assert.match(prompt, new RegExp('CHECK_' + kind));
    assert.match(prompt, /src\/a\.js/);
  }
  const testMode = buildHelperPrompt({
    kind: 'test',
    exec_mode: 'test',
    prompt: 'run regression',
    test_commands: ['node --test', 'go test ./...'],
  });
  assert.match(testMode, /只测模式/);
  assert.match(testMode, /node --test/);
  assert.match(testMode, /go test \.\/\.\.\./);
});

test('normalizeHelperResult bounds raw artifacts and total payload while marking truncation', () => {
  const longContent = 'x'.repeat(MAX_RAW_ARTIFACT_BYTES + 4096);
  const normalized = normalizeHelperResult({
    status: 'ok',
    answer: 'checked',
    accessed_files: [{ path: 'src/a.js', root: 'repo', line_start: 1, line_end: 3, raw_id: 'raw-1' }],
    commands: [{ command: 'node --test', exit_code: 0, duration_ms: 5, stdout: 'ok' }],
    transcript: [{ seq: 1, type: 'assistant', text: 'done' }],
    raw_artifacts: [{ id: 'raw-1', kind: 'file', label: 'src/a.js', content: longContent }],
    usage: { input_tokens: 10, output_tokens: 2, elapsed_ms: 9 },
  });
  assert.equal(normalized.status, 'ok');
  assert.equal(normalized.accessedFiles[0].path, 'src/a.js');
  assert.equal(normalized.accessedFiles[0].lineStart, 1);
  assert.equal(normalized.accessedFiles[0].rawId, 'raw-1');
  assert.equal(normalized.commands[0].exitCode, 0);
  assert.equal(normalized.commands[0].stdout, 'ok');
  assert.equal(normalized.usage.inputTokens, 10);
  assert.equal(normalized.usage.elapsedMs, 9);
  assert.equal(normalized.rawArtifacts[0].truncated, true);
  assert.equal(normalized.rawArtifacts[0].originalBytes, Buffer.byteLength(longContent, 'utf8'));
  assert.ok(
    Buffer.byteLength(normalized.rawArtifacts[0].content, 'utf8') <= MAX_RAW_ARTIFACT_BYTES,
    'single raw artifact must stay within 256KB',
  );

  const budgeted = normalizeHelperResult({
    status: 'ok',
    answer: 'a'.repeat(4096),
    raw_artifacts: [{ id: 'big', content: 'b'.repeat(4096) }],
    commands: [{ command: 'go test ./...', exit_code: 0, output: 'c'.repeat(4096) }],
  }, { maxRawArtifactBytes: 1024, maxTotalBytes: 1200 });
  assert.ok(Buffer.byteLength(JSON.stringify(budgeted), 'utf8') <= 1200, 'total callback payload must stay bounded');
  assert.equal(budgeted.rawArtifacts[0].truncated, true);
  assert.equal(budgeted.rawArtifacts[0].originalBytes, 4096);

  const clarification = normalizeHelperResult({
    status: 'ok',
    answer: HELPER_CLARIFICATION_MARKER + ': which module should I inspect?',
  });
  assert.equal(clarification.status, 'needs_clarification');
  const invalidStatus = normalizeHelperResult({ status: 'weird', answer: 'x' });
  assert.equal(invalidStatus.status, 'error');
  assert.equal(invalidStatus.errorCode, 'helper_runner_error');
  const cancelled = normalizeHelperResult({ status: 'cancelled' });
  assert.equal(cancelled.errorCode, 'helper_cancelled');
  const deduped = normalizeHelperResult({
    status: 'ok',
    raw_artifacts: [{ id: 'dup', content: '1' }, { id: 'dup', content: '2' }],
  });
  assert.notEqual(deduped.rawArtifacts[0].id, deduped.rawArtifacts[1].id);
});

test('runtime registers capabilities.helper and runs helper_request roundtrip with compatible field aliases', async (t) => {
  const harness = await createHarness(t);
  const executed = [];
  let disposeCalls = 0;
  const helperExecutor = {
    id: 'dsh',
    async execute(request, context) {
      executed.push({ request, hasSignal: Boolean(context?.signal), hasEmitEvent: typeof context?.emitEvent === 'function' });
      context.emitEvent?.({ type: 'progress', runId: request.runId });
      return {
        status: 'ok',
        answer: 'Checked ' + request.prompt,
        transcript: [{ seq: 1, timestamp: 't1', type: 'assistant', text: 'done' }],
        accessedFiles: [{ path: 'src/a.js', root: 'repo', operation: 'read', lineStart: 1, lineEnd: 10, rawId: 'raw-1' }],
        commands: [{ command: 'node --test', cwd: '/repo', exitCode: 0, durationMs: 25, output: 'ok' }],
        rawArtifacts: [{ id: 'raw-1', kind: 'file', label: 'src/a.js', content: 'export const x = 1;' }],
        usage: { inputTokens: 100, outputTokens: 20, elapsedMs: 33 },
      };
    },
    dispose() {
      disposeCalls += 1;
    },
  };
  const runtime = startRuntime(t, harness, makeAdapter(), { helperExecutor });
  await waitConnected(harness);
  assert.equal(harness.state.registrations[0].capabilities.helper, true);
  assert.equal(harness.state.registrations[0].capabilities.auto_session, true);

  harness.sendHelperRequest({
    run_id: 'hr_ok',
    kind: 'inspect',
    exec_mode: 'readonly',
    prompt: 'check a.js',
    repo_path: '/repo',
    model_id: 'flash',
    model_provider: 'google',
    reasoning_effort: 'low',
    timeout_sec: 2,
  });
  assert.ok(await waitFor(() => harness.state.results.some((entry) => entry.runId === 'hr_ok')));
  assert.equal(executed.length, 1);
  const request = executed[0].request;
  assert.equal(request.runId, 'hr_ok');
  assert.equal(request.kind, 'inspect');
  assert.equal(request.execMode, 'readonly');
  assert.equal(request.prompt, 'check a.js');
  assert.equal(request.repoPath, '/repo');
  assert.equal(request.model, 'flash');
  assert.equal(request.modelId, 'flash');
  assert.equal(request.modelProvider, 'google');
  assert.equal(request.provider, 'google');
  assert.equal(request.reasoningEffort, 'low');
  assert.equal(request.timeoutSec, 2);
  assert.equal(request.timeoutMs, 2000);
  assert.equal(executed[0].hasSignal, true);
  assert.equal(executed[0].hasEmitEvent, true);

  const claim = harness.state.claims.find((entry) => entry.runId === 'hr_ok');
  assert.ok(claim, 'helper run must be claimed before execution');
  assert.equal(claim.body.executor_id, 'dsh');
  assert.ok(typeof claim.body.instance_id === 'string' && claim.body.instance_id.length > 0);

  const result = harness.state.results.find((entry) => entry.runId === 'hr_ok').body;
  assert.equal(result.status, 'ok');
  assert.equal(result.answer, 'Checked check a.js');
  assert.equal(result.transcript[0].type, 'assistant');
  assert.equal(result.transcript[0].text, 'done');
  assert.equal(result.accessed_files[0].path, 'src/a.js');
  assert.equal(result.accessed_files[0].line_start, 1);
  assert.equal(result.accessed_files[0].raw_id, 'raw-1');
  assert.equal(result.commands[0].command, 'node --test');
  assert.equal(result.commands[0].exit_code, 0);
  assert.equal(result.commands[0].duration_ms, 25);
  assert.equal(result.raw_artifacts[0].id, 'raw-1');
  assert.equal(result.raw_artifacts[0].content, 'export const x = 1;');
  assert.equal(result.usage.input_tokens, 100);
  assert.equal(result.usage.output_tokens, 20);
  assert.equal(result.usage.elapsed_ms, 33);
  assert.equal(result.error_code, '');
  assert.equal(result.error_message, '');
  await runtime.dispose();
  assert.equal(disposeCalls, 1, 'helperExecutor.dispose must be called on runtime disposal');
});

test('claim 409 skips execution silently and executor errors map to helper_runner_error', async (t) => {
  const harness = await createHarness(t);
  let executeCalls = 0;
  const helperExecutor = {
    id: 'dsh',
    async execute(request) {
      executeCalls += 1;
      if (request.runId === 'hr_err') throw new Error('executor exploded');
      return { status: 'ok', answer: 'ok' };
    },
  };
  startRuntime(t, harness, makeAdapter(), { helperExecutor });
  await waitConnected(harness);

  harness.state.claimStatus.hr_dup = 409;
  harness.sendHelperRequest({
    run_id: 'hr_dup',
    kind: 'inspect',
    exec_mode: 'readonly',
    prompt: 'dup',
    repo_path: '/repo',
  });
  assert.ok(await waitFor(() => harness.state.claims.some((entry) => entry.runId === 'hr_dup')));
  await delay(120);
  assert.equal(executeCalls, 0, '409 claim must skip helperExecutor.execute');
  assert.equal(harness.state.results.some((entry) => entry.runId === 'hr_dup'), false, '409 claim must not post a result');

  harness.sendHelperRequest({
    run_id: 'hr_err',
    kind: 'inspect',
    exec_mode: 'readonly',
    prompt: 'boom',
    repo_path: '/repo',
  });
  assert.ok(await waitFor(() => harness.state.results.some((entry) => entry.runId === 'hr_err')));
  const errorResult = harness.state.results.find((entry) => entry.runId === 'hr_err').body;
  assert.equal(errorResult.status, 'error');
  assert.equal(errorResult.error_code, 'helper_runner_error');
  assert.match(errorResult.error_message, /executor exploded/);
});

test('local concurrency limit posts helper_busy without claiming a second run', async (t) => {
  const harness = await createHarness(t);
  let releaseSlow;
  const slowGate = new Promise((resolve) => { releaseSlow = resolve; });
  const executed = [];
  const helperExecutor = {
    id: 'dsh',
    async execute(request, context) {
      executed.push(request.runId);
      if (request.runId === 'hr_slow') {
        await slowGate;
        return { status: 'ok', answer: 'slow done' };
      }
      return { status: 'ok', answer: 'fast done' };
    },
  };
  startRuntime(t, harness, makeAdapter(), { helperExecutor, helperMaxConcurrency: 1 });
  await waitConnected(harness);

  harness.sendHelperRequest({ run_id: 'hr_slow', kind: 'inspect', exec_mode: 'readonly', prompt: 'slow', repo_path: '/repo' });
  assert.ok(await waitFor(() => executed.includes('hr_slow')));
  harness.sendHelperRequest({ run_id: 'hr_busy', kind: 'inspect', exec_mode: 'readonly', prompt: 'busy', repo_path: '/repo' });
  assert.ok(await waitFor(() => harness.state.results.some((entry) => entry.runId === 'hr_busy')));
  const busy = harness.state.results.find((entry) => entry.runId === 'hr_busy').body;
  assert.equal(busy.status, 'error');
  assert.equal(busy.error_code, 'helper_busy');
  assert.deepEqual(busy.transcript, []);
  assert.deepEqual(busy.accessed_files, []);
  assert.deepEqual(busy.commands, []);
  assert.deepEqual(busy.raw_artifacts, []);
  assert.equal(harness.state.claims.some((entry) => entry.runId === 'hr_busy'), false, 'busy run must not be claimed');

  releaseSlow();
  assert.ok(await waitFor(() => harness.state.results.some((entry) => entry.runId === 'hr_slow')));
  assert.equal(harness.state.results.find((entry) => entry.runId === 'hr_slow').body.status, 'ok');
});

test('helper_cancel preempts an active run via AbortController and posts cancelled result', async (t) => {
  const harness = await createHarness(t);
  let abortObserved = false;
  let executeCalls = 0;
  const helperExecutor = {
    id: 'dsh',
    async execute(request, context) {
      executeCalls += 1;
      return await new Promise((resolve) => {
        if (context.signal.aborted) {
          abortObserved = true;
          resolve({ status: 'cancelled', answer: '', errorCode: 'helper_cancelled' });
          return;
        }
        context.signal.addEventListener('abort', () => {
          abortObserved = true;
          resolve({ status: 'cancelled', answer: '', errorCode: 'helper_cancelled', errorMessage: 'aborted by cancel' });
        }, { once: true });
      });
    },
  };
  startRuntime(t, harness, makeAdapter(), { helperExecutor });
  await waitConnected(harness);

  harness.sendHelperCancel({ run_id: 'hr_missing', reason: 'noop' });
  harness.sendHelperRequest({ run_id: 'hr_cancel', kind: 'test', exec_mode: 'test', prompt: 'slow test', repo_path: '/repo' });
  assert.ok(await waitFor(() => harness.state.claims.some((entry) => entry.runId === 'hr_cancel')));
  assert.ok(await waitFor(() => executeCalls === 1));
  harness.sendHelperCancel({ run_id: 'hr_cancel', reason: 'timeout' });
  assert.ok(await waitFor(() => abortObserved));
  assert.ok(await waitFor(() => harness.state.results.some((entry) => entry.runId === 'hr_cancel')));
  const result = harness.state.results.find((entry) => entry.runId === 'hr_cancel').body;
  assert.equal(result.status, 'cancelled');
  assert.equal(result.error_code, 'helper_cancelled');
});

test('runtime dispose aborts active helper runs and calls helperExecutor.dispose once', async (t) => {
  const harness = await createHarness(t);
  let abortObserved = false;
  let disposeCalls = 0;
  const helperExecutor = {
    id: 'dsh',
    async execute(request, context) {
      return await new Promise((resolve) => {
        context.signal.addEventListener('abort', () => {
          abortObserved = true;
          resolve({ status: 'cancelled', answer: '', errorCode: 'helper_cancelled' });
        }, { once: true });
      });
    },
    dispose() {
      disposeCalls += 1;
    },
  };
  const runtime = startRuntime(t, harness, makeAdapter(), { helperExecutor });
  await waitConnected(harness);
  harness.sendHelperRequest({ run_id: 'hr_dispose', kind: 'inspect', exec_mode: 'readonly', prompt: 'hang', repo_path: '/repo' });
  assert.ok(await waitFor(() => harness.state.claims.some((entry) => entry.runId === 'hr_dispose')));
  await runtime.dispose();
  assert.equal(abortObserved, true, 'active helper abort signal must fire on dispose');
  assert.equal(disposeCalls, 1);
  await runtime.dispose();
  assert.equal(disposeCalls, 1, 'dispose must stay idempotent');
  assert.equal(harness.state.results.some((entry) => entry.runId === 'hr_dispose'), false, 'disposed runtime must not post late results');
});

test('helper_request runs outside the formal serial launch queue', async (t) => {
  const harness = await createHarness(t);
  let releaseCreate;
  let createStarted = false;
  const adapter = makeAdapter({
    createSession() {
      createStarted = true;
      return new Promise((resolve) => {
        releaseCreate = () => resolve({ sessionId: 'sess-launched' });
      });
    },
  });
  const helperExecutor = {
    id: 'dsh',
    async execute() {
      return { status: 'ok', answer: 'ran while launch blocked' };
    },
  };
  const runtime = startRuntime(t, harness, adapter, { helperExecutor });
  await waitConnected(harness);

  harness.state.sse.write('event: launch_session\ndata: ' + JSON.stringify({
    task_id: 'T-BLOCK', title: 'Blocked', repo_path: '/repo', worktree_path: '/repo/.worktrees/T', prompt: 'go',
  }) + '\n\n');
  assert.ok(await waitFor(() => createStarted), 'launch_session must enter the serial queue and block on createSession');

  harness.sendHelperRequest({ run_id: 'hr_parallel', kind: 'inspect', exec_mode: 'readonly', prompt: 'parallel', repo_path: '/repo' });
  assert.ok(await waitFor(() => harness.state.results.some((entry) => entry.runId === 'hr_parallel')), 'helper run must finish while formal launch is blocked');
  assert.equal(harness.state.results.find((entry) => entry.runId === 'hr_parallel').body.status, 'ok');

  releaseCreate();
  assert.ok(await waitFor(() => harness.state.boundCalls >= 1), 'blocked formal launch should complete after release');
  await runtime.dispose();
});

test('createBridgeRuntime rejects malformed helperExecutor config and omits helper capability when absent', async (t) => {
  assert.throws(
    () => createBridgeRuntime(makeAdapter(), {
      serverUrl: 'http://127.0.0.1:7420',
      tokenPath: '/tmp/does-not-matter.token',
      helperExecutor: { id: 'dsh' },
    }),
    TypeError,
  );
  assert.throws(
    () => createBridgeRuntime(makeAdapter(), {
      serverUrl: 'http://127.0.0.1:7420',
      tokenPath: '/tmp/does-not-matter.token',
      helperExecutor: { id: 'dsh', execute: () => {}, dispose: 5 },
    }),
    TypeError,
  );
  const harness = await createHarness(t);
  startRuntime(t, harness, makeAdapter(), {});
  await waitConnected(harness);
  assert.equal('helper' in harness.state.registrations[0].capabilities, false, 'helper capability is omitted when no helperExecutor is configured');
});
