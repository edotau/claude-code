'use strict';
// Registers the Databricks chat model provider, its status-bar profile summary and the refresh command.
const { execFile } = require('node:child_process');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const vscode = require('vscode');
const { VENDOR, ChatProvider } = require('./lib/chat-provider');
const { showModelsPanel } = require('./lib/models-panel');

const SUBPROCESS_TIMEOUT_MS = 60_000; // bounds a hung claude-code child
const MAX_BUFFER = 10_485_760;

function runBinary(binary, argv, log) {
  return new Promise((resolve, reject) => {
    execFile(binary, argv, { maxBuffer: MAX_BUFFER, timeout: SUBPROCESS_TIMEOUT_MS }, (err, stdout, stderr) => {
      if (!err) {
        if (log && stderr && stderr.trim()) {
          for (const line of stderr.trim().split('\n')) if (line.trim()) log(`[stderr] ${line.trim()}`);
        }
        return resolve(stdout);
      }
      if (err.code === 'ENOENT') return reject(new Error(`binary not found: ${binary}`));
      if (err.killed) return reject(new Error(`${binary} timed out after ${SUBPROCESS_TIMEOUT_MS / 1_000}s`));
      return reject(new Error(stderr && stderr.trim() ? stderr.trim() : err.message));
    });
  });
}

/** The claude-code binary: the user-level setting only (a workspace must not pick what runs), else the harness bin. */
function harnessBinary() {
  const set = vscode.workspace.getConfiguration('databricksModels').inspect('binary')?.globalValue || 'claude-code';
  const own = path.join(os.homedir(), '.claude', 'bin', 'claude-code');
  return set === 'claude-code' && fs.existsSync(own) ? own : set;
}

/** One vendor per profile from the manifest's `databricksProfiles` (vendor -> profile), else one vendor listing every profile. */
function registerVendors(manifest, provider) {
  const byVendor = (manifest && manifest.databricksProfiles) || {};
  const vendors = Object.entries(byVendor);
  if (!vendors.length) return [vscode.lm.registerLanguageModelChatProvider(VENDOR, provider)];
  return vendors.map(([vendor, profile]) => vscode.lm.registerLanguageModelChatProvider(vendor, provider.forProfile(profile)));
}

function activate(context) {
  if (!vscode.lm || !vscode.lm.registerLanguageModelChatProvider) return;
  const out = vscode.window.createOutputChannel('Databricks Models');
  const binary = harnessBinary();
  const log = (line) => out.appendLine(line);
  const provider = new ChatProvider({ run: (argv) => runBinary(binary, argv, log), log, state: context.globalState });
  const item = vscode.window.createStatusBarItem(vscode.StatusBarAlignment.Right, 100);
  item.command = 'databricksModels.showModels';
  item.tooltip = 'Open the Databricks models page: toggle profiles and see their models';
  const showProfile = async () => {
    const { enabled, profiles } = await provider.summary().catch(() => ({ enabled: [], profiles: [] }));
    const hasGoogle = enabled.some((p) => p === 'gemini-api' || String(p).includes('google'));
    const prefix = hasGoogle ? '◆/✦⚿ Models' : '◆ Databricks';
    item.text = `$(layers) ${prefix}: ${enabled.length} profile${enabled.length === 1 ? '' : 's'}`;
    if (profiles.length) item.show();
    else item.hide();
  };
  provider.onDidChangeLanguageModelChatInformation(showProfile);
  showProfile();
  context.subscriptions.push(
    out,
    item,
    ...registerVendors(context.extension && context.extension.packageJSON, provider),
    vscode.commands.registerCommand('databricksModels.refresh', () => provider.refresh()),
    vscode.commands.registerCommand('databricksModels.showModels', () => showModelsPanel(provider, (line) => out.appendLine(line))),
  );
}

function deactivate() {}

module.exports = { activate, deactivate, runBinary, harnessBinary, registerVendors };
