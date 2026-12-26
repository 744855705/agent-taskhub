/**
 * Independent HelperExecutor contract and helpers.
 *
 * Helper runs are one-shot read-only / test-only sessions that are decoupled from
 * the formal task ExecutorAdapter flow. An implementation returns a complete,
 * self-contained trace that the SDK runtime forwards to TaskHub Broker.
 *
 * Runtime dependencies: Node >= 20 built-ins only.
 */

/** Maximum byte size of a single raw artifact returned to Broker. */
export const MAX_RAW_ARTIFACT_BYTES = 256 * 1024;

/** Safe upper bound for the whole callback payload (Broker accepts up to 16MB). */
export const MAX_HELPER_CALLBACK_BYTES = 8 * 1024 * 1024;

/** Marker a helper model must put at the start of a clarification answer. */
export const HELPER_CLARIFICATION_MARKER = 'NEEDS_CLARIFICATION';

const VALID_HELPER_STATUSES = new Set(['ok', 'needs_clarification', 'error', 'timeout', 'cancelled']);
const MAX_ACCESSED_EXCERPT_BYTES = 16 * 1024;
const MAX_TRANSCRIPT_INPUT_BYTES = 32 * 1024;

const HELPER_KIND_GUIDANCE = {
  inspect: '面向代码摸底、影响面排查、Git 历史考古与问答查证；请给出涉及文件与关键行。',
  review: '面向大 diff 终验核对、跨平台一致性巡检与变更摘要草稿；请逐项核对并给出 path:line 证据。',
  test: '面向整组回归测试与需求级集成实测；请按测试命令逐条执行，并回报命令、退出码与关键输出。',
  triage: '面向长日志根因定位、死胡同排障与最小复现；只读分析，必要时给出最小复现命令但不得实际改动仓库。',
};

const HELPER_EXEC_MODE_GUIDANCE = {
  readonly: '只读模式：仅允许读取文件、搜索与查看 Git 历史等只读操作，禁止执行任何会写入、修改文件或环境的命令。',
  test: '只测模式：允许只读检查与运行测试命令，但严禁修改、创建或删除任何仓库文件与配置；测试命令输出须如实回报退出码。',
};

/**
 * Validate the HelperExecutor contract at the boundary.
 * Throws TypeError on malformed executors; returns the same object when valid.
 */
export function validateHelperExecutor(executor) {
  if (!executor || typeof executor !== 'object' || Array.isArray(executor)) {
    throw new TypeError('HelperExecutor must be an object');
  }
  if (typeof executor.id !== 'string' || !executor.id.trim()) {
    throw new TypeError('HelperExecutor.id must be a non-empty string');
  }
  if (typeof executor.execute !== 'function') {
    throw new TypeError('HelperExecutor.execute must be a function');
  }
  if (executor.dispose !== undefined && typeof executor.dispose !== 'function') {
    throw new TypeError('HelperExecutor.dispose must be a function when provided');
  }
  if (executor.archiveSession !== undefined && typeof executor.archiveSession !== 'function') {
    throw new TypeError('HelperExecutor.archiveSession must be a function when provided');
  }
  if (executor.sessionArchiver !== undefined) {
    validateHelperSessionArchiver(executor.sessionArchiver);
  }
  return executor;
}

/**
 * Validate the single HelperSessionArchiver interface implemented by each executor.
 * Helper sessions are archived (never deleted) on completion so workspaces stay clean
 * while keeping full auditability in the host's archive list.
 */
export function validateHelperSessionArchiver(archiver) {
  if (!archiver || typeof archiver !== 'object' || Array.isArray(archiver)) {
    throw new TypeError('HelperSessionArchiver must be an object');
  }
  if (typeof archiver.archive !== 'function') {
    throw new TypeError('HelperSessionArchiver.archive must be a function');
  }
  return archiver;
}

/**
 * Format a consistent human-readable title for helper sessions before archiving.
 */
