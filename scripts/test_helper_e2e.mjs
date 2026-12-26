/**
 * Cross-process E2E regression suite for G261226-006 (Helper + cancelled terminal).
 *
 * Every test boots the real compiled taskhub binary (real HTTP/SSE/CLI/MCP), mounts
 * the real taskhub-executor-sdk createBridgeRuntime with the real DSHHelperExecutor
 * or CodexHelperExecutor classes behind mock host transports, and uses isolated
 * temporary git repos / homes / loopback ports. No third-party dependencies.
 */
import test, { before, after } from 'node:test';
import assert from 'node:assert/strict';
import { spawn, spawnSync } from 'node:child_process';
import fs from 'node:fs';
import net from 'node:net';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

import { createBridgeRuntime } from '../packages/taskhub-executor-sdk/src/index.js';
import { DSHHelperExecutor } from '../plugins/dsh-taskhub-bridge/src/helper-executor.js';
import { CodexHelperExecutor } from '../plugins/codex-taskhub-bridge/src/helper-executor.js';

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const ROOT = path.resolve(__dirname, '..');
const CORE = path.join(ROOT, 'core');

const ARCHITECT = 'e2e-architect';
const OTHER_ARCHITECT = 'e2e-other';
const MODEL = Object.freeze({
  id: 'flash',
  provider: 'google',
  display_name: 'Flash',
  reasoning_efforts: ['low', 'high'],
  default_effort: 'low',
});
const FORMAL_MODEL = Object.freeze({
  id: 'gpt-5-mini',
  provider: 'openai',
  display_name: 'GPT-5 Mini',
  reasoning_efforts: ['low'],
  default_effort: 'low',
});

let BIN_DIR = '';
let BIN = '';

before(() => {
  BIN_DIR = fs.mkdtempSync(path.join(os.tmpdir(), 'taskhub-e2e-bin-'));
  BIN = path.join(BIN_DIR, process.platform === 'win32' ? 'taskhub.exe' : 'taskhub');
  const result = spawnSync('go', ['build', '-o', BIN, './cmd/taskhub'], {
    cwd: CORE,
    encoding: 'utf8',
    timeout: 240000,
  });
  if (result.error || result.status !== 0) {
    throw new Error(
      'go build taskhub failed: '
        + (result.error ? result.error.message : '')
        + '\nstdout:\n' + (result.stdout || '')
        + '\nstderr:\n' + (result.stderr || ''),
    );
  }
});

after(() => {
  if (BIN_DIR) fs.rmSync(BIN_DIR, { recursive: true, force: true });
});

function delay(ms) {
  return new Promise((resolve) => setTimeout(resolve, ms));
}

async function waitWithTimeout(promise, ms) {
  let timer = null;
  try {
    return await Promise.race([
      promise.then((value) => ({ timedOut: false, value })),
      new Promise((resolve) => {
        timer = setTimeout(() => resolve({ timedOut: true, value: undefined }), ms);
      }),
    ]);
  } finally {
    if (timer) clearTimeout(timer);
  }
}

async function waitFor(predicate, options = {}) {
  const timeout = options.timeout === undefined ? 5000 : options.timeout;
  const interval = options.interval === undefined ? 20 : options.interval;
  const label = options.label || 'condition';
  const deadline = Date.now() + timeout;
  let lastError = null;
  for (;;) {
    try {
      const value = await predicate();
      if (value) return value;
    } catch (err) {
      lastError = err;
    }
    if (Date.now() >= deadline) {
      throw new Error('timed out waiting for ' + label + (lastError ? ': ' + lastError.message : ''));
    }
    await delay(interval);
  }
}

function createCleanup(t) {
  const cleanups = [];
  t.after(async () => {
    const errors = [];
    while (cleanups.length > 0) {
      const fn = cleanups.pop();
      try {
        await fn();
      } catch (err) {
        errors.push(err);
      }
    }
    if (errors.length > 0) {
      throw new Error('cleanup failed: ' + errors.map((err) => err.message).join('; '));
    }
  });
  return {
    defer(fn) {
      cleanups.push(fn);
    },
    tempDir(prefix) {
      const dir = fs.mkdtempSync(path.join(os.tmpdir(), prefix));
      cleanups.push(() => fs.rmSync(dir, { recursive: true, force: true }));
      return dir;
    },
  };
}

function runSync(cmd, args, options) {
  const result = spawnSync(cmd, args, { encoding: 'utf8', timeout: 60000, ...options });
  if (result.error || result.status !== 0) {
    throw new Error(
      cmd + ' ' + args.join(' ') + ' failed (code ' + result.status + ')'
        + (result.error ? ': ' + result.error.message : '')
        + '\nstdout:\n' + (result.stdout || '')
        + '\nstderr:\n' + (result.stderr || ''),
    );
  }
  return result;
}

function git(repoDir, args) {
  const result = runSync('git', ['-C', repoDir].concat(args), {});
  return (result.stdout || '').trim();
}

function gitStatus(repoDir) {
  return git(repoDir, ['status', '--porcelain']);
}

function createTempRepo(ctx) {
  const dir = ctx.tempDir('taskhub-e2e-repo-');
  fs.mkdirSync(path.join(dir, 'src'), { recursive: true });
  fs.mkdirSync(path.join(dir, 'scripts'), { recursive: true });
  fs.mkdirSync(path.join(dir, 'logs'), { recursive: true });
  fs.writeFileSync(path.join(dir, '.gitignore'), '.tasks/\n.worktrees/\n.pending_plan.json\n.pending_submit.json\n');
  fs.writeFileSync(path.join(dir, 'README.md'), '# E2E sample repository\n');
  fs.writeFileSync(path.join(dir, 'src', 'sample.js'), 'export const answer = 42;\nexport const label = "sample";\n');
  fs.writeFileSync(
    path.join(dir, 'scripts', 'sample.test.mjs'),
    "import test from 'node:test';\nimport assert from 'node:assert/strict';\ntest('sample', () => { assert.equal(1 + 1, 2); });\n",
  );
  fs.writeFileSync(path.join(dir, 'logs', 'error.log'), 'ERROR sample failure line\n');
  runSync('git', ['init', '-b', 'main'], { cwd: dir });
  runSync('git', ['config', 'user.name', 'TaskHub E2E'], { cwd: dir });
  runSync('git', ['config', 'user.email', 'taskhub-e2e@example.invalid'], { cwd: dir });
  runSync('git', ['add', '.'], { cwd: dir });
  runSync('git', ['commit', '-m', 'init e2e repo'], { cwd: dir });
  const headSha = git(dir, ['rev-parse', 'HEAD']);
  const baseSha = git(dir, ['rev-parse', '--short', 'HEAD']);
  return { dir, headSha, baseSha };
}

function getFreePort() {
  return new Promise((resolve, reject) => {
    const srv = net.createServer();
    srv.on('error', reject);
    srv.listen(0, '127.0.0.1', () => {
      const address = srv.address();
      srv.close((err) => {
        if (err) reject(err);
        else resolve(address.port);
      });
    });
  });
}

async function createServer(ctx) {
  const port = await getFreePort();
  const homeDir = ctx.tempDir('taskhub-e2e-home-');
  const addr = '127.0.0.1:' + port;
  const baseUrl = 'http://' + addr;
  const env = Object.assign({}, process.env, {
    TASKHUB_HOME: homeDir,
    TASKHUB_ADDR: addr,
    TASKHUB_URL: baseUrl,
    TASKHUB_NO_AUTOSTART: '1',
  });
  const child = spawn(BIN, ['serve', '--addr', addr], {
    cwd: CORE,
    env,
    stdio: ['ignore', 'pipe', 'pipe'],
  });
  let stdout = '';
  let stderr = '';
  let exited = false;
  let exitInfo = null;
  child.stdout.setEncoding('utf8');
  child.stderr.setEncoding('utf8');
  child.stdout.on('data', (chunk) => { stdout += chunk; });
  child.stderr.on('data', (chunk) => { stderr += chunk; });
  const exitPromise = new Promise((resolve) => {
    child.on('exit', (code, signal) => {
      exited = true;
      exitInfo = { code, signal };
      resolve(exitInfo);
    });
  });
  const stop = async () => {
    if (exited) return;
    child.kill('SIGTERM');
    let settled = await waitWithTimeout(exitPromise, 3000);
    if (settled.timedOut && !exited) {
      child.kill('SIGKILL');
      settled = await waitWithTimeout(exitPromise, 2000);
    }
    if (!exited) {
      throw new Error('taskhub serve did not exit after SIGKILL');
    }
  };
  ctx.defer(stop);
  await waitFor(async () => {
    if (exited) throw new Error('taskhub serve exited early ' + JSON.stringify(exitInfo) + ': ' + stderr);
    try {
      const res = await fetch(baseUrl + '/api/v1/health');
      if (!res.ok) return false;
      const body = await res.json();
      return Boolean(body && body.ok === true);
    } catch (err) {
      return false;
    }
  }, { timeout: 15000, interval: 50, label: 'taskhub serve health' });
  const architectToken = fs.readFileSync(path.join(homeDir, 'architect.token'), 'utf8').trim();
  const executorToken = fs.readFileSync(path.join(homeDir, 'executor.token'), 'utf8').trim();
  const execEnv = Object.assign({}, env, { TASKHUB_ARCHITECT_ID: ARCHITECT });
  return {
    port,
    addr,
    homeDir,
    baseUrl,
    env,
    execEnv,
    architectToken,
    executorToken,
    stop,
    logs() {
      return { stdout, stderr };
    },
  };
}

