/**
 * Cross-process E2E regression suite for multi-profile DeepSeek Harness bridges.
 *
 * Boots the real compiled taskhub binary, mounts two real DSH bridge instances with
 * isolated temporary profile roots and mock llm services, and verifies profile-aware
 * registration, targeted launch routing, independent offline transitions and
 * reconnect hydration isolation. Uses Node built-ins only.
 */
import test, { after, before } from 'node:test';
import assert from 'node:assert/strict';
import { spawn, spawnSync } from 'node:child_process';
import fs from 'node:fs';
import net from 'node:net';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

import { apply } from '../plugins/dsh-taskhub-bridge/src/index.js';

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const ROOT = path.resolve(__dirname, '..');
const CORE = path.join(ROOT, 'core');
const ARCHITECT = 'e2e-multi-profile-architect';
const GROUP_ID = 'G261228-E970';
const TASK_WEB_ID = GROUP_ID + '-T01';
const TASK_DESKTOP_ID = GROUP_ID + '-T02';

const WEB_MODEL = Object.freeze({
  id: 'model-web',
  provider: 'provider-web',
  displayName: 'Web Model',
  efforts: ['low', 'high'],
  defaultEffort: 'low',
});
const DESKTOP_MODEL = Object.freeze({
  id: 'model-desktop',
  provider: 'provider-desktop',
  displayName: 'Desktop Model',
  efforts: ['low', 'high'],
  defaultEffort: 'high',
});

let BIN_DIR = '';
let BIN = '';

before(() => {
  BIN_DIR = fs.mkdtempSync(path.join(os.tmpdir(), 'taskhub-multi-profile-e2e-bin-'));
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
        + ' stdout: ' + (result.stdout || '')
        + ' stderr: ' + (result.stderr || ''),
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
  const interval = options.interval === undefined ? 25 : options.interval;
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
      throw new Error('cleanup failed: ' + errors.map((err) => (err && err.message ? err.message : String(err))).join('; '));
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
        + ' stdout: ' + (result.stdout || '')
        + ' stderr: ' + (result.stderr || ''),
    );
  }
  return result;
}

function git(repoDir, args) {
  return (runSync('git', ['-C', repoDir].concat(args), {}).stdout || '').trim();
}

function createTempRepo(ctx) {
  const dir = ctx.tempDir('taskhub-multi-profile-repo-');
  fs.mkdirSync(path.join(dir, 'src'), { recursive: true });
  fs.writeFileSync(path.join(dir, '.gitignore'), '.tasks/');
  fs.writeFileSync(path.join(dir, 'README.md'), '# Multi-profile E2E repository');
  fs.writeFileSync(path.join(dir, 'src', 'sample.js'), 'export const answer = 42;');
  runSync('git', ['init', '-b', 'main'], { cwd: dir });
  runSync('git', ['config', 'user.name', 'TaskHub E2E'], { cwd: dir });
  runSync('git', ['config', 'user.email', 'taskhub-e2e@example.invalid'], { cwd: dir });
  runSync('git', ['add', '.'], { cwd: dir });
  runSync('git', ['commit', '-m', 'init multi-profile e2e repo'], { cwd: dir });
  return {
    dir,
    headSha: git(dir, ['rev-parse', 'HEAD']),
    baseSha: git(dir, ['rev-parse', '--short', 'HEAD']),
  };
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
  const homeDir = ctx.tempDir('taskhub-multi-profile-server-home-');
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
    if (!exited) throw new Error('taskhub serve did not exit after SIGKILL');
  };
  ctx.defer(stop);
  await waitFor(async () => {
    if (exited) {
      throw new Error('taskhub serve exited early ' + JSON.stringify(exitInfo) + ' stderr: ' + stderr);
    }
    try {
      const response = await fetch(baseUrl + '/api/v1/health');
      if (!response.ok) return false;
      const body = await response.json();
      return Boolean(body && body.ok === true);
    } catch (err) {
      return false;
    }
  }, { timeout: 15000, interval: 50, label: 'taskhub serve /api/v1/health' });
  const architectToken = fs.readFileSync(path.join(homeDir, 'architect.token'), 'utf8').trim();
  const executorToken = fs.readFileSync(path.join(homeDir, 'executor.token'), 'utf8').trim();
  return {
    port,
    addr,
    baseUrl,
    homeDir,
    env,
    execEnv: Object.assign({}, env, { TASKHUB_ARCHITECT_ID: ARCHITECT }),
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
      } catch (errJson) {
        json = null;
      }
      resolve({ code: child.exitCode, signal: child.signalCode, stdout: out, stderr: err, json });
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

