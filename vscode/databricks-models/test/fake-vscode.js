'use strict';
// A minimal `vscode` module for node:test: installs itself in the require cache so the provider loads.
const Module = require('node:module');

class Part {
  constructor(...a) {
    this.a = a;
  }
}

const vscode = {
  EventEmitter: class {
    constructor() {
      this.listeners = [];
      this.event = (fn) => this.listeners.push(fn);
    }
    fire() {
      this.listeners.forEach((f) => f());
    }
  },
  LanguageModelTextPart: class extends Part {
    get value() { return this.a[0]; }
  },
  LanguageModelToolCallPart: class extends Part {
    get callId() { return this.a[0]; }
    get name() { return this.a[1]; }
    get input() { return this.a[2]; }
  },
  LanguageModelToolResultPart: class extends Part {
    get callId() { return this.a[0]; }
    get content() { return this.a[1]; }
  },
  LanguageModelDataPart: class extends Part {
    get data() { return this.a[0]; }
    get mimeType() { return this.a[1]; }
  },
  LanguageModelChatMessageRole: { User: 1, Assistant: 2 },
  LanguageModelChatToolMode: { Auto: 1, Required: 2 },
  StatusBarAlignment: { Left: 1, Right: 2 },
  window: {
    createOutputChannel: () => ({ appendLine() {}, dispose() {} }),
    createStatusBarItem: () => ({ show() {}, hide() {}, dispose() {}, text: '', tooltip: '' }),
    showQuickPick: async () => undefined,
  },
  commands: { registerCommand: () => ({ dispose() {} }) },
  workspace: { getConfiguration: () => ({ get: (_key, def) => def, inspect: () => ({}) }) },
};

const realResolve = Module._resolveFilename;
Module._resolveFilename = function (request, ...rest) {
  if (request === 'vscode') return 'vscode';
  return realResolve.call(this, request, ...rest);
};
require.cache.vscode = { id: 'vscode', filename: 'vscode', loaded: true, exports: vscode };

module.exports = { vscode };
