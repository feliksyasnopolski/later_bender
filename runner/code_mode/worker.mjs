import { AsyncLocalStorage } from 'node:async_hooks';
import { spawn } from 'node:child_process';
import { createRequire } from 'node:module';
import { createInterface } from 'node:readline';
import { StringDecoder } from 'node:string_decoder';
import { formatWithOptions } from 'node:util';
import { Evaluator, describeError, encodeValue } from './evaluator.mjs';

const cells = new AsyncLocalStorage();
const active = new Map();
const pending = new Map();
let toolNames = new Set();
const helpResults = new WeakSet();
const captureLimit = 16 * 1024;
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

function shellOutput(stream, name, capture) {
  const buffer = capture ? Buffer.alloc(captureLimit) : null;
  const decoder = new StringDecoder('utf8');
  let bytes = 0;
  stream.on('data', chunk => {
    if (buffer && bytes < buffer.length) chunk.copy(buffer, bytes, 0, buffer.length - bytes);
    bytes += chunk.length;
    const text = decoder.write(chunk);
    if (text) emitLog(name, text);
  });
  stream.on('end', () => {
    const text = decoder.end();
    if (text) emitLog(name, text);
  });
  return () => {
    const truncated = bytes > buffer.length;
    const prefix = buffer.subarray(0, Math.min(bytes, buffer.length));
    return { [name]: truncated ? new StringDecoder('utf8').write(prefix) : prefix.toString('utf8'), [`${name}_truncated`]: truncated };
  };
}

function sh(command, { capture = false } = {}) {
  const current = gate();
  if (typeof command !== 'string') throw new TypeError('sh requires a command string');
  if (typeof capture !== 'boolean') throw new TypeError('sh capture must be boolean');
  return new Promise((resolve, reject) => {
    const child = spawn('/bin/bash', ['-c', command], { stdio: ['ignore', 'pipe', 'pipe'] });
    const abort = () => child.kill('SIGKILL');
    current.addEventListener('abort', abort, { once: true });
    const stdout = shellOutput(child.stdout, 'stdout', capture);
    const stderr = shellOutput(child.stderr, 'stderr', capture);
    child.on('error', reject);
    child.on('close', (code, terminatingSignal) => {
      current.removeEventListener('abort', abort);
      if (current.aborted) reject(current.reason);
      else resolve({ exit_code: code, signal: terminatingSignal, ...(capture ? { ...stdout(), ...stderr() } : {}) });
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

paginate.items = async function* (method, args, key) {
  if (typeof key !== 'string') throw new TypeError('Pass the page array key');
  for await (const page of paginate(method, args)) {
    if (!Object.hasOwn(page, key) || !Array.isArray(page[key])) throw new TypeError(`Page has no array at ${key}`);
    yield* page[key];
  }
};
Object.freeze(paginate);

const helperHelp = Object.freeze({
  sh: { description: 'Run Bash and stream both logs. Optional capture returns UTF-8 prefixes (16 KiB per stream) and truncation flags, independently of the cell log limit.', types: `
type ShellExit = { exit_code: number | null; signal: string | null };
type ShellCapture = { stdout: string; stderr: string; stdout_truncated: boolean; stderr_truncated: boolean };
declare namespace lb {
  function sh(command: string, options: { capture: true }): Promise<ShellExit & ShellCapture>;
  function sh(command: string, options?: { capture?: boolean }): Promise<ShellExit & Partial<ShellCapture>>;
}`.trim() },
  fetch: { description: 'Node fetch with the cell cancellation signal combined with any caller signal.', types: 'declare namespace lb { function fetch(input: string | URL | Request, init?: RequestInit): Promise<Response>; }' },
  signal: { description: 'AbortSignal for the current cell. Cancellation is cooperative.', types: 'declare namespace lb { const signal: AbortSignal; }' },
  progress: { description: 'Append a progress message to the cell log.', types: 'declare namespace lb { function progress(message: unknown): void; }' },
  paginate: { description: 'Iterate pages through next_cursor or next_before_id. Use lb.paginate.items(method, args, "array_key") to iterate the items.', types: `
type PageMethod<A, P> = string | ((args: A) => Promise<P>);
declare namespace lb {
  function paginate<A, P>(method: PageMethod<A, P>, args?: A): AsyncGenerator<P>;
  namespace paginate {
    function items<A, T>(method: PageMethod<A, Record<string, unknown>>, args: A, key: string): AsyncGenerator<T>;
  }
}`.trim() },
  help: { description: 'Find tools, helpers and runtime globals, or get documentation for one lb member.', types: `
declare namespace lb {
  function help(): { tools: string[]; helpers: string[]; globals: string[]; hint: string };
  function help(name: string): Promise<{ description?: string; types: string }>;
}`.trim() },
});

function help(name) {
  if (name === undefined) return { tools: [...toolNames], helpers: Object.keys(helperHelp), globals: Object.keys(globals),
    hint: 'Use the lb prefix for tools and helpers (lb.sh, lb.fetch, etc.). Await lb.help(name) for usage and TypeScript. Standard JavaScript built-ins are also available.' };
  if (typeof name !== 'string') throw new TypeError('Pass an LB tool or helper name');
  const helper = Object.hasOwn(helperHelp, name) ? helperHelp[name] : null;
  const response = helper ? Promise.resolve({ ...helper }) : sdk('$help', { name });
  const documented = response.then(result => {
    helpResults.add(result);
    return result;
  });
  documented.catch(() => {});
  return documented;
}

const lb = { get signal() { return signal(); }, sh, paginate, help,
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
const globals = {
  console: Object.freeze({ log: (...args) => log('stdout', args), error: (...args) => log('stderr', args),
    warn: (...args) => log('stderr', args) }),
  require, Buffer, URL, URLSearchParams, AbortController, AbortSignal,
  setTimeout, clearTimeout, setInterval, clearInterval, setImmediate, clearImmediate, queueMicrotask,
  lb, LbError,
};
const evaluator = new Evaluator(globals);

async function evaluate({ id, source, sdk_names: names, recover_bindings: recoverBindings }) {
  const cell = { id, controller: new AbortController(), logBytes: 0, logTruncated: false, seq: 0, requests: new Map() };
  active.set(id, cell);
  await cells.run(cell, async () => {
    let compiled;
    let result;
    try {
      if (names) installMethods(names);
      compiled = evaluator.compile(source, id, { recoverBindings });
      const value = await compiled.run();
      const encoded = encodeValue(value);
      if (encoded.persisted && helpResults.has(value)) encoded.presentation = 'help';
      result = { status: 'ok', value: encoded };
    } catch (error) {
      const location = describeError(error, id, compiled?.shifted);
      const failure = error instanceof LbError ? { phase: 'lb_tool', code: error.code, retryable: error.retryable } : { phase: compiled ? 'runtime' : 'compile' };
      result = { status: 'error', error: { ...failure, ...location } };
      const recoverable = compiled?.recoverableNames() ?? [];
      if (recoverable.length) {
        result.error.uninitialized_bindings = recoverable.slice(0, 16).map(name => name.length <= 80 ? name : `${name.slice(0, 80)}…`);
        if (recoverable.length > 16) result.error.uninitialized_bindings_truncated = true;
        result.error.recovery = 'After checking prior effects, redeclare only uninitialized names with recover_bindings:true; use lb.sh, lb.fetch, etc. Existing closures keep their lexical bindings.';
      }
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
