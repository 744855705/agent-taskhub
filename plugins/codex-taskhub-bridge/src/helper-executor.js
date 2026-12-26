/**
 * CodexHelperExecutor — Codex app-server implementation of the independent
 * HelperExecutor contract (one-shot readonly/test helper threads).
 *
 * Helper threads are tracked only in helperThreads and never touch the formal
 * task _sessions / session-state flow. Every helper thread is started with
 * sandbox=read-only and approvalPolicy=never.
 *
 * Runtime dependencies: Node >= 20 built-ins only.
 */
import {
  archiveHelperSession,
  buildHelperPrompt,
  formatHelperSessionTitle,
  isSensitivePath,
  normalizeHelperResult,
  validateHelperSessionArchiver,
} from '../../../packages/taskhub-executor-sdk/src/index.js';

const DEFAULT_EXECUTOR_ID = 'codex';
const DEFAULT_REQUEST_TIMEOUT_MS = 30_000;
const DEFAULT_INTERRUPT_TIMEOUT_MS = 2_000;
const DEFAULT_ARCHIVE_TIMEOUT_MS = 5_000;
const MAX_TEXT_CHARS = 32_000;
const AGENT_ITEM_TYPES = new Set(['agentMessage', 'agent_message', 'agent-message']);
const REASONING_ITEM_TYPES = new Set(['reasoning', 'thinking', 'thought', 'reasoningSummary', 'reasoning_summary']);
const COMMAND_ITEM_TYPES = new Set(['commandExecution', 'command_execution', 'exec_command', 'shell', 'shell_command', 'shellCommand', 'command']);
const COMMAND_TYPE_RE = /(command|exec|shell|terminal|bash)/i;
const WRITE_TYPE_RE = /(write|edit|delete|remove|create|rename|move|patch|apply)/i;
const SEARCH_TYPE_RE = /(search|grep|rg|glob|find|query|list|ls\b)/i;
const FILE_ITEM_RE = /(file|read|view|cat|open|stat|inspect|get|fetch|head|tail|diff|blob)/i;

/**
 * Codex implementation of the shared HelperSessionArchiver interface.
 * Archives completed helper threads via Codex app-server `thread/archive` (never deletes).
 */
export function createCodexHelperSessionArchiver(options = {}) {
  const source = options && typeof options === 'object' ? options : {};
  const resolveClient = typeof source.resolveClient === 'function' ? source.resolveClient : null;
  const timeoutMs = readPositiveInt(source.requestTimeoutMs, DEFAULT_ARCHIVE_TIMEOUT_MS);
  return {
    async archive(threadId) {
      const id = readString(threadId);
      if (!id || !resolveClient) return;
      const client = await resolveClient();
      if (!client || typeof client.request !== 'function') return;
      await withTimeout(client.request('thread/archive', { threadId: id }), timeoutMs);
    },
  };
}

/**
 * Create the Codex implementation of the independent HelperExecutor contract.
 *
 * @param {object} [options]
 * @param {string} [options.executorId] executor id reported to TaskHub, default codex
 * @param {() => (object|Promise<object>)} [options.getRpcClient] shared RPC client getter
 * @param {object} [options.rpcClient] directly injected JSON-RPC client
 * @param {number} [options.requestTimeoutMs] per-request timeout budget
 * @param {object} [options.logger] logger
 */
export class CodexHelperExecutor {
  constructor(options = {}) {
    const source = options && typeof options === 'object' && !Array.isArray(options) ? options : {};
    this.id = readString(source.executorId) ?? DEFAULT_EXECUTOR_ID;
    this.helperThreads = new Map();
    this._rpcClient = source.rpcClient && typeof source.rpcClient.request === 'function' ? source.rpcClient : null;
    this._getRpcClient = typeof source.getRpcClient === 'function' ? source.getRpcClient : null;
    this._requestTimeoutMs = readPositiveInt(source.requestTimeoutMs, DEFAULT_REQUEST_TIMEOUT_MS);
    this._log = normalizeLogger(source.logger);
    this.sessionArchiver = source.sessionArchiver
      ? validateHelperSessionArchiver(source.sessionArchiver)
      : createCodexHelperSessionArchiver({
        resolveClient: () => this._resolveClient(),
        requestTimeoutMs: Math.min(this._requestTimeoutMs, DEFAULT_ARCHIVE_TIMEOUT_MS),
      });
  }

  archiveSession(threadId, context = {}) {
    return archiveHelperSession(this.sessionArchiver, threadId, context, this._log);
  }