async function httpJson(server, method, pathname, options = {}) {
  const headers = { accept: 'application/json' };
  if (options.token !== null) headers.authorization = 'Bearer ' + (options.token || server.architectToken);
  if (options.architect !== null) headers['x-taskhub-architect'] = options.architect || ARCHITECT;
  if (options.body !== undefined) headers['content-type'] = 'application/json';
  const response = await fetch(server.baseUrl + pathname, {
    method,
    headers,
    body: options.body === undefined ? undefined : JSON.stringify(options.body),
  });
  const text = await response.text();
  let body = null;
  try {
    body = text ? JSON.parse(text) : null;
  } catch (err) {
    body = null;
  }
  return { status: response.status, text, body };
}

function installFetchObserver() {
  const calls = [];
  const originalFetch = globalThis.fetch;
  const wrapper = async (input, init = {}) => {
    const url = typeof input === 'string'
      ? input
      : (input && typeof input.url === 'string' ? input.url : String(input));
    const method = String((init && init.method) || (input && input.method) || 'GET').toUpperCase();
    let body = null;
    if (init && typeof init.body === 'string') {
      try {
        body = JSON.parse(init.body);
      } catch (err) {
        body = init.body;
      }
    }
    const record = { method, url, body };
    calls.push(record);
    const response = await originalFetch.call(globalThis, input, init);
    record.status = response.status;
    return response;
  };
  globalThis.fetch = wrapper;
  return {
    calls,
    restore() {
      if (globalThis.fetch === wrapper) globalThis.fetch = originalFetch;
    },
  };
}

function writeProfileRoot(dir, slug) {
  fs.mkdirSync(dir, { recursive: true });
  fs.writeFileSync(path.join(dir, 'package.json'), JSON.stringify({ name: 'dsh-profile-' + slug }, null, 2));
  fs.writeFileSync(path.join(dir, 'cordis.yml'), 'plugins: {}');
  return dir;
}

