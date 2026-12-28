/**
 * dsh-taskhub-bridge — thin DeepSeek Harness adapter over the shared taskhub-executor-sdk.
 *
 * The shared SDK owns token reads, executor registration, targeted launcher SSE,
 * backoff reconnect, launch leases, session-bound, state telemetry/heartbeat,
 * managed question polling and disposal. This file only adapts Cordis host
 * services (workspaceRegistry / sessionController / sessions / permissionPresets /
 * sessionTitle) and keeps the two host hooks for approval forwarding and question
 * interception strictly scoped to managed sessions.
 *
 * Runtime dependencies: Node >= 20 built-ins only (bundled self-contained into lib/index.js).
 */
import { randomUUID } from 'node:crypto';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

import { createBridgeRuntime, resolveTokenPath } from '../../../packages/taskhub-executor-sdk/src/index.js';
import {
  DSHHelperExecutor,
  createDSHHelperExecutor,
  createDSHHelperSessionArchiver,
} from './helper-executor.js';

export { resolveTokenPath };
export { DSHHelperExecutor, createDSHHelperExecutor, createDSHHelperSessionArchiver };

/** Plugin id registered in the host. */
export const name = 'taskhub-bridge';

/** No hard injection: every host service is resolved softly through `ctx.get(...)`. */
export const inject = [];

const CLIENT_TIME_ZONE = 'Asia/Shanghai';
const DEFAULT_TOKEN_PATH = '~/.taskhub/executor.token';
const DEFAULT_EXECUTOR_ID = 'dsh';
const MAX_EXCERPT_CHARS = 600;

const DEFAULT_CONFIG = {
  enabled: true,
  serverUrl: 'http://127.0.0.1:7420',
  tokenPath: DEFAULT_TOKEN_PATH,
  executorId: DEFAULT_EXECUTOR_ID,
  permissionPreset: 'danger-full-access',
  reconnectBaseMs: 1000,
  reconnectMaxMs: 5_000,
  heartbeatMs: 30_000,
  questionPollMs: 1000,
  questionTimeoutMs: 300_000,
};

/** Normalize an arbitrary profile label into a stable executor-id slug. */
export function normalizeProfileSlug(raw) {
  if (typeof raw !== 'string') return '';
  const trimmed = raw.trim();
  if (!trimmed) return '';
  return trimmed
    .toLowerCase()
    .replace(/[^\p{L}\p{N}_-]+/gu, '-')
    .replace(/-+/g, '-')
    .replace(/^-+|-+$/g, '');
}

function safeProperty(target, key) {
  try {
    if (target === null || target === undefined) return undefined;
    return target[key];
  } catch {
    return undefined;
  }
}

function softGet(ctx, name) {
  try {
    if (!ctx || typeof ctx !== 'object') return undefined;
    const get = ctx.get;
    if (typeof get !== 'function') return undefined;
    return get.call(ctx, name);
  } catch {
    return undefined;
  }
}

function profileValueToSlug(value) {
  if (typeof value === 'string') return normalizeProfileSlug(value);
  if (value && typeof value === 'object') {
    for (const field of ['name', 'id', 'profile']) {
      const candidate = safeProperty(value, field);
      if (typeof candidate === 'string') {
        const slug = normalizeProfileSlug(candidate);
        if (slug) return slug;
      }
    }
  }
  return '';
}

function slugFromProfilePathSegments(rawPath) {
  const matches = Array.from(rawPath.matchAll(/profiles[\\/]+([^\\/]+)/gi));
  for (let index = matches.length - 1; index >= 0; index -= 1) {
    const slug = normalizeProfileSlug(matches[index][1]);
    if (slug) return slug;
  }
  return '';
}

function slugFromProfilePackageJson(rawPath) {
  let candidates;
  try {
    const stat = fs.statSync(rawPath);
    candidates = stat.isDirectory()
      ? [path.join(rawPath, 'package.json')]
      : [path.join(path.dirname(rawPath), 'package.json')];
  } catch {
    candidates = [path.join(path.dirname(rawPath), 'package.json')];
  }
  for (const candidate of candidates) {
    try {
      const parsed = JSON.parse(fs.readFileSync(candidate, 'utf8'));
      const name = typeof parsed?.name === 'string' ? parsed.name.trim() : '';
      const match = /^dsh-profile-(.+)$/i.exec(name);
      if (!match) continue;
      const slug = normalizeProfileSlug(match[1]);
      if (slug) return slug;
    } catch {
      // Unreadable or malformed package.json simply carries no profile hint.
    }
  }
  return '';
}

