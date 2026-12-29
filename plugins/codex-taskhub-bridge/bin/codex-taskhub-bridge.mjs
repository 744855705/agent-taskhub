#!/usr/bin/env node
/**
 * CLI & background daemon entrypoint for codex-taskhub-bridge
 * (TaskHub ExecutorAdapter over codex app-server stdio JSON-RPC).
 *
 * Subcommands:
 *   up [options]       Start detached background daemon (idempotent)
 *   down [options]     Stop background daemon cleanly
 *   status [options]   Check daemon process & TaskHub online registration status
 *   run [options]      Run in foreground (default when no subcommand is given)
 */
import fs from 'node:fs';
import http from 'node:http';
import https from 'node:https';
import os from 'node:os';
import path from 'node:path';
import process from 'node:process';
import { spawn } from 'node:child_process';
import { fileURLToPath } from 'node:url';
import { DEFAULT_SERVER_URL } from '../../../packages/taskhub-executor-sdk/src/index.js';
import { createCodexAdapter, resolveTokenPath, startCodexBridge } from '../src/index.js';
import { launchCodexApp } from '../src/app-launcher.js';

const THIS_FILE = fileURLToPath(import.meta.url);
const SUBCOMMANDS = new Set(['up', 'down', 'status', 'run']);

const USAGE = `codex-taskhub-bridge — TaskHub Codex Client Executor Bridge

Usage:
  codex-taskhub-bridge [up|down|status|run] [options]

Subcommands:
  up                         Start background daemon and register Codex executor online
  down                       Stop running background daemon cleanly
  status                     Print daemon PID liveness and TaskHub registration status
  run                        Run in foreground (default when omitted)

Options:
  --executor-id <id>         Registered executor ID (default: TASKHUB_EXECUTOR_ID or "codex")
  --display-name <name>      Human-readable display name (default: "Codex Client")
  --server-url <url>         TaskHub HTTP origin (default: TASKHUB_URL or "${DEFAULT_SERVER_URL}")
  --token-path <path>        Node token credential path (default: ~/.taskhub-agent/credentials/bridge-codex.json)
  --codex-bin <path>         Codex CLI binary (default: "codex")
  --approval-policy <policy> Codex approvalPolicy for thread/start (default: "never")
  --sandbox <mode>           Codex sandbox mode for thread/start (default: "danger-full-access")
  --launch-app               Optionally open Codex desktop app if not already running (default: off)
  --app-cmd <cmd>            Custom desktop app command used when --launch-app is set
  --no-preflight             Skip startup codex app-server initialize check before registering online
  --dry-run                  Print resolved JSON options and exit without connecting
  -h, --help                 Show this help message
`;

function resolveTaskHubHome() {
  const envHome = String(process.env.TASKHUB_HOME || '').trim();
  if (envHome) {
    if (envHome === '~') return os.homedir();
    if (envHome.startsWith('~/') || envHome.startsWith('~\\')) {
      return path.join(os.homedir(), envHome.slice(2));
    }
    return path.resolve(envHome);
  }
  return path.join(os.homedir(), '.taskhub');
}

function daemonFiles(executorId) {
  const home = resolveTaskHubHome();
  const safeId = String(executorId || 'codex').replace(/[^a-zA-Z0-9._-]+/g, '_');
  const stem = safeId === 'codex' ? 'codex-bridge' : `codex-bridge-${safeId}`;
  return {
    home,
    stateFile: path.join(home, `${stem}.json`),
    logFile: path.join(home, `${stem}.log`),
  };
}

function isPidAlive(pid) {
  if (!Number.isInteger(pid) || pid <= 0) return false;
  try {
    process.kill(pid, 0);
    return true;
  } catch (err) {
    return err && err.code === 'EPERM';
  }
}

function readDaemonState(stateFile) {
  try {
    const raw = fs.readFileSync(stateFile, 'utf8');
    const parsed = JSON.parse(raw);
    return parsed && typeof parsed === 'object' ? parsed : null;
  } catch {
    return null;
  }
}

function writeDaemonState(stateFile, state) {
  fs.mkdirSync(path.dirname(stateFile), { recursive: true });
  const tmp = `${stateFile}.tmp.${process.pid}`;
  fs.writeFileSync(tmp, `${JSON.stringify(state, null, 2)}\n`, { mode: 0o600 });
  fs.renameSync(tmp, stateFile);
}

function removeDaemonState(stateFile, expectedPid) {
  try {
    if (expectedPid) {
      const cur = readDaemonState(stateFile);
      if (cur && cur.pid && cur.pid !== expectedPid) return;
    }
    fs.unlinkSync(stateFile);
  } catch {
    // Ignore missing state file.
  }
}