function runCli(server, args, options = {}) {
  const env = options.env || server.execEnv;
  const timeout = options.timeout || 30000;
  const allowFailure = options.allowFailure === true;
  return new Promise((resolve, reject) => {
    const child = spawn(BIN, args, { env, stdio: ['pipe', 'pipe', 'pipe'] });
    let stdout = '';
    let stderr = '';
    let settled = false;
    let timer = null;
    child.stdout.setEncoding('utf8');
    child.stderr.setEncoding('utf8');
    child.stdout.on('data', (chunk) => { stdout += chunk; });
    child.stderr.on('data', (chunk) => { stderr += chunk; });
    timer = setTimeout(() => {
      if (!settled) child.kill('SIGKILL');
    }, timeout);
    const finish = () => {
      if (settled) return;
      settled = true;
      if (timer) clearTimeout(timer);
      const out = stdout.trim();
      const err = stderr.trim();
      let json = null;
      try {
        json = out ? JSON.parse(out) : null;
      } catch (parseErr) {
        json = null;
      }
      const result = { code: child.exitCode, signal: child.signalCode, stdout: out, stderr: err, json };
      if (!allowFailure && result.code !== 0) {
        reject(new Error(
          'taskhub ' + args.join(' ') + ' exited ' + result.code
            + (result.signal ? ' (' + result.signal + ')' : '')
            + '\nstdout:\n' + out + '\nstderr:\n' + err,
        ));
        return;
      }
      resolve(result);
    };
    child.on('error', (err) => {
      if (settled) return;
      settled = true;
      if (timer) clearTimeout(timer);
      reject(err);
    });
    child.on('close', finish);
    child.stdin.end(options.input === undefined ? undefined : options.input);
  });
}

function helperHeaders(server, architect, token) {
  const headers = { 'content-type': 'application/json', accept: 'application/json' };
  headers.authorization = 'Bearer ' + (token || server.architectToken);
  if (architect) headers['x-taskhub-architect'] = architect;
  return headers;
}

async function httpJson(server, method, pathname, options = {}) {
  const token = options.token === undefined ? server.architectToken : options.token;
  const architect = options.architect === undefined ? ARCHITECT : options.architect;
  const headers = { accept: 'application/json' };
  if (token) headers.authorization = 'Bearer ' + token;
  if (architect) headers['x-taskhub-architect'] = architect;
  if (options.body !== undefined) headers['content-type'] = 'application/json';
  const response = await fetch(server.baseUrl + pathname, {
    method,
    headers,
    body: options.body === undefined ? undefined : JSON.stringify(options.body),
    signal: options.signal,
  });
  const text = await response.text();
  let body = null;
  try {
    body = text ? JSON.parse(text) : null;
  } catch (err) {
    body = null;
  }
  return { status: response.status, headers: response.headers, text, body };
}

async function registerExecutor(server, options) {
  const models = options.models || [MODEL];
  const response = await httpJson(server, 'POST', '/api/v1/executors/register', {
    token: server.executorToken,
    architect: '',
    body: {
      executor_id: options.executorId,
      display_name: options.displayName || options.executorId,
      kind: options.kind || options.executorId,
      capabilities: {
        auto_session: true,
        steer: true,
        interrupt: true,
        question_modal: false,
        helper: options.helper === true,
      },
      models,
    },
  });
  assert.equal(response.status, 200, 'register executor failed: ' + response.text);
  assert.equal(response.body.ok, true);
  return response.body.executor;
}

function createMockAdapter(options) {
  const calls = { createSession: [], sendMessage: [], cancelTurn: [], disposeSession: [] };
  let sessionSeq = 0;
  const id = options.id;
  const adapter = {
    id,
    displayName: options.displayName || id,
    kind: options.kind || id,
    capabilities: { autoSession: true, steer: true, interrupt: true, questionModal: false },
    async createSession(req) {
      calls.createSession.push(req);
      sessionSeq += 1;
      return { sessionId: id + '-formal-session-' + sessionSeq };
    },
    async sendMessage(req) {
      calls.sendMessage.push(req);
      return true;
    },
    async cancelTurn(req) {
      calls.cancelTurn.push(req);
      return true;
    },
    subscribeEvents() {
      return () => {};
    },
    async disposeSession(req) {
      calls.disposeSession.push(req);
    },
    async handleQuestion() {
      return { answers: [] };
    },
    async listModels() {
      return (options.models || [MODEL]).map((item) => Object.assign({}, item));
    },
  };
  return { adapter, calls };
}

async function startBridge(ctx, server, options) {
  const logs = [];
  const logger = {
    info(message) { logs.push(message); },
    warn(message) { logs.push(message); },
    debug(message) { logs.push(message); },
    error(message) { logs.push(message); },
  };
  const instanceId = options.instanceId || ('inst-' + options.adapter.id);
  const runtime = createBridgeRuntime(options.adapter, {
    serverUrl: server.baseUrl,
    tokenPath: path.join(server.homeDir, 'executor.token'),
    instanceId,
    helperExecutor: options.helperExecutor,
    logger,
    reconnectBaseMs: 50,
    reconnectMaxMs: 200,
    heartbeatMs: 60000,
  });
  runtime.start();
  ctx.defer(async () => {
    await runtime.dispose();
  });
  try {
    await waitFor(
      () => logs.some((line) => line.includes('subscribed to TaskHub launcher stream')),
      { timeout: 8000, interval: 20, label: options.adapter.id + ' launcher subscription' },
    );
  } catch (err) {
    throw new Error(err.message + ' | logs: ' + logs.slice(-8).join(' | '));
  }
  return { runtime, logs, instanceId };
}