export function formatHelperSessionTitle(kind, runId) {
  const normalizedKind = readText(kind).trim().toLowerCase() || 'inspect';
  const normalizedRunId = readText(runId).trim();
  return normalizedRunId
    ? `[Helper:${normalizedKind}] ${normalizedRunId}`
    : `[Helper:${normalizedKind}]`;
}

/**
 * Best-effort archive invocation over the shared HelperSessionArchiver interface.
 * Never throws and never deletes; failures are logged at debug level only.
 */
export async function archiveHelperSession(archiver, sessionId, context = {}, logger = null, timeoutMs = 5000) {
  const id = readText(sessionId).trim();
  if (!id || !archiver || typeof archiver.archive !== 'function') return false;
  let timer = null;
  try {
    const task = Promise.resolve().then(() => archiver.archive(id, context));
    if (timeoutMs > 0) {
      await Promise.race([
        task,
        new Promise((_, reject) => {
          timer = setTimeout(() => reject(new Error(`archive timed out after ${timeoutMs}ms`)), timeoutMs);
          if (typeof timer.unref === 'function') timer.unref();
        }),
      ]);
    } else {
      await task;
    }
    return true;
  } catch (err) {
    const msg = err && typeof err === 'object' && typeof err.message === 'string'
      ? err.message
      : String(err);
    if (logger && typeof logger.debug === 'function') {
      logger.debug(`[taskhub-helper] archive session ${id} skipped (${msg})`);
    }
    return false;
  } finally {
    if (timer) clearTimeout(timer);
  }
}

/**
 * Shared sensitive-path predicate: credentials must never be read or returned.
 * Covers .env*, *.key, *.pem, .ssh/.aws/.gnupg directories and *.token under .taskhub.
 */
export function isSensitivePath(filePath) {
  if (typeof filePath !== 'string') return false;
  const raw = filePath.trim();
  if (!raw) return false;
  const normalized = raw.replace(/\\/g, '/');
  const segments = normalized.split('/').filter(Boolean);
  if (segments.length === 0) return false;
  const base = segments[segments.length - 1];
  const lowerBase = base.toLowerCase();
  if (lowerBase.startsWith('.env')) return true;
  if (lowerBase.endsWith('.key') || lowerBase.endsWith('.pem')) return true;
  if (segments.some((segment) => segment === '.ssh' || segment === '.aws' || segment === '.gnupg')) return true;
  if (lowerBase.endsWith('.token') && (segments.includes('.taskhub') || normalized.startsWith('~') || raw.startsWith('~'))) return true;
  return false;
}

/**
 * Wrap a helper request into the system-discipline prompt shared by all executors.
 */
export function buildHelperPrompt(request) {
  const source = request && typeof request === 'object' && !Array.isArray(request) ? request : {};
  const kindRaw = readText(source.kind).trim().toLowerCase();
  const kind = kindRaw || 'inspect';
  const execModeRaw = readText(source.execMode ?? source.exec_mode).trim().toLowerCase();
  const execMode = execModeRaw === 'test' ? 'test' : 'readonly';
  const prompt = typeof source.prompt === 'string' ? source.prompt : readText(source.prompt);
  const repoPath = readText(source.repoPath ?? source.repo_path).trim();
  const worktreePath = readText(source.worktreePath ?? source.worktree_path).trim();
  const contextPaths = uniqueStrings(source.contextPaths ?? source.context_paths ?? source.focusPaths ?? source.focus_paths);
  const testCommands = uniqueStrings(source.testCommands ?? source.test_commands);
  const guidance = HELPER_KIND_GUIDANCE[kind] || '按用户任务完成只读查证，并给出可核验的 path:line 证据。';

  const lines = [
    '你是 TaskHub Helper 助手，负责在受控的只读/只测环境中完成一次性的查证、核对、排障或回归测试。',
    '【硬性纪律】',
    '1. 严禁修改任何仓库源码、测试、配置或任务文件；严禁创建、删除、重命名、移动任何文件；严禁执行 git commit/push/reset/checkout 等写操作。',
    '2. 每条结论必须附可核验的 path:line（或 path:start-end）证据；没有证据的结论必须明确标注为未核查，禁止编造文件、行号或结果。',
    '3. 拒读任何敏感凭据文件（包括但不限于 .env*、*.key、*.pem、.ssh、.aws、.gnupg、~/.taskhub/*.token 以及系统凭据目录）；不要打开、搜索、打印或回传其内容。',
    `4. 如果需求存在歧义或信息不足，不要猜测；请在回答第一行以 "${HELPER_CLARIFICATION_MARKER}:" 开头只返回一个明确的问题，等待澄清。`,
    '5. 最终回答使用简洁自然语言：先给结论，再列证据（path:line）；不要输出与任务无关的闲聊。',
    '【执行模式】',
    HELPER_EXEC_MODE_GUIDANCE[execMode],
    '【任务类型】',
    `kind=${kind}：${guidance}`,
    '【本次请求上下文】',
    `exec_mode=${execMode}`,
  ];
  if (repoPath) lines.push(`repo_path=${repoPath}`);
  if (worktreePath) lines.push(`worktree_path=${worktreePath}`);
  if (contextPaths.length > 0) lines.push(`focus_paths=${contextPaths.join(', ')}`);
  if (testCommands.length > 0) lines.push(`test_commands=${testCommands.join(' ; ')}`);
  lines.push('【用户任务】', prompt || '(未提供具体任务说明，请按上下文完成只读查证)');
  return lines.join('\n');
}