function createMockHost(options) {
  const listeners = new Map();
  const disposers = [];
  const logs = [];
  const model = options.model;
  const state = {
    createdSessions: [],
    prompts: [],
    selections: [],
    presetSets: [],
    renames: [],
    workspaceCreates: [],
    sessionIndex: 0,
    disposed: false,
  };
  const loader = {
    baseDir: options.profileDir,
    filename: path.join(options.profileDir, 'package.json'),
  };
  const services = {
    loader,
    llm: {
      listProviders() {
        return [{ id: model.provider }];
      },
      async listModels(providerId) {
        if (providerId !== model.provider) return [];
        return [{ id: model.id, name: model.displayName }];
      },
      async resolveModelInfo(providerId, modelId) {
        if (providerId !== model.provider || modelId !== model.id) return {};
        return {
          reasoning: {
            efforts: model.efforts.map((id) => ({ id })),
            defaultEffort: model.defaultEffort,
          },
        };
      },
      async resolveCallConfig(selection) {
        return {
          provider: selection.provider,
          model: selection.model,
          reasoningEffort: selection.reasoningEffort || '',
        };
      },
    },
    workspaceRegistry: {
      async list() {
        return [{ id: 'ws-main', path: options.repoPath }];
      },
      async create(target) {
        state.workspaceCreates.push(target);
        return { id: 'ws-created', path: target };
      },
    },
    sessionController: {
      async create(input) {
        state.sessionIndex += 1;
        const sessionId = options.label + '-session-' + state.sessionIndex;
        state.createdSessions.push({ sessionId, workspaceId: input && input.workspaceId });
        return { sessionId };
      },
      async resolveAgent(sessionId) {
        return {
          agent: {
            model: {
              select(selection) {
                state.selections.push({ sessionId, selection: { ...selection } });
              },
            },
          },
        };
      },
      async prompt(request) {
        const parts = request && Array.isArray(request.content) ? request.content : [];
        const first = parts[0] && typeof parts[0].text === 'string' ? parts[0].text : '';
        state.prompts.push({ sessionId: request && request.sessionId, mode: request && request.mode, text: first });
      },
      cancel(request) {
        return { accepted: true, sessionId: request && request.sessionId };
      },
    },
    sessions: {
      get(sessionId) {
        return { id: sessionId };
      },
    },
    permissionPresets: {
      set(session, preset) {
        state.presetSets.push({ sessionId: session && session.id ? session.id : '', preset });
      },
    },
    sessionTitle: {
      rename(session, title) {
        state.renames.push({ sessionId: session && session.id ? session.id : '', title });
      },
    },
  };
  const ctx = {
    baseDir: options.contextBaseDir,
    logger: {
      info(message) { logs.push('INFO ' + String(message)); },
      warn(message) { logs.push('WARN ' + String(message)); },
      debug(message) { logs.push('DEBUG ' + String(message)); },
      error(message) { logs.push('ERROR ' + String(message)); },
    },
    get(name) {
      return services[name];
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
    emit(eventName, ...args) {
      const bucket = listeners.get(eventName) || [];
      let result;
      for (const fn of Array.from(bucket)) result = fn(...args);
      return result;
    },
    effect(callback) {
      const dispose = callback();
      if (typeof dispose === 'function') disposers.push(dispose);
      return dispose;
    },
    async dispose() {
      if (state.disposed) return;
      state.disposed = true;
      const errors = [];
      while (disposers.length > 0) {
        const dispose = disposers.pop();
        try {
          await dispose();
        } catch (err) {
          errors.push(err);
        }
      }
      if (errors.length > 0) {
        throw new Error('bridge host dispose failed: ' + errors.map((err) => (err && err.message ? err.message : String(err))).join('; '));
      }
    },
  };
  return {
    ctx,
    state,
    logs,
    dispose: () => ctx.dispose(),
  };
}

async function mountProfileBridge(host, server, options) {
  await apply(host.ctx, {
    serverUrl: server.baseUrl,
    tokenPath: path.join(server.homeDir, 'executor.token'),
    reconnectBaseMs: 25,
    reconnectMaxMs: 100,
    heartbeatMs: 60000,
    questionPollMs: 100,
    env: {},
    argv: [],
    cwd: options.cwd,
  });
  const identityLine = 'executor identity executorId=' + options.executorId + ' profile=' + options.profile;
  assert.ok(
    host.logs.some((line) => line.includes(identityLine)),
    'bridge identity detection failed for ' + options.executorId + ': ' + host.logs.join(' | '),
  );
}

async function listExecutors(server, onlineOnly) {
  const response = await httpJson(server, 'GET', '/api/v1/executors' + (onlineOnly ? '?online=true' : ''));
  assert.equal(response.status, 200, response.text);
  assert.equal(response.body && response.body.ok, true, response.text);
  assert.ok(Array.isArray(response.body.executors), response.text);
  return response.body.executors;
}

async function getTask(server, taskId) {
  const response = await httpJson(server, 'GET', '/api/v1/tasks/' + taskId);
  assert.equal(response.status, 200, response.text);
  assert.equal(response.body && response.body.task_id, taskId, response.text);
  return response.body;
}

async function getSessionState(server, taskId) {
  const response = await httpJson(server, 'GET', '/api/v1/tasks/' + taskId + '/session-state');
  assert.equal(response.status, 200, response.text);
  assert.equal(response.body && response.body.ok, true, response.text);
  return response.body.state || {};
}

function launcherCalls(observer, server, executorId) {
  const expectedUrl = server.baseUrl + '/api/v1/events/launcher?executor_id=' + executorId;
  return observer.calls.filter((call) => call.method === 'GET' && call.url === expectedUrl);
}

function launchLeaseCalls(observer, server, taskId) {
  const expectedUrl = server.baseUrl + '/api/v1/tasks/' + taskId + '/launch-lease';
  return observer.calls.filter((call) => call.method === 'POST' && call.url === expectedUrl);
}

function sessionStatePostCalls(observer, server, taskId) {
  const expectedUrl = server.baseUrl + '/api/v1/tasks/' + taskId + '/session-state';
  return observer.calls.filter((call) => call.method === 'POST' && call.url === expectedUrl);
}

function assertExecutorRecord(record, expected) {
  assert.ok(record, 'missing executor ' + expected.executorId);
  assert.equal(record.executor_id, expected.executorId);
  assert.equal(record.profile, expected.profile);
  assert.equal(record.display_name, expected.displayName);
  assert.equal(record.kind, 'dsh');
  assert.equal(record.status, 'online');
  assert.ok(Array.isArray(record.models), 'models must be an array for ' + expected.executorId);
  const model = record.models.find((item) => item && item.id === expected.model.id);
  assert.ok(model, 'missing model ' + expected.model.id + ' in ' + JSON.stringify(record.models));
  assert.equal(model.provider, expected.model.provider);
  assert.equal(model.display_name, expected.model.displayName);
  assert.deepEqual(model.reasoning_efforts, expected.model.efforts);
  assert.equal(model.default_effort, expected.model.defaultEffort);
}

test('two DSH profiles register concurrently, route targeted launches, go offline independently, and isolate reconnect hydration', async (t) => {
  const ctx = createCleanup(t);
  const observer = installFetchObserver();
  ctx.defer(() => observer.restore());
  const repo = createTempRepo(ctx);
  const server = await createServer(ctx);

  const profileHome = ctx.tempDir('taskhub-multi-profile-profiles-');
  const neutralCwd = path.join(profileHome, 'runtime');
  fs.mkdirSync(neutralCwd, { recursive: true });
  const webProfileDir = writeProfileRoot(path.join(profileHome, '.dsh', 'profiles', 'web'), 'web');
  const desktopProfileDir = writeProfileRoot(path.join(profileHome, '.dsh', 'desktop-profile'), 'desktop');

  const webHost = createMockHost({
    label: 'web',
    contextBaseDir: webProfileDir,
    profileDir: webProfileDir,
    repoPath: repo.dir,
    model: WEB_MODEL,
  });
  const desktopHost = createMockHost({
    label: 'desktop',
    contextBaseDir: neutralCwd,
    profileDir: desktopProfileDir,
    repoPath: repo.dir,
    model: DESKTOP_MODEL,
  });
  ctx.defer(() => webHost.dispose());
  ctx.defer(() => desktopHost.dispose());

  await mountProfileBridge(webHost, server, { executorId: 'dsh-web', profile: 'web', cwd: neutralCwd });
  await mountProfileBridge(desktopHost, server, { executorId: 'dsh-desktop', profile: 'desktop', cwd: neutralCwd });

  await waitFor(() => launcherCalls(observer, server, 'dsh-web').length >= 1, {
    timeout: 10000,
    interval: 25,
    label: 'dsh-web launcher subscription',
  });
  await waitFor(() => launcherCalls(observer, server, 'dsh-desktop').length >= 1, {
    timeout: 10000,
    interval: 25,
    label: 'dsh-desktop launcher subscription',
  });
  await waitFor(async () => {
    const online = await listExecutors(server, true);
    return online.some((item) => item.executor_id === 'dsh-web')
      && online.some((item) => item.executor_id === 'dsh-desktop');
  }, { timeout: 10000, interval: 25, label: 'both profile executors online' });

  const onlineExecutors = await listExecutors(server, true);
  assert.equal(onlineExecutors.length, 2, 'only the two profile executors should be online');
  const onlineById = new Map(onlineExecutors.map((item) => [item.executor_id, item]));
  assertExecutorRecord(onlineById.get('dsh-web'), {
    executorId: 'dsh-web',
    profile: 'web',
    displayName: 'DeepSeek Harness (web)',
    model: WEB_MODEL,
  });
  assertExecutorRecord(onlineById.get('dsh-desktop'), {
    executorId: 'dsh-desktop',
    profile: 'desktop',
    displayName: 'DeepSeek Harness (desktop)',
    model: DESKTOP_MODEL,
  });

  const cliResult = await runCli(server, ['list-executors', '--online']);
  assert.equal(cliResult.code, 0, cliResult.stderr);
  assert.equal(cliResult.json && cliResult.json.ok, true, cliResult.stdout);
  assert.equal(cliResult.json.executors.length, 2, cliResult.stdout);
  const cliById = new Map(cliResult.json.executors.map((item) => [item.executor_id, item]));
  assertExecutorRecord(cliById.get('dsh-web'), {
    executorId: 'dsh-web',
    profile: 'web',
    displayName: 'DeepSeek Harness (web)',
    model: WEB_MODEL,
  });
  assertExecutorRecord(cliById.get('dsh-desktop'), {
    executorId: 'dsh-desktop',
    profile: 'desktop',
    displayName: 'DeepSeek Harness (desktop)',
    model: DESKTOP_MODEL,
  });

  const groupPayload = {
    group_id: GROUP_ID,
    repo_path: repo.dir,
    base_commit: repo.headSha,
    dispatch_mode: 'gated',
    title: 'Multi-profile DSH isolation E2E',
    owner_architect: ARCHITECT,
    tasks: [
      {
        task_id: TASK_WEB_ID,
        title: 'Web targeted task',
        task_dir: '.tasks/' + GROUP_ID + '/' + TASK_WEB_ID,
        depends_on: [],
        target_executor: 'dsh-web',
        target_model: WEB_MODEL.id,
        target_model_provider: WEB_MODEL.provider,
        target_reasoning_effort: 'low',
      },
      {
        task_id: TASK_DESKTOP_ID,
        title: 'Desktop targeted task',
        task_dir: '.tasks/' + GROUP_ID + '/' + TASK_DESKTOP_ID,
        depends_on: [],
        target_executor: 'dsh-desktop',
        target_model: DESKTOP_MODEL.id,
        target_model_provider: DESKTOP_MODEL.provider,
        target_reasoning_effort: 'high',
      },
    ],
  };
  const created = await httpJson(server, 'POST', '/api/v1/groups', { body: groupPayload });
  assert.equal(created.status, 201, created.text);
  assert.equal(created.body && created.body.ok, true, created.text);
  const started = await httpJson(server, 'POST', '/api/v1/groups/' + GROUP_ID + '/start', { body: {} });
  assert.equal(started.status, 200, started.text);
  assert.equal(started.body && started.body.ok, true, started.text);
  assert.deepEqual(Array.from(started.body.launched).sort(), [TASK_WEB_ID, TASK_DESKTOP_ID].sort());
  assert.deepEqual(started.body.warnings, []);

  await waitFor(() => launchLeaseCalls(observer, server, TASK_WEB_ID).some((call) => call.body && call.body.executor_id === 'dsh-web'), {
    timeout: 10000,
    interval: 25,
    label: 'T01 launch lease requested by dsh-web',
  });
  await waitFor(() => launchLeaseCalls(observer, server, TASK_DESKTOP_ID).some((call) => call.body && call.body.executor_id === 'dsh-desktop'), {
    timeout: 10000,
    interval: 25,
    label: 'T02 launch lease requested by dsh-desktop',
  });
  await waitFor(() => webHost.state.createdSessions.length >= 1 && webHost.state.prompts.length >= 1, {
    timeout: 10000,
    interval: 25,
    label: 'dsh-web creates one session and delivers T01 prompt',
  });
  await waitFor(() => desktopHost.state.createdSessions.length >= 1 && desktopHost.state.prompts.length >= 1, {
    timeout: 10000,
    interval: 25,
    label: 'dsh-desktop creates one session and delivers T02 prompt',
  });

  assert.equal(webHost.state.createdSessions.length, 1, 'dsh-web must create exactly one session');
  assert.equal(desktopHost.state.createdSessions.length, 1, 'dsh-desktop must create exactly one session');
  const webSessionId = webHost.state.createdSessions[0].sessionId;
  const desktopSessionId = desktopHost.state.createdSessions[0].sessionId;
  assert.notEqual(webSessionId, desktopSessionId);
  assert.deepEqual(webHost.state.selections, [{
    sessionId: webSessionId,
    selection: { model: WEB_MODEL.id, provider: WEB_MODEL.provider, reasoningEffort: 'low' },
  }]);
  assert.deepEqual(desktopHost.state.selections, [{
    sessionId: desktopSessionId,
    selection: { model: DESKTOP_MODEL.id, provider: DESKTOP_MODEL.provider, reasoningEffort: 'high' },
  }]);
  assert.ok(webHost.state.renames.some((item) => item.sessionId === webSessionId && item.title.startsWith('[' + TASK_WEB_ID + ']')), 'dsh-web did not rename its T01 session');
  assert.ok(desktopHost.state.renames.some((item) => item.sessionId === desktopSessionId && item.title.startsWith('[' + TASK_DESKTOP_ID + ']')), 'dsh-desktop did not rename its T02 session');
  assert.ok(webHost.state.prompts[0].text.includes(TASK_WEB_ID), 'dsh-web prompt must target T01');
  assert.equal(webHost.state.prompts[0].text.includes(TASK_DESKTOP_ID), false, 'dsh-web prompt leaked T02');
  assert.ok(desktopHost.state.prompts[0].text.includes(TASK_DESKTOP_ID), 'dsh-desktop prompt must target T02');
  assert.equal(desktopHost.state.prompts[0].text.includes(TASK_WEB_ID), false, 'dsh-desktop prompt leaked T01');
  assert.equal(webHost.state.workspaceCreates.length, 0);
  assert.equal(desktopHost.state.workspaceCreates.length, 0);

  const webTask = await waitFor(async () => {
    const task = await getTask(server, TASK_WEB_ID);
    return task.session_id === webSessionId ? task : null;
  }, { timeout: 10000, interval: 25, label: 'T01 session-bound to dsh-web session' });
  const desktopTask = await waitFor(async () => {
    const task = await getTask(server, TASK_DESKTOP_ID);
    return task.session_id === desktopSessionId ? task : null;
  }, { timeout: 10000, interval: 25, label: 'T02 session-bound to dsh-desktop session' });
  assert.equal(webTask.target_executor, 'dsh-web');
  assert.equal(desktopTask.target_executor, 'dsh-desktop');
  assert.ok(webTask.worktree_path && desktopTask.worktree_path && webTask.worktree_path !== desktopTask.worktree_path);

  webHost.ctx.emit('agent/status', { sessionId: webSessionId, status: 'running' });
  desktopHost.ctx.emit('agent/status', { sessionId: desktopSessionId, status: 'running' });
  await waitFor(async () => (await getSessionState(server, TASK_WEB_ID)).runtime_status === 'running', {
    timeout: 10000,
    interval: 25,
    label: 'T01 running session-state from dsh-web',
  });
  await waitFor(async () => (await getSessionState(server, TASK_DESKTOP_ID)).runtime_status === 'running', {
    timeout: 10000,
    interval: 25,
    label: 'T02 running session-state from dsh-desktop',
  });

  await webHost.dispose();
  await waitFor(async () => {
    const online = await listExecutors(server, true);
    return online.length === 1 && online[0].executor_id === 'dsh-desktop';
  }, { timeout: 10000, interval: 50, label: 'only dsh-desktop stays online after dsh-web closes' });
  const afterWebClose = new Map((await listExecutors(server, false)).map((item) => [item.executor_id, item]));
  assert.equal(afterWebClose.get('dsh-web').status, 'offline');
  assert.equal(afterWebClose.get('dsh-desktop').status, 'online');

  await desktopHost.dispose();
  await waitFor(async () => {
    const online = await listExecutors(server, true);
    return !online.some((item) => item.executor_id === 'dsh-desktop');
  }, { timeout: 10000, interval: 50, label: 'dsh-desktop offline before reconnect' });
  const desktopLauncherBeforeReconnect = launcherCalls(observer, server, 'dsh-desktop').length;
  const reconnectedDesktop = createMockHost({
    label: 'desktop',
    contextBaseDir: neutralCwd,
    profileDir: desktopProfileDir,
    repoPath: repo.dir,
    model: DESKTOP_MODEL,
  });
  ctx.defer(() => reconnectedDesktop.dispose());
  await mountProfileBridge(reconnectedDesktop, server, { executorId: 'dsh-desktop', profile: 'desktop', cwd: neutralCwd });
  await waitFor(() => launcherCalls(observer, server, 'dsh-desktop').length > desktopLauncherBeforeReconnect, {
    timeout: 10000,
    interval: 25,
    label: 'reconnected dsh-desktop launcher subscription',
  });
  await waitFor(async () => (await listExecutors(server, true)).some((item) => item.executor_id === 'dsh-desktop'), {
    timeout: 10000,
    interval: 25,
    label: 'reconnected dsh-desktop online',
  });

  await waitFor(async () => {
    reconnectedDesktop.ctx.emit('agent/status', { sessionId: desktopSessionId, status: 'idle' });
    return (await getSessionState(server, TASK_DESKTOP_ID)).runtime_status === 'idle';
  }, { timeout: 10000, interval: 50, label: 'reconnected dsh-desktop adopts T02 only' });

  const negativeMarker = observer.calls.length;
  reconnectedDesktop.ctx.emit('agent/status', { sessionId: webSessionId, status: 'idle' });
  reconnectedDesktop.ctx.emit('agent/status', { sessionId: desktopSessionId, status: 'running' });
  await waitFor(async () => (await getSessionState(server, TASK_DESKTOP_ID)).runtime_status === 'running', {
    timeout: 10000,
    interval: 25,
    label: 'reconnected dsh-desktop reports T02 running',
  });
  const postReconnectT01Reports = sessionStatePostCalls(observer, server, TASK_WEB_ID)
    .filter((call) => observer.calls.indexOf(call) >= negativeMarker);
  assert.equal(postReconnectT01Reports.length, 0, 'reconnected dsh-desktop must not adopt or report T01 from dsh-web');
  const postReconnectT02Reports = sessionStatePostCalls(observer, server, TASK_DESKTOP_ID)
    .filter((call) => observer.calls.indexOf(call) >= negativeMarker);
  assert.ok(postReconnectT02Reports.length >= 1, 'reconnected dsh-desktop must report its own T02 session-state');
  const t01State = await getSessionState(server, TASK_WEB_ID);
  assert.equal(t01State.runtime_status, 'running');
  assert.equal(t01State.idle_since || '', '');
  assert.equal(reconnectedDesktop.state.createdSessions.length, 0, 'reconnect must not open any new session');
  assert.equal(reconnectedDesktop.state.prompts.length, 0, 'reconnect must not deliver prompts');
  assert.equal(reconnectedDesktop.state.selections.length, 0, 'reconnect must not select models');

  const finalOnline = await listExecutors(server, true);
  assert.equal(finalOnline.length, 1);
  assertExecutorRecord(finalOnline[0], {
    executorId: 'dsh-desktop',
    profile: 'desktop',
    displayName: 'DeepSeek Harness (desktop)',
    model: DESKTOP_MODEL,
  });

  const webLeaseExecutors = launchLeaseCalls(observer, server, TASK_WEB_ID).map((call) => call.body && call.body.executor_id);
  const desktopLeaseExecutors = launchLeaseCalls(observer, server, TASK_DESKTOP_ID).map((call) => call.body && call.body.executor_id);
  assert.ok(webLeaseExecutors.length >= 1, 'T01 launch-lease was never requested');
  assert.ok(webLeaseExecutors.every((id) => id === 'dsh-web'), 'T01 launch_session leaked to another executor: ' + JSON.stringify(webLeaseExecutors));
  assert.ok(desktopLeaseExecutors.length >= 1, 'T02 launch-lease was never requested');
  assert.ok(desktopLeaseExecutors.every((id) => id === 'dsh-desktop'), 'T02 launch_session leaked to another executor: ' + JSON.stringify(desktopLeaseExecutors));
});