  isHelperThread(threadId) {
    return Boolean(threadId && this.helperThreads.has(threadId));
  }

  async dispose() {
    const records = Array.from(this.helperThreads.values());
    const pending = [];
    for (const record of records) {
      try {
        const result = record.cancel('helper executor disposed');
        if (result && typeof result.then === 'function') pending.push(result);
      } catch (err) {
        this._log.debug('[codex-taskhub-helper] dispose cancel failed (' + describeError(err) + ')');
      }
    }
    this.helperThreads.clear();
    await Promise.allSettled(pending);
  }

  async _resolveClient() {
    if (this._rpcClient) return this._rpcClient;
    if (this._getRpcClient) return await this._getRpcClient();
    throw new Error('codex helper executor has no rpc client');
  }

  async execute(request, context = {}) {
    const source = request && typeof request === 'object' && !Array.isArray(request) ? request : {};
    const helperContext = context && typeof context === 'object' ? context : {};
    const signal = helperContext.signal;
    const helperRequest = normalizeHelperRequest(source);
    if (signal && signal.aborted) {
      return helperErrorResult('cancelled', 'helper_cancelled', abortText(signal.reason) || 'helper cancelled');
    }
    const cwd = helperRequest.worktreePath || helperRequest.repoPath;
    if (!cwd) {
      return helperErrorResult('error', 'helper_runner_error', 'helper request requires worktreePath or repoPath');
    }
    let client;
    try {
      client = await this._resolveClient();
    } catch (err) {
      return helperErrorResult('error', 'helper_runner_error', 'codex rpc client unavailable: ' + describeError(err));
    }
    if (!client || typeof client.request !== 'function') {
      return helperErrorResult('error', 'helper_runner_error', 'codex rpc client unavailable');
    }

    const startedAt = Date.now();
    const transcript = [];
    const accessedFiles = [];
    const commands = [];
    const rawArtifacts = [];
    const usage = { inputTokens: 0, outputTokens: 0, cachedInputTokens: 0 };
    const assistantParts = new Map();
    const assistantOrder = [];
    const assistantFullSeen = new Map();
    const thinkingParts = [];
    const accessedSeen = new Set();
    const commandByRawId = new Map();
    const commandResultSeen = new Set();
    const commandPathsSeen = new Map();
    const fileOutputSeen = new Map();
    const rawArtifactsByRawId = new Map();
    let seq = 0;
    let rawCounter = 0;
    let threadId = '';
    let turnId = '';
    let settled = false;
    let outcome = { status: 'ok' };
    let resolveDone;
    const done = new Promise((resolve) => { resolveDone = resolve; });
    let interruptPromise = null;
    let interruptSentFor = '';
    let timeoutTimer = null;
    let unsubscribeNotifications = null;
    let unsubscribeClose = null;
    let abortListener = null;
    const log = this._log;

    const addTranscript = (event) => {
      seq += 1;
      transcript.push({ seq, timestamp: new Date().toISOString(), ...event });
    };

    const assembleOutput = () => {
      const messages = assistantOrder
        .map((key) => assistantParts.get(key) || '')
        .filter(Boolean);
      const answer = messages.length > 0 ? messages[messages.length - 1] : '';
      const intermediate = messages.length > 1 ? messages.slice(0, -1) : [];
      const thinking = [...thinkingParts, ...intermediate].filter(Boolean).join('\n\n---\n\n');
      return { answer, thinking };
    };

    const finish = (status, extra = {}) => {
      if (settled) return;
      settled = true;
      outcome = { status, ...extra };
      resolveDone();
    };

    const interruptTurn = () => {
      const activeTurnId = turnId;
      if (!threadId || !activeTurnId) return Promise.resolve();
      if (interruptSentFor === activeTurnId) return interruptPromise || Promise.resolve();
      interruptSentFor = activeTurnId;
      interruptPromise = (async () => {
        const budget = Math.min(this._requestTimeoutMs, DEFAULT_INTERRUPT_TIMEOUT_MS);
        try {
          await withTimeout(client.request('turn/interrupt', { threadId, turnId: activeTurnId }), budget);
        } catch (err) {
          log.debug('[codex-taskhub-helper] turn/interrupt failed (' + describeError(err) + ')');
        }
      })();
      return interruptPromise;
    };

    const cancelRun = (status, errorCode, errorMessage) => {
      if (settled) return Promise.resolve();
      settled = true;
      outcome = { status, errorCode, errorMessage };
      return interruptTurn().finally(() => resolveDone());
    };

    const onAbort = () => {
      void cancelRun('cancelled', 'helper_cancelled', abortText(signal && signal.reason) || 'helper cancelled');
    };

    const updateAssistant = (itemId, change) => {
      const key = itemId || '__default__';
      if (!assistantParts.has(key)) {
        assistantParts.set(key, '');
        assistantOrder.push(key);
      }
      if (typeof change.full === 'string' && change.full.length > 0) {
        assistantParts.set(key, change.full);
        if (assistantFullSeen.get(key) !== change.full) {
          assistantFullSeen.set(key, change.full);
          addTranscript({ type: 'assistant', text: change.full });
        }
        return;
      }
      if (typeof change.delta === 'string' && change.delta.length > 0) {
        assistantParts.set(key, (assistantParts.get(key) || '') + change.delta);
        addTranscript({ type: 'assistant_delta', text: change.delta });
      }
    };

    const addAccessedFile = (rawPath, options = {}) => {
      const resolved = resolveHelperPath(rawPath, helperRequest);
      if (!resolved.path) return null;
      const operation = options.operation || 'read';
      const rawId = options.rawId || '';
      const key = resolved.path + '|' + operation + '|' + rawId;
      if (accessedSeen.has(key)) return null;
      accessedSeen.add(key);
      const entry = { path: resolved.path, root: resolved.root, operation };
      if (rawId) entry.rawId = rawId;
      if (options.query) entry.query = options.query;
      if (options.lineStart > 0) entry.lineStart = options.lineStart;
      if (options.lineEnd > 0) entry.lineEnd = options.lineEnd;
      if (options.excerpt) entry.excerpt = options.excerpt;
      accessedFiles.push(entry);
      return entry;
    };

    const addRawArtifact = (rawId, kind, label, content) => {
      if (!content) return;
      const id = rawId || ('raw-' + (++rawCounter));
      const existing = rawArtifactsByRawId.get(id);
      if (existing) {
        existing.content = content;
        return;
      }
      const artifact = { id, kind, label, content };
      rawArtifactsByRawId.set(id, artifact);
      rawArtifacts.push(artifact);
    };

    const recordCommandItem = (item, params, method) => {
      const rawId = readString(item.id) ?? readString(params.itemId) ?? readString(params.item_id) ?? ('cmd-' + (++rawCounter));
      const commandText = extractCommandText(item);
      if (!commandText) return;
      let record = commandByRawId.get(rawId);
      if (!record) {
        record = { command: commandText, exitCode: 0, durationMs: 0, rawId };
        const cwdValue = readString(item.cwd);
        if (cwdValue) record.cwd = cwdValue;
        commandByRawId.set(rawId, record);
        commands.push(record);
        addTranscript({ type: 'tool_call', toolName: 'command', input: { command: commandText } });
      } else if (commandText !== record.command) {
        record.command = commandText;
      }
      const stdout = pickText(item, ['stdout']);
      const stderr = pickText(item, ['stderr']);
      const aggregated = pickText(item, ['aggregatedOutput', 'aggregated_output', 'output', 'result', 'text']);
      if (stdout) record.stdout = stdout;
      if (stderr) record.stderr = stderr;
      if (aggregated) record.output = aggregated;
      if (!stdout && aggregated) record.stdout = aggregated;
      const exitCandidate = item.exitCode ?? item.exit_code ?? item.code ?? item.status?.exitCode ?? item.status?.exit_code;
      if (exitCandidate !== undefined && exitCandidate !== null) {
        const exitCode = readInt(exitCandidate, NaN);
        if (Number.isFinite(exitCode)) record.exitCode = exitCode;
      } else if (typeof item.status === 'string') {
        if (/^(failed|error)$/i.test(item.status)) record.exitCode = 1;
        else if (/^(completed|success|succeeded|ok)$/i.test(item.status)) record.exitCode = 0;
      }
      const durationMs = readInt(item.durationMs ?? item.duration_ms, NaN);
      if (Number.isFinite(durationMs) && durationMs > 0) record.durationMs = durationMs;
      const commandOutput = aggregated || [stdout, stderr].filter(Boolean).join('\n');
      if (!commandResultSeen.has(rawId) && (commandOutput || method === 'item/completed')) {
        commandResultSeen.add(rawId);
        addTranscript({ type: 'tool_result', toolName: 'command', output: truncate(commandOutput, MAX_TEXT_CHARS) });
      }
      if (commandOutput) addRawArtifact(rawId, 'command', commandText, commandOutput);
      const extractedPaths = commandPathsSeen.get(rawId) || new Set();
      commandPathsSeen.set(rawId, extractedPaths);
      for (const extracted of extractCommandPaths(commandText)) {
        if (extractedPaths.has(extracted)) continue;
        extractedPaths.add(extracted);
        if (isSensitivePath(extracted)) continue;
        addAccessedFile(extracted, { operation: 'read', rawId, root: 'repo' });
      }
    };

    const recordFileItem = (item, params, method, itemType) => {
      const toolName = itemType || 'file';
      const rawPath = extractPathFromItem(item);
      if (!rawPath) {
        const genericOutput = extractItemText(item);
        if (genericOutput) addTranscript({ type: 'item', toolName, output: truncate(genericOutput, MAX_TEXT_CHARS) });
        return;
      }
      const resolved = resolveHelperPath(rawPath, helperRequest);
      const sensitive = isSensitivePath(rawPath) || isSensitivePath(resolved.path);
      const operation = operationForType(toolName, item);
      const rawId = readString(item.id) ?? readString(params.itemId) ?? readString(params.item_id) ?? ('file-' + (++rawCounter));
      const lineStart = readInt(item.startLine ?? item.start_line ?? item.lineStart ?? item.line_start, 0);
      const lineEnd = readInt(item.endLine ?? item.end_line ?? item.lineEnd ?? item.line_end, 0);
      const query = extractQuery(item, toolName);
      const output = extractItemText(item);
      const excerpt = sensitive ? '' : truncate(output, MAX_TEXT_CHARS);
      addAccessedFile(rawPath, { operation, rawId, query, lineStart, lineEnd, excerpt });
      const lastOutput = fileOutputSeen.get(rawId);
      const changed = output && output !== lastOutput;
      if (sensitive) {
        if (changed || method === 'item/completed') {
          fileOutputSeen.set(rawId, output);
          addTranscript({ type: 'tool_result', toolName, input: { path: rawPath }, output: '[redacted: sensitive path]' });
        }
        return;
      }
      if (changed) {
        fileOutputSeen.set(rawId, output);
        addTranscript({ type: 'tool_result', toolName, input: { path: rawPath, query: query || undefined }, output: truncate(output, MAX_TEXT_CHARS) });
        addRawArtifact(rawId, 'file', resolved.path || rawPath, output);
      }
    };

    const handleItemEvent = (method, params) => {
      const item = params.item && typeof params.item === 'object' ? params.item : null;
      if (!item) return;
      const itemType = readString(item.type) ?? readString(params.itemType) ?? '';
      if (REASONING_ITEM_TYPES.has(itemType) || /reason|think/i.test(itemType)) {
        const text = readText(item.text ?? item.summary ?? item.content ?? params.delta ?? item.delta);
        if (text) {
          thinkingParts.push(text);
          addTranscript({ type: 'thinking', text: truncate(text, MAX_TEXT_CHARS) });
        }
        return;
      }
      if (AGENT_ITEM_TYPES.has(itemType) || /agent[_-]?message/i.test(itemType)) {
        const itemId = readString(item.id) ?? readString(params.itemId) ?? readString(params.item_id) ?? '';
        if (method === 'item/delta') {
          const delta = readText(params.delta ?? item.delta);
          if (delta) updateAssistant(itemId, { delta });
        } else {
          const full = readText(item.text ?? item.content);
          if (full) updateAssistant(itemId, { full });
        }
        return;
      }
      if (COMMAND_ITEM_TYPES.has(itemType) || (itemType && COMMAND_TYPE_RE.test(itemType))) {
        recordCommandItem(item, params, method);
        return;
      }
      if (itemType && (SEARCH_TYPE_RE.test(itemType) || FILE_ITEM_RE.test(itemType) || WRITE_TYPE_RE.test(itemType) || extractPathFromItem(item))) {
        recordFileItem(item, params, method, itemType);
        return;
      }
      const genericOutput = extractItemText(item);
      if (genericOutput) addTranscript({ type: 'item', toolName: itemType || 'item', output: truncate(genericOutput, MAX_TEXT_CHARS) });
    };

    const handleTurnCompleted = (params) => {
      const turn = params.turn && typeof params.turn === 'object' ? params.turn : {};
      const status = (readString(turn.status) ?? readString(params.status) ?? '').toLowerCase();
      const parsedUsage = readUsage(turn.usage ?? params.usage);
      if (parsedUsage) {
        usage.inputTokens = parsedUsage.inputTokens;
        usage.outputTokens = parsedUsage.outputTokens;
        usage.cachedInputTokens = parsedUsage.cachedInputTokens;
      }
      const effectiveTurnId = extractTurnId(params);
      if (effectiveTurnId && !turnId) turnId = effectiveTurnId;
      addTranscript({ type: 'turn_end', text: status || 'completed' });
      const errorValue = turn.error ?? params.error ?? null;
      if (status === 'failed' || status === 'error' || (!status && errorValue)) {
        const message = summarizeError(errorValue) || 'codex turn failed';
        addTranscript({ type: 'error', text: truncate(message, 600) });
        finish('error', { errorCode: 'helper_runner_error', errorMessage: truncate(message, 600) });
        return;
      }
      if (status === 'interrupted' || status === 'cancelled' || status === 'canceled') {
        finish('cancelled', { errorCode: 'helper_cancelled', errorMessage: 'codex turn ' + status });
        return;
      }
      finish('ok');
    };

    const onNotification = (method, params) => {
      if (settled) return;
      const payload = params && typeof params === 'object' ? params : {};
      if (!notificationBelongsToRun(payload, threadId, turnId)) return;
      try {
        if (method === 'item/agentMessage/delta' || method === 'item/agent_message/delta') {
          const delta = readText(payload.delta);
          if (!delta) return;
          const itemId = readString(payload.itemId) ?? readString(payload.item_id) ?? readString(payload.item?.id) ?? '';
          updateAssistant(itemId, { delta });
          return;
        }
        if (method === 'item/started' || method === 'item/updated' || method === 'item/completed' || method === 'item/delta') {
          handleItemEvent(method, payload);
          return;
        }
        if (method === 'turn/started') {
          const startedTurnId = extractTurnId(payload);
          if (startedTurnId) turnId = startedTurnId;
          return;
        }
        if (method === 'turn/completed') {
          handleTurnCompleted(payload);
          return;
        }
        if (method === 'error') {
          if (payload.willRetry === true) return;
          const message = summarizeError(payload.error ?? payload.message ?? payload) || 'codex turn error';
          addTranscript({ type: 'error', text: truncate(message, 600) });
          finish('error', { errorCode: 'helper_runner_error', errorMessage: truncate(message, 600) });
        }
      } catch (err) {
        log.debug('[codex-taskhub-helper] notification handling failed (' + describeError(err) + ')');
      }
    };

    try {
      if (signal) {
        if (signal.aborted) onAbort();
        else {
          signal.addEventListener('abort', onAbort, { once: true });
          abortListener = () => signal.removeEventListener('abort', onAbort);
        }
      }
      const timeoutMs = helperRequest.timeoutMs > 0 ? Math.floor(helperRequest.timeoutMs) : 0;
      if (timeoutMs > 0 && !settled) {
        timeoutTimer = setTimeout(() => {
          void cancelRun('timeout', 'helper_timeout', 'helper timed out after ' + timeoutMs + 'ms');
        }, timeoutMs);
      }
      if (!settled) {
        const threadParams = { cwd, sandbox: 'read-only', approvalPolicy: 'never' };
        if (helperRequest.model) threadParams.model = helperRequest.model;
        if (helperRequest.modelProvider) threadParams.modelProvider = helperRequest.modelProvider;
        let threadResult = null;
        try {
          threadResult = await client.request('thread/start', threadParams);
        } catch (err) {
          finish('error', { errorCode: 'helper_runner_error', errorMessage: 'thread/start failed: ' + describeError(err) });
        }
        if (!settled) {
          threadId = extractThreadIdFromResult(threadResult);
          if (!threadId) {
            finish('error', { errorCode: 'helper_runner_error', errorMessage: 'thread/start returned no thread id' });
          }
        }
        if (threadId && !settled) {
          this.helperThreads.set(threadId, {
            threadId,
            runId: helperRequest.runId,
            startedAt,
            cancel: (message) => cancelRun('cancelled', 'helper_cancelled', message || 'helper cancelled'),
          });
          const title = formatHelperSessionTitle(helperRequest.kind, helperRequest.runId);
          void withTimeout(
            client.request('thread/name/set', { threadId, name: title }),
            Math.min(this._requestTimeoutMs, DEFAULT_INTERRUPT_TIMEOUT_MS),
          ).catch((err) => {
            log.debug('[codex-taskhub-helper] thread/name/set skipped (' + describeError(err) + ')');
          });
          if (typeof client.onNotification === 'function') {
            unsubscribeNotifications = client.onNotification(onNotification);
          }
          if (typeof client.onClose === 'function') {
            unsubscribeClose = client.onClose((err) => {
              if (settled) return;
              finish('error', { errorCode: 'helper_runner_error', errorMessage: 'codex rpc closed: ' + describeError(err) });
            });
          }
        }
        if (threadId && !settled) {
          const turnParams = {
            threadId,
            input: [{ type: 'text', text: buildHelperPrompt(helperRequest) }],
          };
          const effort = helperRequest.reasoningEffort;
          if (effort && effort !== 'default' && effort !== 'none') turnParams.effort = effort;
          try {
            const turnResult = await client.request('turn/start', turnParams);
            const startedTurnId = extractTurnIdFromResult(turnResult);
            if (startedTurnId) turnId = startedTurnId;
          } catch (err) {
            finish('error', { errorCode: 'helper_runner_error', errorMessage: 'turn/start failed: ' + describeError(err) });
          }
        }
        if (settled && (outcome.status === 'cancelled' || outcome.status === 'timeout')) await interruptTurn();
        await done;
      } else {
        await done;
      }
    } finally {
      if (abortListener) {
        try { abortListener(); } catch (err) { log.debug('[codex-taskhub-helper] abort listener disposal failed (' + describeError(err) + ')'); }
      }
      if (timeoutTimer) clearTimeout(timeoutTimer);
      if (unsubscribeNotifications) {
        try { unsubscribeNotifications(); } catch (err) { log.debug('[codex-taskhub-helper] notification disposal failed (' + describeError(err) + ')'); }
      }
      if (unsubscribeClose) {
        try { unsubscribeClose(); } catch (err) { log.debug('[codex-taskhub-helper] close disposal failed (' + describeError(err) + ')'); }
      }
      if (threadId) {
        this.helperThreads.delete(threadId);
        // Fire-and-forget best-effort archive so slow/unsupported thread/archive never delays helper result delivery.
        void this.archiveSession(threadId, {
          runId: helperRequest.runId,
          kind: helperRequest.kind,
          status: outcome.status,
        });
      }
    }

    const assembled = assembleOutput();
    return normalizeHelperResult({
      status: outcome.status,
      answer: assembled.answer,
      thinking: assembled.thinking,
      transcript,
      accessedFiles,
      commands,
      rawArtifacts,
      usage: {
        inputTokens: usage.inputTokens,
        outputTokens: usage.outputTokens,
        cachedInputTokens: usage.cachedInputTokens,
        elapsedMs: Date.now() - startedAt,
      },
      errorCode: outcome.errorCode,
      errorMessage: outcome.errorMessage,
    });
  }
}

