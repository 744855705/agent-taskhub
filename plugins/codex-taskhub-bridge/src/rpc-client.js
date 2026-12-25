/**
 * Codex JSON-RPC 2.0 stdio client (newline-delimited JSON).
 *
 * Codex app-server omits the "jsonrpc" header on the wire; every frame is one
 * JSON object per line. This client supports an injected in-memory transport
 * ({ stdin, stdout, kill }) for offline tests or spawns a real child process.
 */
import fs from 'node:fs';
import path from 'node:path';
import { spawn as spawnChildProcess } from 'node:child_process';

const DEFAULT_COMMAND = 'codex';
const DEFAULT_APP_SERVER_ARGS = ['app-server'];
const DEFAULT_REQUEST_TIMEOUT_MS = 30_000;
const DEFAULT_CLOSE_TIMEOUT_MS = 2_000;
const MAX_STDERR_CHARS = 8_192;
const MAX_BUFFER_CHARS = 4 * 1024 * 1024;

/**
 * Create a JSON-RPC client over stdio.
 *
 * @param {object} [options]
 * @param {{stdin: any, stdout: any, kill?: () => void}} [options.transport] injected transport
 * @param {string} [options.command] executable when transport is omitted
 * @param {string[]} [options.args] arguments when transport is omitted
 * @param {Record<string, string|undefined>} [options.env] child environment
 * @param {string} [options.cwd] child working directory
 * @param {number} [options.requestTimeoutMs] per-request timeout
 * @param {number} [options.closeTimeoutMs] graceful close wait before kill
 * @param {{info?:Function,warn?:Function,debug?:Function,error?:Function}} [options.logger] diagnostics
 * @param {(message: object) => (Promise<unknown>|unknown)} [options.onServerRequest] optional server-request handler
 * @returns {object} client
 */
