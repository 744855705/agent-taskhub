import test from 'node:test';
import assert from 'node:assert/strict';
import http from 'node:http';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';

import {
  apply,
  detectProfile,
  normalizeProfileSlug,
  resolveExecutorIdentity,
} from '../lib/index.js';

function delay(ms) {
  return new Promise((resolve) => setTimeout(resolve, ms));
}

async function waitFor(predicate, { timeout = 4000, interval = 10 } = {}) {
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

function writeToken(t) {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'dsh-bridge-profile-token-'));
  t.after(() => fs.rmSync(dir, { recursive: true, force: true }));
  const tokenPath = path.join(dir, 'executor.token');
  fs.writeFileSync(tokenPath, 'profile-token', 'utf8');
  return tokenPath;
}

async function createTaskHubMock(t, options = {}) {
  const state = {
    registrations: [],
    launcherUrls: [],
    streams: new Map(),
    leaseBodies: [],
    boundBodies: [],
    stateReports: [],
    tasksFetches: 0,
    sockets: new Set(),
  };
  const server = http.createServer(async (req, res) => {
    const url = new URL(req.url, 'http://127.0.0.1');
    if (req.method === 'GET' && url.pathname === '/api/v1/events/launcher') {
      const executorId = url.searchParams.get('executor_id') || '';
      state.launcherUrls.push(req.url);
      res.writeHead(200, { 'content-type': 'text/event-stream', 'cache-control': 'no-cache' });
      res.write(': connected\n\n');
      state.streams.set(executorId, res);
      req.on('close', () => {
        if (state.streams.get(executorId) === res) state.streams.delete(executorId);
      });
      return;
    }
    if (req.method === 'POST' && url.pathname === '/api/v1/executors/register') {
      const body = await readBody(req);
      state.registrations.push(body);
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ ok: true }));
      return;
    }
    if (req.method === 'GET' && url.pathname === '/api/v1/tasks') {
      state.tasksFetches += 1;
      const tasks = typeof options.tasks === 'function' ? options.tasks(state.tasksFetches) : (options.tasks ?? []);
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ ok: true, tasks }));
      return;
    }
    if (req.method === 'POST' && url.pathname.endsWith('/launch-lease')) {
      state.leaseBodies.push({ url: url.pathname, body: await readBody(req) });
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ ok: true, acquired: true }));
      return;
    }
    if (req.method === 'POST' && url.pathname.endsWith('/session-bound')) {
      state.boundBodies.push(await readBody(req));
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ ok: true }));
      return;
    }
    if (req.method === 'POST' && url.pathname.endsWith('/session-state')) {
      const body = await readBody(req);
      const matched = url.pathname.match(/^\/api\/v1\/tasks\/([^/]+)\/session-state$/);
      state.stateReports.push({ taskId: matched ? decodeURIComponent(matched[1]) : '', body });
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ ok: true }));
      return;
    }
    res.writeHead(404, { 'content-type': 'application/json' });
    res.end('{}');
  });
  server.on('connection', (socket) => {
    state.sockets.add(socket);
    socket.on('close', () => state.sockets.delete(socket));
  });
  await new Promise((resolve) => server.listen(0, '127.0.0.1', resolve));
  const baseUrl = `http://127.0.0.1:${server.address().port}`;
  t.after(async () => {
    for (const socket of state.sockets) socket.destroy();
    await new Promise((resolve) => server.close(resolve));
  });
  return { baseUrl, state };
}

