import { AsyncLocalStorage } from 'node:async_hooks';
import { spawn } from 'node:child_process';
import { createRequire } from 'node:module';
import { createInterface } from 'node:readline';
import { formatWithOptions } from 'node:util';
import { Evaluator, describeError, encodeValue } from './evaluator.mjs';

const cells = new AsyncLocalStorage();
const active = new Map();
const pending = new Map();
const write = process.stdout.write.bind(process.stdout);
function send(message) {
  return write(`${JSON.stringify(message)}\n`);
}

function log(stream, args) {
  const cell = cells.getStore();
  if (!cell || !active.has(cell.id)) return;
  const remaining = 1024 * 1024 - cell.logBytes;
  if (remaining <= 0) return;
  const text = `${formatWithOptions({ depth: 3, maxArrayLength: 50, maxStringLength: 32768, customInspect: false, getters: false }, ...args)}\n`;
  const utf8 = Buffer.from(text);
  cell.logBytes += utf8.length;
  send({ type: 'log', id: cell.id, stream, data: utf8.subarray(0, remaining).toString('base64'), truncated: utf8.length >= remaining });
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
    child.stdout.on('data', data => log('stdout', [data.toString()]));
    child.stderr.on('data', data => log('stderr', [data.toString()]));
    child.on('error', reject);
    child.on('close', (code, terminatingSignal) => {
      current.removeEventListener('abort', abort);
      if (current.aborted) reject(current.reason);
      else resolve({ exit_code: code, signal: terminatingSignal });
    });
  });
}

const require = createRequire(`${process.cwd()}/cell.cjs`);
const evaluator = new Evaluator({
  console: Object.freeze({ log: (...args) => log('stdout', args), error: (...args) => log('stderr', args),
    warn: (...args) => log('stderr', args) }),
  require, Buffer, URL, URLSearchParams, AbortController, AbortSignal,
  setTimeout, clearTimeout, setInterval, clearInterval, setImmediate, clearImmediate, queueMicrotask,
  lb: Object.freeze({ get signal() { return signal(); }, sh,
    fetch: (url, options) => {
      const current = gate();
      const signals = [current, options?.signal ?? url?.signal].filter(Boolean);
      return fetch(url, { ...options, signal: AbortSignal.any(signals) });
    },
    progress: message => log('progress', [message]) }),
});

async function evaluate({ id, source }) {
  const cell = { id, controller: new AbortController(), logBytes: 0 };
  active.set(id, cell);
  await cells.run(cell, async () => {
    let compiled;
    let result;
    try {
      compiled = evaluator.compile(source, id);
      const value = await compiled.run();
      result = { status: 'ok', value: encodeValue(value) };
    } catch (error) {
      result = { status: 'error', error: { phase: compiled ? 'runtime' : 'compile', ...describeError(error, id, compiled?.shifted) } };
    }
    active.delete(id);
    send({ type: 'result', id, result, manifest: evaluator.manifest() });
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
  }
});
input.on('close', () => process.exit());
send({ type: 'ready', pid: process.pid, group: Number(process.env.LB_CODE_MODE_GROUP) });