export function createCodexRpcClient(options = {}) {
  const config = normalizeOptions(options);
  const log = config.logger;
  const pending = new Map();
  const notificationHandlers = new Set();
  const closeHandlers = new Set();

  let transport = null;
  let child = null;
  let started = false;
  let closed = false;
  let closing = false;
  let closePromise = null;
  let closeNotified = false;
  let transportClosed = false;
  let nextId = 1;
  let buffer = '';
  let stderrTail = '';
  let initializePromise = null;
  let stdoutHandlers = null;

  function ensureStarted() {
    if (started || closed) return;
    started = true;
    if (config.transport) {
      transport = config.transport;
    } else {
      try {
        const target = resolveSpawnTarget(config.command, config.args, process.platform, config.env);
        child = spawnChildProcess(target.command, target.args, {
          stdio: ['pipe', 'pipe', 'pipe'],
          cwd: config.cwd,
          env: config.env,
          shell: target.shell,
          windowsHide: true,
        });
      } catch (err) {
        handleTransportClosed(err);
        return;
      }
      child.on('error', (err) => {
        log.debug(`[codex-rpc] child process error (${describeError(err)})`);
        handleTransportClosed(err);
      });
      child.on('exit', (code, signal) => {
        if (!closing) {
          const detail = signal ? `signal ${signal}` : `exit code ${code}`;
          handleTransportClosed(new Error(`codex app-server ${detail}${stderrTail ? `: ${lastLine(stderrTail)}` : ''}`));
        }
      });
      if (child.stderr && typeof child.stderr.on === 'function') {
        child.stderr.on('data', (chunk) => {
          const text = chunk.toString('utf8');
          stderrTail = (stderrTail + text).slice(-MAX_STDERR_CHARS);
          const line = lastLine(text);
          if (line) log.debug(`[codex-rpc] stderr: ${line}`);
        });
      }
      if (child.stdout && typeof child.stdout.setEncoding === 'function') child.stdout.setEncoding('utf8');
      transport = {
        stdin: child.stdin,
        stdout: child.stdout,
        kill: () => {
          if (child && child.exitCode === null && child.signalCode === null) {
            try { child.kill('SIGTERM'); } catch (err) { log.debug(`[codex-rpc] SIGTERM failed (${describeError(err)})`); }
          }
        },
      };
    }
    attachTransport(transport);
  }

  function attachTransport(t) {
    if (!t || typeof t !== 'object') {
      handleTransportClosed(new Error('codex rpc transport is missing'));
      return;
    }
    const stdout = t.stdout;
    const stdin = t.stdin;
    if (stdout && typeof stdout.setEncoding === 'function') stdout.setEncoding('utf8');
    if (stdout && typeof stdout.on === 'function') {
      const onData = (chunk) => handleStdoutChunk(chunk);
      const onEnd = () => handleTransportClosed(new Error('codex app-server stdout ended'));
      const onClose = () => handleTransportClosed(new Error('codex app-server stdout closed'));
      const onError = (err) => handleTransportClosed(err);
      stdoutHandlers = { stdout, onData, onEnd, onClose, onError };
      stdout.on('data', onData);
      stdout.on('end', onEnd);
      stdout.on('close', onClose);
      stdout.on('error', onError);
    } else if (stdout && typeof stdout.getReader === 'function') {
      void readWebStream(stdout);
    } else {
      handleTransportClosed(new Error('codex rpc transport stdout is not readable'));
      return;
    }
    if (stdin && typeof stdin.on === 'function') {
      stdin.on('error', (err) => {
        log.debug(`[codex-rpc] stdin error (${describeError(err)})`);
        handleTransportClosed(err);
      });
    }
  }

  async function readWebStream(stream) {
    const reader = stream.getReader();
    const decoder = new TextDecoder();
    try {
      while (!closed) {
        const { done, value } = await reader.read();
        if (done) break;
        handleStdoutChunk(decoder.decode(value, { stream: true }));
      }
    } catch (err) {
      log.debug(`[codex-rpc] stdout read failed (${describeError(err)})`);
    } finally {
      handleTransportClosed(new Error('codex app-server stream ended'));
      try { await reader.cancel(); } catch (err) { /* already closed */ }
    }
  }

  function handleStdoutChunk(chunk) {
    if (closed) return;
    buffer += typeof chunk === 'string' ? chunk : String(chunk);
    if (buffer.length > MAX_BUFFER_CHARS && buffer.indexOf('\n') === -1) {
      buffer = '';
      log.warn('[codex-rpc] discarded an oversized JSONL frame without newline');
      return;
    }
    let newlineIndex = buffer.indexOf('\n');
    while (newlineIndex !== -1) {
      const line = buffer.slice(0, newlineIndex).replace(/\r$/, '').trim();
      buffer = buffer.slice(newlineIndex + 1);
      if (line) handleLine(line);
      newlineIndex = buffer.indexOf('\n');
    }
  }

  function handleLine(line) {
    let message;
    try {
      message = JSON.parse(line);
    } catch (err) {
      log.warn(`[codex-rpc] ignored malformed JSONL frame (${describeError(err)})`);
      return;
    }
    if (!message || typeof message !== 'object' || Array.isArray(message)) return;
    const hasId = message.id !== undefined && message.id !== null;
    if (typeof message.method === 'string') {
      if (hasId) {
        void handleServerRequest(message);
      } else {
        dispatchNotification(message.method, message.params);
      }
      return;
    }
    if (!hasId) return;
    const key = String(message.id);
    const entry = pending.get(key);
    if (!entry) return;
    pending.delete(key);
    clearTimeout(entry.timer);
    if (message.error) {
      entry.reject(createRpcError(message.error, entry.method));
    } else {
      entry.resolve(message.result);
    }
  }

  async function handleServerRequest(message) {
    if (typeof config.onServerRequest === 'function') {
      try {
        const result = await config.onServerRequest(message);
        try { sendRaw({ id: message.id, result: result ?? {} }); } catch (err) { log.debug(`[codex-rpc] server request reply failed (${describeError(err)})`); }
      } catch (err) {
        try { sendRaw({ id: message.id, error: { code: -32603, message: describeError(err) } }); } catch (writeErr) { log.debug(`[codex-rpc] server request error reply failed (${describeError(writeErr)})`); }
      }
      return;
    }
    log.debug(`[codex-rpc] rejected unsupported server request ${message.method}`);
    try {
      sendRaw({ id: message.id, error: { code: -32601, message: `Method not supported: ${message.method}` } });
    } catch (err) {
      log.debug(`[codex-rpc] unsupported server request reply failed (${describeError(err)})`);
    }
  }

  function dispatchNotification(method, params) {
    for (const handler of Array.from(notificationHandlers)) {
      try {
        handler(method, params);
      } catch (err) {
        log.debug(`[codex-rpc] notification handler failed (${describeError(err)})`);
      }
    }
  }

  function sendRaw(message) {
    if (closed) throw createClosedError();
    const stdin = transport?.stdin;
    if (!stdin || typeof stdin.write !== 'function') throw new Error('codex rpc transport stdin is not writable');
    const line = `${JSON.stringify(message)}\n`;
    try {
      stdin.write(line);
    } catch (err) {
      throw new Error(`codex rpc write failed: ${describeError(err)}`);
    }
  }

  function request(method, params) {
    if (closed) return Promise.reject(createClosedError());
    const id = nextId;
    nextId += 1;
    const key = String(id);
    return new Promise((resolve, reject) => {
      const timer = setTimeout(() => {
        if (!pending.has(key)) return;
        pending.delete(key);
        const detail = stderrTail ? ` (stderr: ${lastLine(stderrTail)})` : '';
        const err = new Error(`codex rpc request timed out after ${config.requestTimeoutMs}ms: ${method}${detail}`);
        err.name = 'CodexRpcTimeoutError';
        err.code = 'ETIMEDOUT';
        err.method = method;
        reject(err);
      }, config.requestTimeoutMs);
      pending.set(key, { resolve, reject, timer, method });
      const message = { id, method };
      if (params !== undefined) message.params = params;
      try {
        sendRaw(message);
      } catch (err) {
        pending.delete(key);
        clearTimeout(timer);
        reject(err);
      }
    });
  }

  function notify(method, params) {
    try {
      const message = { method };
      if (params !== undefined) message.params = params;
      sendRaw(message);
      return Promise.resolve();
    } catch (err) {
      return Promise.reject(err);
    }
  }

  function initialize(clientInfo) {
    if (initializePromise) return initializePromise;
    const info = normalizeClientInfo(clientInfo);
    initializePromise = (async () => {
      const result = await request('initialize', { clientInfo: info });
      await notify('initialized');
      return result;
    })().catch((err) => {
      initializePromise = null;
      throw err;
    });
    return initializePromise;
  }

  function onNotification(handler) {
    if (typeof handler !== 'function') throw new TypeError('onNotification(handler) requires a function');
    notificationHandlers.add(handler);
    return () => { notificationHandlers.delete(handler); };
  }

  function onClose(handler) {
    if (typeof handler !== 'function') throw new TypeError('onClose(handler) requires a function');
    closeHandlers.add(handler);
    return () => { closeHandlers.delete(handler); };
  }

  function rejectPending(err) {
    for (const [key, entry] of Array.from(pending.entries())) {
      pending.delete(key);
      clearTimeout(entry.timer);
      entry.reject(err);
    }
  }

  function handleTransportClosed(err) {
    if (transportClosed) return;
    transportClosed = true;
    if (!closing) closed = true;
    const reason = err instanceof Error ? err : new Error(String(err ?? 'codex app-server closed'));
    rejectPending(reason);
    if (!closing) {
      try { transport?.kill?.(); } catch (killErr) { log.debug(`[codex-rpc] transport cleanup failed (${describeError(killErr)})`); }
      notifyClose(reason);
    }
  }

  function notifyClose(err) {
    if (closeNotified) return;
    closeNotified = true;
    for (const handler of Array.from(closeHandlers)) {
      try {
        handler(err);
      } catch (handlerErr) {
        log.debug(`[codex-rpc] close handler failed (${describeError(handlerErr)})`);
      }
    }
  }

  function close() {
    if (closePromise) return closePromise;
    closing = true;
    closed = true;
    transportClosed = true;
    rejectPending(createClosedError());
    closePromise = (async () => {
      if (child) {
        try { child.stdin?.end?.(); } catch (err) { log.debug(`[codex-rpc] stdin close failed (${describeError(err)})`); }
        let exited = await waitForChildExit(child, config.closeTimeoutMs);
        if (!exited) {
          try { child.kill('SIGTERM'); } catch (err) { log.debug(`[codex-rpc] SIGTERM failed (${describeError(err)})`); }
          exited = await waitForChildExit(child, 750);
        }
        if (!exited) {
          try { child.kill('SIGKILL'); } catch (err) { log.debug(`[codex-rpc] SIGKILL failed (${describeError(err)})`); }
          await waitForChildExit(child, 750);
        }
      } else {
        try { transport?.stdin?.end?.(); } catch (err) { log.debug(`[codex-rpc] transport stdin close failed (${describeError(err)})`); }
        try { transport?.kill?.(); } catch (err) { log.debug(`[codex-rpc] transport kill failed (${describeError(err)})`); }
      }
      detachTransport();
      notifyClose(createClosedError());
    })();
    return closePromise;
  }

  function detachTransport() {
    if (!stdoutHandlers) return;
    const { stdout, onData, onEnd, onClose, onError } = stdoutHandlers;
    const remove = typeof stdout.off === 'function' ? stdout.off.bind(stdout) : stdout.removeListener?.bind(stdout);
    if (remove) {
      remove('data', onData);
      remove('end', onEnd);
      remove('close', onClose);
      remove('error', onError);
    }
    stdoutHandlers = null;
  }

  ensureStarted();

  return {
    request,
    notify,
    initialize,
    onNotification,
    onClose,
    close,
    dispose: close,
    isClosed: () => closed,
    get pid() { return child?.pid ?? null; },
    getStderrTail: () => stderrTail,
    get command() { return config.command; },
    get args() { return config.args.slice(); },
  };
}