export function createCodexHelperExecutor(options = {}) {
  return new CodexHelperExecutor(options);
}

function helperErrorResult(status, errorCode, errorMessage) {
  return normalizeHelperResult({ status, answer: '', errorCode, errorMessage });
}

function normalizeHelperRequest(source) {
  const model = readString(source.model) ?? readString(source.modelId) ?? readString(source.model_id) ?? '';
  const provider = readString(source.modelProvider) ?? readString(source.model_provider) ?? readString(source.provider) ?? '';
  const timeoutSec = readPositiveNumber(source.timeoutSec ?? source.timeout_sec);
  const timeoutMsRaw = readPositiveNumber(source.timeoutMs ?? source.timeout_ms);
  return {
    ...source,
    runId: readString(source.runId) ?? readString(source.run_id) ?? '',
    kind: readString(source.kind) ?? 'inspect',
    execMode: (readString(source.execMode) ?? readString(source.exec_mode)) === 'test' ? 'test' : 'readonly',
    prompt: typeof source.prompt === 'string' ? source.prompt : readText(source.prompt),
    repoPath: readString(source.repoPath) ?? readString(source.repo_path) ?? '',
    worktreePath: readString(source.worktreePath) ?? readString(source.worktree_path) ?? '',
    model,
    modelId: model,
    provider,
    modelProvider: provider,
    reasoningEffort: readString(source.reasoningEffort) ?? readString(source.reasoning_effort) ?? '',
    contextPaths: readStringList(source.contextPaths ?? source.context_paths ?? source.focusPaths ?? source.focus_paths),
    testCommands: readStringList(source.testCommands ?? source.test_commands),
    timeoutMs: timeoutMsRaw ?? (timeoutSec ? Math.floor(timeoutSec * 1000) : 0),
  };
}