/**
 * Normalize and safely bound a raw HelperExecutor result for callback delivery.
 * Single raw artifacts are capped at 256KB and the whole payload stays within a safe cap;
 * every truncation sets truncated: true and originalBytes.
 */
export function normalizeHelperResult(raw, limits = {}) {
  const input = raw && typeof raw === 'object' && !Array.isArray(raw) ? raw : {};
  const limitSource = limits && typeof limits === 'object' && !Array.isArray(limits) ? limits : {};
  const maxRawBytes = positiveLimit(limitSource.maxRawArtifactBytes ?? limitSource.max_raw_artifact_bytes, MAX_RAW_ARTIFACT_BYTES);
  const maxTotalBytes = positiveLimit(limitSource.maxTotalBytes ?? limitSource.max_total_bytes ?? limitSource.maxCallbackBytes, MAX_HELPER_CALLBACK_BYTES);

  const statusRaw = typeof input.status === 'string' ? input.status.trim().toLowerCase() : '';
  let status = VALID_HELPER_STATUSES.has(statusRaw) ? statusRaw : (statusRaw ? 'error' : 'ok');
  let errorCode = readText(input.errorCode ?? input.error_code).trim();
  let errorMessage = readText(input.errorMessage ?? input.error_message).trim();
  if (statusRaw && !VALID_HELPER_STATUSES.has(statusRaw)) {
    errorCode = errorCode || 'helper_runner_error';
    errorMessage = errorMessage || `invalid helper status: ${statusRaw}`;
  }

  let answer = readText(input.answer ?? input.text);
  const thinking = readText(input.thinking ?? input.reasoning);
  const trimmedAnswer = answer.replace(/^\s+/, '');
  if (status === 'ok' && (trimmedAnswer.startsWith(HELPER_CLARIFICATION_MARKER) || /(^|\n)\s*NEEDS_CLARIFICATION\b/.test(answer))) {
    status = 'needs_clarification';
  }
  if (status === 'error' && !errorCode) errorCode = 'helper_runner_error';
  if (status === 'cancelled' && !errorCode) errorCode = 'helper_cancelled';
  if (status === 'timeout' && !errorCode) errorCode = 'helper_timeout';

  const transcript = Array.isArray(input.transcript)
    ? input.transcript.map((event, index) => normalizeTranscriptEvent(event, index)).filter(Boolean)
    : [];

  const accessedFiles = Array.isArray(input.accessedFiles ?? input.accessed_files)
    ? (input.accessedFiles ?? input.accessed_files).map(normalizeAccessedFile).filter(Boolean)
    : [];

  const commands = Array.isArray(input.commands)
    ? input.commands.map((command) => normalizeCommand(command, maxRawBytes)).filter(Boolean)
    : [];

  const seenRawIds = new Set();
  const rawArtifacts = Array.isArray(input.rawArtifacts ?? input.raw_artifacts)
    ? (input.rawArtifacts ?? input.raw_artifacts)
      .map((artifact, index) => normalizeRawArtifact(artifact, index, maxRawBytes, seenRawIds))
      .filter(Boolean)
    : [];

  const usageSource = input.usage && typeof input.usage === 'object' && !Array.isArray(input.usage) ? input.usage : null;
  const usage = usageSource
    ? {
      inputTokens: toFiniteInt(usageSource.inputTokens ?? usageSource.input_tokens, 0),
      outputTokens: toFiniteInt(usageSource.outputTokens ?? usageSource.output_tokens, 0),
      cachedInputTokens: toFiniteInt(usageSource.cachedInputTokens ?? usageSource.cached_input_tokens, 0),
      elapsedMs: toFiniteInt(usageSource.elapsedMs ?? usageSource.elapsed_ms, 0),
    }
    : undefined;

  const result = {
    status,
    answer,
    thinking,
    transcript,
    accessedFiles,
    commands,
    rawArtifacts,
    usage,
    errorCode,
    errorMessage,
  };
  return trimResultToBudget(result, maxTotalBytes);
}