function normalizeOptions(options) {
  const raw = options && typeof options === 'object' && !Array.isArray(options) ? options : {};
  const hasTransport = raw.transport && typeof raw.transport === 'object';
  const command = typeof raw.command === 'string' && raw.command.trim() ? raw.command.trim() : DEFAULT_COMMAND;
  const args = Array.isArray(raw.args)
    ? raw.args.map((item) => String(item))
    : (raw.command ? [] : DEFAULT_APP_SERVER_ARGS.slice());
  return {
    transport: hasTransport ? raw.transport : null,
    command,
    args,
    env: raw.env && typeof raw.env === 'object' ? raw.env : process.env,
    cwd: typeof raw.cwd === 'string' && raw.cwd.trim() ? raw.cwd.trim() : undefined,
    requestTimeoutMs: positiveInteger(raw.requestTimeoutMs, DEFAULT_REQUEST_TIMEOUT_MS),
    closeTimeoutMs: positiveInteger(raw.closeTimeoutMs, DEFAULT_CLOSE_TIMEOUT_MS),
    logger: createLogger(raw.logger),
    onServerRequest: typeof raw.onServerRequest === 'function' ? raw.onServerRequest : null,
  };
}

function normalizeClientInfo(value) {
  const raw = value && typeof value === 'object' && !Array.isArray(value) ? value : {};
  const source = raw.clientInfo && typeof raw.clientInfo === 'object' ? raw.clientInfo : raw;
  return {
    name: readString(source.name) ?? 'codex-taskhub-bridge',
    title: readString(source.title) ?? 'Codex TaskHub Bridge',
    version: readString(source.version) ?? '0.1.0',
  };
}

