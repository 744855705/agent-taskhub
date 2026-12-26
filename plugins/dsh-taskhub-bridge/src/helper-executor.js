/**
 * DSHHelperExecutor — DeepSeek Harness implementation of the independent
 * HelperExecutor contract (one-shot readonly/test helper sessions).
 *
 * Helper sessions are tracked only in helperSessions and never touch the formal
 * task managedSessions/telemetry flow. Host services are resolved softly so the
 * plugin stays compatible with Cordis strict proxies.
 *
 * Runtime dependencies: Node >= 20 built-ins only.
 */
import { randomUUID } from 'node:crypto';

import {
  archiveHelperSession,
  buildHelperPrompt,
  formatHelperSessionTitle,
  isSensitivePath,
  normalizeHelperResult,
  validateHelperSessionArchiver,
} from '../../../packages/taskhub-executor-sdk/src/index.js';

import {
  applySessionLocalModel,
  createLogger,
  describeError,
  extractSessionId,
  readString,
  renameSession,
  resolveLaunchWorkspace,
  resolveSessionHandle,
  setPermissionPreset,
  softService,
  summarizeError,
  truncateText,
} from './index.js';

const HELPER_CLIENT_TZ = 'Asia/Shanghai';
const HELPER_WRITE_TOOL_RE = /(write|edit|delete|remove|create|rename|move|copy|mkdir|rmdir|chmod|chown|truncate|append|replace|insert|patch|apply|commit|push|pull|merge|rebase|reset|checkout|stash|restore|clean|install|uninstall|save|upload|unlink|touch)/i;
const HELPER_COMMAND_TOOL_RE = /(bash|shell|exec|command|terminal|cmd|powershell|subprocess)/i;
const HELPER_READ_TOOL_RE = /(read|view|cat|grep|rg|glob|search|list|ls|find|stat|inspect|open|head|tail|show|status|log|diff|history|blame|fetch|get|tree)/i;
const HELPER_CODE_TOOL_RE = /^(?:run_code|eval_code|execute_code|code_exec|code)$/i;
const HELPER_TEST_COMMAND_RE = /(?:^|\s)(?:node\s+--test|node\s+(?:\.?\/)?scripts\/test[\w.-]*|npm\s+(?:test|run\s+test)|pnpm\s+(?:test|run\s+test)|yarn\s+(?:test|run\s+test)|npx\s+(?:vitest|jest|mocha)|go\s+test|pytest|py\.test|python3?\s+-m\s+(?:pytest|unittest)|cargo\s+test|make\s+test|mvn\s+test|gradle\s+test|vitest|jest|ctest|bats|bash\s+(?:\.?\/)?scripts\/test[\w.-]*)(?:\s|$)/i;
const HELPER_SAFE_COMMAND_SEGMENT_RE = /^(?:git\s+(?:status|log|diff|show|rev-parse|branch|ls-files)|ls|cat|head|tail|grep|rg|find|wc|pwd|echo|true|sleep)\b/i;
const HELPER_MUTATING_COMMAND_RE = /(^|[^0-9])>{1,2}\s*[^&\s]|\b(?:sed\s+-i|rm\s|rmdir\s|mv\s|cp\s|tee\s|chmod\s|chown\s|mkdir\s|touch\s|truncate\s|dd\s|git\s+(?:commit|push|reset|checkout|clean|merge|rebase|stash))\b/i;
const HELPER_SENSITIVE_COMMAND_RE = /(?:^|\s)['"]?(?:\S*\.env(?:\.\S*)?|\S*\.(?:key|pem|token))['"]?(?=\s|$)|(?:^|\/)(?:\.ssh|\.aws|\.gnupg)(?:\/|$)/i;

/**
 * DeepSeek Harness implementation of the shared HelperSessionArchiver interface.
 * Archives completed helper sessions via host workspaceRegistry (never deletes).
 */
export function createDSHHelperSessionArchiver(options = {}) {
  const source = options && typeof options === 'object' ? options : {};
  const ctx = source.ctx;
  const log = source.log ?? createLogger(ctx);
  return {
    async archive(sessionId) {
      const id = readString(sessionId);
      if (!id) return;
      const workspaceRegistry = softService(ctx, 'workspaceRegistry', log);
      if (typeof workspaceRegistry?.archiveSession === 'function') {
        await workspaceRegistry.archiveSession(id, { stopActivity: true });
        return;
      }
      const workspaceController = softService(ctx, 'workspaceController', log);
      if (typeof workspaceController?.archiveSession === 'function') {
        await workspaceController.archiveSession({ sessionId: id, stopActivity: true });
        return;
      }
      const sessionController = softService(ctx, 'sessionController', log);
      if (typeof sessionController?.archive === 'function') {
        await sessionController.archive({ sessionId: id });
        return;
      }
      const sessions = softService(ctx, 'sessions', log);
      if (typeof sessions?.archive === 'function') {
        await sessions.archive(id);
      }
    },
  };
}

export class DSHHelperExecutor {
  constructor(options = {}) {
    const source = options && typeof options === 'object' ? options : {};
    this.id = readString(source.executorId) ?? 'dsh';
    this._ctx = source.ctx;
    this._log = source.log ?? createLogger(source.ctx);
    this._lifetimeSignal = source.lifetimeSignal ?? null;
    this.sessionArchiver = source.sessionArchiver
      ? validateHelperSessionArchiver(source.sessionArchiver)
      : createDSHHelperSessionArchiver({ ctx: this._ctx, log: this._log });
    this.helperSessions = new Map();
  }

  archiveSession(sessionId, context = {}) {
    return archiveHelperSession(this.sessionArchiver, sessionId, context, this._log);
  }

  isHelperSession(sessionId) {
    const id = readString(sessionId);
    return Boolean(id && this.helperSessions.has(id));
  }

  handleApprovalRequest(approvalRequest) {
    const sessionId = helperSessionIdFromRequest(approvalRequest);
    if (!sessionId) return undefined;
    const session = this.helperSessions.get(sessionId);
    if (!session) return undefined;
    const callId = readString(approvalRequest?.callId) ?? readString(approvalRequest?.call_id) ?? '';
    const pending = callId && session.pendingByCallId ? session.pendingByCallId.get(callId) : null;
    return helperDecideApproval(session.execMode, approvalRequest, pending);
  }

  handleQuestionRequest(questionRequest) {
    const sessionId = helperSessionIdFromRequest(questionRequest);
    if (!sessionId || !this.helperSessions.has(sessionId)) return undefined;
    // Helper sessions never open host modals or post TaskHub questions.
    return { answers: [] };
  }

  dispose() {
    const sessions = Array.from(this.helperSessions.values());
    for (const session of sessions) {
      try {
        if (typeof session.disposeRun === 'function') session.disposeRun();
      } catch (err) {
        this._log.debug('[taskhub-helper] dispose run failed (' + describeError(err) + ')');
      }
    }
    this.helperSessions.clear();
  }

  async execute(request, context = {}) {
    const source = request && typeof request === 'object' && !Array.isArray(request) ? request : {};
    const helperContext = context && typeof context === 'object' ? context : {};
    const signal = helperContext.signal;
    const execModeRaw = readString(source.execMode) ?? readString(source.exec_mode);
    const execMode = execModeRaw === 'test' ? 'test' : 'readonly';
    const kind = readString(source.kind) ?? 'inspect';
    const helperRequest = helperNormalizeRequest(source, kind, execMode);
    if (signal && signal.aborted) {
      return normalizeHelperResult({
        status: 'cancelled',
        answer: '',
        errorCode: 'helper_cancelled',
        errorMessage: helperAbortText(signal.reason) || 'helper cancelled',
      });
    }
    const targetPath = helperRequest.repoPath || helperRequest.worktreePath;
    if (!targetPath) return helperErrorResult('helper_runner_error', 'helper request requires repoPath or worktreePath');
    const sessionController = softService(this._ctx, 'sessionController', this._log);
    if (typeof sessionController?.create !== 'function') {
      return helperErrorResult('helper_runner_error', 'host sessionController.create unavailable');
    }
    const workspaceRegistry = softService(this._ctx, 'workspaceRegistry', this._log);
    let workspace = null;
    try {
      workspace = await resolveLaunchWorkspace(workspaceRegistry, targetPath, this._log);
    } catch (err) {
      return helperErrorResult('helper_runner_error', 'resolve helper workspace failed: ' + describeError(err));
    }
    if (!workspace) return helperErrorResult('helper_runner_error', 'unable to resolve helper workspace');
    let created;
    try {
      created = await sessionController.create({ workspaceId: workspace.id });
    } catch (err) {
      return helperErrorResult('helper_runner_error', 'create helper session failed: ' + describeError(err));
    }
    const sessionId = readString(created?.sessionId);
    if (!sessionId) return helperErrorResult('helper_runner_error', 'host returned no helper sessionId');
    const log = this._log;
    const session = resolveSessionHandle(this._ctx, sessionId, log);
    // Helper sessions force workspace-write + ask so approvals are intercepted; never danger-full-access.
    setPermissionPreset(this._ctx, session, 'workspace-write', log);
    renameSession(this._ctx, session, formatHelperSessionTitle(kind, helperRequest.runId), log);

    const startedAt = Date.now();
    const disposers = [];
    const pendingCalls = [];
    const pendingByCallId = new Map();
    const transcript = [];
    const accessedFiles = [];
    const commands = [];
    const rawArtifacts = [];
    const assistantMessages = [];
    const thinkingParts = [];
    const usage = { inputTokens: 0, outputTokens: 0, cachedInputTokens: 0 };
    let usageFromMessages = false;
    let seq = 0;
    let rawCounter = 0;
    let settled = false;
    let promptStarted = false;
    let timeoutTimer = null;
    let resolveDone;
    const done = new Promise((resolve) => { resolveDone = resolve; });
    let outcome = { status: 'ok' };

    const cancelHost = () => {
      try {
        if (typeof sessionController.cancel === 'function') {
          const result = sessionController.cancel({ sessionId });
          if (result && typeof result.catch === 'function') {
            result.catch((err) => log.debug('[taskhub-helper] cancel helper session failed (' + describeError(err) + ')'));
          }
        }
      } catch (err) {
        log.debug('[taskhub-helper] cancel helper session failed (' + describeError(err) + ')');
      }
    };
    const addTranscript = (event) => {
      seq += 1;
      transcript.push({ seq, timestamp: new Date().toISOString(), ...event });
    };
    const finish = (status, extra = {}) => {
      if (settled) return;
      settled = true;
      outcome = { status, ...extra };
      resolveDone();
    };
    const record = {
      sessionId,
      runId: helperRequest.runId,
      kind,
      execMode,
      startedAt,
      pendingByCallId,
      disposeRun: () => {
        if (settled) return;
        cancelHost();
        this.helperSessions.delete(sessionId);
        finish('cancelled', { errorCode: 'helper_cancelled', errorMessage: 'helper executor disposed' });
      },
    };
    this.helperSessions.set(sessionId, record);

    const onAbort = () => {
      if (settled) return;
      cancelHost();
      this.helperSessions.delete(sessionId);
      finish('cancelled', {
        errorCode: 'helper_cancelled',
        errorMessage: helperAbortText(signal?.reason) || 'helper cancelled',
      });
    };
    const onLifetimeAbort = () => {
      if (settled) return;
      cancelHost();
      this.helperSessions.delete(sessionId);
      finish('cancelled', { errorCode: 'helper_cancelled', errorMessage: 'bridge disposed' });
    };

    const matchesSession = (sessionLike, maybeEvent) => helperSessionIdFromEvent(sessionLike, maybeEvent) === sessionId;

    const recordToolCall = (pending) => {
      const parsedInput = helperParseToolInput(pending.input);
      pending.parsedInput = parsedInput;
      pending.commands = [];
      pending.accessedFiles = [];

      if (helperIsCodeTool(pending.toolName)) {
        const codeText = typeof parsedInput === 'object' && parsedInput !== null
          ? (readString(parsedInput.code) ?? readString(parsedInput.script) ?? '')
          : (typeof parsedInput === 'string' ? parsedInput : '');
        const innerCalls = helperExtractCodeCalls(codeText);
        for (const inner of innerCalls) {
          if (helperIsWriteTool(inner.name)) {
            pending.isWrite = true;
            continue;
          }
          if (helperIsCommandTool(inner.name)) {
            pending.isCommand = true;
            const cmdText = helperExtractCommand(inner.args);
            const cmdCwd = readString(inner.args?.workdir) ?? readString(inner.args?.cwd) ?? (helperRequest.worktreePath || helperRequest.repoPath || '');
            if (cmdText && HELPER_SENSITIVE_COMMAND_RE.test(cmdText)) pending.sensitive = true;
            if (cmdText) {
              const cmdRecord = {
                command: cmdText,
                cwd: cmdCwd,
                exitCode: 0,
                durationMs: 0,
                rawId: pending.rawId,
              };
              commands.push(cmdRecord);
              pending.commands.push(cmdRecord);
              if (!pending.command) pending.command = cmdRecord;
            }
            continue;
          }
          const innerPath = helperExtractPath(inner.args);
          const resolved = helperResolvePath(innerPath, helperRequest);
          const innerSensitive = Boolean(innerPath && isSensitivePath(innerPath))
            || Boolean(resolved.path && isSensitivePath(resolved.path));
          if (innerSensitive) {
            pending.sensitive = true;
            continue;
          }
          if (!innerPath) continue;
          pending.isRead = true;
          const entry = {
            path: resolved.path,
            root: resolved.root,
            operation: helperOperationForTool(inner.name),
            rawId: pending.rawId,
          };
          const range = helperExtractLineRange(inner.args);
          if (range.lineStart > 0) entry.lineStart = range.lineStart;
          if (range.lineEnd > 0) entry.lineEnd = range.lineEnd;
          const query = helperExtractQuery(inner.args, inner.name);
          if (query) entry.query = query;
          accessedFiles.push(entry);
          pending.accessedFiles.push(entry);
          if (!pending.path) {
            pending.path = resolved.path;
            pending.root = resolved.root;
            pending.cwd = resolved.cwd;
            pending.accessedFile = entry;
          }
        }
        return;
      }

      const rawPath = helperExtractPath(parsedInput);
      const resolved = helperResolvePath(rawPath, helperRequest);
      pending.path = resolved.path;
      pending.root = resolved.root;
      pending.cwd = resolved.cwd;
      pending.sensitive = Boolean(rawPath && isSensitivePath(rawPath))
        || Boolean(resolved.path && isSensitivePath(resolved.path));
      if (pending.isCommand) {
        const command = helperExtractCommand(parsedInput);
        if (command && HELPER_SENSITIVE_COMMAND_RE.test(command)) pending.sensitive = true;
        pending.command = {
          command: command || pending.toolName,
          cwd: resolved.cwd,
          exitCode: 0,
          durationMs: 0,
          rawId: pending.rawId,
        };
        commands.push(pending.command);
        pending.commands.push(pending.command);
        return;
      }
      if (pending.sensitive || !rawPath) return;
      const operation = helperOperationForTool(pending.toolName);
      const entry = {
        path: resolved.path,
        root: resolved.root,
        operation,
        rawId: pending.rawId,
      };
      const range = helperExtractLineRange(parsedInput);
      if (range.lineStart > 0) entry.lineStart = range.lineStart;
      if (range.lineEnd > 0) entry.lineEnd = range.lineEnd;
      const query = helperExtractQuery(parsedInput, pending.toolName);
      if (query) entry.query = query;
      accessedFiles.push(entry);
      pending.accessedFiles.push(entry);
      pending.accessedFile = entry;
    };

    const recordToolResult = (data) => {
      const resultToolName = helperToolName(data);
      const callId = readString(data?.message?.toolCallId)
        ?? readString(data?.message?.tool_call_id)
        ?? readString(data?.callId)
        ?? readString(data?.call_id)
        ?? readString(data?.id)
        ?? '';
      let pending = callId ? pendingByCallId.get(callId) ?? null : null;
      if (pending) {
        pendingByCallId.delete(callId);
        pending.resolved = true;
        const index = pendingCalls.indexOf(pending);
        if (index >= 0) pendingCalls.splice(index, 1);
      } else {
        const index = pendingCalls.findIndex((entry) => !entry.resolved && (!resultToolName || entry.toolName === resultToolName));
        if (index >= 0) pending = pendingCalls.splice(index, 1)[0];
      }
      const outputText = helperExtractOutputText(data);
      if (!pending) {
        if (outputText) addTranscript({ type: 'tool_result', toolName: resultToolName || 'tool', output: outputText });
        return;
      }
      pending.resolved = true;
      if (pending.sensitive) {
        addTranscript({ type: 'tool_result', toolName: pending.toolName, output: '[redacted: sensitive path]' });
        return;
      }
      const stdout = helperReadText(data?.stdout);
      const stderr = helperReadText(data?.stderr);
      const resultOutput = outputText || [stdout, stderr].filter(Boolean).join('\n');
      const isError = data?.message?.isError === true || data?.isError === true || Boolean(data?.error);
      if (pending.isCommand && pending.commands && pending.commands.length > 0) {
        const parsedExitCode = helperInferExitCode(data, resultOutput, isError);
        const durationMs = helperReadInt(data?.durationMs ?? data?.duration_ms ?? data?.meta?.durationMs, 0);
        for (const cmd of pending.commands) {
          cmd.exitCode = parsedExitCode;
          if (durationMs > 0) cmd.durationMs = durationMs;
          if (stdout) cmd.stdout = stdout;
          if (stderr) cmd.stderr = stderr;
          if (resultOutput) cmd.output = resultOutput;
        }
      }
      addTranscript({ type: 'tool_result', toolName: pending.toolName, output: resultOutput });
      if (resultOutput) {
        const label = pending.isCommand
          ? (pending.command?.command ?? pending.toolName)
          : (pending.path || (typeof pending.parsedInput === 'object' ? readString(pending.parsedInput?.description) : '') || pending.toolName);
        rawArtifacts.push({
          id: pending.rawId,
          kind: pending.isCommand ? 'command' : pending.isRead ? 'file' : 'tool',
          label,
          content: resultOutput,
        });
      }
    };

    const accumulateUsage = (rawUsage) => {
      const parsed = helperReadUsage(rawUsage);
      if (!parsed) return;
      if (parsed.inputTokens === 0 && parsed.outputTokens === 0 && parsed.cachedInputTokens === 0) return;
      usageFromMessages = true;
      usage.inputTokens += parsed.inputTokens;
      usage.outputTokens += parsed.outputTokens;
      usage.cachedInputTokens += parsed.cachedInputTokens;
    };

    const captureUsage = (rawUsage) => {
      const parsed = helperReadUsage(rawUsage);
      if (!parsed) return;
      if (usageFromMessages) return;
      usage.inputTokens = parsed.inputTokens;
      usage.outputTokens = parsed.outputTokens;
      usage.cachedInputTokens = parsed.cachedInputTokens;
    };

    const onSessionEvent = (sessionLike, maybeEvent) => {
      if (settled || !matchesSession(sessionLike, maybeEvent)) return;
      const event = maybeEvent && typeof maybeEvent === 'object' ? maybeEvent : sessionLike;
      if (!event || typeof event !== 'object') return;
      const type = readString(event.type);
      const data = event.data && typeof event.data === 'object' ? event.data : event;
      if (type === 'assistant/message') {
        const split = helperSplitAssistantContent(data?.message?.content ?? data?.content ?? data?.text ?? event.content);
        if (split.thinking) {
          thinkingParts.push(split.thinking);
          addTranscript({ type: 'thinking', text: split.thinking });
        }
        if (split.text) {
          assistantMessages.push(split.text);
          addTranscript({ type: 'assistant', text: split.text });
        }
        accumulateUsage(data?.usage ?? event.usage);
        return;
      }
      if (type === 'tool/call') {
        const toolName = helperToolName(data) || 'tool';
        const input = data?.input ?? data?.arguments ?? data?.args ?? event.input ?? {};
        const callId = readString(data?.callId) ?? readString(data?.call_id) ?? readString(data?.id) ?? '';
        const pending = {
          toolName,
          input,
          callId,
          rawId: 'raw-' + (++rawCounter),
          sensitive: false,
          resolved: false,
          isCommand: helperIsCommandTool(toolName),
          isRead: helperIsReadTool(toolName),
          isWrite: helperIsWriteTool(toolName),
        };
        if (callId) pendingByCallId.set(callId, pending);
        pendingCalls.push(pending);
        addTranscript({ type: 'tool_call', toolName, input: helperCloneSafe(input) });
        recordToolCall(pending);
        return;
      }
      if (type === 'tool/result') {
        recordToolResult(data);
        return;
      }
      if (type === 'turn/end') {
        const reason = event.reason ?? data?.reason ?? data;
        const reasonKind = (readString(reason?.kind) ?? readString(reason?.status) ?? '').toLowerCase();
        captureUsage(reason?.usage ?? data?.usage ?? event.usage);
        addTranscript({ type: 'turn_end', text: reasonKind || 'end' });
        if (reasonKind === 'error' || reason?.error) {
          const message = summarizeError(reason?.error ?? reason?.message ?? reason?.detail ?? reason) || 'turn ended with error';
          finish('error', { errorCode: 'helper_runner_error', errorMessage: truncateText(message, 600) });
        } else {
          finish('ok');
        }
      }
    };

    const onAgentStatus = (payload, maybeStatus) => {
      if (settled || !matchesSession(payload, maybeStatus)) return;
      const status = readString(payload?.status)
        ?? (typeof maybeStatus === 'string' ? readString(maybeStatus) : readString(maybeStatus?.status));
      if (status === 'idle' && (promptStarted || transcript.length > 0)) {
        finish('ok');
      } else if (status === 'error') {
        finish('error', { errorCode: 'helper_runner_error', errorMessage: 'helper agent status error' });
      }
    };

    const onAgentError = (payload, maybeError) => {
      if (settled || !matchesSession(payload, maybeError)) return;
      const message = summarizeError(payload?.error ?? payload?.message ?? payload?.reason ?? maybeError ?? payload)
        || 'helper agent error';
      addTranscript({ type: 'error', text: truncateText(message, 600) });
      finish('error', { errorCode: 'helper_runner_error', errorMessage: truncateText(message, 600) });
    };

    const register = (eventName, handler) => {
      if (typeof this._ctx?.on !== 'function') return;
      try {
        const dispose = this._ctx.on(eventName, handler);
        if (typeof dispose === 'function') disposers.push(dispose);
      } catch (err) {
        log.debug('[taskhub-helper] ' + eventName + ' listener registration failed (' + describeError(err) + ')');
      }
    };

    try {
      if (signal) {
        if (signal.aborted) onAbort();
        else {
          signal.addEventListener('abort', onAbort, { once: true });
          disposers.push(() => signal.removeEventListener('abort', onAbort));
        }
      }
      if (this._lifetimeSignal) {
        if (this._lifetimeSignal.aborted) onLifetimeAbort();
        else {
          this._lifetimeSignal.addEventListener('abort', onLifetimeAbort, { once: true });
          disposers.push(() => this._lifetimeSignal.removeEventListener('abort', onLifetimeAbort));
        }
      }
      if (!settled) {
        register('session/event', onSessionEvent);
        register('agent/status', onAgentStatus);
        register('agent/error', onAgentError);
      }
      if (!settled) {
        const requestedModel = readString(helperRequest.model) ?? readString(helperRequest.modelId);
        if (requestedModel) {
          let provider = readString(helperRequest.modelProvider) ?? readString(helperRequest.provider);
          let model = requestedModel;
          if (!provider && model.includes('/')) {
            const slash = model.indexOf('/');
            provider = model.slice(0, slash);
            model = model.slice(slash + 1);
          }
          const selection = { model };
          if (provider) selection.provider = provider;
          const effort = readString(helperRequest.reasoningEffort);
          if (effort && effort !== 'default' && effort !== 'none') selection.reasoningEffort = effort;
          try {
            await applySessionLocalModel(this._ctx, sessionController, session, sessionId, selection, log);
          } catch (err) {
            finish('error', {
              errorCode: 'helper_runner_error',
              errorMessage: 'apply helper model failed: ' + describeError(err),
            });
          }
        }
      }
      if (!settled) {
        const timeoutMs = helperRequest.timeoutMs > 0 ? Math.floor(helperRequest.timeoutMs) : 0;
        if (timeoutMs > 0) {
          timeoutTimer = setTimeout(() => {
            if (settled) return;
            cancelHost();
            this.helperSessions.delete(sessionId);
            finish('timeout', {
              errorCode: 'helper_timeout',
              errorMessage: 'helper timed out after ' + timeoutMs + 'ms',
            });
          }, timeoutMs);
        }
        promptStarted = true;
        try {
          const promptRequest = {
            requestId: randomUUID(),
            sessionId,
            mode: 'queue',
            content: [{ type: 'text', text: buildHelperPrompt(helperRequest) }],
            clientTimeZone: HELPER_CLIENT_TZ,
          };
          const promptResult = sessionController.prompt(promptRequest, signal);
          if (promptResult && typeof promptResult.then === 'function') await promptResult;
        } catch (err) {
          finish('error', {
            errorCode: 'helper_runner_error',
            errorMessage: 'prompt helper session failed: ' + describeError(err),
          });
        }
      }
      await done;
    } finally {
      for (const dispose of disposers.splice(0)) {
        try {
          dispose();
        } catch (err) {
          log.debug('[taskhub-helper] listener disposal failed (' + describeError(err) + ')');
        }
      }
      if (timeoutTimer) clearTimeout(timeoutTimer);
      this.helperSessions.delete(sessionId);
      // Fire-and-forget best-effort archive so slow host archiving never delays helper result delivery.
      void this.archiveSession(sessionId, {
        runId: helperRequest.runId,
        kind,
        status: outcome.status,
      });
    }

    const finalAnswer = assistantMessages.length > 0 ? assistantMessages[assistantMessages.length - 1] : '';
    const intermediateMessages = assistantMessages.length > 1 ? assistantMessages.slice(0, -1) : [];
    const combinedThinking = [...thinkingParts, ...intermediateMessages].filter(Boolean).join('\n\n---\n\n');

    return normalizeHelperResult({
      status: outcome.status,
      answer: finalAnswer,
      thinking: combinedThinking,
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

export function createDSHHelperExecutor(options = {}) {
  return new DSHHelperExecutor(options);
}

function helperErrorResult(errorCode, errorMessage) {
  return normalizeHelperResult({ status: 'error', answer: '', errorCode, errorMessage });
}

function helperNormalizeRequest(source, kind, execMode) {
  const model = readString(source.model) ?? readString(source.modelId) ?? readString(source.model_id) ?? '';
  const provider = readString(source.modelProvider) ?? readString(source.model_provider) ?? readString(source.provider) ?? '';
  const timeoutSecRaw = helperReadPositiveNumber(source.timeoutSec ?? source.timeout_sec);
  const timeoutMsRaw = helperReadPositiveNumber(source.timeoutMs ?? source.timeout_ms);
  return {
    ...source,
    runId: readString(source.runId) ?? readString(source.run_id) ?? '',
    kind,
    execMode,
    prompt: typeof source.prompt === 'string' ? source.prompt : '',
    repoPath: readString(source.repoPath) ?? readString(source.repo_path) ?? '',
    worktreePath: readString(source.worktreePath) ?? readString(source.worktree_path) ?? '',
    model,
    modelId: model,
    provider,
    modelProvider: provider,
    reasoningEffort: readString(source.reasoningEffort) ?? readString(source.reasoning_effort) ?? '',
    contextPaths: helperReadStringList(
      source.contextPaths ?? source.context_paths ?? source.focusPaths ?? source.focus_paths,
    ),
    testCommands: helperReadStringList(source.testCommands ?? source.test_commands),
    timeoutMs: timeoutMsRaw ?? (timeoutSecRaw ? Math.floor(timeoutSecRaw * 1000) : 0),
  };
}

function helperSessionIdFromRequest(request) {
  if (!request || typeof request !== 'object') return '';
  return extractSessionId(request.agent)
    ?? readString(request.sessionId)
    ?? readString(request.session_id)
    ?? extractSessionId(request)
    ?? '';
}

function helperSessionIdFromEvent(first, second) {
  for (const item of [first, second]) {
    if (!item || typeof item !== 'object') continue;
    const direct = readString(item.sessionId)
      ?? readString(item.session_id)
      ?? readString(item.agent?.id)
      ?? readString(item.session?.id)
      ?? readString(item.session?.header?.id)
      ?? readString(item.agent?.session?.id)
      ?? readString(item.agent?.session?.header?.id)
      ?? readString(item.id);
    if (direct) return direct;
    const extracted = extractSessionId(item)
      ?? extractSessionId(item.agent)
      ?? extractSessionId(item.session);
    if (extracted) return extracted;
  }
  return '';
}

function helperApprovalToolName(request) {
  if (!request || typeof request !== 'object') return '';
  return readString(request.toolName)
    ?? readString(request.tool_name)
    ?? readString(request.tool)
    ?? readString(request.tool?.name)
    ?? readString(request.name)
    ?? readString(request.input?.name)
    ?? readString(request.input?.toolName)
    ?? readString(request.data?.name)
    ?? '';
}

function helperApprovalInput(request) {
  if (!request || typeof request !== 'object') return {};
  return request.input
    ?? request.arguments
    ?? request.args
    ?? request.toolInput
    ?? request.tool_input
    ?? request.data?.input
    ?? request.call?.input
    ?? {};
}

function helperDecideApproval(execMode, approvalRequest, pendingCall = null) {
  const toolName = helperApprovalToolName(approvalRequest);
  const rawInput = helperApprovalInput(approvalRequest);
  const parsedInput = helperParseToolInput(
    rawInput && (typeof rawInput !== 'object' || Object.keys(rawInput).length > 0)
      ? rawInput
      : (pendingCall?.input ?? {}),
  );
  if (helperIsCodeTool(toolName)) {
    const codeText = typeof parsedInput === 'object' && parsedInput !== null
      ? (readString(parsedInput.code) ?? readString(parsedInput.script) ?? '')
      : (typeof parsedInput === 'string' ? parsedInput : '');
    const innerCalls = helperExtractCodeCalls(codeText);
    if (innerCalls.length === 0) return 'rejected';
    for (const inner of innerCalls) {
      if (helperIsWriteTool(inner.name)) return 'rejected';
      const innerPath = helperExtractPath(inner.args);
      if (innerPath && isSensitivePath(innerPath)) return 'rejected';
      if (helperIsCommandTool(inner.name)) {
        if (execMode === 'readonly') return 'rejected';
        const command = helperExtractCommand(inner.args);
        if (!command || HELPER_SENSITIVE_COMMAND_RE.test(command) || !helperIsTestCommand(command)) {
          return 'rejected';
        }
        continue;
      }
      if (!helperIsReadTool(inner.name)) return 'rejected';
    }
    return 'allowed-once';
  }
  const filePath = helperExtractPath(parsedInput)
    || readString(approvalRequest?.path)
    || readString(approvalRequest?.filePath)
    || readString(approvalRequest?.file_path)
    || '';
  if (filePath && isSensitivePath(filePath)) return 'rejected';
  if (helperIsWriteTool(toolName)) return 'rejected';
  if (execMode === 'readonly') {
    return helperIsReadTool(toolName) ? 'allowed-once' : 'rejected';
  }
  if (helperIsReadTool(toolName)) return 'allowed-once';
  if (helperIsCommandTool(toolName)) {
    const command = helperExtractCommand(parsedInput)
      || readString(approvalRequest?.command)
      || readString(approvalRequest?.cmd)
      || '';
    if (command && HELPER_SENSITIVE_COMMAND_RE.test(command)) return 'rejected';
    return /test/i.test(toolName) || helperIsTestCommand(command) ? 'allowed-once' : 'rejected';
  }
  if (/test/i.test(toolName)) return 'allowed-once';
  return 'rejected';
}

function helperIsCodeTool(toolName) {
  const name = String(toolName || '').trim();
  return Boolean(name) && HELPER_CODE_TOOL_RE.test(name);
}

function helperParseToolInput(input) {
  if (typeof input !== 'string') return input;
  const trimmed = input.trim();
  if (!trimmed) return '';
  if ((trimmed.startsWith('{') && trimmed.endsWith('}')) || (trimmed.startsWith('[') && trimmed.endsWith(']'))) {
    try {
      return JSON.parse(trimmed);
    } catch {
      return input;
    }
  }
  return input;
}

function helperExtractCodeCalls(code) {
  if (typeof code !== 'string' || !code.trim()) return [];
  const calls = [];
  const pattern = /\btools\.([A-Za-z_][A-Za-z0-9_]*)\s*\(/g;
  let match;
  while ((match = pattern.exec(code)) !== null) {
    const name = match[1];
    const startIdx = match.index + match[0].length;
    const rawArgs = helperSliceBalancedParens(code, startIdx);
    const args = helperParseJsCallArgs(rawArgs);
    calls.push({ name, args });
  }
  return calls;
}

function helperSliceBalancedParens(source, startIdx) {
  let depth = 1;
  let quote = '';
  let escaped = false;
  for (let i = startIdx; i < source.length; i += 1) {
    const ch = source[i];
    if (quote) {
      if (escaped) {
        escaped = false;
      } else if (ch === '\\') {
        escaped = true;
      } else if (ch === quote) {
        quote = '';
      }
      continue;
    }
    if (ch === '"' || ch === '\'' || ch === '`') {
      quote = ch;
      continue;
    }
    if (ch === '(') depth += 1;
    else if (ch === ')') {
      depth -= 1;
      if (depth === 0) return source.slice(startIdx, i).trim();
    }
  }
  return source.slice(startIdx).trim();
}

function helperParseJsCallArgs(rawArgs) {
  if (!rawArgs) return {};
  const trimmed = rawArgs.trim();
  const parsed = helperParseToolInput(trimmed);
  if (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) return parsed;
  if ((trimmed.startsWith('"') && trimmed.endsWith('"')) || (trimmed.startsWith('\'') && trimmed.endsWith('\''))) {
    return helperUnquoteJsString(trimmed);
  }
  const obj = {};
  const strKeys = ['file_path', 'filePath', 'path', 'file', 'filename', 'target', 'dir', 'directory', 'folder', 'pattern', 'query', 'regex', 'glob', 'search', 'command', 'cmd', 'script', 'workdir', 'cwd', 'description'];
  for (const key of strKeys) {
    const value = helperExtractJsObjectStringProp(trimmed, key);
    if (value !== undefined) obj[key] = value;
  }
  const intKeys = ['start_line', 'startLine', 'end_line', 'endLine', 'lineStart', 'line_start', 'lineEnd', 'line_end', 'offset', 'limit'];
  for (const key of intKeys) {
    const m = new RegExp(`(?:^|[{,\\s])['"]?${key}['"]?\\s*:\\s*(\\d+)`).exec(trimmed);
    if (m) obj[key] = Number(m[1]);
  }
  return obj;
}

function helperExtractJsObjectStringProp(source, key) {
  const re = new RegExp(`(?:^|[{,\\s])['"]?${key}['"]?\\s*:\\s*`, 'g');
  const m = re.exec(source);
  if (!m) return undefined;
  let i = m.index + m[0].length;
  const quote = source[i];
  if (quote !== '"' && quote !== '\'' && quote !== '`') return undefined;
  let out = '';
  let escaped = false;
  for (i += 1; i < source.length; i += 1) {
    const ch = source[i];
    if (escaped) {
      if (ch === 'n') out += '\n';
      else if (ch === 'r') out += '\r';
      else if (ch === 't') out += '\t';
      else out += ch;
      escaped = false;
      continue;
    }
    if (ch === '\\') {
      escaped = true;
      continue;
    }
    if (ch === quote) return out;
    out += ch;
  }
  return out;
}

function helperUnquoteJsString(literal) {
  const quote = literal[0];
  let out = '';
  let escaped = false;
  for (let i = 1; i < literal.length - 1; i += 1) {
    const ch = literal[i];
    if (escaped) {
      if (ch === 'n') out += '\n';
      else if (ch === 'r') out += '\r';
      else if (ch === 't') out += '\t';
      else out += ch;
      escaped = false;
      continue;
    }
    if (ch === '\\') {
      escaped = true;
      continue;
    }
    if (ch === quote) break;
    out += ch;
  }
  return out;
}

function helperInferExitCode(data, outputText, isError) {
  const direct = data?.exitCode ?? data?.exit_code ?? data?.code ?? data?.meta?.exitCode ?? data?.meta?.exit_code;
  if (direct !== undefined && direct !== null) {
    return helperReadInt(direct, isError ? 1 : 0);
  }
  if (typeof outputText === 'string' && outputText) {
    const exitEq = /\bEXIT_CODE=(\d+)\b/.exec(outputText);
    if (exitEq) return helperReadInt(exitEq[1], isError ? 1 : 0);
    const exitJson = /["']?exitCode["']?\s*:\s*(\d+)/.exec(outputText);
    if (exitJson) return helperReadInt(exitJson[1], isError ? 1 : 0);
  }
  return isError ? 1 : 0;
}

function helperIsWriteTool(toolName) {
  const name = String(toolName || '');
  return Boolean(name) && HELPER_WRITE_TOOL_RE.test(name);
}

function helperIsCommandTool(toolName) {
  const name = String(toolName || '');
  return Boolean(name) && HELPER_COMMAND_TOOL_RE.test(name);
}

function helperIsReadTool(toolName) {
  const name = String(toolName || '');
  return Boolean(name) && HELPER_READ_TOOL_RE.test(name);
}

function helperIsTestCommand(command) {
  const text = helperReadText(command).trim();
  if (!text) return false;
  if (HELPER_MUTATING_COMMAND_RE.test(text)) return false;
  const segments = text.split(/\s*(?:&&|\|\||;|\|)\s*/).filter(Boolean);
  if (segments.length === 0) return false;
  return segments.every((segment) => HELPER_TEST_COMMAND_RE.test(segment) || HELPER_SAFE_COMMAND_SEGMENT_RE.test(segment));
}

function helperToolName(data) {
  if (!data || typeof data !== 'object') return '';
  return readString(data.name)
    ?? readString(data.toolName)
    ?? readString(data.tool_name)
    ?? readString(data.tool?.name)
    ?? readString(data.tool)
    ?? '';
}

function helperExtractPath(input) {
  if (typeof input === 'string') {
    const trimmed = input.trim();
    if (!trimmed || trimmed.startsWith('{') || trimmed.startsWith('[') || trimmed.includes('\n')) return '';
    return trimmed;
  }
  if (!input || typeof input !== 'object') return '';
  for (const key of ['path', 'file', 'file_path', 'filePath', 'filename', 'target', 'dir', 'directory', 'folder']) {
    const value = readString(input[key]);
    if (value) return value;
  }
  return '';
}

function helperResolvePath(rawPath, request) {
  const resolved = { path: '', root: 'repo', cwd: request.worktreePath || request.repoPath || '' };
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
  resolved.path = normalized;
  return resolved;
}

function helperExtractLineRange(input) {
  if (!input || typeof input !== 'object') return { lineStart: 0, lineEnd: 0 };
  return {
    lineStart: helperReadInt(input.startLine ?? input.start_line ?? input.lineStart ?? input.line_start, 0),
    lineEnd: helperReadInt(input.endLine ?? input.end_line ?? input.lineEnd ?? input.line_end, 0),
  };
}

function helperExtractQuery(input, toolName) {
  if (!input || typeof input !== 'object') return '';
  if (!/grep|rg|search|query|glob|find/i.test(String(toolName || ''))) return '';
  return readString(input.pattern)
    ?? readString(input.query)
    ?? readString(input.regex)
    ?? readString(input.glob)
    ?? readString(input.search)
    ?? '';
}

function helperExtractCommand(input) {
  if (typeof input === 'string') return input.trim();
  if (!input || typeof input !== 'object') return '';
  return readString(input.command)
    ?? readString(input.cmd)
    ?? readString(input.script)
    ?? readString(input.shellCommand)
    ?? readString(input.shell_command)
    ?? '';
}

function helperOperationForTool(toolName) {
  const name = String(toolName || '');
  if (/delete|remove|unlink|rmdir/i.test(name)) return 'delete';
  if (/rename|move/i.test(name)) return 'move';
  if (/create|mkdir|touch|new_file/i.test(name)) return 'create';
  if (helperIsWriteTool(name)) return 'write';
  if (/grep|rg|search|query|find/i.test(name)) return 'search';
  if (/glob|list|ls\b|dir/i.test(name)) return 'list';
  return 'read';
}

function helperSplitAssistantContent(content) {
  if (typeof content === 'string') return { text: content, thinking: '' };
  if (!Array.isArray(content)) return { text: '', thinking: '' };
  const textParts = [];
  const thinkingParts = [];
  for (const part of content) {
    if (typeof part === 'string') {
      if (part) textParts.push(part);
      continue;
    }
    if (!part || typeof part !== 'object') continue;
    const blockType = String(part.type || '').trim().toLowerCase();
    const body = typeof part.text === 'string'
      ? part.text
      : (typeof part.content === 'string' ? part.content : '');
    if (!body) continue;
    if (blockType === 'reasoning' || blockType === 'thinking' || blockType === 'thought') {
      thinkingParts.push(body);
    } else if (!blockType || blockType === 'text' || blockType === 'output_text') {
      textParts.push(body);
    }
  }
  return {
    text: textParts.join('\n'),
    thinking: thinkingParts.join('\n'),
  };
}

function helperContentText(content) {
  if (typeof content === 'string') return content;
  if (!Array.isArray(content)) return '';
  const parts = [];
  for (const part of content) {
    if (typeof part === 'string') {
      if (part) parts.push(part);
      continue;
    }
    if (!part || typeof part !== 'object') continue;
    if (typeof part.text === 'string' && part.text) parts.push(part.text);
    else if (typeof part.content === 'string' && part.content) parts.push(part.content);
  }
  return parts.join('\n');
}

function helperExtractOutputText(data) {
  if (data === null || data === undefined) return '';
  if (typeof data === 'string') return data;
  if (typeof data !== 'object') return String(data);
  if (data.message && typeof data.message === 'object') {
    const msgText = helperContentText(data.message.content ?? data.message.text);
    if (msgText) return msgText;
  }
  const candidates = [
    data.output,
    data.aggregatedOutput,
    data.aggregated_output,
    data.result,
    data.content,
    data.text,
    data.stdout,
    data.stderr,
    data.error,
  ];
  for (const candidate of candidates) {
    if (typeof candidate === 'string' && candidate) return candidate;
    if (Array.isArray(candidate)) {
      const joined = helperContentText(candidate);
      if (joined) return joined;
    }
    if (candidate && typeof candidate === 'object') {
      const encoded = helperCloneSafe(candidate);
      if (encoded !== undefined) {
        try {
          return JSON.stringify(encoded);
        } catch (err) {
          // Fall through to the next candidate.
        }
      }
    }
  }
  return '';
}

function helperReadUsage(rawUsage) {
  if (!rawUsage || typeof rawUsage !== 'object') return null;
  return {
    inputTokens: helperReadInt(rawUsage.inputTokens ?? rawUsage.input_tokens ?? rawUsage.prompt_tokens ?? rawUsage.promptTokens, 0),
    outputTokens: helperReadInt(rawUsage.outputTokens ?? rawUsage.output_tokens ?? rawUsage.completion_tokens ?? rawUsage.completionTokens, 0),
    cachedInputTokens: helperReadInt(
      rawUsage.cachedInputTokens
      ?? rawUsage.cached_input_tokens
      ?? rawUsage.cacheReadTokens
      ?? rawUsage.cache_read_tokens
      ?? rawUsage.cache_read_input_tokens,
      0,
    ),
  };
}

function helperAbortText(reason) {
  if (typeof reason === 'string') return reason.trim();
  if (reason && typeof reason === 'object' && typeof reason.message === 'string') return reason.message.trim();
  return '';
}

function helperReadText(value) {
  if (typeof value === 'string') return value;
  if (value === null || value === undefined) return '';
  if (typeof value === 'number' || typeof value === 'boolean') return String(value);
  return '';
}

function helperReadInt(value, fallback) {
  if (typeof value === 'number' && Number.isFinite(value)) return Math.trunc(value);
  if (typeof value === 'string' && value.trim()) {
    const parsed = Number(value);
    if (Number.isFinite(parsed)) return Math.trunc(parsed);
  }
  return fallback;
}

function helperReadPositiveNumber(value) {
  if (typeof value === 'number' && Number.isFinite(value) && value > 0) return value;
  if (typeof value === 'string' && value.trim()) {
    const parsed = Number(value);
    if (Number.isFinite(parsed) && parsed > 0) return parsed;
  }
  return undefined;
}

function helperReadStringList(value) {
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

function helperCloneSafe(value) {
  if (value === undefined) return undefined;
  try {
    return JSON.parse(JSON.stringify(value));
  } catch (err) {
    return String(value);
  }
}
