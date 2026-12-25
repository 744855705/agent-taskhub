#!/usr/bin/env node
/**
 * CLI entrypoint for codex-taskhub-bridge (TaskHub ExecutorAdapter over codex app-server).
 */
import process from 'node:process';
import { DEFAULT_SERVER_URL } from '../../../packages/taskhub-executor-sdk/src/index.js';
import { resolveTokenPath, startCodexBridge } from '../src/index.js';

const USAGE = `codex-taskhub-bridge — TaskHub Codex Client Executor Bridge

Usage:
  codex-taskhub-bridge [options]

Options:
  --executor-id <id>         Registered executor ID (default: TASKHUB_EXECUTOR_ID or "codex")
  --display-name <name>      Human-readable display name (default: "Codex Client")
  --server-url <url>         TaskHub HTTP origin (default: TASKHUB_URL or "${DEFAULT_SERVER_URL}")
  --token-path <path>        Executor token path (default: ~/.taskhub/executor.token)
  --codex-bin <path>         Codex CLI binary (default: "codex")
  --approval-policy <policy> Codex approvalPolicy for thread/start (default: "never")
  --dry-run                  Print resolved JSON options and exit without connecting
  -h, --help                 Show this help message
`;

function parseArgs(argv) {
  const opts = {
    executorId: process.env.TASKHUB_EXECUTOR_ID || 'codex',
    displayName: 'Codex Client',
    serverUrl: process.env.TASKHUB_URL || DEFAULT_SERVER_URL,
    tokenPath: undefined,
    codexBin: 'codex',
    approvalPolicy: 'never',
    dryRun: false,
    help: false,
  };

  for (let i = 0; i < argv.length; i += 1) {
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
  }
  return opts;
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
    process.stdout.write(`${JSON.stringify({
      ok: true,
      dry_run: true,
      executor_id: opts.executorId,
      display_name: opts.displayName,
      server_url: opts.serverUrl,
      token_path: resolvedTokenPath,
      codex_bin: opts.codexBin,
      approval_policy: opts.approvalPolicy,
    }, null, 2)}\n`);
    process.exit(0);
  }

  const bridge = startCodexBridge({
    executorId: opts.executorId,
    displayName: opts.displayName,
    serverUrl: opts.serverUrl,
    tokenPath: resolvedTokenPath,
    codexBin: opts.codexBin,
    approvalPolicy: opts.approvalPolicy,
  });

  const shutdown = async () => {
    try {
      await bridge.dispose();
    } finally {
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