function createRpcError(error, method) {
  const message = typeof error?.message === 'string' ? error.message : 'unknown JSON-RPC error';
  const err = new Error(`${method} failed: ${message}`);
  err.name = 'CodexRpcError';
  err.code = error?.code ?? 'JSON_RPC_ERROR';
  err.data = error?.data;
  err.method = method;
  return err;
}

function createClosedError() {
  const err = new Error('codex rpc client is closed');
  err.name = 'CodexRpcClosedError';
  err.code = 'ECODEX_CLOSED';
  return err;
}

function waitForChildExit(proc, timeoutMs) {
  if (!proc) return Promise.resolve(true);
  if (proc.exitCode !== null || proc.signalCode !== null) return Promise.resolve(true);
  return new Promise((resolve) => {
    let settled = false;
    const finish = (value) => {
      if (settled) return;
      settled = true;
      clearTimeout(timer);
      proc.removeListener?.('exit', onExit);
      resolve(value);
    };
    const onExit = () => finish(true);
    const timer = setTimeout(() => finish(false), Math.max(1, timeoutMs));
    proc.once('exit', onExit);
  });
}

function positiveInteger(value, fallback) {
  return typeof value === 'number' && Number.isFinite(value) && value > 0 ? Math.floor(value) : fallback;
}