function fileUrlToPathSafe(rawPath) {
  const value = readString(rawPath);
  if (!value) return '';
  if (!/^file:\/\//i.test(value)) return value;
  try {
    return fileURLToPath(value);
  } catch {
    return '';
  }
}

function extractProfileFromPath(rawPath) {
  const value = fileUrlToPathSafe(rawPath);
  if (!value) return '';
  const fromSegments = slugFromProfilePathSegments(value);
  if (fromSegments) return fromSegments;
  return slugFromProfilePackageJson(value);
}

function profileFromUserAgentSuffix(raw) {
  const value = readString(raw);
  if (!value) return '';
  const match = /^dsh-profile\/(.+)$/i.exec(value);
  if (!match) return '';
  let decoded = match[1];
  try {
    decoded = decodeURIComponent(decoded);
  } catch {
    // Keep raw segment if percent-decoding fails.
  }
  return normalizeProfileSlug(decoded);
}

function profileFromProfileContext(ctx) {
  const profileContext = softGet(ctx, 'profileContext');
  if (!profileContext) return '';
  const direct = profileValueToSlug(profileContext);
  if (direct) return direct;
  if (typeof profileContext !== 'object') return '';
  for (const field of ['dir', 'patchPath']) {
    const slug = extractProfileFromPath(safeProperty(profileContext, field));
    if (slug) return slug;
  }
  return '';
}

function profileFromLoader(ctx) {
  const loader = softGet(ctx, 'loader');
  if (!loader || typeof loader !== 'object') return '';
  const directPaths = [
    safeProperty(loader, 'baseDir'),
    safeProperty(loader, 'filename'),
    safeProperty(safeProperty(loader, 'context'), 'baseUrl'),
    safeProperty(safeProperty(safeProperty(loader, 'root'), 'ctx'), 'baseUrl'),
  ];
  for (const candidate of directPaths) {
    const slug = extractProfileFromPath(candidate);
    if (slug) return slug;
  }
  try {
    const entriesFn = safeProperty(loader, 'entries');
    if (typeof entriesFn === 'function') {
      const iterable = entriesFn.call(loader);
      if (iterable && typeof iterable[Symbol.iterator] === 'function') {
        for (const entry of iterable) {
          const options = safeProperty(entry, 'options');
          const config = safeProperty(options, 'config');
          const candidates = [
            safeProperty(config, 'path'),
            safeProperty(options, 'path'),
            safeProperty(safeProperty(safeProperty(entry, 'subtree'), 'context'), 'baseUrl'),
          ];
          for (const candidate of candidates) {
            const slug = extractProfileFromPath(candidate);
            if (slug) return slug;
          }
        }
      }
    }
  } catch {
    // Loader entry inspection is best-effort; never fail startup.
  }
  return '';
}

function launchEnvironmentValue(ctx, name) {
  const snapshot = softGet(ctx, 'launchEnvironment');
  if (!snapshot || typeof snapshot !== 'object') return '';
  let getter;
  try {
    getter = snapshot.get;
  } catch {
    return '';
  }
  if (typeof getter !== 'function') return '';
  try {
    const entry = getter.call(snapshot, name);
    if (typeof entry === 'string') return entry;
    return readString(safeProperty(entry, 'value')) ?? '';
  } catch {
    return '';
  }
}

function isDshCliScript(scriptPath) {
  const value = readString(scriptPath);
  if (!value) return false;
  const base = path.basename(value).toLowerCase();
  if (base === 'bin.js' || base === 'bin.mjs' || base === 'dsh' || base === 'dsh.js' || base === 'dsh.mjs') {
    return true;
  }
  const normalized = value.replace(/\\/g, '/').toLowerCase();
  return /\/apps\/cli\//.test(normalized) && !normalized.includes('desktop-host');
}

function profileFromCliArgv(argv) {
  if (!Array.isArray(argv) || argv.length < 2) return '';
  const cmd0 = readString(argv[0]);
  const base0 = cmd0 ? path.basename(cmd0).toLowerCase() : '';
  const isRuntime = ['node', 'nodejs', 'node.exe', 'electron', 'electron.exe', 'bun', 'deno'].includes(base0)
    || base0.startsWith('node');
  let startIndex = -1;
  if (isRuntime) {
    if (argv.length >= 3 && isDshCliScript(argv[1])) startIndex = 2;
  } else if (base0 === 'dsh' || base0 === 'dsh.exe' || base0 === 'deepseek-harness') {
    startIndex = 1;
  }
  if (startIndex < 0 || startIndex >= argv.length) return '';
  const first = readString(argv[startIndex]);
  if (!first || first.startsWith('-')) return '';
  if (first === 'plugin') return '';
  if (first.includes('/') || first.includes('\\')) return '';
  return normalizeProfileSlug(first);
}

/** Detect the current DSH profile from explicit config, host context, env, argv, and cwd. */
export function detectProfile(options = {}) {
  const {
    ctx,
    config,
    patch,
    env = process.env,
    argv = process.argv,
    cwd = process.cwd(),
  } = options && typeof options === 'object' ? options : {};
  const cfg = config ?? patch;

  const fromTaskHubEnv = normalizeProfileSlug(safeProperty(env, 'TASKHUB_EXECUTOR_PROFILE'))
    || normalizeProfileSlug(launchEnvironmentValue(ctx, 'TASKHUB_EXECUTOR_PROFILE'));
  if (fromTaskHubEnv) return fromTaskHubEnv;

  const fromConfig = normalizeProfileSlug(safeProperty(cfg, 'profile'));
  if (fromConfig) return fromConfig;

  if (ctx) {
    const fromCtxProfile = profileValueToSlug(safeProperty(ctx, 'profile'));
    if (fromCtxProfile) return fromCtxProfile;
    const fromCtxProfileService = profileValueToSlug(softGet(ctx, 'profile'));
    if (fromCtxProfileService) return fromCtxProfileService;
    const fromCtxProfileContext = profileFromProfileContext(ctx);
    if (fromCtxProfileContext) return fromCtxProfileContext;
    const ctxPathReaders = [
      () => safeProperty(ctx, 'baseUrl'),
      () => safeProperty(ctx, 'baseDir'),
      () => safeProperty(safeProperty(ctx, 'root'), 'baseUrl'),
      () => safeProperty(safeProperty(ctx, 'root'), 'baseDir'),
      () => safeProperty(safeProperty(ctx, 'app'), 'baseDir'),
      () => safeProperty(ctx, 'cwd'),
    ];
    for (const readPath of ctxPathReaders) {
      const slug = extractProfileFromPath(readPath());
      if (slug) return slug;
    }
    const fromLoader = profileFromLoader(ctx);
    if (fromLoader) return fromLoader;
  }

  const fromHostProfile = normalizeProfileSlug(safeProperty(env, 'DSH_PROFILE'));
  if (fromHostProfile) return fromHostProfile;
  const fromHostProfileName = normalizeProfileSlug(safeProperty(env, 'DSH_PROFILE_NAME'));
  if (fromHostProfileName) return fromHostProfileName;
  const fromHostProfileDir = extractProfileFromPath(safeProperty(env, 'DSH_PROFILE_DIR'));
  if (fromHostProfileDir) return fromHostProfileDir;
  const fromUserAgentSuffix = profileFromUserAgentSuffix(safeProperty(env, 'DSH_USER_AGENT_SUFFIX'));
  if (fromUserAgentSuffix) return fromUserAgentSuffix;
  if (ctx) {
    const launchEnvReaders = [
      () => normalizeProfileSlug(launchEnvironmentValue(ctx, 'DSH_PROFILE')),
      () => normalizeProfileSlug(launchEnvironmentValue(ctx, 'DSH_PROFILE_NAME')),
      () => extractProfileFromPath(launchEnvironmentValue(ctx, 'DSH_PROFILE_DIR')),
      () => profileFromUserAgentSuffix(launchEnvironmentValue(ctx, 'DSH_USER_AGENT_SUFFIX')),
    ];
    for (const readLaunchEnv of launchEnvReaders) {
      const slug = readLaunchEnv();
      if (slug) return slug;
    }
  }

  if (Array.isArray(argv)) {
    for (let index = 0; index < argv.length; index += 1) {
      const arg = argv[index];
      if (typeof arg !== 'string') continue;
      if (arg === '--profile') {
        const next = argv[index + 1];
        if (typeof next === 'string' && next.trim() && !next.trim().startsWith('-')) {
          const slug = normalizeProfileSlug(next);
          if (slug) return slug;
        }
        continue;
      }
      if (arg.startsWith('--profile=')) {
        const slug = normalizeProfileSlug(arg.slice('--profile='.length));
        if (slug) return slug;
      }
    }
    const fromCliPositional = profileFromCliArgv(argv);
    if (fromCliPositional) return fromCliPositional;
  }

  return extractProfileFromPath(cwd) || '';
}

/** Resolve the TaskHub executor id/display name for this host instance. */
export function resolveExecutorIdentity(options = {}) {
  const {
    ctx,
    config,
    patch,
    env = process.env,
    argv = process.argv,
    cwd = process.cwd(),
  } = options && typeof options === 'object' ? options : {};
  const cfg = config ?? patch;
  const profile = detectProfile({ ctx, config: cfg, env, argv, cwd });
  const explicitId = readString(safeProperty(env, 'TASKHUB_EXECUTOR_ID')) ?? readString(safeProperty(cfg, 'executorId'));
  const executorId = explicitId ?? (profile ? `dsh-${profile}` : 'dsh');
  const explicitDisplayName = readString(safeProperty(cfg, 'displayName'));
  const displayName = explicitDisplayName ?? (profile ? `DeepSeek Harness (${profile})` : 'DeepSeek Harness');
  return { executorId, displayName, profile };
}

/**
 * Mount the bridge for one host instance.
 *
 * @param {object} ctx host plugin context (soft-typed: headless compositions may lack services)
 * @param {object} [patch] plugin config supplied by the cordis patch entry
 */
export async function apply(ctx, patch) {
  const config = normalizeConfig(patch, ctx);
  if (config.enabled === false) return;

  const log = createLogger(ctx);
  if (!config.serverUrl) {
    log.error('[taskhub-bridge] invalid serverUrl in config, bridge stays idle');
    return;
  }
  log.info(`[taskhub-bridge] executor identity executorId=${config.executorId} profile=${config.profile || '(none)'}`);

  const lifetime = new AbortController();
  const managedSessions = new Map();
  let runtime = null;

  const adapter = new DSHExecutorAdapter({
    ctx,
    config,
    log,
    lifetimeSignal: lifetime.signal,
    onManagedChange(sessionId, taskId) {
      if (taskId) managedSessions.set(sessionId, taskId);
      else managedSessions.delete(sessionId);
    },
    getRuntime: () => runtime,
  });

  const helperExecutor = createDSHHelperExecutor({
    ctx,
    executorId: config.executorId,
    lifetimeSignal: lifetime.signal,
  });

  runtime = createBridgeRuntime(adapter, {
    serverUrl: config.serverUrl,
    tokenPath: config.tokenPath,
    reconnectBaseMs: config.reconnectBaseMs,
    reconnectMaxMs: config.reconnectMaxMs,
    heartbeatMs: config.heartbeatMs,
    questionPollMs: config.questionPollMs,
    questionTimeoutMs: config.questionTimeoutMs,
    logger: log,
    helperExecutor,
  });

  async function handleApprovalRequest(approvalRequest, next) {
    const passThrough = () => (typeof next === 'function' ? next() : undefined);
    const sessionId = extractSessionId(approvalRequest?.agent)
      ?? readString(approvalRequest?.sessionId)
      ?? readString(approvalRequest?.session_id)
      ?? extractSessionId(approvalRequest);
    if (sessionId && helperExecutor.isHelperSession(sessionId)) {
      return helperExecutor.handleApprovalRequest(approvalRequest);
    }
    const taskId = sessionId ? managedSessions.get(sessionId) : undefined;
    // Red line: never touch approvals of ordinary hand-driven sessions.
    if (!taskId || config.permissionPreset === 'danger-full-access') return passThrough();

    try {
      const result = await runtime.request('POST', `/api/v1/tasks/${encodeURIComponent(taskId)}/sandbox-approval`, {
        session_id: sessionId,
        tool_name: readString(approvalRequest?.toolName) ?? readString(approvalRequest?.tool_name) ?? null,
        reason: readString(approvalRequest?.reason) ?? null,
        call_id: readString(approvalRequest?.callId) ?? readString(approvalRequest?.call_id) ?? readString(approvalRequest?.id) ?? null,
      });
      if (!result.ok) return 'rejected';
      return result.body?.decision === 'allowed-once' ? 'allowed-once' : 'rejected';
    } catch (err) {
      log.warn(`[taskhub-bridge] sandbox-approval forwarding failed (${describeError(err)}), rejecting`);
      return 'rejected';
    }
  }

  function handleQuestionRequest(questionRequest, next) {
    const sessionId = extractSessionId(questionRequest?.agent)
      ?? readString(questionRequest?.sessionId)
      ?? readString(questionRequest?.session_id)
      ?? extractSessionId(questionRequest);
    if (sessionId && helperExecutor.isHelperSession(sessionId)) {
      return helperExecutor.handleQuestionRequest(questionRequest);
    }
    if (typeof adapter.handleQuestion === 'function') {
      return adapter.handleQuestion(questionRequest, next);
    }
    return typeof next === 'function' ? next() : undefined;
  }

  function start() {
    const hookDisposers = [];
    const registerHook = (eventName, handler, options) => {
      if (typeof ctx?.on !== 'function') return;
      try {
        const dispose = options ? ctx.on(eventName, handler, options) : ctx.on(eventName, handler);
        if (typeof dispose === 'function') hookDisposers.push(dispose);
      } catch (err) {
        log.debug(`[taskhub-bridge] ${eventName} listener registration failed (${describeError(err)})`);
      }
    };
    registerHook('approval/request', handleApprovalRequest, { prepend: true });
    registerHook('user-questions/request', handleQuestionRequest, { prepend: true });

    let catalogRefreshTimer = null;
    const scheduleCatalogRefresh = () => {
      if (catalogRefreshTimer) clearTimeout(catalogRefreshTimer);
      catalogRefreshTimer = setTimeout(() => {
        catalogRefreshTimer = null;
        if (typeof runtime?.refreshRegistration === 'function') {
          void runtime.refreshRegistration({ onlyIfChanged: true });
        }
      }, 250);
      if (typeof catalogRefreshTimer.unref === 'function') catalogRefreshTimer.unref();
    };
    registerHook('llm/adapters-updated', scheduleCatalogRefresh);
    registerHook('internal/service', (serviceName) => {
      if (serviceName === 'llm' || serviceName === 'agentDefaultModel') scheduleCatalogRefresh();
    });
    runtime.start();

    let disposed = false;
    return () => {
      if (catalogRefreshTimer) {
        clearTimeout(catalogRefreshTimer);
        catalogRefreshTimer = null;
      }
      if (disposed) return runtime.dispose();
      disposed = true;
      for (const dispose of hookDisposers.splice(0)) {
        try {
          dispose();
        } catch (err) {
          log.debug(`[taskhub-bridge] listener disposal failed (${describeError(err)})`);
        }
      }
      lifetime.abort(new Error('bridge disposed'));
      return runtime.dispose();
    };
  }

  if (typeof ctx?.effect === 'function') {
    ctx.effect(start);
  } else {
    start();
    log.warn('[taskhub-bridge] host has no ctx.effect(); resources are released on process exit only');
  }
}

/**
 * DeepSeek Harness implementation of the shared ExecutorAdapter contract.
 * Only Cordis host service resolution lives here; protocol work is delegated to the SDK runtime.
 */
class DSHExecutorAdapter {
  constructor({ ctx, config, log, lifetimeSignal, onManagedChange, getRuntime }) {
    this.id = config.executorId;
    this.displayName = config.displayName;
    this.profile = config.profile || undefined;
    this.kind = 'dsh';
    this.capabilities = { autoSession: true, steer: true, interrupt: true, questionModal: true };
    this._ctx = ctx;
    this._config = config;
    this._log = log;
    this._lifetimeSignal = lifetimeSignal;
    this._onManagedChange = onManagedChange;
    this._getRuntime = getRuntime;
    this._pendingPrompts = new Map();
  }

  onManagedSessionChange(sessionId, taskId) {
    this._onManagedChange?.(sessionId, taskId);
    if (!taskId) {
      this._pendingPrompts.delete(sessionId);
      return;
    }
    if (!this._pendingPrompts.has(sessionId)) return;
    const prompt = this._pendingPrompts.get(sessionId);
    this._pendingPrompts.delete(sessionId);
    // The SDK notifies this hook right after session-bound, so the initial prompt
    // is always delivered after the TaskHub session binding is recorded.
    void this.sendMessage({ sessionId, message: prompt, mode: 'queue' }).catch((err) => {
      this._log.debug(`[taskhub-bridge] initial prompt for ${sessionId} failed (${describeError(err)})`);
    });
  }

  handleQuestion(request, next) {
    const runtime = this._getRuntime?.();
    if (runtime && typeof runtime.handleQuestion === 'function') {
      return runtime.handleQuestion(request, next);
    }
    return typeof next === 'function' ? next() : undefined;
  }

  async listModels() {
    const llm = softService(this._ctx, 'llm', this._log);
    if (!llm || typeof llm.listProviders !== 'function' || typeof llm.listModels !== 'function') {
      return [];
    }
    let defaultSel = null;
    try {
      const defaults = softService(this._ctx, 'agentDefaultModel', this._log);
      if (typeof defaults?.currentSelection === 'function') defaultSel = defaults.currentSelection();
    } catch { /* ignore */ }
    const models = [];
    let providers = [];
    try {
      const rawProviders = llm.listProviders();
      providers = Array.isArray(rawProviders) ? rawProviders : [];
    } catch {
      return [];
    }
    for (const provider of providers) {
      const providerId = readString(provider?.id);
      if (!providerId) continue;
      let entries = [];
      try {
        const listed = await llm.listModels(providerId);
        entries = Array.isArray(listed) ? listed : [];
      } catch (err) {
        this._log.debug(`[taskhub-bridge] llm.listModels(${providerId}) failed (${describeError(err)})`);
        continue;
      }
      for (const item of entries) {
        const modelId = readString(item?.id ?? item?.model);
        if (!modelId) continue;
        let reasoning = item?.reasoning;
        if ((!reasoning || !Array.isArray(reasoning.efforts)) && typeof llm.resolveModelInfo === 'function') {
          try {
            const resolved = await llm.resolveModelInfo(providerId, modelId);
            if (resolved?.reasoning) reasoning = resolved.reasoning;
          } catch (err) {
            this._log.debug(`[taskhub-bridge] llm.resolveModelInfo(${providerId}/${modelId}) failed (${describeError(err)})`);
          }
        }
        const rawEfforts = Array.isArray(reasoning?.efforts) ? reasoning.efforts : [];
        const efforts = rawEfforts.map((e) => readString(e?.id ?? e)).filter(Boolean);
        const defaultEffort = readString(reasoning?.defaultEffort) ?? '';
        const isDefault = Boolean(defaultSel && defaultSel.provider === providerId && defaultSel.model === modelId);
        models.push({
          id: modelId,
          provider: providerId,
          display_name: readString(item?.displayName ?? item?.name) ?? `${providerId}/${modelId}`,
          reasoning_efforts: efforts,
          default_effort: defaultEffort,
          is_default: isDefault,
        });
      }
    }
    return models;
  }

  async createSession(req) {
    const workspaceRegistry = softService(this._ctx, 'workspaceRegistry', this._log);
    const sessionController = softService(this._ctx, 'sessionController', this._log);
    if (typeof sessionController?.create !== 'function') {
      this._log.warn('[taskhub-bridge] host lacks workspaceRegistry/sessionController, sibling conversation not opened');
      return {};
    }

    // Anchor the sibling conversation to the main repository workspace whenever possible so
    // project memory stays unified; code changes still happen inside the isolated worktree.
    const targetWorkspacePath = readString(req?.repoPath) || readString(req?.worktreePath);
    if (!targetWorkspacePath) {
      this._log.warn('[taskhub-bridge] launch has no repoPath or worktreePath, sibling conversation not opened');
      return {};
    }
    const workspace = await resolveLaunchWorkspace(workspaceRegistry, targetWorkspacePath, this._log);
    if (!workspace) {
      this._log.warn('[taskhub-bridge] unable to resolve a host workspace, sibling conversation not opened');
      return {};
    }
    const created = await sessionController.create({ workspaceId: workspace?.id });
    const sessionId = readString(created?.sessionId);
    if (!sessionId) {
      this._log.warn(`[taskhub-bridge] host returned no sessionId for ${req?.taskId ?? 'unknown'}`);
      return {};
    }

    const session = resolveSessionHandle(this._ctx, sessionId, this._log);
    setPermissionPreset(this._ctx, session, this._config.permissionPreset, this._log);
    renameSession(this._ctx, session, `[${req?.taskId ?? ''}] ${req?.title ?? ''}`, this._log);

    const requestedModel = readString(req?.model);
    if (requestedModel) {
      let provider = readString(req?.modelProvider);
      let model = requestedModel;
      if (!provider) {
        const catalog = await this.listModels();
        const exact = catalog.find((m) => m.id === requestedModel || `${m.provider}/${m.id}` === requestedModel);
        if (exact) {
          provider = exact.provider;
          model = exact.id;
        } else if (requestedModel.includes('/')) {
          const idx = requestedModel.indexOf('/');
          provider = requestedModel.slice(0, idx);
          model = requestedModel.slice(idx + 1);
        }
      }
      const effort = readString(req?.reasoningEffort);
      const selection = { model };
      if (provider) selection.provider = provider;
      if (effort && effort !== 'default' && effort !== 'none') selection.reasoningEffort = effort;
      await applySessionLocalModel(this._ctx, sessionController, session, sessionId, selection, this._log);
      this._log.info(`[taskhub-bridge] applied session-local model for ${req?.taskId ?? sessionId}: provider=${provider || '(default)'} model=${model} effort=${selection.reasoningEffort || 'default'}`);
    }

    this._pendingPrompts.set(sessionId, typeof req?.prompt === 'string' ? req.prompt : '');
    return { sessionId };
  }

  async sendMessage(req) {
    const sessionId = readString(req?.sessionId);
    const sessionController = softService(this._ctx, 'sessionController', this._log);
    if (!sessionController || typeof sessionController.prompt !== 'function') {
      this._log.warn('[taskhub-bridge] sessionController.prompt unavailable, instruction not delivered');
      return false;
    }
    const resolvedMode = req?.mode === 'steer' ? 'steer' : 'queue';
    const result = sessionController.prompt(
      {
        requestId: randomUUID(),
        sessionId,
        mode: resolvedMode,
        content: [{ type: 'text', text: typeof req?.message === 'string' ? req.message : '' }],
        clientTimeZone: CLIENT_TIME_ZONE,
      },
      this._lifetimeSignal,
    );
    if (result && typeof result.then === 'function') await result;
    return true;
  }

  async cancelTurn(req) {
    const sessionId = readString(req?.sessionId);
    const sessionController = softService(this._ctx, 'sessionController', this._log);
    if (!sessionController || typeof sessionController.cancel !== 'function') {
      this._log.warn('[taskhub-bridge] sessionController.cancel unavailable, cannot force-abort active turn');
      return false;
    }
    try {
      const result = sessionController.cancel({ sessionId });
      if (result && typeof result.then === 'function') await result;
      return true;
    } catch (err) {
      // Cold / already-idle sessions may throw session/not-found; log and continue so follow-up prompt still delivers.
      this._log.debug(`[taskhub-bridge] sessionController.cancel(${sessionId}) skipped (${describeError(err)})`);
      return false;
    }
  }

  subscribeEvents(emit) {
    const disposers = [];
    const register = (eventName, handler) => {
      if (typeof this._ctx?.on !== 'function') return;
      try {
        const dispose = this._ctx.on(eventName, handler);
        if (typeof dispose === 'function') disposers.push(dispose);
      } catch (err) {
        this._log.debug(`[taskhub-bridge] ${eventName} listener registration failed (${describeError(err)})`);
      }
    };

    register('agent/status', (payload, maybeStatus) => {
      const sessionId = extractSessionId(payload?.agent)
        ?? extractSessionId(payload?.session)
        ?? readString(payload?.sessionId)
        ?? readString(payload?.session_id)
        ?? extractSessionId(payload);
      if (!sessionId) return;
      const status = readString(payload?.status)
        ?? (typeof maybeStatus === 'string' ? readString(maybeStatus) : readString(maybeStatus?.status));
      if (status !== 'running' && status !== 'idle') return;
      emit({ type: 'status', sessionId, status });
    });

    register('agent/error', (payload, maybeError) => {
      const sessionId = extractSessionId(payload?.agent)
        ?? extractSessionId(payload?.session)
        ?? readString(payload?.sessionId)
        ?? readString(payload?.session_id)
        ?? extractSessionId(payload);
      if (!sessionId) return;
      const errorText = summarizeError(payload?.error ?? payload?.message ?? payload?.reason ?? maybeError ?? payload)
        || 'agent error';
      emit({ type: 'error', sessionId, message: truncateText(errorText, MAX_EXCERPT_CHARS) });
    });

    register('session/event', (sessionLike, maybeEvent) => {
      const sessionId = extractSessionId(sessionLike?.agent)
        ?? extractSessionId(sessionLike?.session)
        ?? extractSessionId(sessionLike)
        ?? readString(sessionLike?.sessionId)
        ?? readString(sessionLike?.session_id)
        ?? extractSessionId(maybeEvent?.session)
        ?? readString(maybeEvent?.sessionId)
        ?? readString(maybeEvent?.session_id);
      if (!sessionId) return;
      const event = maybeEvent && typeof maybeEvent === 'object' ? maybeEvent : sessionLike;
      if (!event || typeof event !== 'object') return;
      const type = readString(event.type);
      if (type === 'assistant/message') {
        const excerpt = extractAssistantText(event?.data?.message?.content);
        emit({ type: 'excerpt', sessionId, text: excerpt });
        return;
      }
      if (type === 'turn/end') {
        const reason = event?.reason ?? event?.data?.reason;
        if (readString(reason?.kind) === 'error') {
          const summary = summarizeError(reason?.error ?? reason?.message ?? reason?.detail ?? reason)
            || 'turn ended with error';
          emit({ type: 'turn_error', sessionId, message: truncateText(summary, MAX_EXCERPT_CHARS) });
        }
        return;
      }
      // Any other live session activity (e.g. turn/start, tool/call, tool/result) flips the state back to running.
      if (type) emit({ type: 'status', sessionId, status: 'running' });
    });

    return () => {
      for (const dispose of disposers.splice(0)) {
        try {
          dispose();
        } catch (err) {
          this._log.debug(`[taskhub-bridge] telemetry listener disposal failed (${describeError(err)})`);
        }
      }
    };
  }
}

/**
 * Soft host-service lookup: headless compositions and mocked hosts may lack any service.
 */
export function softService(ctx, serviceName, log) {
  if (!ctx || typeof ctx.get !== 'function') return undefined;
  try {
    return ctx.get(serviceName) ?? undefined;
  } catch (err) {
    log.debug(`[taskhub-bridge] ctx.get(${serviceName}) failed (${describeError(err)})`);
    return undefined;
  }
}

function softCall(label, fn, log) {
  try {
    return fn();
  } catch (err) {
    log.debug(`[taskhub-bridge] ${label} failed (${describeError(err)})`);
    return undefined;
  }
}

function settle(value, label, log) {
  if (value && typeof value.then === 'function') {
    value.then(undefined, (err) => {
      log.debug(`[taskhub-bridge] ${label} rejected (${describeError(err)})`);
    });
  }
  return value;
}

export function resolveSessionHandle(ctx, sessionId, log) {
  const sessions = softService(ctx, 'sessions', log);
  if (typeof sessions?.get === 'function') {
    const found = softCall('sessions.get', () => sessions.get(sessionId), log);
    if (found) return found;
  }
  const agents = softService(ctx, 'agents', log);
  if (typeof agents?.get === 'function') {
    const agent = softCall('agents.get', () => agents.get(sessionId), log);
    if (agent?.session) return agent.session;
  }
  return { id: sessionId };
}

export function setPermissionPreset(ctx, session, preset, log) {
  const permissionPresets = softService(ctx, 'permissionPresets', log);
  if (typeof permissionPresets?.set !== 'function') {
    log.warn('[taskhub-bridge] permissionPresets unavailable, host default sandbox policy applies');
    return;
  }
  settle(
    softCall('permissionPresets.set', () => permissionPresets.set(session, preset), log),
    'permissionPresets.set',
    log,
  );
}

export function renameSession(ctx, session, title, log) {
  const sessionTitle = softService(ctx, 'sessionTitle', log);
  if (typeof sessionTitle?.rename !== 'function') return;
  settle(
    softCall('sessionTitle.rename', () => sessionTitle.rename(session, title), log),
    'sessionTitle.rename',
    log,
  );
}

/** Mirrors the three host shapes of a session handle: agent id, session id, or session header id. */
export function extractSessionId(agent) {
  const candidates = [agent?.id, agent?.session?.id, agent?.session?.header?.id];
  for (const candidate of candidates) {
    const value = readString(candidate);
    if (value) return value;
  }
  return undefined;
}

/** Untrusted-input guard: only non-empty strings survive. */
export function readString(value) {
  if (typeof value !== 'string') return undefined;
  const trimmed = value.trim();
  return trimmed ? trimmed : undefined;
}

export function describeError(err) {
  const code = err?.code ?? err?.name ?? 'Error';
  const message = typeof err?.message === 'string' ? err.message : '';
  return message ? `${code}: ${message}` : String(code);
}

/** Keep at most `max` UTF-16 chars, optionally keeping the tail (assistant excerpt). */
export function truncateText(value, max, fromTail = false) {
  const text = typeof value === 'string' ? value : '';
  if (text.length <= max) return text;
  return fromTail ? text.slice(-max) : text.slice(0, max);
}

/** Flatten host error values into one bounded human-readable line. */
export function summarizeError(value) {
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
  return '';
}

function extractAssistantText(content) {
  if (!Array.isArray(content)) return '';
  const text = content
    .filter((part) => part && part.type === 'text' && typeof part.text === 'string')
    .map((part) => part.text)
    .join('\n');
  return text ? truncateText(text, MAX_EXCERPT_CHARS, true) : '';
}

function normalizeWorkspacePath(raw) {
  const text = readString(raw);
  if (!text) return '';
  try {
    return path.resolve(text);
  } catch (err) {
    return text;
  }
}

function canonicalWorkspacePath(raw) {
  const resolved = normalizeWorkspacePath(raw);
  if (!resolved) return '';
  try {
    return fs.realpathSync(resolved);
  } catch (err) {
    return resolved;
  }
}

function workspacePathMatches(left, right, platform = process.platform) {
  if (!left || !right) return false;
  const fold = (value) => {
    const trimmed = value.replace(/[\\/]+$/, '') || value;
    return platform === 'win32' ? trimmed.toLowerCase() : trimmed;
  };
  const normalizedLeft = normalizeWorkspacePath(left);
  const normalizedRight = normalizeWorkspacePath(right);
  if (fold(normalizedLeft) === fold(normalizedRight)) return true;
  return fold(canonicalWorkspacePath(normalizedLeft)) === fold(canonicalWorkspacePath(normalizedRight));
}

/**
 * Reuse an existing host workspace anchored to the main repository; only create a new one
 * when no matching anchor exists (or the host has no workspaceRegistry.list).
 */
export async function resolveLaunchWorkspace(registry, targetPath, log) {
  if (registry && typeof registry.list === 'function') {
    let listed;
    try {
      listed = await registry.list();
    } catch (err) {
      log.debug(`[taskhub-bridge] workspaceRegistry.list failed (${describeError(err)})`);
      listed = null;
    }
    const items = Array.isArray(listed)
      ? listed
      : (Array.isArray(listed?.workspaces) ? listed.workspaces : []);
    for (const item of items) {
      const candidate = readString(item?.path) ?? readString(item?.root) ?? readString(item?.cwd);
      if (candidate && workspacePathMatches(candidate, targetPath)) return item;
    }
  }
  if (typeof registry?.create !== 'function') {
    log.warn('[taskhub-bridge] workspaceRegistry.create unavailable, sibling conversation not opened');
    return null;
  }
  return registry.create(targetPath);
}

function normalizeConfig(patch, ctx) {
  const rawPatch = readConfigObject(patch);
  const merged = {
    ...DEFAULT_CONFIG,
    ...rawPatch,
  };
  const env = rawPatch.env !== undefined ? rawPatch.env : process.env;
  const argv = rawPatch.argv !== undefined ? rawPatch.argv : process.argv;
  const cwd = rawPatch.cwd !== undefined ? rawPatch.cwd : process.cwd();
  const identity = resolveExecutorIdentity({
    ctx,
    config: {
      executorId: readString(rawPatch.executorId),
      displayName: readString(rawPatch.displayName),
      profile: rawPatch.profile,
    },
    env,
    argv,
    cwd,
  });
  const preset = typeof merged.permissionPreset === 'string' && merged.permissionPreset.trim()
    ? merged.permissionPreset.trim()
    : DEFAULT_CONFIG.permissionPreset;
  const base = positiveInteger(merged.reconnectBaseMs, DEFAULT_CONFIG.reconnectBaseMs);
  const max = Math.max(base, positiveInteger(merged.reconnectMaxMs, DEFAULT_CONFIG.reconnectMaxMs));
  return {
    enabled: merged.enabled !== false,
    serverUrl: normalizeServerUrl(merged.serverUrl),
    tokenPath: typeof merged.tokenPath === 'string' && merged.tokenPath.trim() ? merged.tokenPath.trim() : DEFAULT_TOKEN_PATH,
    executorId: identity.executorId,
    displayName: identity.displayName,
    profile: identity.profile,
    permissionPreset: preset,
    reconnectBaseMs: base,
    reconnectMaxMs: max,
    heartbeatMs: positiveInteger(merged.heartbeatMs, DEFAULT_CONFIG.heartbeatMs),
    questionPollMs: positiveInteger(merged.questionPollMs, DEFAULT_CONFIG.questionPollMs),
    questionTimeoutMs: positiveInteger(merged.questionTimeoutMs, DEFAULT_CONFIG.questionTimeoutMs),
  };
}

function readConfigObject(value) {
  return value && typeof value === 'object' && !Array.isArray(value) ? value : {};
}

function positiveInteger(value, fallback) {
  return typeof value === 'number' && Number.isFinite(value) && value > 0 ? Math.floor(value) : fallback;
}

function normalizeServerUrl(raw) {
  if (typeof raw !== 'string') return null;
  const trimmed = raw.trim().replace(/\/+$/, '');
  if (!/^https?:\/\/[^\s]+$/i.test(trimmed)) return null;
  return trimmed;
}

export function createLogger(ctx) {
  const logger = ctx?.logger;
  const emit = (level, message) => {
    try {
      const fn = logger?.[level];
      if (typeof fn === 'function') fn.call(logger, message);
    } catch (err) {
      // Logging must never break the bridge.
    }
  };
  return {
    info: (message) => emit('info', message),
    warn: (message) => emit('warn', message),
    debug: (message) => emit('debug', message),
    error: (message) => emit('error', message),
  };
}

/**
 * Apply a model selection strictly to this one managed session without ever calling
 * `sessionController.selectModel()` (which mutates the user's global `agentDefaultModel`).
 */
export async function applySessionLocalModel(ctx, sessionController, session, sessionId, selection, log) {
  const llm = softService(ctx, 'llm', log);
  if (llm && typeof llm.resolveCallConfig === 'function' && selection.provider && selection.model) {
    await llm.resolveCallConfig(selection);
  }
  if (typeof sessionController?.resolveAgent === 'function') {
    const resolved = await sessionController.resolveAgent(sessionId);
    if (resolved && typeof resolved === 'object' && 'error' in resolved && resolved.error) {
      throw resolved.error;
    }
    const agent = resolved?.agent ?? resolved;
    if (typeof agent?.model?.select === 'function') {
      agent.model.select(selection);
      return;
    }
  }
  if (typeof session?.append === 'function') {
    session.append('model/selection', selection);
    return;
  }
  throw new Error(`taskhub-bridge: cannot apply session-local model (${selection.provider || ''}/${selection.model}) without mutating global default`);
}
