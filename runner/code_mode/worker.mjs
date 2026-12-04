import { AsyncLocalStorage } from 'node:async_hooks';
import { spawn } from 'node:child_process';
import { createRequire } from 'node:module';
import { createInterface } from 'node:readline';
import { formatWithOptions } from 'node:util';
import { Evaluator, describeError, encodeValue } from './evaluator.mjs';

const cells = new AsyncLocalStorage();
const active = new Map();
const pending = new Map();
let toolNames = new Set();
const write = process.stdout.write.bind(process.stdout);
function send(message) {
  return write(`${JSON.stringify(message)}\n`);
}

function log(stream, args) {
  const text = `${formatWithOptions({ depth: 3, maxArrayLength: 50, maxStringLength: 32768, customInspect: false, getters: false }, ...args)}\n`;
  emitLog(stream, text);
}

function emitLog(stream, text) {
  const cell = cells.getStore();
  if (!cell || !active.has(cell.id)) return;
  const remaining = 1024 * 1024 - cell.logBytes;
  if (remaining <= 0) {
    if (!cell.logTruncated) send({ type: 'log', id: cell.id, stream, data: '', truncated: true });
    cell.logTruncated = true;
    return;
  }
  const utf8 = Buffer.from(text);
  cell.logBytes += utf8.length;
  cell.logTruncated = utf8.length > remaining;
  send({ type: 'log', id: cell.id, stream, data: utf8.subarray(0, remaining).toString('base64'), truncated: cell.logTruncated });
}

function signal() {
  const cell = cells.getStore();
  if (!cell) throw new Error('No active cell context');
  return cell.controller.signal;
}

function gate() {
  const current = signal();
  current.throwIfAborted();
  if (!active.has(cells.getStore().id)) throw new Error('Cell has settled');
  return current;
}

function sh(command) {
  const current = gate();
  if (typeof command !== 'string') throw new TypeError('sh requires a command string');
  return new Promise((resolve, reject) => {
    const child = spawn('/bin/bash', ['-c', command], { stdio: ['ignore', 'pipe', 'pipe'] });
    const abort = () => child.kill('SIGKILL');
    current.addEventListener('abort', abort, { once: true });
    child.stdout.setEncoding('utf8').on('data', text => emitLog('stdout', text));
    child.stderr.setEncoding('utf8').on('data', text => emitLog('stderr', text));
    child.on('error', reject);
    child.on('close', (code, terminatingSignal) => {
      current.removeEventListener('abort', abort);
      if (current.aborted) reject(current.reason);
      else resolve({ exit_code: code, signal: terminatingSignal });
    });
  });
}

class LbError extends Error {
  constructor({ code, message, retryable }) {
    super(message);
    this.name = 'LbError';
    this.code = code;
    this.retryable = Boolean(retryable);
  }
}

function sdk(name, args) {
  const current = gate();
  const cell = cells.getStore();
  if (args === null || typeof args !== 'object' || Array.isArray(args)) {
    throw new LbError({ code: 'validation_failed', message: 'Pass one LB tool argument object' });
  }
  const seq = ++cell.seq;
  const message = { type: 'sdk', id: cell.id, seq, name, args };
  // Serialize before registering a promise handler (arguments can throw).
  const line = JSON.stringify(message);
  if (Buffer.byteLength(line) > 96 * 1024) {
    throw new LbError({ code: 'sdk_request_too_large', message: 'SDK arguments exceed the 96 KiB transport limit' });
  }
  current.throwIfAborted();
  const response = new Promise((resolve, reject) => {
    const abort = () => {
      cell.requests.delete(seq);
      reject(current.reason);
    };
    current.addEventListener('abort', abort, { once: true });
    cell.requests.set(seq, response => {
      current.removeEventListener('abort', abort);
      if (response.error) reject(new LbError(response.error));
      else resolve(response.value);
    });
    write(`${line}\n`);
  });
  // An ignored SDK Promise must not crash the interpreter on an SDK error.
  // Awaiting the original Promise still observes that error.
  response.catch(() => {});
  return response;
}