function readString(value) {
  if (typeof value !== 'string') return undefined;
  const trimmed = value.trim();
  return trimmed || undefined;
}

function lastLine(text) {
  const lines = String(text).trim().split(/\r?\n/);
  return lines[lines.length - 1] || '';
}

function describeError(err) {
  const code = err?.code ?? err?.name ?? 'Error';
  const message = typeof err?.message === 'string' ? err.message : '';
  return message ? `${code}: ${message}` : String(code);
}

function createLogger(logger) {
  const emit = (level, message) => {
    try {
      const fn = logger?.[level];
      if (typeof fn === 'function') fn.call(logger, message);
    } catch (err) { /* logging must never break the RPC client */ }
  };
  return {
    info: (message) => emit('info', message),
    warn: (message) => emit('warn', message),
    debug: (message) => emit('debug', message),
    error: (message) => emit('error', message),
  };
}

/**
 * Resolve cross-platform spawn command/args, handling Windows `.cmd`/`.bat` shims
 * (such as npm-installed `codex.cmd`) without breaking POSIX direct exec.
 */
export function resolveSpawnTarget(command, args = [], platform = process.platform, env = process.env, existsSync = fs.existsSync) {
  const cmd = String(command || '').trim() || DEFAULT_COMMAND;
  const argv = Array.isArray(args) ? args.map((a) => String(a)) : [];
  if (platform !== 'win32') {
    return { command: cmd, args: argv, shell: false };
  }
  const lower = cmd.toLowerCase();
  if (lower.endsWith('.cmd') || lower.endsWith('.bat')) {
    return { command: cmd, args: argv, shell: true };
  }
  if (lower.endsWith('.exe') || lower.endsWith('.com')) {
    return { command: cmd, args: argv, shell: false };
  }
  const hasSep = cmd.includes('\\') || cmd.includes('/');
  if (!hasSep) {
    const pathVar = env?.PATH || env?.Path || '';
    const dirs = pathVar.split(';').map((d) => d.trim()).filter(Boolean);
    for (const dir of dirs) {
      const exe = path.win32.join(dir, `${cmd}.exe`);
      if (existsSync(exe)) return { command: exe, args: argv, shell: false };
      const cmdFile = path.win32.join(dir, `${cmd}.cmd`);
      if (existsSync(cmdFile)) return { command: cmdFile, args: argv, shell: true };
      const batFile = path.win32.join(dir, `${cmd}.bat`);
      if (existsSync(batFile)) return { command: batFile, args: argv, shell: true };
    }
    return { command: cmd, args: argv, shell: true };
  }
  return { command: cmd, args: argv, shell: false };
}
