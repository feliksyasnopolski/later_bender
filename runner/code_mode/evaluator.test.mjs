import assert from 'node:assert/strict';
import { test } from 'node:test';
import { Evaluator, describeError, encodeValue } from './evaluator.mjs';

const ref = 'CELL-729fde09cc1e5494219687be';
const evaluate = (vm, source) => vm.compile(source, ref).run();
const plain = value => encodeValue(value).data;

test('a failed initializer can be explicitly retried without repairing old lexical closures', async () => {
  const vm = new Evaluator({ lb: { sh: async () => ({ exit_code: 0 }) } });
  await evaluate(vm, 'let effect = 0');
  await assert.rejects(evaluate(vm, 'effect++; const old = () => sh1; const sh1 = await sh("true"); const other = 1'), /sh is not defined/);
  assert.throws(() => vm.compile('const sh1 = await lb.sh("true")', ref), /Binding already exists: sh1/);
  assert.equal(await vm.compile('const sh1 = await lb.sh("true"); const other = 2; sh1.exit_code + other', ref,
    { recoverBindings: true }).run(), 2);
  assert.equal(await evaluate(vm, 'sh1.exit_code'), 0);
  assert.equal(await evaluate(vm, 'effect'), 1);
  await assert.rejects(evaluate(vm, 'old()'), { name: 'ReferenceError' });
  assert.throws(() => vm.compile('const old = 1', ref, { recoverBindings: true }), /Binding already exists: old/);
});

test('only settled failures can release names, including partial destructuring after await', async () => {
  const { promise, resolve } = Promise.withResolvers();
  const vm = new Evaluator({ pause: promise });
  const retry = { recoverBindings: true };
  const failed = vm.compile(`
    const readLocal = () => second;
    await pause;
    const [first, second = (() => { throw Error('initializer failed'); })()] = [1];
    const third = 3;
  `, ref);
  const pending = failed.run();
  assert.throws(() => vm.compile('const second = 2', ref, retry), /Binding already exists: second/);
  assert.deepEqual(failed.recoverableNames(), []);
  await evaluate(vm, 'const readGlobal = () => second');
  resolve();
  await assert.rejects(pending, /initializer failed/);
  assert.deepEqual(failed.recoverableNames(), ['second', 'third']);
  assert.throws(() => vm.compile('const second = 2; const first = 0', ref, retry), /Binding already exists: first/);
  assert.throws(() => vm.compile('const second = 2; const third =', ref, retry), SyntaxError);
  await assert.rejects(evaluate(vm, 'readGlobal()'), { name: 'ReferenceError' });
  const stale = vm.compile('const second = 100', ref, retry);
  assert.equal(await vm.compile('let second = 2; const third = 3; first + second + third', ref, retry).run(), 6);
  await assert.rejects(stale.run(), /Binding already exists: second/);
  assert.equal(await evaluate(vm, 'second = 4; readGlobal()'), 4);
  await assert.rejects(evaluate(vm, 'readLocal()'), { name: 'ReferenceError' });
});

test('a later rejected result does not make initialized bindings recoverable', async () => {
  const vm = new Evaluator();
  const failed = vm.compile('const done = 1; Promise.reject(Error("result rejected"))', ref);
  await assert.rejects(failed.run(), /result rejected/);
  assert.deepEqual(failed.recoverableNames(), []);
  assert.throws(() => vm.compile('const done = 2', ref, { recoverBindings: true }), /Binding already exists: done/);
  assert.equal(await evaluate(vm, 'done'), 1);
});

test('overlapping cells see live initialized bindings, native TDZ, and stable closures', async () => {
  const { promise, resolve } = Promise.withResolvers();
  const vm = new Evaluator({ pause: promise });
  const first = evaluate(vm, 'let before = 1; const read = () => before; await pause; let after = read() + 1; after');
  assert.equal(await evaluate(vm, 'before'), 1);
  await assert.rejects(evaluate(vm, 'typeof after'), { name: 'ReferenceError' });
  await assert.rejects(evaluate(vm, 'after = 10'), { name: 'ReferenceError' });
  assert.throws(() => vm.compile('let after = 0', ref), /Binding already exists: after/);
  await assert.rejects(evaluate(vm, 'read = 0'), { name: 'TypeError' });
  assert.equal(await evaluate(vm, 'before = 10'), 10);
  assert.deepEqual(vm.manifest().find(binding => binding.name === 'after'), {
    name: 'after', initialized: false, approximate_bytes: null,
  });
  resolve();
  assert.equal(await first, 11);
  assert.deepEqual(plain(await evaluate(vm, '[read(), after]')), [10, 11]);
});

test('destructuring, loop scopes, var and closures keep normal JavaScript semantics', async () => {
  const vm = new Evaluator();
  await evaluate(vm, `const { a: [item = 9], ...rest } = {a: [], b: 2};
    let fns = []; for (let i=0; i<3; i++) fns.push(() => i);
    for (var counter=0; counter<3; counter++) {}
    { const block = 20; var saved = block; }
    class Example { static { var hidden = 99; } };`);
  assert.deepEqual(plain(await evaluate(vm, '([item, rest.b, fns.map(f => f()), counter, saved, typeof i, typeof block, typeof hidden])')), [
    9, 2, [0, 1, 2], 3, 20, 'undefined', 'undefined', 'undefined',
  ]);
  await assert.rejects(evaluate(vm, 'item++'), { name: 'TypeError' });
  assert.equal(await evaluate(vm, 'let local = 1\nlocal + 2 // eof'), 3);
  assert.equal(await evaluate(vm, 'if (true) { 10 }'), undefined);
});

test('source locations survive await and last-expression rewriting', async () => {
  const vm = new Evaluator();
  assert.throws(() => vm.compile('await 0;\nconst = 2', ref), error => {
    assert.deepEqual(describeError(error, ref).location, { line: 2, column: 7 });
    return true;
  });
  const compiled = vm.compile('await 0;\n  nope()', ref);
  await assert.rejects(compiled.run(), error => {
    assert.deepEqual(describeError(error, ref, compiled.shifted).location, { line: 2, column: 3 });
    return true;
  });
  assert.throws(() => vm.compile('import x from "./x"', ref), /Use require/);
});

test('only plain JSON values persist; no silent coercions or object getters', async () => {
  const vm = new Evaluator({ Buffer });
  const cases = [
    ['new Map()', 'unsupported_object'], ['new Set()', 'unsupported_object'], ['new (class Value {})()', 'unsupported_object'],
    ['new (class Value extends Array {})()', 'unsupported_object'],
    ['1n', 'unsupported_value'], ['Buffer.from("a")', 'unsupported_object'], ['NaN', 'unsupported_value'],
    ['let a = {}; a.a = a; a', 'cyclic_value'], ['({ get a() { throw 1 } })', 'unsupported_property'],
    ['[,,]', 'sparse_array'], ['"x".repeat(300000)', 'value_too_large'],
  ];
  for (const [source, reason] of cases) {
    assert.deepEqual(encodeValue(await evaluate(vm, source)), { persisted: false, reason });
  }
  assert.deepEqual(encodeValue(await evaluate(vm, 'undefined')), { persisted: true, kind: 'undefined' });
  assert.equal(plain(await evaluate(vm, '({ value: 42 })')).value, 42);
});