async function createHost(profileDir) {
  const listeners = new Map();
  const disposers = [];
  const sessions = new Map();
  const state = { created: [], prompts: [] };
  const services = {
    loader: { baseDir: profileDir, filename: path.join(profileDir, 'cordis.yml') },
    workspaceRegistry: {
      async list() { return [{ id: 'ws-1', path: '/tmp/repo' }]; },
      async create(targetPath) { return { id: 'ws-1', path: targetPath }; },
    },
    sessionController: {
      async create() {
        const sessionId = `sess-${state.created.length + 1}`;
        sessions.set(sessionId, { id: sessionId });
        state.created.push({ sessionId });
        return { sessionId };
      },
      async prompt(req) { state.prompts.push(req); },
    },
    sessions: { get: (id) => sessions.get(id) },
    permissionPresets: { set() {} },
    sessionTitle: { rename() {} },
  };
  const ctx = {
    baseDir: profileDir,
    logger: { info() {}, warn() {}, debug() {}, error() {} },
    get(name) { return services[name]; },
    on(event, fn) {
      if (!listeners.has(event)) listeners.set(event, []);
      listeners.get(event).push(fn);
      return () => {
        const bucket = listeners.get(event) || [];
        const index = bucket.indexOf(fn);
        if (index >= 0) bucket.splice(index, 1);
      };
    },
    emit(event, ...args) {
      for (const fn of listeners.get(event) || []) fn(...args);
    },
    effect(callback) {
      const dispose = callback();
      if (typeof dispose === 'function') disposers.push(dispose);
      return dispose;
    },
    async dispose() {
      for (const dispose of disposers) await dispose();
    },
  };
  return { ctx, state };
}

test('normalizeProfileSlug lowercases, collapses separators, and drops unusable input', () => {
  assert.equal(normalizeProfileSlug('web'), 'web');
  assert.equal(normalizeProfileSlug('  Web  '), 'web');
  assert.equal(normalizeProfileSlug('Desktop App'), 'desktop-app');
  assert.equal(normalizeProfileSlug('My_Work!'), 'my_work');
  assert.equal(normalizeProfileSlug('a---b'), 'a-b');
  assert.equal(normalizeProfileSlug('---'), '');
  assert.equal(normalizeProfileSlug('   '), '');
  assert.equal(normalizeProfileSlug(undefined), '');
  assert.equal(normalizeProfileSlug(42), '');
});

test('detectProfile resolves sources in the documented priority order', () => {
  assert.equal(
    detectProfile({
      env: { TASKHUB_EXECUTOR_PROFILE: 'Override Env', DSH_PROFILE: 'beta' },
      config: { profile: 'from-config' },
      ctx: { baseDir: '/tmp/u/.dsh/profiles/web' },
      argv: ['node', 'dsh', '--profile', 'alpha'],
      cwd: '/tmp',
    }),
    'override-env',
  );
  assert.equal(
    detectProfile({
      env: { DSH_PROFILE: 'beta' },
      patch: { profile: 'from-patch' },
      ctx: { baseDir: '/tmp/u/.dsh/profiles/web' },
      argv: ['node', 'dsh', '--profile', 'alpha'],
      cwd: '/tmp',
    }),
    'from-patch',
  );
  assert.equal(
    detectProfile({
      env: { DSH_PROFILE: 'beta' },
      ctx: { baseDir: '/tmp/u/.dsh/profiles/web' },
      argv: ['node', 'dsh', '--profile', 'alpha'],
      cwd: '/tmp',
    }),
    'web',
  );
  assert.equal(
    detectProfile({
      env: { DSH_PROFILE: 'beta' },
      argv: ['node', 'dsh', '--profile', 'alpha'],
      cwd: '/tmp',
    }),
    'beta',
  );
  assert.equal(
    detectProfile({ env: {}, argv: ['node', 'dsh', '--profile', 'alpha'], cwd: '/tmp' }),
    'alpha',
  );
  assert.equal(
    detectProfile({ env: {}, argv: ['node', 'dsh', '--profile=beta'], cwd: '/tmp' }),
    'beta',
  );
  assert.equal(
    detectProfile({ env: {}, argv: ['node', 'dsh', '-p', 'nope'], cwd: '/tmp' }),
    '',
  );
  assert.equal(
    detectProfile({ env: {}, argv: ['node', 'dsh', '--profile', '--other'], cwd: '/tmp' }),
    '',
  );
});