function notificationBelongsToRun(payload, threadId, turnId) {
  const notifThreadId = extractThreadId(payload);
  if (notifThreadId) return Boolean(threadId) && notifThreadId === threadId;
  const notifTurnId = extractTurnId(payload);
  if (notifTurnId && turnId) return notifTurnId === turnId;
  return false;
}

function extractThreadIdFromResult(result) {
  return readString(result?.thread?.id)
    ?? readString(result?.threadId)
    ?? readString(result?.thread_id)
    ?? readString(result?.id);
}

function extractTurnIdFromResult(result) {
  return readString(result?.turn?.id)
    ?? readString(result?.turnId)
    ?? readString(result?.turn_id)
    ?? readString(result?.id);
}

function extractThreadId(params) {
  return readString(params?.threadId)
    ?? readString(params?.thread_id)
    ?? readString(params?.thread?.id)
    ?? readString(params?.turn?.threadId)
    ?? readString(params?.turn?.thread_id);
}

function extractTurnId(params) {
  return readString(params?.turnId)
    ?? readString(params?.turn_id)
    ?? readString(params?.turn?.id)
    ?? readString(params?.item?.turnId)
    ?? readString(params?.item?.turn_id);
}

function extractCommandText(item) {
  return readString(item.command)
    ?? readString(item.cmd)
    ?? readString(item.commandLine)
    ?? readString(item.command_line)
    ?? readString(item.script)
    ?? readString(item.shellCommand)
    ?? readString(item.shell_command)
    ?? readString(item.exec?.command)
    ?? readString(item.input?.command)
    ?? '';
}