function normalizeTranscriptEvent(event, index) {
  if (event === null || event === undefined) return null;
  const item = typeof event === 'object' && !Array.isArray(event) ? event : { text: readText(event) };
  const out = {
    seq: toFiniteInt(item.seq, index + 1),
    type: readText(item.type ?? item.kind).trim() || 'event',
  };
  const timestamp = readText(item.timestamp ?? item.time).trim();
  if (timestamp) out.timestamp = timestamp;
  const toolName = readText(item.toolName ?? item.tool_name).trim();
  if (toolName) out.toolName = toolName;
  const input = cloneJsonSafe(item.input);
  if (input !== undefined) {
    const encoded = safeJsonStringify(input);
    if (encoded !== null && Buffer.byteLength(encoded, 'utf8') > MAX_TRANSCRIPT_INPUT_BYTES) {
      const cut = truncateToBytes(encoded, MAX_TRANSCRIPT_INPUT_BYTES);
      out.input = { truncated: true, originalBytes: cut.originalBytes, preview: cut.text };
    } else {
      out.input = input;
    }
  }
  const output = readText(item.output ?? item.result);
  if (output) out.output = output;
  const text = readText(item.text ?? item.content);
  if (text) out.text = text;
  return out;
}

function normalizeAccessedFile(rawFile) {
  if (!rawFile || typeof rawFile !== 'object' || Array.isArray(rawFile)) return null;
  const filePath = readText(rawFile.path ?? rawFile.file ?? rawFile.filePath ?? rawFile.file_path).trim();
  if (!filePath) return null;
  const entry = {
    path: filePath,
    root: readText(rawFile.root).trim() || 'repo',
    operation: readText(rawFile.operation ?? rawFile.op).trim() || 'read',
  };
  const lineStart = toFiniteInt(rawFile.lineStart ?? rawFile.line_start ?? rawFile.startLine, 0);
  const lineEnd = toFiniteInt(rawFile.lineEnd ?? rawFile.line_end ?? rawFile.endLine, 0);
  if (lineStart > 0) entry.lineStart = lineStart;
  if (lineEnd > 0) entry.lineEnd = lineEnd;
  const query = readText(rawFile.query).trim();
  if (query) entry.query = query;
  const rawId = readText(rawFile.rawId ?? rawFile.raw_id).trim();
  if (rawId) entry.rawId = rawId;
  const contentHash = readText(rawFile.contentHash ?? rawFile.content_hash).trim();
  if (contentHash) entry.contentHash = contentHash;
  const excerptRaw = readText(rawFile.excerpt);
  if (excerptRaw) {
    const cut = truncateToBytes(excerptRaw, MAX_ACCESSED_EXCERPT_BYTES);
    entry.excerpt = cut.text;
    if (cut.truncated || rawFile.truncated === true) {
      entry.truncated = true;
      entry.originalBytes = Math.max(cut.originalBytes, toFiniteInt(rawFile.originalBytes ?? rawFile.original_bytes, 0));
    }
  } else if (rawFile.truncated === true) {
    entry.truncated = true;
    const originalBytes = toFiniteInt(rawFile.originalBytes ?? rawFile.original_bytes, 0);
    if (originalBytes > 0) entry.originalBytes = originalBytes;
  }
  return entry;
}

