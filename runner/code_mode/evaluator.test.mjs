import assert from 'node:assert/strict';
import { test } from 'node:test';
import { Evaluator, describeError, encodeValue } from './evaluator.mjs';

const ref = 'CELL-729fde09cc1e5494219687be';
const evaluate = (vm, source) => vm.compile(source, ref).run();
const plain = value => encodeValue(value).data;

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