function sleep(ms) {
  return new Promise((resolve) => setTimeout(resolve, ms));
}

function fetchRegisteredStatus(serverUrl, tokenPath, executorId) {
  return new Promise((resolve) => {
    let token = '';
    try {
      token = fs.readFileSync(tokenPath, 'utf8').trim();
    } catch {
      resolve(null);
      return;
    }
    let parsedUrl;
    try {
      parsedUrl = new URL(`${serverUrl}/api/v1/executors`);
    } catch {
      resolve(null);
      return;
    }
    const mod = parsedUrl.protocol === 'https:' ? https : http;
    const req = mod.request(
      parsedUrl,
      {
        method: 'GET',
        headers: {
          Authorization: `Bearer ${token}`,
          Accept: 'application/json',
        },
        timeout: 2000,
      },
      (res) => {
        const chunks = [];
        res.on('data', (c) => chunks.push(c));
        res.on('end', () => {
          try {
            const body = JSON.parse(Buffer.concat(chunks).toString('utf8') || '{}');
            const list = Array.isArray(body.executors) ? body.executors : [];
            const found = list.find((e) => e && e.executor_id === executorId);
            resolve(found ? String(found.status || 'unknown') : 'unregistered');
          } catch {
            resolve(null);
          }
        });
      },
    );
    req.on('timeout', () => {
      req.destroy();
      resolve(null);
    });
    req.on('error', () => resolve(null));
    req.end();
  });
}

function parseArgs(argv) {
  const opts = {
    command: 'run',
    executorId: process.env.TASKHUB_EXECUTOR_ID || 'codex',
    displayName: 'Codex Client',
    serverUrl: process.env.TASKHUB_URL || DEFAULT_SERVER_URL,
    tokenPath: undefined,
    codexBin: 'codex',
    approvalPolicy: 'never',
    sandbox: 'danger-full-access',
    launchApp: false,
    appCmd: '',
    preflight: true,
    dryRun: false,
    help: false,
    internalDaemon: false,
  };

  let startIndex = 0;
  if (argv.length > 0 && !argv[0].startsWith('-')) {
    if (!SUBCOMMANDS.has(argv[0])) {
      throw new Error(`unknown subcommand: ${argv[0]}`);
    }
    opts.command = argv[0];
    startIndex = 1;
  }

  for (let i = startIndex; i < argv.length; i += 1) {
    const arg = argv[i];
    const nextValue = () => {
      if (i + 1 >= argv.length) {
        throw new Error(`missing value for ${arg}`);
      }
      i += 1;
      return argv[i];
    };
    switch (arg) {
      case '-h':
      case '--help':
        opts.help = true;
        break;
      case '--dry-run':
        opts.dryRun = true;
        break;
      case '--internal-daemon':
        opts.internalDaemon = true;
        break;
      case '--executor-id':
        opts.executorId = nextValue();
        break;
      case '--display-name':
        opts.displayName = nextValue();
        break;
      case '--server-url':
        opts.serverUrl = nextValue();
        break;
      case '--token-path':
        opts.tokenPath = nextValue();
        break;
      case '--codex-bin':
        opts.codexBin = nextValue();
        break;
      case '--approval-policy':
        opts.approvalPolicy = nextValue();
        break;
      case '--sandbox':
        opts.sandbox = nextValue();
        break;
      case '--launch-app':
        opts.launchApp = true;
        break;
      case '--app-cmd':
        opts.appCmd = nextValue();
        break;
      case '--no-preflight':
        opts.preflight = false;
        break;
      default:
        throw new Error(`unknown option: ${arg}`);
    }
  }

  if (!opts.help) {
    const url = String(opts.serverUrl || '').trim();
    if (!/^https?:\/\//i.test(url)) {
      throw new Error(`--server-url must be an http(s) URL, got: ${url}`);
    }
    opts.serverUrl = url.replace(/\/+$/, '');
    const validSandboxes = new Set(['read-only', 'workspace-write', 'danger-full-access']);
    if (!validSandboxes.has(opts.sandbox)) {
      throw new Error(`--sandbox must be one of read-only, workspace-write, danger-full-access, got: ${opts.sandbox}`);
    }
  }
  return opts;
}

