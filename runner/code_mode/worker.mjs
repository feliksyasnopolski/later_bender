import { AsyncLocalStorage } from 'node:async_hooks';
import { spawn } from 'node:child_process';
import { createHash } from 'node:crypto';
import { channel } from 'node:diagnostics_channel';
import { createRequire } from 'node:module';
import { createInterface } from 'node:readline';
import { StringDecoder } from 'node:string_decoder';
import { formatWithOptions } from 'node:util';
import { Evaluator, describeError, encodeValue } from './evaluator.mjs';

const cells = new AsyncLocalStorage();
const active = new Map();
const pending = new Map();
const grants = new Map();
const observations = new Map();
const fetchEffects = new AsyncLocalStorage();
const httpRequests = new WeakMap();
const nativeFetch = globalThis.fetch;
const NativeRequest = globalThis.Request;
const sessionDirectory = process.cwd();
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

function emitLog(stream, text, effect) {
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
  send({ type: 'log', id: cell.id, effect, stream, data: utf8.subarray(0, remaining).toString('base64'), truncated: cell.logTruncated });
}

function signal() {
  const cell = cells.getStore();
  if (!cell) throw new Error('No active cell context');
  return cell.controller.signal;
}

function gate() {
  const current = signal();
  current.throwIfAborted();
  const cell = cells.getStore();
  if (!active.has(cell.id) || cell.settling) throw new Error('Cell has settled');
  return current;
}

function shellOutput(stream, name, capture, effect) {
  const buffer = capture ? Buffer.alloc(captureLimit) : null;
  const decoder = new StringDecoder('utf8');
  let bytes = 0;
  stream?.on('data', chunk => {
    if (buffer && bytes < buffer.length) chunk.copy(buffer, bytes, 0, buffer.length - bytes);
    bytes += chunk.length;
    const text = decoder.write(chunk);
    if (text) emitLog(name, text, effect);
  });
  stream?.on('end', () => {
    const text = decoder.end();
    if (text) emitLog(name, text, effect);
  });
  return () => {
    const truncated = bytes > buffer.length;
    const prefix = buffer.subarray(0, Math.min(bytes, buffer.length));
    return { [name]: truncated ? new StringDecoder('utf8').write(prefix) : prefix.toString('utf8'), [`${name}_truncated`]: truncated };
  };
}

function digest(value) {
  return createHash('sha256').update(JSON.stringify(value)).digest('hex');
}

class EffectCapacityError extends Error {
  constructor({ error, code, scope, dispatched }) {
    super(error);
    this.name = 'EffectCapacityError';
    this.code = code;
    this.scope = scope;
    this.dispatched = dispatched;
  }
}

function runEffect(kind, intent, current, dispatch) {
  const cell = cells.getStore();
  const seq = ++cell.effectSeq;
  const key = `${cell.id}:${seq}`;
  let release;
  const admission = new Promise(resolve => { release = resolve; });
  cell.admissions.add(admission);
  const result = (async () => {
    let operation;
    let effect;
    const observe = evidence => new Promise(resolve => {
      observations.set(effect, resolve);
      send({ type: 'effect_observation', id: cell.id, effect, ...evidence });
    });
    try {
      const grant = await new Promise(resolve => {
        grants.set(key, resolve);
        send({ type: 'effect_intent', id: cell.id, seq, kind, intent });
      });
      if (grant.error) throw grant.code ? new EffectCapacityError(grant) : new Error(grant.error);
      effect = grant.effect;
      if (current.aborted || !active.has(cell.id)) {
        operation = { evidence: { state: 'not_dispatched', reason: 'cancelled_before_call' },
          error: current.reason ?? new Error('Cell settled before dispatch') };
      } else {
        const attempt = correlated => send({ type: 'effect_attempt', id: cell.id, effect, correlated });
        operation = dispatch(effect, attempt);
      }
    } finally {
      cell.admissions.delete(admission);
      release();
    }
    const completed = await operation;
    await observe(completed.evidence);
    if (Object.hasOwn(completed, 'error')) throw completed.error;
    return completed.value;
  })();
  result.catch(() => {});
  return result;
}