function normalizeCommand(rawCommand, maxRawBytes) {
  if (!rawCommand || typeof rawCommand !== 'object' || Array.isArray(rawCommand)) return null;
  const command = readText(rawCommand.command ?? rawCommand.cmd).trim();
  if (!command) return null;
  const out = {
    command,
    exitCode: toFiniteInt(rawCommand.exitCode ?? rawCommand.exit_code ?? rawCommand.code, 0),
    durationMs: toFiniteInt(rawCommand.durationMs ?? rawCommand.duration_ms, 0),
  };
  const cwd = readText(rawCommand.cwd).trim();
  if (cwd) out.cwd = cwd;
  const rawId = readText(rawCommand.rawId ?? rawCommand.raw_id).trim();
  if (rawId) out.rawId = rawId;
  let truncated = rawCommand.truncated === true;
  let originalBytes = toFiniteInt(rawCommand.originalBytes ?? rawCommand.original_bytes, 0);
  for (const [sourceKey, targetKey] of [['output', 'output'], ['stdout', 'stdout'], ['stderr', 'stderr'], ['aggregatedOutput', 'output']]) {
    const value = readText(rawCommand[sourceKey]);
    if (!value) continue;
    const cut = truncateToBytes(value, maxRawBytes);
    if (targetKey === 'output' && out.output) continue;
    out[targetKey] = cut.text;
    if (cut.truncated) {
      truncated = true;
      originalBytes = Math.max(originalBytes, cut.originalBytes);
    }
  }
  if (truncated) {
    out.truncated = true;
    out.originalBytes = originalBytes;
  }
  return out;
}

function normalizeRawArtifact(rawArtifact, index, maxRawBytes, seenIds) {
  if (rawArtifact === null || rawArtifact === undefined) return null;
  const item = typeof rawArtifact === 'object' && !Array.isArray(rawArtifact) ? rawArtifact : { content: readText(rawArtifact) };
  const id = sanitizeRawId(readText(item.id), index, seenIds);
  const contentRaw = readText(item.content ?? item.text);
  const cut = truncateToBytes(contentRaw, maxRawBytes);
  const originalBytes = Math.max(cut.originalBytes, toFiniteInt(item.originalBytes ?? item.original_bytes, 0));
  const truncated = item.truncated === true || cut.truncated;
  const artifact = {
    id,
    kind: readText(item.kind).trim() || 'text',
    label: readText(item.label ?? item.path ?? item.name).trim(),
    content: cut.text,
    truncated,
  };
  if (truncated) artifact.originalBytes = originalBytes;
  else if (originalBytes > 0) artifact.originalBytes = originalBytes;
  return artifact;
}