function extractPathFromItem(item) {
  if (!item || typeof item !== 'object') return '';
  const candidates = [
    item.path, item.file, item.filePath, item.file_path, item.filename, item.target,
    item.args?.path, item.args?.file, item.arguments?.path, item.arguments?.file,
    item.input?.path, item.input?.file, item.input?.file_path,
  ];
  for (const candidate of candidates) {
    const value = readString(candidate);
    if (value) return value;
  }
  return '';
}

function extractQuery(item, toolName) {
  if (!item || typeof item !== 'object') return '';
  if (!/grep|rg|search|query|glob|find/i.test(String(toolName || item.type || ''))) return '';
  return readString(item.pattern)
    ?? readString(item.query)
    ?? readString(item.regex)
    ?? readString(item.glob)
    ?? readString(item.search)
    ?? readString(item.args?.pattern)
    ?? readString(item.args?.query)
    ?? readString(item.input?.pattern)
    ?? readString(item.input?.query)
    ?? '';
}

function extractItemText(item) {
  if (!item || typeof item !== 'object') return readText(item);
  for (const key of ['output', 'aggregatedOutput', 'aggregated_output', 'result', 'content', 'text', 'stdout', 'stderr']) {
    const value = pickText(item, [key]);
    if (value) return value;
  }
  return '';
}