function shell(command, cwd, env, capture, current, effect, attempt) {
  const argv = ['-c', command];
  let child;
  try {
    child = spawn('/bin/bash', argv, { cwd, env: { ...env, LB_EFFECT_ID: effect }, stdio: ['ignore', 'pipe', 'pipe'] });
  } catch (error) {
    return { evidence: { state: 'not_dispatched', reason: 'invalid_invocation' }, error };
  }
  return new Promise(resolve => {
    const abort = () => child.kill('SIGKILL');
    current.addEventListener('abort', abort, { once: true });
    const stdout = shellOutput(child.stdout, 'stdout', capture, effect);
    const stderr = shellOutput(child.stderr, 'stderr', capture, effect);
    let spawned = false;
    let failure;
    child.once('spawn', () => { spawned = true; attempt(true); });
    child.on('error', error => { failure = error; });
    child.on('close', (code, terminatingSignal) => {
      current.removeEventListener('abort', abort);
      const status = { exit_code: code, signal: terminatingSignal };
      if (failure && (!spawned || code === null && terminatingSignal === null)) {
        const evidence = spawned ? { state: 'unknown', reason: 'shell_error' } : { state: 'not_dispatched', reason: 'spawn_failed' };
        resolve({ evidence, error: failure });
      } else {
        const evidence = { state: 'process_exit_observed', ...status };
        if (current.aborted) resolve({ evidence, error: current.reason });
        else if (failure) resolve({ evidence, error: failure });
        else resolve({ evidence, value: { ...status, ...(capture ? { ...stdout(), ...stderr() } : {}) } });
      }
    });
  });
}

function sh(command, { capture = false } = {}) {
  const current = gate();
  if (typeof command !== 'string') throw new TypeError('sh requires a command string');
  if (typeof capture !== 'boolean') throw new TypeError('sh capture must be boolean');
  const cell = cells.getStore();
  const cwd = process.cwd();
  const env = { ...process.env, LB_EXEC_ID: cell.id };
  const relevantEnv = ['PATH', 'HOME', 'SHELL', 'LANG', 'LC_ALL', 'LC_CTYPE', 'TZ', 'TERM', 'BASH_ENV', 'ENV'];
  const intent = { capture, command_digest: digest(command), cwd_digest: digest(cwd),
    environment_digest: digest(relevantEnv.map(name => [name, env[name]])),
    cwd: cwd === '/workspace' ? 'workspace' : cwd === sessionDirectory ? 'session' :
      cwd === '/workspace/shared' ? 'shared' : 'other' };
  return runEffect('sh', intent, current, (effect, attempt) => shell(command, cwd, env, capture, current, effect, attempt));
}

// Node's native fetch may use multiple HTTP requests (redirects, connections).
// Associate diagnostic evidence with the actual requests, not a global current cell.
channel('undici:request:create').subscribe(({ request }) => {
  const effect = fetchEffects.getStore();
  if (!effect) return;
  effect.created++;
  httpRequests.set(request, effect);
});
channel('undici:client:sendHeaders').subscribe(({ request, headers }) => {
  const effect = httpRequests.get(request);
  if (!effect || effect.finished) return;
  const correlated = effect.header && typeof headers === 'string' && headers.split('\r\n').some(line =>
    line.slice(0, line.indexOf(':')).toLowerCase() === effect.header && line.slice(line.indexOf(':') + 1).trim() === effect.id);
  effect.attempts++;
  effect.attempt(Boolean(correlated));
});
channel('undici:request:headers').subscribe(({ request, response }) => {
  const effect = httpRequests.get(request);
  if (effect) effect.lastStatus = response.statusCode;
});
channel('undici:request:error').subscribe(({ request, error }) => {
  const effect = httpRequests.get(request);
  if (effect) effect.lastError = error;
});