async function handleUp(opts, resolvedTokenPath) {
  const { home, stateFile, logFile } = daemonFiles(opts.executorId);
  const existing = readDaemonState(stateFile);
  if (existing && isPidAlive(existing.pid)) {
    const reg = await fetchRegisteredStatus(opts.serverUrl, resolvedTokenPath, opts.executorId);
    process.stdout.write(`${JSON.stringify({
      ok: true,
      started: false,
      running: true,
      pid: existing.pid,
      executor_id: opts.executorId,
      display_name: existing.display_name || opts.displayName,
      server_url: existing.server_url || opts.serverUrl,
      state_file: stateFile,
      log_file: existing.log_file || logFile,
      registered_status: reg,
    }, null, 2)}\n`);
    return;
  }

  fs.mkdirSync(home, { recursive: true });
  const logFd = fs.openSync(logFile, 'a');
  const childArgs = [
    THIS_FILE,
    'run',
    '--internal-daemon',
    '--executor-id', opts.executorId,
    '--display-name', opts.displayName,
    '--server-url', opts.serverUrl,
    '--token-path', resolvedTokenPath,
    '--codex-bin', opts.codexBin,
    '--approval-policy', opts.approvalPolicy,
    '--sandbox', opts.sandbox,
  ];
  if (opts.launchApp) childArgs.push('--launch-app');
  if (opts.appCmd) childArgs.push('--app-cmd', opts.appCmd);
  if (!opts.preflight) childArgs.push('--no-preflight');
  const child = spawn(process.execPath, childArgs, {
    detached: true,
    windowsHide: true,
    stdio: ['ignore', logFd, logFd],
    env: process.env,
  });
  fs.closeSync(logFd);
  child.unref();

  const state = {
    pid: child.pid,
    executor_id: opts.executorId,
    display_name: opts.displayName,
    server_url: opts.serverUrl,
    token_path: resolvedTokenPath,
    codex_bin: opts.codexBin,
    approval_policy: opts.approvalPolicy,
    sandbox: opts.sandbox,
    launch_app: opts.launchApp,
    app_cmd: opts.appCmd,
    preflight: opts.preflight,
    log_file: logFile,
    started_at: new Date().toISOString(),
  };
  writeDaemonState(stateFile, state);

  const deadline = Date.now() + 8000;
  let reg = null;
  while (Date.now() < deadline) {
    await sleep(150);
    if (!isPidAlive(child.pid)) {
      removeDaemonState(stateFile, child.pid);
      let tail = '';
      try {
        const raw = fs.readFileSync(logFile, 'utf8').trim();
        const lines = raw.split(/\r?\n/);
        tail = lines.slice(-10).join('\n');
      } catch { /* ignore */ }
      process.stderr.write(`error: codex-taskhub-bridge daemon exited early (preflight or startup failed); see log: ${logFile}\n${tail ? `${tail}\n` : ''}`);
      process.exit(1);
    }
    reg = await fetchRegisteredStatus(opts.serverUrl, resolvedTokenPath, opts.executorId);
    if (reg === 'online') break;
  }
  process.stdout.write(`${JSON.stringify({
    ok: true,
    started: true,
    running: true,
    pid: child.pid,
    executor_id: opts.executorId,
    display_name: opts.displayName,
    server_url: opts.serverUrl,
    state_file: stateFile,
    log_file: logFile,
    registered_status: reg,
  }, null, 2)}\n`);
}

async function handleDown(opts) {
  const { stateFile } = daemonFiles(opts.executorId);
  const existing = readDaemonState(stateFile);
  if (!existing || !isPidAlive(existing.pid)) {
    removeDaemonState(stateFile);
    process.stdout.write(`${JSON.stringify({
      ok: true,
      stopped: false,
      running: false,
      pid: existing?.pid || 0,
      executor_id: opts.executorId,
    }, null, 2)}\n`);
    return;
  }

  const pid = existing.pid;
  try {
    process.kill(pid, 'SIGTERM');
  } catch {
    // Already dead.
  }
  const deadline = Date.now() + 3000;
  while (Date.now() < deadline && isPidAlive(pid)) {
    await sleep(80);
  }
  if (isPidAlive(pid)) {
    try {
      process.kill(pid, 'SIGKILL');
    } catch {
      // Ignore.
    }
    await sleep(100);
  }
  removeDaemonState(stateFile, pid);
  process.stdout.write(`${JSON.stringify({
    ok: true,
    stopped: true,
    running: false,
    pid,
    executor_id: opts.executorId,
  }, null, 2)}\n`);
}