function operationForType(toolName, item) {
  const name = String(toolName || '');
  if (WRITE_TYPE_RE.test(name)) return 'write';
  if (/grep|rg|search|query|find/i.test(name)) return 'search';
  if (/glob|list|ls\b|dir/i.test(name)) return 'list';
  if (readString(item?.operation)) return readString(item.operation);
  return 'read';
}

function resolveHelperPath(rawPath, request) {
  const resolved = { path: '', root: 'repo' };
  if (!rawPath) return resolved;
  let normalized = String(rawPath).replace(/\\/g, '/');
  const worktreeBase = request.worktreePath ? String(request.worktreePath).replace(/\\/g, '/').replace(/\/+$/, '') : '';
  const repoBase = request.repoPath ? String(request.repoPath).replace(/\\/g, '/').replace(/\/+$/, '') : '';
  if (worktreeBase && normalized.startsWith(worktreeBase + '/')) {
    resolved.root = 'worktree';
    normalized = normalized.slice(worktreeBase.length + 1);
  } else if (repoBase && normalized.startsWith(repoBase + '/')) {
    resolved.root = 'repo';
    normalized = normalized.slice(repoBase.length + 1);
  }
  normalized = normalized.replace(/^\.\//, '');
  resolved.path = normalized;
  return resolved;
}

function extractCommandPaths(command) {
  const text = readText(command);
  if (!text) return [];
  const tokens = text.match(/"[^"]*"|'[^']*'|[^\s;&|<>()]+/g) || [];
  const paths = [];
  const seen = new Set();
  for (const rawToken of tokens) {
    let token = rawToken.replace(/^["']|["']$/g, '');
    token = token.replace(/^[<>]+/, '').replace(/[<>]+$/, '');
    if (!token || token.startsWith('-')) continue;
    if (token.includes('://')) continue;
    if (/^[A-Za-z]$/.test(token)) continue;
    token = token.replace(/:\d+(?::\d+)?$/, '');
    if (!token || token.includes('$')) continue;
    if (token.includes('...') || token.includes('*')) continue;
    const looksPath = token.includes('/') || /\.[A-Za-z0-9]+$/.test(token);
    if (!looksPath) continue;
    if (token === '.' || token === '..' || token === '/' || token === './') continue;
    const normalized = token.replace(/^\.\//, '');
    if (!normalized || seen.has(normalized)) continue;
    seen.add(normalized);
    paths.push(normalized);
  }
  return paths;
}

function readUsage(rawUsage) {
  if (!rawUsage || typeof rawUsage !== 'object') return null;
  return {
    inputTokens: readInt(rawUsage.inputTokens ?? rawUsage.input_tokens ?? rawUsage.prompt_tokens, 0),
    outputTokens: readInt(rawUsage.outputTokens ?? rawUsage.output_tokens ?? rawUsage.completion_tokens, 0),
    cachedInputTokens: readInt(rawUsage.cachedInputTokens ?? rawUsage.cached_input_tokens ?? rawUsage.cache_read_input_tokens, 0),
  };
}

function pickText(object, keys) {
  if (!object || typeof object !== 'object') return '';
  for (const key of keys) {
    const value = readText(object[key]);
    if (value) return value;
  }
  return '';
}

function truncate(value, max) {
  const text = typeof value === 'string' ? value : String(value ?? '');
  if (text.length <= max) return text;
  return text.slice(0, max);
}

function summarizeError(value) {
  if (typeof value === 'string') return value.trim();
  if (value && typeof value === 'object') {
    const parts = [
      readString(value.code),
      readString(value.name),
      readString(value.message),
      readString(value.detail),
    ].filter(Boolean);
    if (parts.length) return parts.join(': ');
    try {
      const encoded = JSON.stringify(value);
      return encoded && encoded !== '{}' ? encoded : '';
    } catch (err) {
      return '';
    }
  }
  return readText(value);
}

function abortText(reason) {
  if (typeof reason === 'string') return reason.trim();
  if (reason && typeof reason === 'object' && typeof reason.message === 'string') return reason.message.trim();
  return '';
}

function describeError(err) {
  const code = err?.code ?? err?.name ?? 'Error';
  const message = typeof err?.message === 'string' ? err.message : '';
  return message ? code + ': ' + message : String(code);
}

async function withTimeout(promise, timeoutMs) {
  let timer;
  try {
    return await Promise.race([
      Promise.resolve(promise),
      new Promise((_, reject) => {
        timer = setTimeout(() => reject(new Error('timeout after ' + timeoutMs + 'ms')), timeoutMs);
        if (timer && typeof timer.unref === 'function') timer.unref();
      }),
    ]);
  } finally {
    if (timer) clearTimeout(timer);
  }
}

function readString(value) {
  if (typeof value !== 'string') return undefined;
  const trimmed = value.trim();
  return trimmed || undefined;
}

function readText(value) {
  if (typeof value === 'string') return value;
  if (value === null || value === undefined) return '';
  if (typeof value === 'number' || typeof value === 'boolean') return String(value);
  return '';
}

function readInt(value, fallback) {
  if (typeof value === 'number' && Number.isFinite(value)) return Math.trunc(value);
  if (typeof value === 'string' && value.trim()) {
    const parsed = Number(value);
    if (Number.isFinite(parsed)) return Math.trunc(parsed);
  }
  return fallback;
}

function readPositiveInt(value, fallback) {
  const parsed = readPositiveNumber(value);
  return parsed === undefined ? fallback : Math.floor(parsed);
}

function readPositiveNumber(value) {
  if (typeof value === 'number' && Number.isFinite(value) && value > 0) return value;
  if (typeof value === 'string' && value.trim()) {
    const parsed = Number(value);
    if (Number.isFinite(parsed) && parsed > 0) return parsed;
  }
  return undefined;
}

function readStringList(value) {
  if (!Array.isArray(value)) return [];
  const seen = new Set();
  const out = [];
  for (const entry of value) {
    const text = readString(entry);
    if (!text || seen.has(text)) continue;
    seen.add(text);
    out.push(text);
  }
  return out;
}

function normalizeLogger(logger) {
  const emit = (level, message) => {
    try {
      const fn = logger && logger[level];
      if (typeof fn === 'function') fn.call(logger, message);
    } catch (err) { /* logging must never break the helper */ }
  };
  return {
    info: (message) => emit('info', message),
    warn: (message) => emit('warn', message),
    debug: (message) => emit('debug', message),
    error: (message) => emit('error', message),
  };
}