const correlationHeaders = new Map([['request-id', 'x-request-id'], ['idempotency-key', 'idempotency-key']]);
const httpMethods = new Set(['GET', 'HEAD', 'POST', 'PUT', 'PATCH', 'DELETE', 'OPTIONS', 'CONNECT', 'TRACE']);
const protocols = new Set(['http:', 'https:', 'data:', 'blob:']);
const remoteIdPattern = /^(?:[0-9]{1,20}|[a-f0-9]{8}(?:-[a-f0-9]{4}){3}-[a-f0-9]{12})$/i;

async function fetchResponse(request, dispatcher, header, responseIdHeader, id, attempt) {
  const evidence = { id, header, attempt, created: 0, attempts: 0 };
  if (header) request.headers.set(header, id);
  try {
    const value = await fetchEffects.run(evidence, () => nativeFetch(request, { dispatcher }));
    const responseId = responseIdHeader ? value.headers.get(responseIdHeader) : null;
    const http = /^https?:/.test(request.url);
    if (http && !evidence.lastStatus) return { value, evidence: { state: 'unknown', reason: 'unverified_response' } };
    const state = http ? 'response_observed' : 'local_response_observed';
    return { value, evidence: { state, status: value.status, last_http_status: evidence.lastStatus,
      response_id: responseId && remoteIdPattern.test(responseId) ? responseId : undefined } };
  } catch (error) {
    const dnsFailure = !dispatcher && evidence.created === 1 && !evidence.attempts && !evidence.lastStatus &&
      evidence.lastError && error?.cause === evidence.lastError && ['ENOTFOUND', 'EAI_AGAIN'].includes(evidence.lastError.code);
    const timedOut = request.signal.reason?.name === 'TimeoutError' || error?.cause?.code === 'UND_ERR_CONNECT_TIMEOUT';
    const reason = timedOut ? 'timeout' : request.signal.aborted ? 'abort' : 'transport_error';
    return { error, evidence: dnsFailure ? { state: 'not_dispatched', reason: 'dns_failed' } :
      { state: 'unknown', reason, last_http_status: evidence.lastStatus } };
  } finally {
    evidence.finished = true;
  }
}