function createDshHost(options) {
  const workspacePath = options.workspacePath;
  const listeners = new Map();
  const state = {
    createdSessions: [],
    prompts: [],
    cancels: [],
    selections: [],
    presetSets: [],
    workspaceCreates: [],
    sessionIndex: 0,
    globalSelectCalls: 0,
    mode: 'ok',
    gateReleases: [],
    beforeEmit: null,
  };
  let eventSeq = 0;
  function emit(eventName, ...args) {
    const bucket = listeners.get(eventName) || [];
    let result;
    for (const fn of Array.from(bucket)) result = fn(...args);
    return result;
  }
  function buildSuccess(request) {
    const sessionId = request.sessionId;
    const text = request && request.content && request.content[0] ? request.content[0].text : '';
    const kindMatch = text.match(/kind=([a-z]+)/);
    const kind = kindMatch ? kindMatch[1] : 'inspect';
    const modeMatch = text.match(/exec_mode=(readonly|test)/);
    const execMode = modeMatch ? modeMatch[1] : 'readonly';
    return () => {
      if (typeof state.beforeEmit === 'function') state.beforeEmit({ request, kind, execMode });
      const readCallId = 'call-' + (++eventSeq);
      emit('session/event', { sessionId }, {
        type: 'tool/call',
        data: { name: 'read_file', callId: readCallId, input: { path: 'src/sample.js', startLine: 1, endLine: 2 } },
      });
      emit('session/event', { sessionId }, {
        type: 'tool/result',
        data: { name: 'read_file', callId: readCallId, output: 'export const answer = 42;\n' },
      });
      if (execMode === 'test') {
        const cmdCallId = 'call-' + (++eventSeq);
        emit('session/event', { sessionId }, {
          type: 'tool/call',
          data: { name: 'run_command', callId: cmdCallId, input: { command: 'node --test scripts/sample.test.mjs' } },
        });
        emit('session/event', { sessionId }, {
          type: 'tool/result',
          data: {
            name: 'run_command',
            callId: cmdCallId,
            stdout: 'tests 1\npass 1\n',
            stderr: '',
            exitCode: 0,
            durationMs: 7,
          },
        });
      }
      emit('session/event', { sessionId }, {
        type: 'assistant/message',
        data: { message: { content: [{ type: 'text', text: 'DSH helper answer for ' + kind + ' (' + execMode + ') src/sample.js:1' }] } },
      });
      emit('session/event', { sessionId }, {
        type: 'turn/end',
        data: { reason: { kind: 'completed', usage: { input_tokens: 120, output_tokens: 30 } } },
      });
    };
  }
  const services = {
    workspaceRegistry: {
      async list() {
        return [{ id: 'ws-main', path: workspacePath }];
      },
      async create(target) {
        state.workspaceCreates.push(target);
        return { id: 'ws-created', path: target };
      },
    },
    sessionController: {
      async create(input) {
        state.sessionIndex += 1;
        const sessionId = 'hs-' + state.sessionIndex;
        state.createdSessions.push({ sessionId, workspaceId: input.workspaceId });
        return { sessionId };
      },
      async resolveAgent(sessionId) {
        await delay(25);
        return {
          agent: {
            model: {
              select(selection) {
                state.selections.push({ sessionId, selection });
              },
            },
          },
        };
      },
      selectModel() {
        state.globalSelectCalls += 1;
        throw new Error('sessionController.selectModel must never be called');
      },
      async prompt(request) {
        state.prompts.push(request);
        const runSuccess = buildSuccess(request);
        if (state.mode === 'gate') {
          state.gateReleases.push(() => setTimeout(runSuccess, 5));
          return;
        }
        if (state.mode === 'hang') return;
        setTimeout(runSuccess, 5);
      },
      cancel(request) {
        state.cancels.push(request);
        return { accepted: true };
      },
    },
    permissionPresets: {
      set(session, preset) {
        state.presetSets.push({ sessionId: session ? session.id : '', preset });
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
  const ctx = {
    logger: { info() {}, warn() {}, debug() {}, error() {} },
    get(serviceName) {
      return services[serviceName];
    },
    on(eventName, listener) {
      if (!listeners.has(eventName)) listeners.set(eventName, []);
      listeners.get(eventName).push(listener);
      return () => {
        const bucket = listeners.get(eventName) || [];
        const index = bucket.indexOf(listener);
        if (index >= 0) bucket.splice(index, 1);
      };
    },
  };
  return { ctx, state, emit, listeners };
}

async function startDshBridge(ctx, server, options = {}) {
  const executorId = options.executorId || 'dsh';
  const host = options.host || createDshHost({ workspacePath: options.workspacePath });
  const helper = new DSHHelperExecutor({ ctx: host.ctx, executorId });
  const mock = createMockAdapter({
    id: executorId,
    displayName: 'DSH E2E Executor',
    kind: 'dsh',
    models: [MODEL],
  });
  const bridge = await startBridge(ctx, server, {
    adapter: mock.adapter,
    helperExecutor: helper,
    instanceId: options.instanceId,
  });
  return {
    host,
    helper,
    adapter: mock.adapter,
    adapterCalls: mock.calls,
    runtime: bridge.runtime,
    logs: bridge.logs,
    instanceId: bridge.instanceId,
  };
}

function createCodexMockClient() {
  const listeners = new Set();
  const calls = [];
  let threadSeq = 0;
  let turnSeq = 0;
  const client = {
    calls,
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
    async request(method, params) {
      calls.push({ method, params });
      if (method === 'thread/start') {
        threadSeq += 1;
        return { thread: { id: 'thr_helper_' + threadSeq } };
      }
      if (method === 'turn/start') {
        turnSeq += 1;
        const threadId = params.threadId;
        const turnId = 'turn_helper_' + turnSeq;
        const text = params.input && params.input[0] ? params.input[0].text : '';
        const kindMatch = text.match(/kind=([a-z]+)/);
        const kind = kindMatch ? kindMatch[1] : 'inspect';
        const modeMatch = text.match(/exec_mode=(readonly|test)/);
        const execMode = modeMatch ? modeMatch[1] : 'readonly';
        setTimeout(() => {
          const notify = (name, payload) => {
            for (const fn of Array.from(listeners)) fn(name, payload);
          };
          notify('item/completed', {
            threadId,
            turnId,
            item: { id: 'file-1', type: 'fileRead', path: 'src/sample.js', startLine: 1, endLine: 2, output: 'export const answer = 42;\n' },
          });
          if (execMode === 'test') {
            notify('item/completed', {
              threadId,
              turnId,
              item: {
                id: 'cmd-1',
                type: 'commandExecution',
                command: 'node --test scripts/sample.test.mjs',
                exitCode: 0,
                stdout: 'tests 1\npass 1\n',
                durationMs: 7,
                status: 'completed',
              },
            });
          }
          notify('item/completed', {
            threadId,
            turnId,
            item: { id: 'msg-1', type: 'agentMessage', text: 'Codex helper answer for ' + kind + ' (' + execMode + ') src/sample.js:1' },
          });
          notify('turn/completed', {
            threadId,
            turnId,
            turn: { id: turnId, status: 'completed', usage: { input_tokens: 111, output_tokens: 22, cached_input_tokens: 3 } },
          });
        }, 5);
        return { turn: { id: turnId } };
      }
      if (method === 'turn/interrupt') return { ok: true };
      return {};
    },
  };
  return client;
}

async function startCodexBridge(ctx, server, options = {}) {
  const executorId = options.executorId || 'codex';
  const client = options.client || createCodexMockClient();
  const helper = new CodexHelperExecutor({ executorId, rpcClient: client });
  const mock = createMockAdapter({
    id: executorId,
    displayName: 'Codex E2E Executor',
    kind: 'codex',
    models: [MODEL],
  });
  const bridge = await startBridge(ctx, server, {
    adapter: mock.adapter,
    helperExecutor: helper,
    instanceId: options.instanceId,
  });
  return {
    client,
    helper,
    adapter: mock.adapter,
    adapterCalls: mock.calls,
    runtime: bridge.runtime,
    logs: bridge.logs,
    instanceId: bridge.instanceId,
  };
}

function startMcp(ctx, server, options = {}) {
  const architect = options.architect || ARCHITECT;
  const env = Object.assign({}, server.env, { TASKHUB_ARCHITECT_ID: architect });
  const child = spawn(BIN, ['mcp', '--role', 'architect', '--architect', architect], {
    env,
    stdio: ['pipe', 'pipe', 'pipe'],
  });
  const pending = new Map();
  let nextId = 1;
  let buffer = '';
  let stderr = '';
  let closed = false;
  child.stdout.setEncoding('utf8');
  child.stderr.setEncoding('utf8');
  child.stderr.on('data', (chunk) => { stderr += chunk; });
  child.stdout.on('data', (chunk) => {
    buffer += chunk;
    let index = buffer.indexOf('\n');
    while (index !== -1) {
      const line = buffer.slice(0, index).trim();
      buffer = buffer.slice(index + 1);
      if (line) {
        let message = null;
        try {
          message = JSON.parse(line);
        } catch (err) {
          message = null;
        }
        if (message && message.id !== undefined && pending.has(message.id)) {
          const entry = pending.get(message.id);
          pending.delete(message.id);
          clearTimeout(entry.timer);
          if (message.error) {
            entry.reject(new Error('MCP error ' + message.error.code + ': ' + message.error.message));
          } else {
            entry.resolve(message.result);
          }
        }
      }
      index = buffer.indexOf('\n');
    }
  });
  const closePromise = new Promise((resolve) => {
    child.on('close', (code, signal) => resolve({ code, signal }));
  });
  function request(method, params) {
    if (closed) return Promise.reject(new Error('MCP client is closed'));
    return new Promise((resolve, reject) => {
      const id = nextId;
      nextId += 1;
      const timer = setTimeout(() => {
        pending.delete(id);
        reject(new Error('MCP ' + method + ' timed out\nstderr:\n' + stderr));
      }, 30000);
      pending.set(id, { resolve, reject, timer });
      try {
        child.stdin.write(JSON.stringify({ jsonrpc: '2.0', id, method, params }) + '\n');
      } catch (err) {
        clearTimeout(timer);
        pending.delete(id);
        reject(err);
      }
    });
  }
  function notify(method, params) {
    if (closed) return;
    child.stdin.write(JSON.stringify({ jsonrpc: '2.0', method, params }) + '\n');
  }
  async function close() {
    if (closed) return;
    closed = true;
    for (const entry of pending.values()) {
      clearTimeout(entry.timer);
      entry.reject(new Error('MCP client closed'));
    }
    pending.clear();
    try {
      child.stdin.end();
    } catch (err) {
      // stdin may already be closed; the child is still reaped below.
    }
    let settled = await waitWithTimeout(closePromise, 1500);
    if (settled.timedOut) {
      child.kill('SIGTERM');
      settled = await waitWithTimeout(closePromise, 1500);
    }
    if (settled.timedOut) {
      child.kill('SIGKILL');
      settled = await waitWithTimeout(closePromise, 1000);
    }
    if (settled.timedOut) throw new Error('taskhub mcp did not exit');
  }
  ctx.defer(close);
  async function callTool(name, args) {
    const result = await request('tools/call', { name, arguments: args || {} });
    const text = result && result.content && result.content[0] ? result.content[0].text : '';
    if (result && result.isError) {
      throw new Error(text || ('MCP tool ' + name + ' failed'));
    }
    let value = text;
    try {
      value = text ? JSON.parse(text) : null;
    } catch (err) {
      value = text;
    }
    return { text, value, raw: result };
  }
  return { request, notify, close, callTool, stderr: () => stderr };
}

async function openLauncherTap(ctx, server, executorId) {
  const frames = [];
  const controller = new AbortController();
  let closed = false;
  let markReady = null;
  const ready = new Promise((resolve) => { markReady = resolve; });
  const done = (async () => {
    try {
      const response = await fetch(
        server.baseUrl + '/api/v1/events/launcher?executor_id=' + encodeURIComponent(executorId),
        {
          headers: {
            authorization: 'Bearer ' + server.executorToken,
            accept: 'text/event-stream',
          },
          signal: controller.signal,
        },
      );
      if (!response.ok || !response.body) {
        markReady();
        return;
      }
      markReady();
      const reader = response.body.getReader();
      const decoder = new TextDecoder();
      let buffer = '';
      while (!closed) {
        const chunk = await reader.read();
        if (chunk.done) break;
        buffer += decoder.decode(chunk.value, { stream: true });
        let boundary = buffer.indexOf('\n\n');
        while (boundary !== -1) {
          const rawFrame = buffer.slice(0, boundary);
          buffer = buffer.slice(boundary + 2);
          let eventName = 'message';
          const dataLines = [];
          for (const rawLine of rawFrame.split('\n')) {
            if (!rawLine || rawLine.startsWith(':')) continue;
            const colon = rawLine.indexOf(':');
            const field = colon === -1 ? rawLine : rawLine.slice(0, colon);
            let value = colon === -1 ? '' : rawLine.slice(colon + 1);
            if (value.startsWith(' ')) value = value.slice(1);
            if (field === 'event') eventName = value;
            else if (field === 'data') dataLines.push(value);
          }
          if (dataLines.length > 0) {
            let data = null;
            try {
              data = JSON.parse(dataLines.join('\n'));
            } catch (err) {
              data = null;
            }
            frames.push({ event: eventName, data });
          }
          boundary = buffer.indexOf('\n\n');
        }
      }
    } catch (err) {
      // Abort during teardown is expected; nothing to surface.
    } finally {
      if (markReady) markReady();
    }
  })();
  const close = async () => {
    closed = true;
    controller.abort();
    await waitWithTimeout(done, 1500);
  };
  ctx.defer(close);
  await ready;
  return { frames, close };
}

function buildGroup(repo, options) {
  const group = {
    group_id: options.groupId,
    repo_path: repo.dir,
    base_commit: repo.baseSha,
    dispatch_mode: 'gated',
    title: options.title,
    owner_architect: ARCHITECT,
    tasks: options.tasks,
  };
  if (options.defaults) Object.assign(group, options.defaults);
  return group;
}

function singleTask(groupId, title) {
  return [{
    task_id: groupId + '-T01',
    title: title || 'Only Task',
    task_dir: '.tasks/' + groupId + '/' + groupId + '-T01',
    depends_on: [],
  }];
}

async function createGroupViaCli(server, dir, group) {
  const file = path.join(dir, group.group_id + '.json');
  fs.writeFileSync(file, JSON.stringify(group, null, 2));
  const result = await runCli(server, ['create-group', '--file', file]);
  assert.equal(result.code, 0, result.stderr);
  assert.equal(result.json.ok, true);
  return result.json;
}

async function configureHelperRoute(server, options = {}) {
  const result = await runCli(server, [
    'helper',
    'configure',
    '--executor',
    options.executorId || 'dsh',
    '--model',
    options.model || 'flash',
    '--provider',
    options.provider || 'google',
    '--effort',
    options.effort || 'low',
  ]);
  assert.equal(result.code, 0, result.stderr);
  assert.equal(result.json.ok, true);
  return result.json.route;
}

async function listHelperRuns(server, params) {
  const query = new URLSearchParams(params).toString();
  const response = await httpJson(server, 'GET', '/api/v1/helper/runs?' + query);
  assert.equal(response.status, 200, response.text);
  assert.equal(response.body.ok, true);
  return response.body.runs;
}

function readJsonFile(filePath) {
  assert.ok(fs.existsSync(filePath), 'expected file to exist: ' + filePath);
  return JSON.parse(fs.readFileSync(filePath, 'utf8'));
}

test('cancelled task converges group to abandoned terminal state and leaves active/running filters', async (t) => {
  const ctx = createCleanup(t);
  const repo = createTempRepo(ctx);
  const server = await createServer(ctx);
  await registerExecutor(server, { executorId: 'dsh', displayName: 'DSH', kind: 'dsh', helper: false });
  const groupDir = ctx.tempDir('taskhub-e2e-groups-');

  const groupA = buildGroup(repo, {
    groupId: 'G261226-E901',
    title: 'Cancel Convergence Group',
    tasks: singleTask('G261226-E901', 'Cancelled via cancel'),
  });
  await createGroupViaCli(server, groupDir, groupA);
  const startedA = await runCli(server, [
    'start-group', groupA.group_id,
    '--executor', 'dsh',
    '--model', 'flash',
    '--provider', 'google',
    '--effort', 'low',
  ]);
  assert.equal(startedA.code, 0, startedA.stderr);
  assert.equal(startedA.json.ok, true);
  assert.ok(Array.isArray(startedA.json.launched) && startedA.json.launched.includes('G261226-E901-T01'), JSON.stringify(startedA.json));
  const cancelledA = await runCli(server, ['cancel', 'G261226-E901-T01', '--reason', 'all attempts failed']);
  assert.equal(cancelledA.code, 0, cancelledA.stderr);
  assert.equal(cancelledA.json.ok, true);
  assert.equal(cancelledA.json.status, 'cancelled');

  const groupB = buildGroup(repo, {
    groupId: 'G261226-E902',
    title: 'Escalation Cancel Convergence Group',
    tasks: singleTask('G261226-E902', 'Escalated then cancelled'),
  });
  await createGroupViaCli(server, groupDir, groupB);
  const startedB = await runCli(server, [
    'start-group', groupB.group_id,
    '--executor', 'dsh',
    '--model', 'flash',
    '--provider', 'google',
    '--effort', 'low',
  ]);
  assert.equal(startedB.code, 0, startedB.stderr);
  assert.equal(startedB.json.ok, true);
  const taskB = 'G261226-E902-T01';
  const claimB = await runCli(server, ['claim', taskB, '--executor', 'dsh', '--session', 'e2e-session-b']);
  assert.equal(claimB.code, 0, claimB.stderr);
  assert.equal(claimB.json.ok, true);
  assert.equal(claimB.json.status, 'planning');
  for (let attempt = 1; attempt <= 4; attempt += 1) {
    const plan = await runCli(server, [
      'submit-plan', taskB,
      '--files', 'README.md',
      '--commands', 'true',
      '--summary', 'plan attempt ' + attempt,
      '--rollback', 'git restore README.md',
    ]);
    assert.equal(plan.code, 0, plan.stderr);
    assert.equal(plan.json.ok, true);
    assert.equal(plan.json.status, 'pending_approval');
    const rejected = await runCli(server, ['reject-plan', taskB, '--reason', 'reject attempt ' + attempt]);
    assert.equal(rejected.code, 0, rejected.stderr);
    assert.equal(rejected.json.ok, true);
    const expected = attempt < 4 ? 'plan_rejected' : 'escalated';
    assert.equal(rejected.json.status, expected, 'reject ' + attempt + ' status');
    assert.equal(rejected.json.reject_count, attempt);
  }
  const escalatedTask = await httpJson(server, 'GET', '/api/v1/tasks/' + taskB);
  assert.equal(escalatedTask.status, 200, escalatedTask.text);
  assert.equal(escalatedTask.body.status, 'escalated');
  const resolved = await runCli(server, [
    'resolve-escalation', taskB,
    '--action', 'cancel',
    '--reason', 'architect cancelled escalated task',
  ]);
  assert.equal(resolved.code, 0, resolved.stderr);
  assert.equal(resolved.json.ok, true);
  assert.equal(resolved.json.status, 'cancelled');

  for (const group of [groupA, groupB]) {
    const groupResponse = await httpJson(server, 'GET', '/api/v1/groups/' + group.group_id);
    assert.equal(groupResponse.status, 200, groupResponse.text);
    assert.equal(groupResponse.body.group.status, 'abandoned', 'group ' + group.group_id);
    const history = await httpJson(server, 'GET', '/api/v1/events/history?group_id=' + encodeURIComponent(group.group_id));
    assert.equal(history.status, 200, history.text);
    assert.ok(
      history.body.events.some((event) => event.event_type === 'group_abandoned'),
      'group_abandoned event missing for ' + group.group_id,
    );
  }

  const active = await httpJson(server, 'GET', '/api/v1/groups?status=active');
  assert.equal(active.status, 200, active.text);
  const activeIds = active.body.groups.map((group) => group.group_id);
  assert.equal(activeIds.includes(groupA.group_id), false, 'abandoned group leaked into active');
  assert.equal(activeIds.includes(groupB.group_id), false, 'abandoned group leaked into active');
  const running = await httpJson(server, 'GET', '/api/v1/groups?status=running');
  assert.equal(running.status, 200, running.text);
  const runningIds = running.body.groups.map((group) => group.group_id);
  assert.equal(runningIds.includes(groupA.group_id), false, 'abandoned group leaked into running');
  assert.equal(runningIds.includes(groupB.group_id), false, 'abandoned group leaked into running');
  const abandoned = await httpJson(server, 'GET', '/api/v1/groups?status=abandoned');
  assert.equal(abandoned.status, 200, abandoned.text);
  const abandonedIds = abandoned.body.groups.map((group) => group.group_id);
  assert.ok(abandonedIds.includes(groupA.group_id), 'abandoned group missing from status=abandoned');
  assert.ok(abandonedIds.includes(groupB.group_id), 'abandoned group missing from status=abandoned');

  const indexResponse = await fetch(server.baseUrl + '/', { headers: { accept: 'text/html' } });
  assert.equal(indexResponse.status, 200);
  const indexHtml = await indexResponse.text();
  assert.match(indexHtml, /data-group-status="abandoned"/);
  assert.match(indexHtml, /id="gcount-abandoned"/);
  assert.match(indexHtml, /data-tab="helper"/);
  assert.match(indexHtml, /id="tab-helper"/);
  const appResponse = await fetch(server.baseUrl + '/app.js');
  assert.equal(appResponse.status, 200);
  const appJs = await appResponse.text();
  assert.match(appJs, /group_abandoned/);
  assert.match(appJs, /\/api\/v1\/helper\/runs/);
  assert.match(appJs, /\/api\/v1\/helper\/route/);
  assert.ok(appJs.includes('workspace_mutated'), 'app.js must render workspace_mutated');
});

test('helper route isolation and helper_not_configured gate', async (t) => {
  const ctx = createCleanup(t);
  const repo = createTempRepo(ctx);
  const server = await createServer(ctx);
  await registerExecutor(server, { executorId: 'dsh', displayName: 'DSH Helper', kind: 'dsh', helper: true, models: [MODEL] });
  await registerExecutor(server, { executorId: 'codex', displayName: 'Codex Formal', kind: 'codex', helper: false, models: [FORMAL_MODEL] });

  const missingCli = await runCli(
    server,
    ['helper', 'inspect', '--repo', repo.dir, '--prompt', 'gate check before route configured'],
    { allowFailure: true },
  );
  assert.notEqual(missingCli.code, 0, 'helper call without route must fail');
  const missingText = missingCli.stdout + '\n' + missingCli.stderr;
  assert.match(missingText, /helper_not_configured/);
  assert.match(missingText, /dsh/);

  const missingHttp = await httpJson(server, 'POST', '/api/v1/helper/runs', {
    body: { kind: 'inspect', prompt: 'gate check', repo_path: repo.dir },
  });
  assert.equal(missingHttp.status, 400, missingHttp.text);
  assert.equal(missingHttp.body.ok, false);
  assert.equal(missingHttp.body.error_code, 'helper_not_configured');
  const candidates = Array.isArray(missingHttp.body.candidates) ? missingHttp.body.candidates : [];
  const dshCandidate = candidates.find((candidate) => candidate.executor_id === 'dsh');
  assert.ok(dshCandidate, 'helper_not_configured must list online helper candidates');
  assert.ok(dshCandidate.models.some((model) => model.id === 'flash'));

  const badRoute = await httpJson(server, 'PUT', '/api/v1/helper/route', {
    body: { executor_id: 'codex', model_id: 'gpt-5-mini', provider: 'openai', reasoning_effort: 'low' },
  });
  assert.equal(badRoute.status, 409, badRoute.text);
  assert.equal(badRoute.body.error_code, 'helper_capability_unsupported');

  const configured = await configureHelperRoute(server);
  assert.equal(configured.architect_id, ARCHITECT);
  assert.equal(configured.executor_id, 'dsh');
  assert.equal(configured.model_id, 'flash');
  assert.equal(configured.reasoning_effort, 'low');
  const routeCli = await runCli(server, ['helper', 'route']);
  assert.equal(routeCli.code, 0, routeCli.stderr);
  assert.equal(routeCli.json.route.executor_id, 'dsh');
  assert.equal(routeCli.json.route.model_id, 'flash');

  const otherPut = await httpJson(server, 'PUT', '/api/v1/helper/route', {
    architect: OTHER_ARCHITECT,
    body: { executor_id: 'dsh', model_id: 'flash', provider: 'google', reasoning_effort: 'high' },
  });
  assert.equal(otherPut.status, 200, otherPut.text);
  assert.equal(otherPut.body.route.architect_id, OTHER_ARCHITECT);
  assert.equal(otherPut.body.route.reasoning_effort, 'high');
  const otherGet = await httpJson(server, 'GET', '/api/v1/helper/route', { architect: OTHER_ARCHITECT });
  assert.equal(otherGet.status, 200, otherGet.text);
  assert.equal(otherGet.body.route.reasoning_effort, 'high');
  const mainGet = await httpJson(server, 'GET', '/api/v1/helper/route', { architect: ARCHITECT });
  assert.equal(mainGet.status, 200, mainGet.text);
  assert.equal(mainGet.body.route.reasoning_effort, 'low');

  const unconfiguredArch = await runCli(
    server,
    ['helper', 'inspect', '--repo', repo.dir, '--prompt', 'unconfigured architect', '--architect', 'unconfigured-architect'],
    { allowFailure: true },
  );
  assert.notEqual(unconfiguredArch.code, 0, 'route must be per-architect');
  assert.match(unconfiguredArch.stdout + unconfiguredArch.stderr, /helper_not_configured/);

  const groupDir = ctx.tempDir('taskhub-e2e-groups-');
  const groupId = 'G261226-E920';
  const taskId = groupId + '-T01';
  const formalGroup = buildGroup(repo, {
    groupId,
    title: 'Formal Routing Isolation Group',
    tasks: singleTask(groupId, 'Formal task must use codex'),
    defaults: {
      default_executor: 'codex',
      default_model: 'gpt-5-mini',
      default_model_provider: 'openai',
      default_reasoning_effort: 'low',
    },
  });
  await createGroupViaCli(server, groupDir, formalGroup);
  const started = await runCli(server, ['start-group', groupId]);
  assert.equal(started.code, 0, started.stderr);
  assert.equal(started.json.ok, true);
  assert.ok(Array.isArray(started.json.launched) && started.json.launched.includes(taskId), JSON.stringify(started.json));
  const taskResponse = await httpJson(server, 'GET', '/api/v1/tasks/' + taskId);
  assert.equal(taskResponse.status, 200, taskResponse.text);
  assert.equal(taskResponse.body.target_executor, 'codex');
  assert.equal(taskResponse.body.target_model, 'gpt-5-mini');
  assert.equal(taskResponse.body.target_model_provider, 'openai');
  assert.equal(taskResponse.body.target_reasoning_effort, 'low');
  assert.equal(taskResponse.body.status, 'ready');
  const routeAfter = await runCli(server, ['helper', 'route']);
  assert.equal(routeAfter.json.route.executor_id, 'dsh');
  const allRoutes = await httpJson(server, 'GET', '/api/v1/helper/route?all=true', { architect: '' });
  assert.equal(allRoutes.status, 200, allRoutes.text);
  assert.equal(allRoutes.body.routes.length, 2);
  assert.ok(allRoutes.body.routes.every((route) => route.executor_id === 'dsh'), 'formal routing must not leak into helper routes');
});

test('DSHHelperExecutor end-to-end via real taskhub serve + SDK + CLI for inspect/review/test/triage', async (t) => {
  const ctx = createCleanup(t);
  const repo = createTempRepo(ctx);
  const server = await createServer(ctx);
  const dsh = await startDshBridge(ctx, server, { workspacePath: repo.dir });
  await configureHelperRoute(server);

  const cases = [
    {
      kind: 'inspect',
      expectedMode: 'readonly',
      args: ['helper', 'inspect', '--repo', repo.dir, '--prompt', 'Inspect the sample repository', '--include-git-history', '--focus-paths', 'src/sample.js'],
    },
    {
      kind: 'review',
      expectedMode: 'readonly',
      args: ['helper', 'review', '--repo', repo.dir, '--prompt', 'Review the sample change', '--base-ref', 'main', '--spec-paths', 'README.md'],
    },
    {
      kind: 'test',
      expectedMode: 'test',
      args: ['helper', 'test', '--repo', repo.dir, '--prompt', 'Run the sample tests', '--spec-paths', 'README.md', '--test-commands', 'node --test scripts/sample.test.mjs'],
    },
    {
      kind: 'triage',
      expectedMode: 'test',
      args: ['helper', 'triage', '--repo', repo.dir, '--prompt', 'Triage the sample error log', '--log-paths', 'logs/error.log'],
    },
  ];
  const runIds = [];
  for (const item of cases) {
    const promptsBefore = dsh.host.state.prompts.length;
    const result = await runCli(server, item.args);
    assert.equal(result.code, 0, result.stderr);
    const output = result.json;
    assert.equal(output.ok, true, JSON.stringify(output));
    assert.equal(output.status, 'ok');
    assert.equal(output.kind, item.kind);
    assert.equal(output.exec_mode, item.expectedMode);
    assert.ok(output.answer.includes('DSH helper answer for ' + item.kind + ' (' + item.expectedMode + ')'), output.answer);
    assert.ok(output.accessed_files_count >= 1, 'expected accessed files for ' + item.kind);
    if (item.expectedMode === 'test') {
      assert.equal(output.commands_summary.length, 1);
      assert.equal(output.commands_summary[0].command, 'node --test scripts/sample.test.mjs');
      assert.equal(output.commands_summary[0].exit_code, 0);
    } else {
      assert.equal(output.commands_summary.length, 0);
    }
    assert.match(output.artifact_rel_dir, /^\.tasks\/_helper\/runs\//);
    assert.ok(fs.existsSync(path.join(repo.dir, output.artifact_rel_dir, 'result.md')));
    assert.equal(dsh.host.state.prompts.length, promptsBefore + 1);
    assert.equal(dsh.host.state.selections.length, promptsBefore + 1);
    assert.deepEqual(dsh.host.state.selections[dsh.host.state.selections.length - 1].selection, {
      model: 'flash',
      provider: 'google',
      reasoningEffort: 'low',
    });
    assert.equal(dsh.host.state.workspaceCreates.length, 0, 'anchored repo workspace must be reused');
    assert.equal(dsh.host.state.globalSelectCalls, 0, 'global default model must never be mutated');
    runIds.push(output.run_id);
  }
  assert.equal(runIds.length, 4);
  assert.equal(dsh.host.state.cancels.length, 0);
  assert.equal(dsh.helper.helperSessions.size, 0);
  assert.equal(dsh.host.state.presetSets.length, 4);
  assert.ok(dsh.host.state.presetSets.every((entry) => entry.preset === 'workspace-write'));

  const listResult = await runCli(server, ['helper', 'list', '--repo', repo.dir, '--kind', 'inspect', '--limit', '10']);
  assert.equal(listResult.code, 0, listResult.stderr);
  assert.equal(listResult.json.ok, true);
  assert.ok(listResult.json.runs.some((run) => run.run_id === runIds[0]));
  assert.ok(listResult.json.runs.every((run) => run.repo_path === repo.dir && run.kind === 'inspect'));
  const showResult = await runCli(server, ['helper', 'show', runIds[2]]);
  assert.equal(showResult.code, 0, showResult.stderr);
  assert.equal(showResult.json.ok, true);
  assert.equal(showResult.json.run.run_id, runIds[2]);
  assert.equal(showResult.json.run.kind, 'test');
  assert.equal(showResult.json.run.status, 'ok');
  assert.equal(gitStatus(repo.dir), '', 'helper runs must keep the repo working tree clean');
});

test('CodexHelperExecutor end-to-end via real taskhub serve + SDK + MCP architect tools', async (t) => {
  const ctx = createCleanup(t);
  const repo = createTempRepo(ctx);
  const server = await createServer(ctx);
  const codex = await startCodexBridge(ctx, server);
  const mcp = startMcp(ctx, server);

  const initialized = await mcp.request('initialize', {
    protocolVersion: '2024-11-05',
    capabilities: {},
    clientInfo: { name: 'taskhub-helper-e2e', version: '1.0.0' },
  });
  assert.equal(initialized.role, 'architect');
  mcp.notify('notifications/initialized', {});
  const listed = await mcp.request('tools/list', {});
  const toolNames = listed.tools.map((tool) => tool.name);
  for (const expected of ['helper_inspect', 'helper_review', 'helper_test', 'helper_triage', 'helper_configure']) {
    assert.ok(toolNames.includes(expected), 'MCP tools/list missing ' + expected + ': ' + toolNames.join(','));
  }

  const configured = await mcp.callTool('helper_configure', {
    executor: 'codex',
    model: 'flash',
    model_provider: 'google',
    reasoning_effort: 'low',
  });
  assert.equal(configured.value.ok, true);
  assert.equal(configured.value.route.architect_id, ARCHITECT);
  assert.equal(configured.value.route.executor_id, 'codex');
  assert.equal(configured.value.route.model_id, 'flash');
  assert.equal(configured.value.route.reasoning_effort, 'low');
  const routeView = await mcp.callTool('helper_configure', {});
  assert.equal(routeView.value.ok, true);
  assert.equal(routeView.value.route.executor_id, 'codex');

  const cases = [
    {
      tool: 'helper_inspect',
      kind: 'inspect',
      expectedMode: 'readonly',
      args: {
        prompt: 'MCP inspect the sample repository',
        repo_path: repo.dir,
        focus_paths: ['src/sample.js'],
        include_git_history: true,
      },
    },
    {
      tool: 'helper_review',
      kind: 'review',
      expectedMode: 'readonly',
      args: {
        prompt: 'MCP review the sample change',
        repo_path: repo.dir,
        base_ref: 'main',
        spec_paths: ['README.md'],
        focus_paths: ['src/sample.js'],
      },
    },
    {
      tool: 'helper_test',
      kind: 'test',
      expectedMode: 'test',
      args: {
        prompt: 'MCP run the sample tests',
        repo_path: repo.dir,
        spec_paths: ['README.md'],
        test_commands: ['node --test scripts/sample.test.mjs'],
      },
    },
    {
      tool: 'helper_triage',
      kind: 'triage',
      expectedMode: 'readonly',
      args: {
        prompt: 'MCP triage the sample error log without repro',
        repo_path: repo.dir,
        log_paths: ['logs/error.log'],
        allow_repro: false,
      },
    },
  ];
  const runIds = [];
  for (const item of cases) {
    const call = await mcp.callTool(item.tool, item.args);
    const output = call.value;
    assert.equal(output.ok, true, item.tool + ': ' + JSON.stringify(output));
    assert.equal(output.status, 'ok');
    assert.equal(output.kind, item.kind);
    assert.equal(output.exec_mode, item.expectedMode);
    assert.ok(output.answer.includes('Codex helper answer for ' + item.kind + ' (' + item.expectedMode + ')'), output.answer);
    assert.ok(output.accessed_files_count >= 1, item.tool + ' expected accessed files');
    if (item.expectedMode === 'test') {
      assert.equal(output.commands_summary.length, 1);
      assert.equal(output.commands_summary[0].command, 'node --test scripts/sample.test.mjs');
      assert.equal(output.commands_summary[0].exit_code, 0);
    } else {
      assert.equal(output.commands_summary.length, 0);
    }
    assert.match(output.artifact_rel_dir, /^\.tasks\/_helper\/runs\//);
    assert.ok(fs.existsSync(path.join(repo.dir, output.artifact_rel_dir, 'result.md')));
    runIds.push(output.run_id);
    assert.equal(codex.helper.helperThreads.size, 0);
  }
  assert.equal(runIds.length, 4);
  const threadStarts = codex.client.calls.filter((call) => call.method === 'thread/start');
  const turnStarts = codex.client.calls.filter((call) => call.method === 'turn/start');
  assert.equal(threadStarts.length, 4);
  assert.equal(turnStarts.length, 4);
  for (const call of threadStarts) {
    assert.equal(call.params.sandbox, 'read-only');
    assert.equal(call.params.approvalPolicy, 'never');
    assert.equal(call.params.cwd, repo.dir);
    assert.equal(call.params.model, 'flash');
    assert.equal(call.params.modelProvider, 'google');
  }
  for (const call of turnStarts) {
    assert.equal(call.params.effort, 'low');
    assert.ok(call.params.input[0].text.includes('TaskHub Helper'));
  }
  assert.equal(codex.adapterCalls.createSession.length, 0, 'helper threads must stay isolated from formal sessions');

  const listResult = await runCli(server, ['helper', 'list', '--repo', repo.dir, '--limit', '20']);
  assert.equal(listResult.code, 0, listResult.stderr);
  assert.equal(listResult.json.ok, true);
  const kinds = new Set(listResult.json.runs.map((run) => run.kind));
  for (const kind of ['inspect', 'review', 'test', 'triage']) {
    assert.ok(kinds.has(kind), 'helper list missing kind ' + kind);
  }
  assert.equal(gitStatus(repo.dir), '', 'helper runs must keep the repo working tree clean');
});

test('Broker full artifact persistence, path traversal protection, git cleanliness, and workspace_mutated detection', async (t) => {
  const ctx = createCleanup(t);
  const repo = createTempRepo(ctx);
  const server = await createServer(ctx);
  const dsh = await startDshBridge(ctx, server, { workspacePath: repo.dir });
  await configureHelperRoute(server);
  assert.equal(gitStatus(repo.dir), '');

  const result = await runCli(server, [
    'helper', 'test',
    '--repo', repo.dir,
    '--prompt', 'Run test and persist every artifact',
    '--spec-paths', 'README.md',
    '--test-commands', 'node --test scripts/sample.test.mjs',
  ]);
  assert.equal(result.code, 0, result.stderr);
  const output = result.json;
  assert.equal(output.ok, true);
  assert.equal(output.status, 'ok');
  assert.equal(output.kind, 'test');
  assert.equal(output.exec_mode, 'test');
  assert.equal(output.accessed_files_count, 1);
  assert.equal(output.commands_summary.length, 1);
  assert.equal(output.commands_summary[0].exit_code, 0);
  assert.equal(output.usage.input_tokens, 120);
  assert.equal(output.usage.output_tokens, 30);

  const runId = output.run_id;
  const relDir = output.artifact_rel_dir;
  assert.equal(relDir, '.tasks/_helper/runs/' + runId);
  const runDir = path.join(repo.dir, relDir);
  for (const name of ['request.json', 'run.json', 'result.md', 'accessed_files.json', 'commands.json', 'transcript.jsonl']) {
    assert.ok(fs.existsSync(path.join(runDir, name)), 'missing artifact ' + name);
  }
  const rawDir = path.join(runDir, 'raw');
  assert.ok(fs.existsSync(rawDir), 'missing raw directory');
  const rawFiles = fs.readdirSync(rawDir);
  assert.ok(rawFiles.includes('raw-1.txt'), 'missing raw-1.txt: ' + rawFiles.join(','));
  assert.ok(rawFiles.includes('raw-2.txt'), 'missing raw-2.txt: ' + rawFiles.join(','));
  const rawContents = rawFiles.map((name) => fs.readFileSync(path.join(rawDir, name), 'utf8')).join('\n');
  assert.ok(rawContents.includes('export const answer = 42;'), 'raw file output missing read content');
  assert.ok(rawContents.includes('tests 1'), 'raw command output missing test output');
  assert.ok(fs.existsSync(path.join(runDir, 'scratch')), 'missing scratch directory');

  const requestDoc = readJsonFile(path.join(runDir, 'request.json'));
  assert.equal(requestDoc.request.kind, 'test');
  assert.equal(requestDoc.request.prompt, 'Run test and persist every artifact');
  assert.equal(requestDoc.request.repo_path, repo.dir);
  assert.equal(requestDoc.request.test_commands[0], 'node --test scripts/sample.test.mjs');
  assert.equal(requestDoc.route.architect_id, ARCHITECT);
  assert.equal(requestDoc.route.executor_id, 'dsh');
  assert.equal(requestDoc.route.model_id, 'flash');
  assert.equal(requestDoc.route.reasoning_effort, 'low');

  const runDoc = readJsonFile(path.join(runDir, 'run.json'));
  assert.equal(runDoc.run_id, runId);
  assert.equal(runDoc.status, 'ok');
  assert.equal(runDoc.kind, 'test');
  assert.equal(runDoc.exec_mode, 'test');
  assert.equal(runDoc.workspace_mutated, false);
  assert.equal(runDoc.accessed_files_count, 1);
  assert.equal(runDoc.commands_count, 1);
  assert.equal(runDoc.artifact_rel_dir, relDir);
  assert.equal(runDoc.input_tokens, 120);
  assert.equal(runDoc.output_tokens, 30);

  const runResponse = await httpJson(server, 'GET', '/api/v1/helper/runs/' + encodeURIComponent(runId));
  assert.equal(runResponse.status, 200, runResponse.text);
  assert.equal(runResponse.body.run.claimed_by, dsh.instanceId);
  assert.equal(runResponse.body.run.status, 'ok');
  assert.equal(runResponse.body.run.workspace_mutated, false);
  assert.equal(runResponse.body.run.artifact_rel_dir, relDir);

  const accessedDoc = readJsonFile(path.join(runDir, 'accessed_files.json'));
  assert.equal(Array.isArray(accessedDoc), true);
  assert.equal(accessedDoc.length, 1);
  assert.equal(accessedDoc[0].path, 'src/sample.js');
  assert.equal(accessedDoc[0].root, 'repo');
  assert.equal(accessedDoc[0].operation, 'read');
  assert.equal(accessedDoc[0].line_start, 1);
  assert.equal(accessedDoc[0].line_end, 2);
  assert.equal(accessedDoc[0].raw_id, 'raw-1');

  const commandsDoc = readJsonFile(path.join(runDir, 'commands.json'));
  assert.equal(commandsDoc.length, 1);
  assert.equal(commandsDoc[0].command, 'node --test scripts/sample.test.mjs');
  assert.equal(commandsDoc[0].exit_code, 0);
  assert.equal(commandsDoc[0].duration_ms, 7);
  assert.equal(commandsDoc[0].cwd, repo.dir);
  assert.equal(commandsDoc[0].raw_id, 'raw-2');
  assert.ok(commandsDoc[0].stdout.includes('pass 1'));

  const resultMd = fs.readFileSync(path.join(runDir, 'result.md'), 'utf8');
  assert.ok(resultMd.includes('DSH helper answer for test (test) src/sample.js:1'));
  const transcriptLines = fs.readFileSync(path.join(runDir, 'transcript.jsonl'), 'utf8').trim().split('\n').filter(Boolean);
  assert.ok(transcriptLines.length >= 6, 'transcript.jsonl must contain the full trace');
  const transcript = transcriptLines.map((line) => JSON.parse(line));
  const transcriptTypes = new Set(transcript.map((event) => event.type));
  for (const expectedType of ['tool_call', 'tool_result', 'assistant', 'turn_end']) {
    assert.ok(transcriptTypes.has(expectedType), 'transcript missing event type ' + expectedType);
  }

  const artifactResult = await httpJson(server, 'GET', '/api/v1/helper/runs/' + encodeURIComponent(runId) + '/artifact?path=result.md');
  assert.equal(artifactResult.status, 200, artifactResult.text);
  assert.ok(artifactResult.text.includes('DSH helper answer for test (test) src/sample.js:1'));
  const artifactCommands = await httpJson(server, 'GET', '/api/v1/helper/runs/' + encodeURIComponent(runId) + '/artifact?path=commands.json');
  assert.equal(artifactCommands.status, 200, artifactCommands.text);
  assert.equal(artifactCommands.body[0].command, 'node --test scripts/sample.test.mjs');
  const artifactRaw = await httpJson(server, 'GET', '/api/v1/helper/runs/' + encodeURIComponent(runId) + '/artifact?path=raw/raw-1.txt');
  assert.equal(artifactRaw.status, 200, artifactRaw.text);
  assert.ok(artifactRaw.text.includes('export const answer = 42;'));

  const missingPath = await httpJson(server, 'GET', '/api/v1/helper/runs/' + encodeURIComponent(runId) + '/artifact');
  assert.equal(missingPath.status, 400, missingPath.text);
  assert.equal(missingPath.body.error.code, 'bad_request');

  const secretDir = ctx.tempDir('taskhub-e2e-secret-');
  const secretFile = path.join(secretDir, 'outside.txt');
  fs.writeFileSync(secretFile, 'TOP_SECRET_E2E_CONTENT\n');
  const traversalPaths = [
    '../request.json',
    'raw/../../run.json',
    path.relative(runDir, secretFile),
    secretFile,
    '..\\request.json',
  ];
  for (const badPath of traversalPaths) {
    const query = new URLSearchParams({ path: badPath }).toString();
    const response = await httpJson(server, 'GET', '/api/v1/helper/runs/' + encodeURIComponent(runId) + '/artifact?' + query);
    assert.equal(response.status, 400, 'expected 400 for traversal path ' + JSON.stringify(badPath) + ': ' + response.text);
    assert.equal(response.body.error.code, 'helper_invalid_path', 'unexpected error code for ' + JSON.stringify(badPath));
    assert.equal(response.text.includes('TOP_SECRET_E2E_CONTENT'), false);
  }
  if (process.platform !== 'win32') {
    const linkPath = path.join(rawDir, 'evil-link.txt');
    fs.symlinkSync(secretFile, linkPath);
    const symlinkResponse = await httpJson(
      server,
      'GET',
      '/api/v1/helper/runs/' + encodeURIComponent(runId) + '/artifact?' + new URLSearchParams({ path: 'raw/evil-link.txt' }).toString(),
    );
    assert.equal(symlinkResponse.status, 400, symlinkResponse.text);
    assert.equal(symlinkResponse.body.error.code, 'helper_invalid_path');
    assert.equal(symlinkResponse.text.includes('TOP_SECRET_E2E_CONTENT'), false);
  }

  assert.equal(gitStatus(repo.dir), '', 'artifact persistence under .tasks/ must keep git status clean');

  dsh.host.state.beforeEmit = () => {
    fs.writeFileSync(path.join(repo.dir, 'polluted.txt'), 'polluted by helper\n');
  };
  const polluted = await runCli(server, [
    'helper', 'test',
    '--repo', repo.dir,
    '--prompt', 'Run test that pollutes the workspace',
    '--test-commands', 'node --test scripts/sample.test.mjs',
  ]);
  assert.equal(polluted.code, 0, polluted.stderr);
  assert.equal(polluted.json.ok, true);
  assert.equal(polluted.json.status, 'ok');
  assert.equal(polluted.json.snapshot.workspace_mutated, true);
  assert.ok(polluted.json.snapshot.files.includes('polluted.txt'), JSON.stringify(polluted.json.snapshot));
  const pollutedRun = await httpJson(server, 'GET', '/api/v1/helper/runs/' + encodeURIComponent(polluted.json.run_id));
  assert.equal(pollutedRun.status, 200, pollutedRun.text);
  assert.equal(pollutedRun.body.run.workspace_mutated, true);
  const pollutedRunDoc = readJsonFile(path.join(repo.dir, polluted.json.artifact_rel_dir, 'run.json'));
  assert.equal(pollutedRunDoc.workspace_mutated, true);
  assert.ok(fs.existsSync(path.join(repo.dir, polluted.json.artifact_rel_dir, 'result.md')));
  assert.match(gitStatus(repo.dir), /polluted\.txt/);
  fs.rmSync(path.join(repo.dir, 'polluted.txt'));
  assert.equal(gitStatus(repo.dir), '');
});

test('helper_cancel preemption on timeout/cancel and multi-instance claim deduplication', async (t) => {
  const ctx = createCleanup(t);
  const repo = createTempRepo(ctx);
  const server = await createServer(ctx);
  const hostA = createDshHost({ workspacePath: repo.dir });
  const hostB = createDshHost({ workspacePath: repo.dir });
  const bridgeA = await startDshBridge(ctx, server, { host: hostA, instanceId: 'inst-a' });
  const bridgeB = await startDshBridge(ctx, server, { host: hostB, instanceId: 'inst-b' });
  const bridges = [bridgeA, bridgeB];
  const tap = await openLauncherTap(ctx, server, 'dsh');
  await configureHelperRoute(server);

  const totalPrompts = () => bridges.reduce((sum, bridge) => sum + bridge.host.state.prompts.length, 0);
  const totalCancels = () => bridges.reduce((sum, bridge) => sum + bridge.host.state.cancels.length, 0);
  const totalGateReleases = () => bridges.reduce((sum, bridge) => sum + bridge.host.state.gateReleases.length, 0);

  // Sub-case 1: two real bridge instances on the same executor id; exactly one claims and executes.
  const dedup = await runCli(server, [
    'helper', 'inspect',
    '--repo', repo.dir,
    '--prompt', 'dedup check across two bridge instances',
  ]);
  assert.equal(dedup.code, 0, dedup.stderr);
  assert.equal(dedup.json.ok, true);
  assert.equal(dedup.json.status, 'ok');
  assert.ok(dedup.json.answer.includes('DSH helper answer for inspect (readonly)'));
  const promptCounts = [hostA.state.prompts.length, hostB.state.prompts.length];
  assert.equal(promptCounts[0] + promptCounts[1], 1, 'exactly one instance may execute: ' + JSON.stringify(promptCounts));
  const winner = hostA.state.prompts.length === 1 ? bridgeA : bridgeB;
  const loser = winner === bridgeA ? bridgeB : bridgeA;
  assert.equal(loser.host.state.prompts.length, 0);
  const dedupRun = await httpJson(server, 'GET', '/api/v1/helper/runs/' + encodeURIComponent(dedup.json.run_id));
  assert.equal(dedupRun.status, 200, dedupRun.text);
  assert.equal(dedupRun.body.run.claimed_by, winner.instanceId);

  // Sub-case 2: while a helper run is gated in-flight, formal task APIs keep working and a duplicate claim gets 409.
  hostA.state.mode = 'gate';
  hostB.state.mode = 'gate';
  const promptsBeforeGate = totalPrompts();
  let gateResponse = null;
  const gateFetch = (async () => {
    const response = await fetch(server.baseUrl + '/api/v1/helper/runs', {
      method: 'POST',
      headers: helperHeaders(server, ARCHITECT),
      body: JSON.stringify({
        kind: 'inspect',
        prompt: 'gate check while helper holds',
        repo_path: repo.dir,
        timeout_sec: 30,
      }),
    });
    return { status: response.status, body: await response.json() };
  })();
  await waitFor(
    () => totalPrompts() === promptsBeforeGate + 1 && totalGateReleases() === 1,
    { timeout: 5000, label: 'gated helper execution to start' },
  );
  const runningRun = await waitFor(async () => {
    const runs = await listHelperRuns(server, { repo: repo.dir, status: 'running', limit: 20 });
    return runs.find((run) => run.prompt_excerpt.includes('gate check while helper holds'));
  }, { timeout: 5000, label: 'running helper run record' });
  const duplicateClaim = await httpJson(
    server,
    'POST',
    '/api/v1/helper/runs/' + encodeURIComponent(runningRun.run_id) + '/claim',
    {
      token: server.executorToken,
      architect: '',
      body: { instance_id: 'rogue-instance', executor_id: 'dsh' },
    },
  );
  assert.equal(duplicateClaim.status, 409, 'duplicate claim must be rejected: ' + duplicateClaim.text);
  assert.equal(duplicateClaim.body.error.code, 'already_claimed');

  const groupId = 'G261226-E960';
  const taskId = groupId + '-T01';
  const formalGroup = buildGroup(repo, {
    groupId,
    title: 'Formal task during gated helper run',
    tasks: singleTask(groupId, 'Formal task must not block behind helper'),
    defaults: {
      default_executor: 'dsh',
      default_model: 'flash',
      default_model_provider: 'google',
      default_reasoning_effort: 'low',
    },
  });
  const createdGroup = await httpJson(server, 'POST', '/api/v1/groups', { body: formalGroup });
  assert.ok(createdGroup.status === 200 || createdGroup.status === 201, createdGroup.text);
  assert.equal(createdGroup.body.ok, true);
  const startedGroup = await httpJson(server, 'POST', '/api/v1/groups/' + groupId + '/start', { body: {} });
  assert.equal(startedGroup.status, 200, startedGroup.text);
  assert.equal(startedGroup.body.ok, true);
  assert.ok(Array.isArray(startedGroup.body.launched) && startedGroup.body.launched.includes(taskId), JSON.stringify(startedGroup.body));
  const formalGroupState = await httpJson(server, 'GET', '/api/v1/groups/' + groupId);
  assert.equal(formalGroupState.status, 200, formalGroupState.text);
  assert.equal(formalGroupState.body.group.status, 'running');
  const formalTaskState = await httpJson(server, 'GET', '/api/v1/tasks/' + taskId);
  assert.equal(formalTaskState.status, 200, formalTaskState.text);
  assert.equal(formalTaskState.body.status, 'ready');
  const stillRunning = await listHelperRuns(server, { repo: repo.dir, status: 'running', limit: 20 });
  assert.ok(stillRunning.some((run) => run.run_id === runningRun.run_id), 'helper run must still be gated while formal API worked');

  for (const bridge of bridges) {
    const releases = bridge.host.state.gateReleases.splice(0);
    for (const release of releases) release();
  }
  gateResponse = await gateFetch;
  assert.equal(gateResponse.status, 200, JSON.stringify(gateResponse.body));
  assert.equal(gateResponse.body.ok, true);
  assert.equal(gateResponse.body.status, 'ok');
  assert.ok(gateResponse.body.answer.includes('DSH helper answer for inspect'));

  // Sub-case 3: broker timeout dispatches helper_cancel and preempts the hanging host session.
  hostA.state.mode = 'hang';
  hostB.state.mode = 'hang';
  const promptsBeforeTimeout = totalPrompts();
  const cancelsBeforeTimeout = totalCancels();
  const timeoutCli = await runCli(
    server,
    ['helper', 'inspect', '--repo', repo.dir, '--prompt', 'HANG until broker timeout cancels', '--timeout', '1'],
    { allowFailure: true, timeout: 30000 },
  );
  assert.notEqual(timeoutCli.code, 0, 'timed out helper CLI must fail: ' + timeoutCli.stdout);
  assert.match(timeoutCli.stdout + '\n' + timeoutCli.stderr, /helper_timeout/);
  const timeoutRun = await waitFor(async () => {
    const runs = await listHelperRuns(server, { repo: repo.dir, status: 'timeout', limit: 20 });
    return runs.find((run) => run.prompt_excerpt.includes('HANG until broker timeout cancels'));
  }, { timeout: 5000, label: 'timeout helper run record' });
  assert.equal(timeoutRun.error_code, 'helper_timeout');
  assert.equal(timeoutRun.workspace_mutated, false);
  assert.ok(timeoutRun.artifact_rel_dir, 'timeout run must persist artifacts');
  const timeoutResultMd = path.join(repo.dir, timeoutRun.artifact_rel_dir, 'result.md');
  assert.ok(fs.existsSync(timeoutResultMd), 'timeout result.md missing');
  assert.match(fs.readFileSync(timeoutResultMd, 'utf8'), /helper_timeout/);
  await waitFor(
    () => tap.frames.some((frame) => frame.event === 'helper_cancel' && frame.data && frame.data.run_id === timeoutRun.run_id),
    { timeout: 3000, label: 'helper_cancel SSE frame for timeout run' },
  );
  await waitFor(() => totalPrompts() === promptsBeforeTimeout + 1, { timeout: 3000, label: 'timeout helper prompt count' });
  await waitFor(() => totalCancels() >= cancelsBeforeTimeout + 1, { timeout: 3000, label: 'host session cancel after helper_cancel' });
  await waitFor(
    () => bridges.every((bridge) => bridge.helper.helperSessions.size === 0),
    { timeout: 3000, label: 'DSH helper sessions cleaned after timeout' },
  );

  // Sub-case 4: caller cancels the in-flight HTTP request; broker sends helper_cancel and records cancelled.
  const promptsBeforeCancel = totalPrompts();
  const cancelsBeforeCancel = totalCancels();
  const cancelController = new AbortController();
  let cancelFetchError = null;
  const cancelFetch = fetch(server.baseUrl + '/api/v1/helper/runs', {
    method: 'POST',
    headers: helperHeaders(server, ARCHITECT),
    body: JSON.stringify({
      kind: 'inspect',
      prompt: 'CANCEL me while running',
      repo_path: repo.dir,
      timeout_sec: 30,
    }),
    signal: cancelController.signal,
  }).catch((err) => {
    cancelFetchError = err;
    return null;
  });
  await waitFor(
    () => totalPrompts() === promptsBeforeCancel + 1,
    { timeout: 5000, label: 'hanging helper execution to start for caller cancel' },
  );
  await waitFor(async () => {
    const runs = await listHelperRuns(server, { repo: repo.dir, status: 'running', limit: 20 });
    return runs.some((run) => run.prompt_excerpt.includes('CANCEL me while running'));
  }, { timeout: 5000, label: 'running helper record before caller cancel' });
  cancelController.abort(new Error('caller cancelled'));
  await cancelFetch;
  assert.ok(cancelFetchError, 'aborted helper request fetch must reject');
  const cancelledRun = await waitFor(async () => {
    const runs = await listHelperRuns(server, { repo: repo.dir, status: 'cancelled', limit: 20 });
    return runs.find((run) => run.prompt_excerpt.includes('CANCEL me while running'));
  }, { timeout: 5000, label: 'cancelled helper run record' });
  assert.equal(cancelledRun.error_code, 'helper_cancelled');
  assert.ok(cancelledRun.artifact_rel_dir, 'cancelled run must persist artifacts');
  assert.ok(fs.existsSync(path.join(repo.dir, cancelledRun.artifact_rel_dir, 'result.md')));
  await waitFor(
    () => tap.frames.some((frame) => frame.event === 'helper_cancel' && frame.data && frame.data.run_id === cancelledRun.run_id),
    { timeout: 3000, label: 'helper_cancel SSE frame for caller-cancelled run' },
  );
  await waitFor(() => totalCancels() >= cancelsBeforeCancel + 1, { timeout: 3000, label: 'host session cancel after caller cancellation' });
  await waitFor(
    () => bridges.every((bridge) => bridge.helper.helperSessions.size === 0),
    { timeout: 3000, label: 'DSH helper sessions cleaned after caller cancellation' },
  );
  assert.equal(gitStatus(repo.dir), '', 'helper cancellation tests must not mutate the repo');
});