test('detectProfile reads ctx shapes, package.json names, host env, and cwd safely', (t) => {
  const tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), 'dsh-profile-detect-'));
  t.after(() => fs.rmSync(tmpDir, { recursive: true, force: true }));
  fs.writeFileSync(path.join(tmpDir, 'package.json'), JSON.stringify({ name: 'dsh-profile-work' }), 'utf8');

  assert.equal(detectProfile({ ctx: { baseDir: 'C:\\Users\\me\\.dsh\\profiles\\Desktop' }, env: {}, argv: [], cwd: '/tmp' }), 'desktop');
  assert.equal(detectProfile({ ctx: { root: { baseDir: '/x/.dsh/profiles/root-prof' } }, env: {}, argv: [], cwd: '/tmp' }), 'root-prof');
  assert.equal(detectProfile({ ctx: { app: { baseDir: '/x/.dsh/profiles/app-prof' } }, env: {}, argv: [], cwd: '/tmp' }), 'app-prof');
  assert.equal(detectProfile({ ctx: { cwd: '/x/.dsh/profiles/ctx-cwd' }, env: {}, argv: [], cwd: '/tmp' }), 'ctx-cwd');
  assert.equal(detectProfile({ ctx: { profile: 'FromCtx' }, env: {}, argv: [], cwd: '/tmp' }), 'fromctx');
  assert.equal(detectProfile({ ctx: { profile: { name: 'Work' } }, env: {}, argv: [], cwd: '/tmp' }), 'work');
  assert.equal(detectProfile({ ctx: { get: (name) => (name === 'profile' ? 'alpha' : undefined) }, env: {}, argv: [], cwd: '/tmp' }), 'alpha');
  assert.equal(
    detectProfile({
      ctx: { get: (name) => (name === 'loader' ? { filename: '/u/.dsh/profiles/loader/package.json' } : undefined) },
      env: {},
      argv: [],
      cwd: '/tmp',
    }),
    'loader',
  );
  assert.equal(detectProfile({ ctx: { baseDir: tmpDir }, env: {}, argv: [], cwd: '/tmp' }), 'work');
  assert.equal(detectProfile({ env: {}, argv: [], cwd: tmpDir }), 'work');
  assert.equal(detectProfile({ env: { DSH_PROFILE: 'gamma' }, argv: [], cwd: '/tmp' }), 'gamma');
  assert.equal(detectProfile({ env: { DSH_PROFILE_NAME: 'delta' }, argv: [], cwd: '/tmp' }), 'delta');
  assert.equal(detectProfile({ env: { DSH_PROFILE_DIR: '/x/.dsh/profiles/epsilon' }, argv: [], cwd: '/tmp' }), 'epsilon');
  assert.equal(detectProfile({ ctx: {}, env: {}, argv: [], cwd: '/tmp' }), '');

  const strictProxyCtx = {
    get baseDir() { throw new Error('undeclared ctx property'); },
    get profile() { throw new Error('undeclared ctx profile'); },
    get(name) { if (name === 'profile' || name === 'loader') throw new Error('undeclared service'); return undefined; },
  };
  assert.equal(detectProfile({ ctx: strictProxyCtx, env: {}, argv: [], cwd: '/tmp' }), '');
});

test('resolveExecutorIdentity derives ids and honors explicit overrides', () => {
  assert.deepEqual(
    resolveExecutorIdentity({ ctx: { baseDir: '/tmp/u/.dsh/profiles/web' }, env: {}, argv: [], cwd: '/tmp' }),
    { executorId: 'dsh-web', displayName: 'DeepSeek Harness (web)', profile: 'web' },
  );
  assert.deepEqual(
    resolveExecutorIdentity({
      ctx: { baseDir: '/tmp/u/.dsh/profiles/web' },
      env: { TASKHUB_EXECUTOR_ID: 'dsh-custom' },
      argv: [],
      cwd: '/tmp',
    }),
    { executorId: 'dsh-custom', displayName: 'DeepSeek Harness (web)', profile: 'web' },
  );
  assert.deepEqual(
    resolveExecutorIdentity({
      patch: { executorId: 'dsh-desktop', displayName: 'My DSH' },
      env: {},
      argv: [],
      cwd: '/tmp',
    }),
    { executorId: 'dsh-desktop', displayName: 'My DSH', profile: '' },
  );
  assert.deepEqual(
    resolveExecutorIdentity({ ctx: {}, env: {}, argv: [], cwd: '/tmp' }),
    { executorId: 'dsh', displayName: 'DeepSeek Harness', profile: '' },
  );
});