function journaledFetch(input, options) {
  const current = gate();
  let request, combined = current, dispatcher, header, responseIdHeader, invalid;
  let intent = { method: '<custom>', protocol: 'other:', request_digest: digest(null) };
  try {
    const init = { ...options };
    dispatcher = init.dispatcher;
    combined = AbortSignal.any([current, init.signal ?? input?.signal].filter(Boolean));
    request = new NativeRequest(input, { ...init, signal: combined });
    const url = new URL(request.url);
    const protocol = protocols.has(url.protocol) ? url.protocol : 'other:';
    const method = httpMethods.has(request.method) ? request.method : '<custom>';
    // Exclude userinfo, query, fragment, all header values and body bytes.
    const endpoint = /^https?:$/.test(protocol) ? `${url.origin}${url.pathname}` : protocol;
    intent = { method, protocol, request_digest: digest([method, endpoint, request.body !== null]) };
    const settings = Object.hasOwn(init, 'lbEffect') ? init.lbEffect : null;
    const correlation = settings && Object.hasOwn(settings, 'correlation') ? settings.correlation : undefined;
    responseIdHeader = settings && Object.hasOwn(settings, 'responseIdHeader') ? settings.responseIdHeader : undefined;
    header = correlationHeaders.get(correlation);
    if (correlation !== undefined && (!header || !/^https?:$/.test(protocol) || request.redirect === 'follow' ||
        request.headers.has(header) || dispatcher)) {
      throw new TypeError('Effect correlation requires HTTP, redirect:"error" or "manual", and no existing correlation header or custom dispatcher');
    }
    if (responseIdHeader !== undefined && !['x-request-id', 'x-resource-id'].includes(responseIdHeader)) {
      throw new TypeError('Unsupported response ID header');
    }
    intent.correlation = correlation;
    intent.response_id_header = responseIdHeader;
  } catch (error) {
    invalid = { evidence: { state: 'not_dispatched', reason: 'invalid_invocation' }, error };
  }
  return runEffect('fetch', intent, combined, (effect, attempt) => invalid ??
    fetchResponse(request, dispatcher, header, responseIdHeader, effect, attempt));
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
  sh: { description: 'Run Bash and stream both logs. Optional capture returns UTF-8 prefixes (16 KiB per stream) and truncation flags. The shell command invocation was journaled; effects performed by the command were not. Inspect with js_effects.', types: `
type ShellExit = { exit_code: number | null; signal: string | null };
type ShellCapture = { stdout: string; stderr: string; stdout_truncated: boolean; stderr_truncated: boolean };
declare namespace lb {
  function sh(command: string, options: { capture: true }): Promise<ShellExit & ShellCapture>;
  function sh(command: string, options?: { capture?: boolean }): Promise<ShellExit & Partial<ShellCapture>>;
}`.trim() },
  fetch: { description: 'Node fetch with cell cancellation and a durable journal (js_effects). No correlation header by default. Opt in only if the target supports X-Request-ID or documents Idempotency-Key semantics and you can use redirect:"error" or "manual". responseIdHeader explicitly allows storing a UUID or numeric response ID from that header. An observed HTTP response is not proof of the intended effect.', types: `
type EffectOptions = { correlation?: 'request-id' | 'idempotency-key'; responseIdHeader?: 'x-request-id' | 'x-resource-id' };
declare namespace lb { function fetch(input: string | URL | Request, init?: RequestInit & { lbEffect?: EffectOptions }): Promise<Response>; }`.trim() },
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

const lb = { get signal() { return signal(); }, sh, paginate, help, fetch: journaledFetch,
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
  const cell = { id, controller: new AbortController(), logBytes: 0, logTruncated: false, seq: 0, requests: new Map(),
    effectSeq: 0, admissions: new Set(), settling: false };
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
      let failure = { phase: compiled ? 'runtime' : 'compile' };
      if (error instanceof LbError) failure = { phase: 'lb_tool', code: error.code, retryable: error.retryable };
      if (error instanceof EffectCapacityError) {
        failure = { ...failure, code: error.code, scope: error.scope, dispatched: error.dispatched };
      }
      result = { status: 'error', error: { ...failure, ...location } };
      const recoverable = compiled?.recoverableNames() ?? [];
      if (recoverable.length) {
        result.error.uninitialized_bindings = recoverable.slice(0, 16).map(name => name.length <= 80 ? name : `${name.slice(0, 80)}…`);
        if (recoverable.length > 16) result.error.uninitialized_bindings_truncated = true;
        result.error.recovery = 'After checking prior effects, redeclare only uninitialized names with recover_bindings:true; use lb.sh, lb.fetch, etc. Existing closures keep their lexical bindings.';
      }
    }
    // Calls made before settlement can get their dispatch decision even if the
    // caller didn't await their result. Do not admit effects from later callbacks.
    cell.settling = true;
    await Promise.all(cell.admissions);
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
    case 'effect_grant': {
      const key = `${id}:${message.seq}`;
      const grant = grants.get(key);
      grants.delete(key);
      grant?.(message);
      break;
    }
    case 'effect_observed': {
      const acknowledge = observations.get(message.effect);
      observations.delete(message.effect);
      acknowledge?.();
      break;
    }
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
send({ type: 'ready', pid: process.pid, group: Number(process.env.LB_CODE_MODE_GROUP), effect_protocol: 2 });
setInterval(() => send({ type: 'heartbeat' }), 1000).unref();
