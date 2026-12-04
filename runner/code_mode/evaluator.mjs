import { parse } from 'acorn';
import vm from 'node:vm';
import { types } from 'node:util';

function addPattern(pattern, bindings) {
  switch (pattern.type) {
    case 'Identifier': bindings.set(pattern.name, pattern.loc.start); break;
    case 'AssignmentPattern': addPattern(pattern.left, bindings); break;
    case 'RestElement': addPattern(pattern.argument, bindings); break;
    case 'ArrayPattern':
      for (const element of pattern.elements) if (element) addPattern(element, bindings);
      break;
    case 'ObjectPattern':
      for (const property of pattern.properties) addPattern(property.value ?? property, bindings);
      break;
  }
}

function collectVars(node, bindings) {
  if (!node?.type || /Function|Class/.test(node.type)) return;
  if (node.type === 'VariableDeclaration' && node.kind === 'var') {
    for (const { id } of node.declarations) addPattern(id, bindings);
  }
  for (const child of Object.values(node)) {
    if (Array.isArray(child)) for (const element of child) collectVars(element, bindings);
    else collectVars(child, bindings);
  }
}

export class Evaluator {
  #context;
  #bindings = new Map();

  constructor(globals = {}) {
    this.#context = vm.createContext(vm.constants.DONT_CONTEXTIFY);
    Object.assign(this.#context, globals);
  }

  compile(source, ref) {
    const tokens = [];
    const ast = parse(source, { ecmaVersion: 'latest', sourceType: 'module', locations: true, preserveParens: true, onToken: tokens });
    const bindings = new Map();
    for (const node of ast.body) {
      if (/^(Import|Export)/.test(node.type)) {
        throw Object.assign(new SyntaxError('Use require() or dynamic import() in cells'), { loc: node.loc.start });
      }
      if (node.type === 'VariableDeclaration') {
        for (const { id } of node.declarations) addPattern(id, bindings);
      } else if (node.type === 'FunctionDeclaration' || node.type === 'ClassDeclaration') {
        addPattern(node.id, bindings);
      }
      collectVars(node, bindings);
    }
    if (this.#bindings.size + bindings.size > 512) throw new SyntaxError('Interpreter binding limit exceeded');
    for (const [name, loc] of bindings) {
      if (Object.hasOwn(this.#context, name)) throw Object.assign(new SyntaxError(`Binding already exists: ${name}`), { loc });
    }

    let register = '__registerCell';
    while (tokens.some(({ value }) => typeof value === 'string' && value.startsWith(register))) register += '_';
    const registration = [...bindings.keys()].map(name => {
      // The setter parameter must not shadow the binding it assigns to.
      const parameter = `${register}Value`;
      return `${register}(${JSON.stringify(name)},()=>${name},(${parameter})=>${name}=${parameter});`;
    });
    const last = ast.body.at(-1);
    let shifted;
    if (last?.type === 'ExpressionStatement') {
      const { start, end, loc } = last.expression;
      source = `${source.slice(0, start)}return (${source.slice(start, end)})${source.slice(end)}`;
      shifted = loc.start;
    }
    // Keep source on its original lines. The leading newline also preserves
    // the source's final line if it ends in a line comment.
    const script = new vm.Script(`(${register})=>{ 'use strict'; return (async()=>{\n${registration.join('')}\n${source}\n})(); }`, {
      filename: ref, lineOffset: -2, importModuleDynamically: vm.constants.USE_MAIN_CONTEXT_DEFAULT_LOADER,
    });
    return {
      shifted,
      run: () => script.runInContext(this.#context)((name, get, set) => {
        this.#bindings.set(name, get);
        Object.defineProperty(this.#context, name, { get, set, enumerable: true });
      }),
    };
  }

  manifest() {
    return [...this.#bindings].map(([name, get]) => {
      try {
        const value = get();
        return { name, initialized: true, approximate_bytes: approximateBytes(value) };
      } catch {
        return { name, initialized: false, approximate_bytes: null };
      }
    });
  }
}

function approximateBytes(value) {
  if (value == null) return 0;
  if (typeof value === 'string') return value.length * 2;
  if (typeof value === 'number') return 8;
  if (typeof value === 'boolean') return 1;
  return null; // No object traversal, getters, or claim about V8 heap size.
}

export function describeError(error, ref, shifted) {
  try {
    const message = typeof error?.message === 'string' ? error.message : String(error);
    const stack = typeof error?.stack === 'string' ? error.stack : '';
    const frame = stack.match(new RegExp(`${ref}:(\\d+):(\\d+)`));
    let location = error?.loc ? { line: error.loc.line, column: error.loc.column + 1 } : null;
    if (frame) {
      const [, line, column] = frame.map(Number);
      const correction = line === shifted?.line && column > shifted.column + 8 ? 8 : 0;
      location = { line, column: column - correction };
    }
    return { message: message.slice(0, 2048), location };
  } catch {
    return { message: 'Cell threw an unprintable value', location: null };
  }
}

const MAX_VALUE_BYTES = 256 * 1024;

export function encodeValue(value) {
  if (value === undefined) return { persisted: true, kind: 'undefined' };
  const ancestors = new Set();
  let budget = MAX_VALUE_BYTES;
  function charge(bytes) {
    budget -= bytes;
    if (budget < 0) throw new Error('value_too_large');
  }
  function copy(item, depth) {
    charge(1);
    if (depth > 100) throw new Error('value_too_deep');
    if (item === null || typeof item === 'boolean' || Number.isFinite(item)) return item;
    if (typeof item === 'string') {
      charge(Buffer.byteLength(item));
      return item;
    }
    if (typeof item !== 'object' || types.isProxy(item)) throw new Error('unsupported_value');
    if (ancestors.has(item)) throw new Error('cyclic_value');
    ancestors.add(item);
    const array = Array.isArray(item);
    const prototype = Object.getPrototypeOf(item);
    if (types.isProxy(prototype)) throw new Error('unsupported_object');
    const constructor = prototype && Object.getOwnPropertyDescriptor(prototype, 'constructor')?.value;
    const name = typeof constructor === 'function' && !types.isProxy(constructor) &&
      Object.getOwnPropertyDescriptor(constructor, 'name')?.value;
    const plain = array ? name === 'Array' : prototype === null || (name === 'Object' && Object.getPrototypeOf(prototype) === null);
    if (!plain) {
      throw new Error('unsupported_object');
    }
    const result = array ? [] : Object.create(null);
    if (array) charge(item.length);
    for (const key of Reflect.ownKeys(item)) {
      if (array && key === 'length') continue;
      if (typeof key === 'symbol' || (array && (!/^(0|[1-9]\d*)$/.test(key) || Number(key) >= item.length))) {
        throw new Error('unsupported_key');
      }
      const descriptor = Object.getOwnPropertyDescriptor(item, key);
      if (!descriptor.enumerable || !Object.hasOwn(descriptor, 'value')) throw new Error('unsupported_property');
      charge(Buffer.byteLength(key));
      result[key] = copy(descriptor.value, depth + 1);
    }
    if (array && Object.keys(result).length !== item.length) throw new Error('sparse_array');
    ancestors.delete(item);
    return result;
  }

  try {
    const data = copy(value, 0);
    if (Buffer.byteLength(JSON.stringify(data)) > MAX_VALUE_BYTES) throw new Error('value_too_large');
    return { persisted: true, kind: 'json', data };
  } catch (error) {
    return { persisted: false, reason: error.message };
  }
}