async function handleStatus(opts, resolvedTokenPath) {
  const { stateFile, logFile } = daemonFiles(opts.executorId);
  const existing = readDaemonState(stateFile);
  const running = Boolean(existing && isPidAlive(existing.pid));
  const serverUrl = existing?.server_url || opts.serverUrl;
  const reg = await fetchRegisteredStatus(serverUrl, resolvedTokenPath, opts.executorId);
  process.stdout.write(`${JSON.stringify({
    ok: true,
    running,
    pid: running ? existing.pid : 0,
    executor_id: opts.executorId,
    display_name: existing?.display_name || opts.displayName,
    server_url: serverUrl,
    state_file: stateFile,
    log_file: existing?.log_file || logFile,
    started_at: running ? existing.started_at : '',
    registered_status: reg,
  }, null, 2)}\n`);
}

async function main() {
  let opts;
  try {
    opts = parseArgs(process.argv.slice(2));
  } catch (err) {
    process.stderr.write(`error: ${err instanceof Error ? err.message : String(err)}\n`);
    process.exit(2);
  }

  if (opts.help) {
    process.stdout.write(USAGE);
    process.exit(0);
  }

  const resolvedTokenPath = resolveTokenPath(opts.tokenPath);
  if (opts.dryRun) {
    const { stateFile, logFile } = daemonFiles(opts.executorId);
    process.stdout.write(`${JSON.stringify({
      ok: true,
      dry_run: true,
      command: opts.command,
      executor_id: opts.executorId,
      display_name: opts.displayName,
      server_url: opts.serverUrl,
      token_path: resolvedTokenPath,
      codex_bin: opts.codexBin,
      approval_policy: opts.approvalPolicy,
      sandbox: opts.sandbox,
      launch_app: opts.launchApp,
      app_cmd: opts.appCmd,
      preflight: opts.preflight,
      state_file: stateFile,
      log_file: logFile,
    }, null, 2)}\n`);
    process.exit(0);
  }

  if (opts.command === 'up') {
    await handleUp(opts, resolvedTokenPath);
    return;
  }
  if (opts.command === 'down') {
    await handleDown(opts);
    return;
  }
  if (opts.command === 'status') {
    await handleStatus(opts, resolvedTokenPath);
    return;
  }

  const { stateFile, logFile } = daemonFiles(opts.executorId);
  if (opts.internalDaemon) {
    writeDaemonState(stateFile, {
      pid: process.pid,
      executor_id: opts.executorId,
      display_name: opts.displayName,
      server_url: opts.serverUrl,
      token_path: resolvedTokenPath,
      codex_bin: opts.codexBin,
      approval_policy: opts.approvalPolicy,
      sandbox: opts.sandbox,
      log_file: logFile,
      started_at: new Date().toISOString(),
    });
  }

  const logger = {
    info: (msg) => process.stdout.write(`[${new Date().toISOString()}] INFO ${msg}\n`),
    warn: (msg) => process.stderr.write(`[${new Date().toISOString()}] WARN ${msg}\n`),
    error: (msg) => process.stderr.write(`[${new Date().toISOString()}] ERROR ${msg}\n`),
    debug: () => {},
  };

  const adapter = createCodexAdapter({
    executorId: opts.executorId,
    displayName: opts.displayName,
    codexBin: opts.codexBin,
    approvalPolicy: opts.approvalPolicy,
    sandbox: opts.sandbox,
    logger,
  });

  if (opts.preflight) {
    try {
      const probe = await adapter.preflight();
      logger.info(`[codex-taskhub-bridge] preflight ok (${probe.userAgent || opts.codexBin})`);
    } catch (err) {
      logger.error(`[codex-taskhub-bridge] preflight failed (${err instanceof Error ? err.message : String(err)}); refusing to register online`);
      await adapter.dispose();
      if (opts.internalDaemon) removeDaemonState(stateFile, process.pid);
      process.exit(1);
    }
  }

  if (opts.launchApp) {
    launchCodexApp({ appCmd: opts.appCmd, logger });
  }

  const bridge = startCodexBridge({
    adapter,
    executorId: opts.executorId,
    displayName: opts.displayName,
    serverUrl: opts.serverUrl,
    tokenPath: resolvedTokenPath,
    codexBin: opts.codexBin,
    approvalPolicy: opts.approvalPolicy,
    sandbox: opts.sandbox,
    logger,
  });

  const shutdown = async () => {
    try {
      await bridge.dispose();
    } finally {
      if (opts.internalDaemon) removeDaemonState(stateFile, process.pid);
      process.exit(0);
    }
  };
  process.once('SIGINT', () => { void shutdown(); });
  process.once('SIGTERM', () => { void shutdown(); });
}

main().catch((err) => {
  process.stderr.write(`fatal: ${err instanceof Error ? err.message : String(err)}\n`);
  process.exit(1);
});