async function* paginate(method, args = {}) {
  const call = typeof method === 'string' && toolNames.has(method) ? lb[method] : method;
  if (typeof call !== 'function') throw new TypeError('Pass an LB paging method or its name');
  let next = args;
  const seen = new Set();
  while (true) {
    const page = await call(next);
    yield page;
    const [key, cursor] = Object.hasOwn(page, 'next_cursor') ? ['cursor', page.next_cursor] : ['before_id', page.next_before_id];
    if (cursor == null) return;
    if (seen.has(cursor)) throw new LbError({ code: 'invalid_cursor', message: 'LB returned a repeated pagination cursor' });
    seen.add(cursor);
    next = { ...args, [key]: cursor };
  }
}

const lb = { get signal() { return signal(); }, sh, paginate,
  help: name => name === undefined ? { tools: [...toolNames], helpers: ['signal', 'sh', 'fetch', 'progress', 'paginate', 'help'], hint: 'await lb.help(name) returns tool usage and generated TypeScript.' } : sdk('$help', { name }),
  fetch: (url, options) => {
    const current = gate();
    const signals = [current, options?.signal ?? url?.signal].filter(Boolean);
    return fetch(url, { ...options, signal: AbortSignal.any(signals) });
  },
  progress: message => log('progress', [message]),
};

function installMethods(names) {
  if (toolNames.size) return;
  toolNames = new Set(names);
  for (const name of names) lb[name] = (args = {}) => sdk(name, args);
  Object.freeze(lb);
}

const require = createRequire(`${process.cwd()}/cell.cjs`);
const evaluator = new Evaluator({
  console: Object.freeze({ log: (...args) => log('stdout', args), error: (...args) => log('stderr', args),
    warn: (...args) => log('stderr', args) }),
  require, Buffer, URL, URLSearchParams, AbortController, AbortSignal,
  setTimeout, clearTimeout, setInterval, clearInterval, setImmediate, clearImmediate, queueMicrotask,
  lb, LbError,
});

async function evaluate({ id, source, sdk_names: names }) {
  const cell = { id, controller: new AbortController(), logBytes: 0, logTruncated: false, seq: 0, requests: new Map() };
  active.set(id, cell);
  await cells.run(cell, async () => {
    let compiled;
    let result;
    try {
      if (names) installMethods(names);
      compiled = evaluator.compile(source, id);
      const value = await compiled.run();
      result = { status: 'ok', value: encodeValue(value) };
    } catch (error) {
      const location = describeError(error, id, compiled?.shifted);
      const failure = error instanceof LbError ? { phase: 'lb_tool', code: error.code, retryable: error.retryable } : { phase: compiled ? 'runtime' : 'compile' };
      result = { status: 'error', error: { ...failure, ...location } };
    }
    active.delete(id);
    for (const respond of cell.requests.values()) {
      respond({ error: { code: 'cell_settled', message: 'Cell settled before the SDK response; effects may have occurred' } });
    }
    cell.requests.clear();
    const bindings = evaluator.manifest();
    const manifest = bindings.slice(0, 32).map(binding => binding.name.length <= 80 ? binding : {
      ...binding, name: binding.name.slice(0, 80), name_truncated: true,
    });
    send({ type: 'result', id, result, manifest, manifest_truncated: bindings.length > manifest.length });
  });
}

// The host commits started before granting the worker permission to evaluate.
const input = createInterface({ input: process.stdin, crlfDelay: Infinity });
input.on('line', line => {
  const message = JSON.parse(line);
  const { id } = message;
  switch (message.type) {
    case 'dispatch': pending.set(id, message); send({ type: 'start', id }); break;
    case 'start': {
      const job = pending.get(id);
      pending.delete(id);
      if (message.granted && job) void evaluate(job);
      break;
    }
    case 'cancel': active.get(id)?.controller.abort(new Error('Cell cancellation requested')); break;
    case 'sdk': {
      const cell = active.get(id);
      const respond = cell?.requests.get(message.seq);
      cell?.requests.delete(message.seq);
      respond?.(message);
      break;
    }
  }
});
input.on('close', () => process.exit());
send({ type: 'ready', pid: process.pid, group: Number(process.env.LB_CODE_MODE_GROUP) });
setInterval(() => send({ type: 'heartbeat' }), 1000).unref();