test('apply sends profile metadata when detected and keeps legacy payload without a profile', async (t) => {
  const tokenPath = writeToken(t);
  const mock = await createTaskHubMock(t, { tasks: [] });
  const profiledHost = await createHost('/tmp/dsh-home/.dsh/profiles/web');
  await apply(profiledHost.ctx, {
    serverUrl: mock.baseUrl,
    tokenPath,
    reconnectBaseMs: 10,
    reconnectMaxMs: 20,
    env: {},
    argv: [],
    cwd: '/tmp',
  });
  t.after(() => profiledHost.ctx.dispose());
  assert.ok(await waitFor(() => mock.state.streams.has('dsh-web') && mock.state.registrations.length >= 1));
  const profiledRegistration = mock.state.registrations.find((item) => item.executor_id === 'dsh-web');
  assert.ok(profiledRegistration);
  assert.equal(profiledRegistration.display_name, 'DeepSeek Harness (web)');
  assert.equal(profiledRegistration.profile, 'web');

  const plainHost = await createHost('/tmp/no-profile-dir');
  await apply(plainHost.ctx, {
    serverUrl: mock.baseUrl,
    tokenPath,
    reconnectBaseMs: 10,
    reconnectMaxMs: 20,
    env: {},
    argv: [],
    cwd: '/tmp',
  });
  t.after(() => plainHost.ctx.dispose());
  assert.ok(await waitFor(() => mock.state.streams.has('dsh') && mock.state.registrations.some((item) => item.executor_id === 'dsh')));
  const plainRegistration = mock.state.registrations.find((item) => item.executor_id === 'dsh');
  assert.equal(plainRegistration.display_name, 'DeepSeek Harness');
  assert.equal(Object.prototype.hasOwnProperty.call(plainRegistration, 'profile'), false);
  assert.deepEqual(Object.keys(plainRegistration).sort(), ['capabilities', 'display_name', 'executor_id', 'kind']);

  const explicitHost = await createHost('/tmp/dsh-home/.dsh/profiles/ignored');
  await apply(explicitHost.ctx, {
    serverUrl: mock.baseUrl,
    tokenPath,
    reconnectBaseMs: 10,
    reconnectMaxMs: 20,
    profile: 'explicit-profile',
    displayName: 'Explicit Name',
    env: {},
    argv: [],
    cwd: '/tmp',
  });
  t.after(() => explicitHost.ctx.dispose());
  assert.ok(await waitFor(() => mock.state.registrations.some((item) => item.executor_id === 'dsh-explicit-profile')));
  const explicitRegistration = mock.state.registrations.find((item) => item.executor_id === 'dsh-explicit-profile');
  assert.equal(explicitRegistration.display_name, 'Explicit Name');
  assert.equal(explicitRegistration.profile, 'explicit-profile');
  assert.equal(mock.state.registrations.some((item) => item.executor_id === 'dsh-ignored'), false);
});

