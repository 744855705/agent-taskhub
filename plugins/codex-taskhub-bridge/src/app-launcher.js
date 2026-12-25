/**
 * Optional, best-effort cross-platform Codex Desktop App launcher.
 *
 * Headless execution via `codex app-server` NEVER requires the GUI app to be
 * open. This module is only invoked when the user explicitly opts in via
 * `--launch-app` (or `launchApp: true`), and any launch failure is logged as
 * a warning without blocking task execution.
 *
 * Runtime dependencies: Node >= 20 built-ins only.
 */
import fs from 'node:fs';
import path from 'node:path';
import { spawn, spawnSync } from 'node:child_process';

/**
 * Resolve ordered launch candidates for the Codex Desktop App on a given OS.
 * Pure helper so all three platforms can be unit-tested deterministically.
 *
 * @param {object} [options]
 * @param {string} [options.platform] process.platform override
 * @param {string} [options.appCmd] explicit user override command
 * @param {Record<string, string|undefined>} [options.env] environment map
 * @param {(p: string) => boolean} [options.existsSync] fs.existsSync override
 * @returns {Array<{command: string, args: string[], shell?: boolean, label: string}>}
 */
export function resolveAppLaunchCandidates(options = {}) {
  const platform = options.platform || process.platform;
  const env = options.env || process.env;
  const exists = typeof options.existsSync === 'function' ? options.existsSync : fs.existsSync;
  const explicit = typeof options.appCmd === 'string' ? options.appCmd.trim() : '';

  if (explicit) {
    return [{ command: explicit, args: [], shell: true, label: explicit }];
  }

  if (platform === 'darwin') {
    return [
      { command: 'open', args: ['-a', 'Codex'], shell: false, label: 'open -a Codex' },
      { command: 'open', args: ['-a', 'ChatGPT'], shell: false, label: 'open -a ChatGPT' },
    ];
  }

  if (platform === 'win32') {
    const localAppData = env.LOCALAPPDATA || '';
    const candidates = [];
    if (localAppData) {
      const exePaths = [
        path.win32.join(localAppData, 'Programs', 'Codex', 'Codex.exe'),
        path.win32.join(localAppData, 'OpenAI', 'Codex', 'Codex.exe'),
        path.win32.join(localAppData, 'Programs', 'ChatGPT', 'ChatGPT.exe'),
      ];
      for (const exe of exePaths) {
        if (exists(exe)) {
          candidates.push({ command: exe, args: [], shell: false, label: exe });
        }
      }
    }
    candidates.push({
      command: 'cmd.exe',
      args: ['/d', '/c', 'start', '', 'codex://'],
      shell: false,
      label: 'start codex://',
    });
    return candidates;
  }

  // Linux / POSIX fallback
  const candidates = [];
  const linuxPaths = [
    '/usr/lib/chatgpt/ChatGPT',
    '/usr/bin/codex-desktop',
    '/usr/bin/chatgpt',
  ];
  for (const bin of linuxPaths) {
    if (exists(bin)) {
      candidates.push({ command: bin, args: [], shell: false, label: bin });
    }
  }
  if (exists('/usr/share/applications/chatgpt.desktop')) {
    candidates.push({ command: 'gtk-launch', args: ['chatgpt'], shell: false, label: 'gtk-launch chatgpt' });
  }
  if (exists('/usr/share/applications/codex.desktop')) {
    candidates.push({ command: 'gtk-launch', args: ['codex'], shell: false, label: 'gtk-launch codex' });
  }
  return candidates;
}

/**
 * Best-effort check whether Codex / ChatGPT Desktop GUI is already running.
 */
export function isCodexAppRunning(platform = process.platform) {
  try {
    if (platform === 'win32') {
      const res = spawnSync('tasklist', ['/NH'], {
        encoding: 'utf8',
        windowsHide: true,
        timeout: 2000,
      });
      if (res.status !== 0) return false;
      return /\b(Codex|ChatGPT)\.exe\b/i.test(res.stdout || '');
    }
    const pattern = platform === 'darwin' ? 'Codex\\.app|ChatGPT\\.app' : '/chatgpt/ChatGPT|codex-desktop';
    const res = spawnSync('pgrep', ['-f', pattern], {
      encoding: 'utf8',
      timeout: 2000,
    });
    return res.status === 0 && Boolean((res.stdout || '').trim());
  } catch {
    return false;
  }
}

/**
 * Launch the Codex Desktop App in detached background mode (best-effort).
 * Never throws; returns `{ launched, alreadyRunning, candidate, reason }`.
 */
export function launchCodexApp(options = {}) {
  const platform = options.platform || process.platform;
  const logger = options.logger;
  const logInfo = (msg) => { try { logger?.info?.(msg); } catch { /* ignore */ } };
  const logWarn = (msg) => { try { logger?.warn?.(msg); } catch { /* ignore */ } };

  if (!options.force && !options.appCmd && isCodexAppRunning(platform)) {
    logInfo('[codex-taskhub-bridge] Codex desktop app is already running; skipping --launch-app');
    return { launched: false, alreadyRunning: true, candidate: null, reason: 'already_running' };
  }

  const candidates = resolveAppLaunchCandidates(options);
  if (candidates.length === 0) {
    logWarn(`[codex-taskhub-bridge] --launch-app found no Codex desktop binary on ${platform}; continuing headless (pass --app-cmd to specify one)`);
    return { launched: false, alreadyRunning: false, candidate: null, reason: 'no_candidate' };
  }

  const chosen = candidates[0];
  try {
    const child = spawn(chosen.command, chosen.args, {
      detached: true,
      stdio: 'ignore',
      shell: Boolean(chosen.shell),
      windowsHide: true,
      env: options.env || process.env,
    });
    child.on('error', (err) => {
      logWarn(`[codex-taskhub-bridge] --launch-app (${chosen.label}) failed: ${err?.message || err}; continuing headless`);
    });
    child.unref();
    logInfo(`[codex-taskhub-bridge] launched Codex desktop app via: ${chosen.label}`);
    return { launched: true, alreadyRunning: false, candidate: chosen.label, reason: 'launched' };
  } catch (err) {
    logWarn(`[codex-taskhub-bridge] --launch-app (${chosen.label}) failed: ${err?.message || err}; continuing headless`);
    return { launched: false, alreadyRunning: false, candidate: chosen.label, reason: err?.message || 'spawn_error' };
  }
}