function trimResultToBudget(result, maxTotalBytes) {
  const size = () => payloadBytes(result);
  let guard = 0;
  while (size() > maxTotalBytes && guard < 4096) {
    guard += 1;
    const over = size() - maxTotalBytes;
    let best = null;
    const consider = (target, key, kind) => {
      const value = target?.[key];
      if (typeof value !== 'string' || !value) return;
      const bytes = Buffer.byteLength(value, 'utf8');
      if (!best || bytes > best.bytes) best = { target, key, bytes, kind };
    };
    for (const artifact of result.rawArtifacts) consider(artifact, 'content', 'raw');
    for (const command of result.commands) {
      consider(command, 'output', 'command');
      consider(command, 'stdout', 'command');
      consider(command, 'stderr', 'command');
    }
    for (const event of result.transcript) {
      consider(event, 'text', 'transcript');
      consider(event, 'output', 'transcript');
    }
    consider(result, 'thinking', 'thinking');
    consider(result, 'answer', 'answer');
    if (!best) break;
    const keepBytes = Math.max(0, best.bytes - Math.max(over, Math.ceil(best.bytes / 2)));
    const cut = truncateToBytes(best.target[best.key], keepBytes);
    if (best.kind === 'raw') {
      best.target.truncated = true;
      best.target.originalBytes = Math.max(toFiniteInt(best.target.originalBytes, 0), cut.originalBytes);
    } else if (best.kind === 'command') {
      best.target.truncated = true;
      best.target.originalBytes = Math.max(toFiniteInt(best.target.originalBytes, 0), cut.originalBytes);
    }
    best.target[best.key] = cut.text;
  }
  while (size() > maxTotalBytes && result.transcript.length > 0) result.transcript.pop();
  while (size() > maxTotalBytes && result.rawArtifacts.length > 0) result.rawArtifacts.pop();
  while (size() > maxTotalBytes && result.commands.length > 0) result.commands.pop();
  while (size() > maxTotalBytes && result.accessedFiles.length > 0) result.accessedFiles.pop();
  if (size() > maxTotalBytes) result.answer = '';
  return result;
}

function payloadBytes(result) {
  const encoded = safeJsonStringify(result);
  return encoded === null ? Number.MAX_SAFE_INTEGER : Buffer.byteLength(encoded, 'utf8');
}

function safeJsonStringify(value) {
  try {
    const encoded = JSON.stringify(value);
    return encoded === undefined ? 'null' : encoded;
  } catch (err) {
    return null;
  }
}

function cloneJsonSafe(value) {
  if (value === undefined) return undefined;
  try {
    return JSON.parse(JSON.stringify(value));
  } catch (err) {
    return String(value);
  }
}

function truncateToBytes(text, maxBytes) {
  const value = typeof text === 'string' ? text : String(text ?? '');
  const originalBytes = Buffer.byteLength(value, 'utf8');
  const limit = Math.max(0, Math.floor(maxBytes));
  if (originalBytes <= limit) return { text: value, originalBytes, truncated: false };
  let low = 0;
  let high = value.length;
  while (low < high) {
    const mid = Math.ceil((low + high) / 2);
    if (Buffer.byteLength(value.slice(0, mid), 'utf8') <= limit) low = mid;
    else high = mid - 1;
  }
  return { text: value.slice(0, low), originalBytes, truncated: true };
}

function sanitizeRawId(rawId, index, seenIds) {
  const base = rawId.trim().replace(/[^A-Za-z0-9._-]/g, '-') || `raw-${index + 1}`;
  let candidate = base;
  let suffix = 2;
  while (seenIds.has(candidate)) {
    candidate = `${base}-${suffix}`;
    suffix += 1;
  }
  seenIds.add(candidate);
  return candidate;
}

function readText(value) {
  if (typeof value === 'string') return value;
  if (value === null || value === undefined) return '';
  if (typeof value === 'number' || typeof value === 'boolean') return String(value);
  return '';
}

function toFiniteInt(value, fallback = 0) {
  if (typeof value === 'number' && Number.isFinite(value)) return Math.trunc(value);
  if (typeof value === 'string' && value.trim()) {
    const parsed = Number(value);
    if (Number.isFinite(parsed)) return Math.trunc(parsed);
  }
  return fallback;
}

function positiveLimit(value, fallback) {
  return typeof value === 'number' && Number.isFinite(value) && value > 0 ? Math.floor(value) : fallback;
}

function uniqueStrings(value) {
  if (!Array.isArray(value)) return [];
  const seen = new Set();
  const out = [];
  for (const entry of value) {
    const text = readText(entry).trim();
    if (!text || seen.has(text)) continue;
    seen.add(text);
    out.push(text);
  }
  return out;
}