test('two profiles register concurrently and receive only their targeted launch stream', async (t) => {
  const tokenPath = writeToken(t);
  const mock = await createTaskHubMock(t, { tasks: [] });
  const webHost = await createHost('/tmp/dsh-home/.dsh/profiles/web');
  const desktopHost = await createHost('/tmp/dsh-home/.dsh/profiles/desktop');
  const baseConfig = {
    serverUrl: mock.baseUrl,
    tokenPath,
    reconnectBaseMs: 10,
    reconnectMaxMs: 20,
    heartbeatMs: 60_000,
    env: {},
    argv: [],
    cwd: '/tmp',
  };
  await apply(webHost.ctx, baseConfig);
  await apply(desktopHost.ctx, baseConfig);
  t.after(() => webHost.ctx.dispose());
  t.after(() => desktopHost.ctx.dispose());

  assert.ok(await waitFor(() => mock.state.streams.has('dsh-web') && mock.state.streams.has('dsh-desktop')));
  assert.ok(mock.state.launcherUrls.includes('/api/v1/events/launcher?executor_id=dsh-web'));
  assert.ok(mock.state.launcherUrls.includes('/api/v1/events/launcher?executor_id=dsh-desktop'));
  const regWeb = mock.state.registrations.find((item) => item.executor_id === 'dsh-web');
  const regDesktop = mock.state.registrations.find((item) => item.executor_id === 'dsh-desktop');
  assert.equal(regWeb?.profile, 'web');
  assert.equal(regDesktop?.profile, 'desktop');

  mock.state.streams.get('dsh-web').write(
    `event: launch_session\ndata: ${JSON.stringify({
      task_id: 'T-WEB-LIVE',
      group_id: 'G-PROFILE',
      title: 'Web Task',
      repo_path: '/tmp/repo',
      worktree_path: '/tmp/repo/.worktrees/T-WEB-LIVE',
      prompt: 'do web',
    })}\n\n`,
  );
  assert.ok(await waitFor(() => webHost.state.created.length === 1 && webHost.state.prompts.length === 1));
  assert.equal(desktopHost.state.created.length, 0);
  assert.equal(mock.state.leaseBodies[0].body.executor_id, 'dsh-web');

  mock.state.streams.get('dsh-desktop').write(
    `event: launch_session\ndata: ${JSON.stringify({
      task_id: 'T-DESKTOP-LIVE',
      group_id: 'G-PROFILE',
      title: 'Desktop Task',
      repo_path: '/tmp/repo',
      worktree_path: '/tmp/repo/.worktrees/T-DESKTOP-LIVE',
      prompt: 'do desktop',
    })}\n\n`,
  );
  assert.ok(await waitFor(() => desktopHost.state.created.length === 1 && desktopHost.state.prompts.length === 1));
  assert.equal(webHost.state.created.length, 1);
  assert.equal(mock.state.leaseBodies[1].body.executor_id, 'dsh-desktop');
});

test('reconnect hydration only adopts tasks addressed to the current profile executor', async (t) => {
  const tokenPath = writeToken(t);
  const mock = await createTaskHubMock(t, {
    tasks: (fetchCount) => (fetchCount === 1
      ? [{ task_id: 'T-FIRST-OTHER', status: 'in_progress', session_id: 'sess-other-1', target_executor: 'dsh-desktop' }]
      : [
          { task_id: 'T-WEB-OWN', status: 'in_progress', session_id: 'sess-web', target_executor: 'dsh-web' },
          { task_id: 'T-DESKTOP-OTHER', status: 'in_progress', session_id: 'sess-desktop', executor: 'dsh-desktop' },
        ]),
  });
  const webHost = await createHost('/tmp/dsh-home/.dsh/profiles/web');
  await apply(webHost.ctx, {
    serverUrl: mock.baseUrl,
    tokenPath,
    reconnectBaseMs: 10,
    reconnectMaxMs: 20,
    heartbeatMs: 60_000,
    env: {},
    argv: [],
    cwd: '/tmp',
  });
  t.after(() => webHost.ctx.dispose());
  assert.ok(await waitFor(() => mock.state.tasksFetches === 1 && mock.state.streams.size === 1));
  webHost.ctx.emit('agent/status', { sessionId: 'sess-other-1', status: 'running' });
  await delay(80);
  assert.equal(mock.state.stateReports.some((report) => report.taskId === 'T-FIRST-OTHER'), false);

  mock.state.streams.get('dsh-web').destroy();
  assert.ok(await waitFor(() => mock.state.tasksFetches >= 2 && mock.state.streams.has('dsh-web')));
  webHost.ctx.emit('agent/status', { sessionId: 'sess-web', status: 'running' });
  webHost.ctx.emit('agent/status', { sessionId: 'sess-desktop', status: 'running' });
  assert.ok(await waitFor(() => mock.state.stateReports.some((report) => report.taskId === 'T-WEB-OWN')));
  await delay(80);
  assert.equal(mock.state.stateReports.some((report) => report.taskId === 'T-DESKTOP-OTHER'), false);
});
