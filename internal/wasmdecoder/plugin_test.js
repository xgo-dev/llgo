// Copyright (c) 2026 The XGo Authors (xgo.dev). All rights reserved.
// Licensed under the Apache License, Version 2.0.

const assert = require('node:assert/strict');
const test = require('node:test');
const debuggerSchema = require('../debugabi/schema_v1.json');

require('./plugin.js');
require('./goroutines.js');

const {LLGoLanguageExtensionPlugin} = globalThis.LLGoLanguageExtension;

function uleb(value) {
  const result = [];
  do {
    let current = value & 0x7f;
    value >>>= 7;
    if (value) current |= 0x80;
    result.push(current);
  } while (value);
  return result;
}

function custom(name, payload) {
  const nameBytes = [...new TextEncoder().encode(name)];
  const contents = [...uleb(nameBytes.length), ...nameBytes, ...payload];
  return [0, ...uleb(contents.length), ...contents];
}

function moduleBytes({marker = true, id = [1, 2, 3, 4], pointerSize = 4} = {}) {
  const result = [0, 0x61, 0x73, 0x6d, 1, 0, 0, 0];
  if (marker) {
    result.push(...custom('llgo.debugger', [
      0x4c, 0x4c, 0x47, 0x4f, 0x44, 0x42, 0x47, 0,
      1, 1, 3, 1, 0, pointerSize, 1, 0,
    ]));
  }
  result.push(...custom('build_id', [...uleb(id.length), ...id]));
  return new Uint8Array(result);
}

function fixtureIndex(pointerSize = 4) {
  return {
    contract: 'llgo.browser.debug', version: 1, build_id: '01020304', artifact: 'embedded',
    record: {
      record_version: 1, schema_version: 1, runtime_layout_version: 3,
      llgo_abi_version: 1, pointer_size: pointerSize, byte_order: 1,
    },
    sources: [{id: 'source', path: '/src/main.go', url: '/__llgo/source/source', local: true}],
    lines: [{source: 'source', line: 7, column: 1, start: 10, end: 20}],
    functions: [{name: 'main.main', ranges: [{start: 10, end: 20}]}],
    variables: [
      {name: 'constant', scope: 'LOCAL', type: 'int32', depth: 2, ranges: [{start: 10, end: 20}],
       constant: {kind: 'signed', value: '41'}},
      {name: 'local', scope: 'LOCAL', type: 'int32', depth: 2, ranges: [{start: 10, end: 20}],
       locations: [{expression: 'ed00009f'}]},
    ],
    types: [{id: 'int32', name: 'int32', kind: 'integer', size: 4, signed: true, complete: true}],
  };
}

function response(value, init) {
  return new Response(typeof value === 'string' ? value : JSON.stringify(value), init);
}

function addrExpr(addr, pointerSize) {
  const buf = new Uint8Array(1 + pointerSize);
  buf[0] = 0x03;
  const view = new DataView(buf.buffer);
  if (pointerSize === 8) view.setBigUint64(1, BigInt(addr), true);
  else view.setUint32(1, Number(addr), true);
  return [...buf].map(b => b.toString(16).padStart(2, '0')).join('');
}

function writeABIName(memory, addr, text) {
  const bytes = new TextEncoder().encode(text);
  const lenBytes = uleb(bytes.length);
  memory[addr] = 1; // exported flag
  memory.set(lenBytes, addr + 1);
  memory.set(bytes, addr + 1 + lenBytes.length);
  return 1 + lenBytes.length + bytes.length;
}

test('coordinated inspection rejects changed stops and stale expanded objects', async () => {
  const index = {...fixtureIndex(), worker_control: true};
  let state = {enabled: true, ready: true, paused: true, stopId: 7};
  const plugin = new LLGoLanguageExtensionPlugin({
    getWasmLocal: async () => {
      state = {...state, stopId: 8};
      return {type: 'i32', value: 42};
    },
  }, async url => {
    if (url.endsWith('/debug-index.json')) return response(index);
    if (url.endsWith('/debug-schema.json')) return response(debuggerSchema);
    if (url.endsWith('/worker-state')) return response(state);
    if (url.endsWith('/plugin-ready')) return new Response(null, {status: 204});
    throw new Error(`unexpected URL ${url}`);
  });
  await plugin.addRawModule('module', undefined, {
    url: 'http://127.0.0.1:1234/program.wasm', code: moduleBytes().buffer,
  });
  const context = {rawModuleId: 'module', codeOffset: 12, inlineFrameIndex: 0};
  assert.equal((await plugin.evaluate('constant', context, 1n)).value, 41);
  await assert.rejects(plugin.evaluate('local', context, 1n), /resumed or changed/);
  const module = plugin.module('module');
  await assert.rejects(plugin.withWorkerStop(module, async () => {
    const value = plugin.snapshotObject(module, {type: 'object'}, []);
    state = {...state, stopId: state.stopId + 1};
    return value;
  }), /resumed or changed/);
  assert.equal(plugin.objects.size, 0, 'rejected inspection releases unpublished handles');
  const object = await plugin.withWorkerStop(module, async () =>
    plugin.snapshotObject(module, {type: 'object'}, [{name: 'id', value: {type: 'number', value: 1}}]));
  state = {...state, paused: false, stopId: 9};
  await assert.rejects(plugin.getProperties(object.objectId), /resumed or changed/);
  state = {...state, error: 'worker transport disconnected'};
  await assert.rejects(plugin.evaluate('constant', context, 1n), /transport disconnected/);
});

for (const width of [4, 8]) {
  test(`v3 1-word *rtFuncVal closure captures preserve reference and value storage (${width} bytes)`, async () => {
    const index = fixtureIndex(width);
    index.function_values = [
      {index: 7, name: 'main.capture$1', environment: 'envptr'},
      {index: 8, name: 'main.opaque', environment: 'word'},
      {index: 9, name: 'main.incomplete', environment: 'missingptr'},
      {index: 10, name: '__llgo_stub.main.Target.Method$bound'},
    ];
    index.types.push(
      {id: 'word', kind: 'integer', name: 'uintptr', size: width, complete: true},
      {id: 'intptr', kind: 'pointer', name: '*int32', size: width, elem: 'int32', complete: true},
      {id: 'envptr', kind: 'pointer', size: width, elem: 'env', complete: true},
      {id: 'missingptr', kind: 'pointer', size: width, elem: 'missing', complete: true},
      {id: 'missing', kind: 'struct', size: width, complete: false},
      {id: 'env', kind: 'struct', name: 'captures', size: width + 4, complete: true,
        fields: [{name: 'reference', type: 'intptr', offset: 0}, {name: 'value', type: 'int32', offset: width}]},
      {id: 'fn', kind: 'pointer', name: 'func() int32', size: width, elem: 'word', complete: true},
    );
    const memory = new Uint8Array(512);
    const view = new DataView(memory.buffer);
    const word = (at, value) => width === 4 ? view.setUint32(at, value, true) : view.setBigUint64(at, BigInt(value), true);
    // Variable slot at 16 holds 1-word *rtFuncVal pointer -> 128.
    // At 128: { codePtr: 7 @ +0, env: { reference: 192 @ +width, value: 23 @ +2*width } }.
    word(16, 128);
    word(128, 7);
    word(128 + width, 192);
    view.setInt32(128 + width * 2, 23, true);
    view.setInt32(192, 41, true);

    const plugin = new LLGoLanguageExtensionPlugin({
      getWasmLinearMemory: async (offset, length) => memory.slice(offset, offset + length).buffer,
    }, async url => {
      if (url.endsWith('/debug-index.json')) return response(index);
      if (url.endsWith('/debug-schema.json')) return response(debuggerSchema);
      if (url.endsWith('/plugin-ready')) return new Response(null, {status: 204});
      throw new Error(`unexpected URL ${url}`);
    });
    await plugin.addRawModule('module', undefined, {
      url: 'http://host/closure.wasm', code: moduleBytes({pointerSize: width}).buffer,
    });
    const module = plugin.module('module');
    const read = () => plugin.remoteObject(module, module.types.get('fn'), {kind: 'address', value: 16n}, 'stop');

    for (const value of [41, 52]) {
      view.setInt32(192, value, true);
      const fn = await read();
      assert.equal(fn.description, 'func[7] main.capture$1 (closure)');
      const props = await plugin.getProperties(fn.objectId);
      const captures = props.find(p => p.name === 'captures').value;
      const fields = Object.fromEntries((await plugin.getProperties(captures.objectId)).map(p => [p.name, p.value]));
      assert.equal(fields.value.value, 23);
      assert.equal((await plugin.getProperties(fields.reference.objectId))[0].value.value, value);
      await plugin.releaseObject(fn.objectId);
      assert.equal(plugin.objects.size, 0, 'release includes captured pointers');
    }

    // Bound method annotation and __llgo_stub. prefix stripping.
    word(128, 10);
    const bound = await read();
    assert.equal(bound.description, 'func[10] main.Target.Method$bound (bound method)');
    await plugin.releaseObject(bound.objectId);

    for (const code of [8, 9, 99]) {
      word(128, code);
      const fn = await read();
      assert.ok(!(await plugin.getProperties(fn.objectId)).some(p => p.name === 'captures'),
        'opaque, incomplete and unknown functions have no guessed capture layout');
      await plugin.releaseObject(fn.objectId);
    }

    // Nil funcval pointer.
    word(16, 0);
    assert.equal((await read()).type, 'null');
  });
}

test('LLGo language extension maps DWARF index and evaluates constants and Wasm locals', async () => {
  const calls = [];
  const services = {
    getWasmLocal: async (index, stopId) => {
      calls.push(['local', index, stopId]);
      return {type: 'i32', value: 42};
    },
    getWasmGlobal: async () => { throw new Error('unexpected global'); },
    getWasmOp: async () => { throw new Error('unexpected operand'); },
    getWasmLinearMemory: async () => { throw new Error('unexpected memory'); },
  };
  const fetcher = async url => {
    if (String(url).endsWith('/__llgo/debug-index.json')) return response(fixtureIndex());
    if (String(url).endsWith('/__llgo/debug-schema.json')) return response(debuggerSchema);
    if (String(url).endsWith('/__llgo/plugin-ready')) {
      calls.push(['ready']);
      return new Response(null, {status: 204});
    }
    throw new Error(`unexpected URL ${url}`);
  };
  const plugin = new LLGoLanguageExtensionPlugin(services, fetcher);
  const rawModule = {url: 'http://127.0.0.1:1234/program.wasm', code: moduleBytes().buffer};
  const sources = await plugin.addRawModule('module', undefined, rawModule);
  assert.deepEqual(sources, ['http://127.0.0.1:1234/__llgo/source/source']);
  assert.deepEqual(await plugin.sourceLocationToRawLocation({
    rawModuleId: 'module', sourceFileURL: sources[0], lineNumber: 7, columnNumber: 0,
  }), [{rawModuleId: 'module', startOffset: 10, endOffset: 20}]);
  assert.deepEqual(await plugin.rawLocationToSourceLocation({
    rawModuleId: 'module', codeOffset: 12, inlineFrameIndex: 0,
  }), [{rawModuleId: 'module', sourceFileURL: sources[0], lineNumber: 7, columnNumber: 1}]);
  assert.deepEqual(await plugin.getMappedLines('module', sources[0]), [7]);
  assert.deepEqual(await plugin.getFunctionInfo({rawModuleId: 'module', codeOffset: 12, inlineFrameIndex: 0}), {
    frames: [{name: 'main.main'}], missingSymbolFiles: [],
  });
  assert.deepEqual((await plugin.listVariablesInScope({rawModuleId: 'module', codeOffset: 12})).map(v => v.name),
                   ['constant', 'local']);
  assert.deepEqual(await plugin.evaluate('constant', {rawModuleId: 'module', codeOffset: 12}, 'stop'), {
    type: 'number', value: 41, description: '41', hasChildren: false,
  });
  assert.deepEqual(await plugin.evaluate('local', {rawModuleId: 'module', codeOffset: 12}, 'stop'), {
    type: 'number', value: 42, description: '42', hasChildren: false,
  });
  assert.deepEqual(calls, [['ready'], ['local', 0, 'stop']]);
});

test('LLGo language extension reports missing symbols and ignores non-LLGo modules', async () => {
  const fetcher = async url => {
    if (String(url).endsWith('/__llgo/debug-index.json')) {
      return response({missing_symbol_files: ['http://host/missing.wasm']}, {status: 424});
    }
    throw new Error(`unexpected URL ${url}`);
  };
  const plugin = new LLGoLanguageExtensionPlugin({}, fetcher);
  const missing = await plugin.addRawModule('missing', 'http://host/missing.wasm', {
    url: 'http://host/program.wasm', code: moduleBytes().buffer,
  });
  assert.deepEqual(missing, {missingSymbolFiles: ['http://host/missing.wasm']});

  const ignored = await plugin.addRawModule('plain', undefined, {
    url: 'http://host/plain.wasm', code: moduleBytes({marker: false}).buffer,
  });
  assert.deepEqual(ignored, []);
});

test('LLGo language extension presents strings, slices, aggregates, and children from linear memory', async () => {
  const index = fixtureIndex();
  index.types.push(
      {id: 'uint32', name: 'uint32', kind: 'integer', size: 4, complete: true},
      {id: 'int32ptr', name: '*int32', kind: 'pointer', size: 4, elem: 'int32', complete: true},
      {id: 'string', name: 'string', kind: 'struct', size: 8, complete: true,
       fields: [{name: 'data', type: 'int32ptr', offset: 0}, {name: 'len', type: 'uint32', offset: 4}]},
      {id: 'slice', name: '[]int32', kind: 'struct', size: 12, complete: true,
       fields: [{name: 'data', type: 'int32ptr', offset: 0}, {name: 'len', type: 'uint32', offset: 4},
                {name: 'cap', type: 'uint32', offset: 8}]},
      {id: 'pair', name: 'main.Pair', kind: 'struct', size: 8, complete: true,
       fields: [{name: 'Left', type: 'int32', offset: 0}, {name: 'Right', type: 'int32', offset: 4}]},
  );
  index.variables.push(
      {name: 'text', scope: 'LOCAL', type: 'string', depth: 2, ranges: [{start: 10, end: 20}],
       locations: [{expression: '0310000000'}]},
      {name: 'values', scope: 'LOCAL', type: 'slice', depth: 2, ranges: [{start: 10, end: 20}],
       locations: [{expression: '0320000000'}]},
      {name: 'pair', scope: 'LOCAL', type: 'pair', depth: 2, ranges: [{start: 10, end: 20}],
       locations: [{expression: '0340000000'}]},
  );
  const memory = new Uint8Array(256);
  const view = new DataView(memory.buffer);
  view.setUint32(16, 100, true);
  view.setUint32(20, 3, true);
  memory.set(new TextEncoder().encode('abc'), 100);
  view.setUint32(32, 120, true);
  view.setUint32(36, 2, true);
  view.setUint32(40, 3, true);
  view.setInt32(64, 9, true);
  view.setInt32(68, 10, true);
  view.setInt32(120, 7, true);
  view.setInt32(124, 8, true);
  const services = {
    getWasmLinearMemory: async (offset, length) => memory.slice(offset, offset + length).buffer,
  };
  const fetcher = async url => {
    if (String(url).endsWith('/__llgo/debug-index.json')) return response(index);
    if (String(url).endsWith('/__llgo/debug-schema.json')) return response(debuggerSchema);
    if (String(url).endsWith('/__llgo/plugin-ready')) return new Response(null, {status: 204});
    throw new Error(`unexpected URL ${url}`);
  };
  const plugin = new LLGoLanguageExtensionPlugin(services, fetcher);
  const context = {rawModuleId: 'module', codeOffset: 12};
  await plugin.addRawModule('module', undefined, {
    url: 'http://127.0.0.1:1234/program.wasm', code: moduleBytes().buffer,
  });
  assert.deepEqual(await plugin.evaluate('text', context, 'stop'), {
    type: 'string', className: 'string', value: 'abc', description: '"abc"', hasChildren: false,
    linearMemoryAddress: 100, linearMemorySize: 3,
  });
  const values = await plugin.evaluate('values', context, 'stop');
  assert.equal(values.description, '[]int32 len=2 cap=3');
  assert.deepEqual((await plugin.getProperties(values.objectId)).map(item => [item.name, item.value.value]),
                   [['0', 7], ['1', 8]]);
  assert.deepEqual(await plugin.evaluate('pair.Right', context, 'stop'), {
    type: 'number', value: 10, description: '10', hasChildren: false,
  });
});

test('LLGo language extension rejects stale browser indexes', async () => {
  const index = fixtureIndex();
  index.build_id = 'ffffffff';
  const fetcher = async url => {
    if (String(url).endsWith('/__llgo/debug-index.json')) return response(index);
    throw new Error(`unexpected URL ${url}`);
  };
  const plugin = new LLGoLanguageExtensionPlugin({}, fetcher);
  await assert.rejects(plugin.addRawModule('stale', undefined, {
    url: 'http://host/program.wasm', code: moduleBytes().buffer,
  }), /build_id mismatch/);
});

for (const width of [4, 8]) {
  for (const structPrefix of ['', 'struct ']) {
    test(`v3 runtime layouts (SwissMap, rtChan, abi.Type, ITab, DirectIface) width=${width} prefix=${JSON.stringify(structPrefix)}`, async () => {
      const layout = debuggerSchema.runtime_layouts['3'];
      const rtOffs = width === 8 ? layout.runtime_type.offsets_64 : layout.runtime_type.offsets_32;
      const ifaceOffs = width === 8 ? layout.interface.offsets_64 : layout.interface.offsets_32;
      const mapOffs = width === 8 ? layout.map.offsets_64 : layout.map.offsets_32;
      const chOffs = width === 8 ? layout.channel.offsets_64 : layout.channel.offsets_32;

      const index = fixtureIndex(width);
      index.types.push(
        {id: 'u8', name: 'uint8', kind: 'integer', size: 1, complete: true},
        {id: 'u32', name: 'uint32', kind: 'integer', size: 4, complete: true},
        {id: 'word', name: 'uintptr', kind: 'integer', size: width, complete: true},
        {id: 'ptrInt', name: '*int32', kind: 'pointer', size: width, elem: 'int32', complete: true},
        {id: 'emptyInterface', name: 'interface{}', kind: 'struct', size: width * 2, complete: true,
          fields: [{name: 'tab', type: 'word', offset: 0}, {name: 'data', type: 'word', offset: width}]},
        {id: 'namedAny', name: 'main.Any', kind: 'typedef', size: width * 2, elem: 'emptyInterface', complete: true},
        {id: 'nonemptyInterface', name: 'interface{Value() int32}', kind: 'struct', size: width * 2, complete: true,
          fields: [{name: 'tab', type: 'word', offset: 0}, {name: 'data', type: 'word', offset: width}]},
        {id: 'pointerBox', name: 'main.PointerBox', kind: 'struct', size: width, complete: true,
          fields: [{name: 'Pointer', type: 'ptrInt', offset: 0}]},
        {id: 'mapInline', name: 'map[int32]int32', kind: 'pointer', size: width, elem: 'word', complete: true},
        {id: 'mapDir', name: 'map[int32]int32', kind: 'pointer', size: width, elem: 'word', complete: true},
        {id: 'chan', name: 'chan int32', kind: 'pointer', size: width, elem: 'word', complete: true},
        {id: 'closedChan', name: '<-chan int32', kind: 'pointer', size: width, elem: 'word', complete: true},
      );
      for (const type of index.types) {
        if (type.kind === 'struct') type.name = structPrefix + type.name;
      }

      const memory = new Uint8Array(8192);
      const view = new DataView(memory.buffer);
      const u32 = (at, v) => view.setUint32(at, v, true);
      const u64 = (at, v) => view.setBigUint64(at, BigInt(v), true);
      const ptr = (at, v) => width === 8 ? u64(at, v) : u32(at, v);

      // Write abi.Type descriptors:
      // 0x400: int32 (direct name offset, TFlagExtraStar stripping '*')
      const int32Type = 0x400;
      memory[int32Type + rtOffs.tflag] = 2; // TFlagExtraStar
      memory[int32Type + rtOffs.kind] = 5;  // KindInt32
      view.setInt32(int32Type + rtOffs.str, 0x100, true);
      writeABIName(memory, int32Type + 0x100, '*int32');

      // 0x580: interface{Value() int32} descriptor (kind=20)
      const interType = 0x580;
      memory[interType + rtOffs.kind] = 20;
      view.setInt32(interType + rtOffs.str, 0x80, true);
      writeABIName(memory, interType + 0x80, 'interface{Value() int32}');

      // 0x640: ITab { Inter: interType, Type: int32Type }
      const itabAddr = 0x640;
      ptr(itabAddr + ifaceOffs.itab_inter, interType);
      ptr(itabAddr + ifaceOffs.itab_type, int32Type);

      // 0x700: *int32 descriptor (TFlagDirectIface=32 on Go 1.26+, indirect name slot 1<<29)
      const ptrIntType = 0x700;
      memory[ptrIntType + rtOffs.tflag] = 32; // TFlagDirectIface
      memory[ptrIntType + rtOffs.kind] = 22;  // KindPointer
      const indirSlotOff = 0x40;
      view.setInt32(ptrIntType + rtOffs.str, (1 << 29) | indirSlotOff, true);
      ptr(ptrIntType + rtOffs.size, int32Type); // PtrType.Elem -> int32
      ptr(ptrIntType + indirSlotOff, 0x780);
      writeABIName(memory, 0x780, '*int32');

      // 0x800: main.PointerBox (KindDirectIface=32 in Kind_ on Go 1.24-1.25, dynamic table 1<<30)
      const boxType = 0x800;
      memory[boxType + rtOffs.kind] = 25 | 32; // KindStruct | KindDirectIface
      view.setInt32(boxType + rtOffs.str, (1 << 30) | 1, true);
      const dynPtrsAddr = 0x880;
      const dynNextAddr = 0x890;
      const dynTableAddr = 0x8a0;
      const dynNameAddr = 0x8c0;
      ptr(dynPtrsAddr, dynTableAddr);
      u32(dynNextAddr, 2);
      ptr(dynTableAddr + width, dynNameAddr);
      writeABIName(memory, dynNameAddr, 'main.PointerBox');

      // Boxed int32 value = 42 at 0x900.
      const intValAddr = 0x900;
      view.setInt32(intValAddr, 42, true);

      // Local interface variables:
      const varDynamic = 0x100;
      ptr(varDynamic, int32Type); ptr(varDynamic + width, intValAddr);
      const varNonEmpty = 0x120;
      ptr(varNonEmpty, itabAddr); ptr(varNonEmpty + width, intValAddr);
      const varPtrAny = 0x140;
      ptr(varPtrAny, ptrIntType); ptr(varPtrAny + width, intValAddr);
      const varTypedNil = 0x160;
      ptr(varTypedNil, ptrIntType); ptr(varTypedNil + width, 0);
      const varNamedAny = 0x180;
      ptr(varNamedAny, int32Type); ptr(varNamedAny + width, intValAddr);
      const varBoxed = 0x1a0;
      ptr(varBoxed, boxType); ptr(varBoxed + width, intValAddr);

      // SwissMap 1: single inline group (dirLen == 0, dirPtr == 0x1000).
      // Group layout for int32 -> int32: ctrl(8B) + 8 * {key:4, val:4}(8B) = 72B.
      const map1Var = 0x1c0;
      const map1Hdr = 0x0a00;
      const group1 = 0x1000;
      ptr(map1Var, map1Hdr);
      u64(map1Hdr + mapOffs.used, 2);
      ptr(map1Hdr + mapOffs.dir_ptr, group1);
      ptr(map1Hdr + mapOffs.dir_len, 0);
      memory.fill(0x80, group1, group1 + 8); // empty
      memory[group1 + 0] = 0x12; // occupied
      memory[group1 + 1] = 0xfe; // deleted
      memory[group1 + 2] = 0x34; // occupied
      view.setInt32(group1 + 8 + 0 * 8, 1, true); view.setInt32(group1 + 8 + 0 * 8 + 4, 11, true);
      view.setInt32(group1 + 8 + 1 * 8, 99, true); view.setInt32(group1 + 8 + 1 * 8 + 4, 999, true);
      view.setInt32(group1 + 8 + 2 * 8, 2, true); view.setInt32(group1 + 8 + 2 * 8 + 4, 22, true);

      // SwissMap 2: directory of 2 aliased entries pointing to 1 table (dirLen == 2).
      const map2Var = 0x1d0;
      const map2Hdr = 0x0b00;
      const dirArr = 0x0b80;
      const table1 = 0x0c00;
      const group2 = 0x1100;
      ptr(map2Var, map2Hdr);
      u64(map2Hdr + mapOffs.used, 1);
      ptr(map2Hdr + mapOffs.dir_ptr, dirArr);
      ptr(map2Hdr + mapOffs.dir_len, 2);
      ptr(dirArr, table1);
      ptr(dirArr + width, table1); // duplicate table pointer must be deduplicated
      ptr(table1 + mapOffs.table_groups_data, group2);
      u64(table1 + mapOffs.table_groups_length_mask, 0);
      memory.fill(0x80, group2, group2 + 8);
      memory[group2 + 5] = 0x07;
      view.setInt32(group2 + 8 + 5 * 8, 7, true); view.setInt32(group2 + 8 + 5 * 8 + 4, 77, true);

      // Channel 1 (open buffered with wrap-around recvIdx=1, cap=3, qcount=2): [10, 11, 12] -> reads [11, 12]
      const ch1Var = 0x1e0;
      const ch1Hdr = 0x0d00;
      const chBuf = 0x0e00;
      ptr(ch1Var, ch1Hdr);
      u32(ch1Hdr + chOffs.qcount, 2);
      ptr(ch1Hdr + chOffs.buf, chBuf);
      ptr(ch1Hdr + chOffs.elem_size, 4);
      ptr(ch1Hdr + chOffs.cap, 3);
      ptr(ch1Hdr + chOffs.recv_idx, 1);
      memory[ch1Hdr + chOffs.closed] = 0;
      u32(ch1Hdr + chOffs.closed_flag, 0);
      view.setInt32(chBuf, 10, true);
      view.setInt32(chBuf + 4, 11, true);
      view.setInt32(chBuf + 8, 12, true);

      // Channel 2 (closed via closedFlag=1)
      const ch2Var = 0x1f0;
      const ch2Hdr = 0x0e80;
      ptr(ch2Var, ch2Hdr);
      u32(ch2Hdr + chOffs.qcount, 0);
      ptr(ch2Hdr + chOffs.buf, chBuf);
      ptr(ch2Hdr + chOffs.elem_size, 4);
      ptr(ch2Hdr + chOffs.cap, 2);
      ptr(ch2Hdr + chOffs.recv_idx, 0);
      memory[ch2Hdr + chOffs.closed] = 0;
      u32(ch2Hdr + chOffs.closed_flag, 1);

      index.variables.push(
        {name: 'runtime.reflectOffPtrs', scope: 'GLOBAL', type: 'word', depth: 0,
          locations: [{expression: addrExpr(dynPtrsAddr, width)}]},
        {name: 'runtime.reflectOffNext', scope: 'GLOBAL', type: 'u32', depth: 0,
          locations: [{expression: addrExpr(dynNextAddr, width)}]},
        {name: 'dynamic', scope: 'LOCAL', type: 'emptyInterface', depth: 2, ranges: [{start: 10, end: 20}],
          locations: [{expression: addrExpr(varDynamic, width)}]},
        {name: 'nonempty', scope: 'LOCAL', type: 'nonemptyInterface', depth: 2, ranges: [{start: 10, end: 20}],
          locations: [{expression: addrExpr(varNonEmpty, width)}]},
        {name: 'pointerAny', scope: 'LOCAL', type: 'emptyInterface', depth: 2, ranges: [{start: 10, end: 20}],
          locations: [{expression: addrExpr(varPtrAny, width)}]},
        {name: 'typedNil', scope: 'LOCAL', type: 'emptyInterface', depth: 2, ranges: [{start: 10, end: 20}],
          locations: [{expression: addrExpr(varTypedNil, width)}]},
        {name: 'namedAny', scope: 'LOCAL', type: 'namedAny', depth: 2, ranges: [{start: 10, end: 20}],
          locations: [{expression: addrExpr(varNamedAny, width)}]},
        {name: 'boxedPointer', scope: 'LOCAL', type: 'emptyInterface', depth: 2, ranges: [{start: 10, end: 20}],
          locations: [{expression: addrExpr(varBoxed, width)}]},
        {name: 'mapping', scope: 'LOCAL', type: 'mapInline', depth: 2, ranges: [{start: 10, end: 20}],
          locations: [{expression: addrExpr(map1Var, width)}]},
        {name: 'dirMapping', scope: 'LOCAL', type: 'mapDir', depth: 2, ranges: [{start: 10, end: 20}],
          locations: [{expression: addrExpr(map2Var, width)}]},
        {name: 'queue', scope: 'LOCAL', type: 'chan', depth: 2, ranges: [{start: 10, end: 20}],
          locations: [{expression: addrExpr(ch1Var, width)}]},
        {name: 'closedQueue', scope: 'LOCAL', type: 'closedChan', depth: 2, ranges: [{start: 10, end: 20}],
          locations: [{expression: addrExpr(ch2Var, width)}]},
      );

      const services = {
        getWasmLinearMemory: async (offset, length) => memory.slice(offset, offset + length).buffer,
      };
      const fetcher = async url => {
        if (String(url).endsWith('/__llgo/debug-index.json')) return response(index);
        if (String(url).endsWith('/__llgo/debug-schema.json')) return response(debuggerSchema);
        if (String(url).endsWith('/__llgo/plugin-ready')) return new Response(null, {status: 204});
        throw new Error(`unexpected URL ${url}`);
      };
      const plugin = new LLGoLanguageExtensionPlugin(services, fetcher);
      const context = {rawModuleId: 'module', codeOffset: 12};
      await plugin.addRawModule('module', undefined, {
        url: 'http://127.0.0.1:1234/program.wasm', code: moduleBytes({pointerSize: width}).buffer,
      });

      const dynamic = await plugin.evaluate('dynamic', context, 'stop');
      assert.equal(dynamic.description, 'type=int32');
      assert.equal((await plugin.getProperties(dynamic.objectId))[0].value.value, 42);

      const nonempty = await plugin.evaluate('nonempty', context, 'stop');
      assert.equal(nonempty.description, 'type=int32');
      assert.equal((await plugin.getProperties(nonempty.objectId))[0].value.value, 42);

      const pointerAny = await plugin.evaluate('pointerAny', context, 'stop');
      assert.equal(pointerAny.description, 'type=*int32');
      const pointerValue = (await plugin.getProperties(pointerAny.objectId))[0].value;
      assert.equal(pointerValue.description, '0x900');
      assert.equal((await plugin.getProperties(pointerValue.objectId))[0].value.value, 42);

      const typedNil = await plugin.evaluate('typedNil', context, 'stop');
      assert.equal(typedNil.description, 'type=*int32');
      assert.equal(typedNil.hasChildren, true);
      assert.equal((await plugin.getProperties(typedNil.objectId))[0].value.description, 'nil');

      const namedAny = await plugin.evaluate('namedAny', context, 'stop');
      assert.equal(namedAny.description, 'type=int32');
      assert.equal((await plugin.getProperties(namedAny.objectId))[0].value.value, 42);

      const boxedPointer = await plugin.evaluate('boxedPointer', context, 'stop');
      assert.equal(boxedPointer.description, 'type=main.PointerBox');
      const boxedValue = (await plugin.getProperties(boxedPointer.objectId))[0].value;
      assert.equal((await plugin.getProperties(boxedValue.objectId))[0].value.description, '0x900');

      const mapping = await plugin.evaluate('mapping', context, 'stop');
      assert.equal(mapping.description, 'len=2');
      assert.deepEqual((await plugin.getProperties(mapping.objectId)).map(item => [item.name, item.value.value]),
                       [['key[0]', 1], ['value[0]', 11], ['key[1]', 2], ['value[1]', 22]]);

      const dirMapping = await plugin.evaluate('dirMapping', context, 'stop');
      assert.equal(dirMapping.description, 'len=1');
      assert.deepEqual((await plugin.getProperties(dirMapping.objectId)).map(item => [item.name, item.value.value]),
                       [['key[0]', 7], ['value[0]', 77]]);

      const queue = await plugin.evaluate('queue', context, 'stop');
      assert.equal(queue.description, 'len=2 cap=3');
      assert.deepEqual((await plugin.getProperties(queue.objectId)).map(item => item.value.value), [11, 12]);

      const closedQueue = await plugin.evaluate('closedQueue', context, 'stop');
      assert.equal(closedQueue.description, 'len=0 cap=2 closed');
      assert.equal(closedQueue.hasChildren, false);
    });
  }
}

for (const width of [4, 8]) {
  test(`v3 interface type lookup uses UncommonType.PkgPath and preserves pointer identity (${width} bytes)`, async () => {
    const layout = debuggerSchema.runtime_layouts['3'];
    const rtOffs = width === 8 ? layout.runtime_type.offsets_64 : layout.runtime_type.offsets_32;
    const baseSize = rtOffs.size;
    const types = [
      {id: 'int', name: 'int32', kind: 'integer', size: 4, signed: true, complete: true},
      {id: 'actual', name: 'example.com/one.Record', kind: 'typedef', elem: 'int', size: 4, complete: true},
      {id: 'pointer', name: '*example.com/one.Record', kind: 'pointer', elem: 'actual', size: width, complete: true},
      {id: 'decoy', name: 'pkg.Record', kind: 'integer', size: 1, complete: true},
      {id: 'other', name: 'example.com/two.Record', kind: 'integer', size: 1, complete: true},
    ];
    const memory = new Uint8Array(2048);
    const view = new DataView(memory.buffer);
    const word = (at, v) => width === 8 ? view.setBigUint64(at, BigInt(v), true) : view.setUint32(at, v, true);

    // 0x100: named + uncommon type pkg.Record with UncommonType immediately after abi.Type.
    const namedAddr = 0x100;
    memory[namedAddr + rtOffs.tflag] = 1 | 4; // TFlagUncommon | TFlagNamed
    memory[namedAddr + rtOffs.kind] = 5;      // KindInt32
    view.setInt32(namedAddr + rtOffs.str, 0x300, true);
    writeABIName(memory, namedAddr + 0x300, 'pkg.Record');
    // UncommonType.PkgPath at namedAddr + baseSize + 0, resolved relative to namedAddr.
    view.setInt32(namedAddr + baseSize, 0x340, true);
    writeABIName(memory, namedAddr + 0x340, 'example.com/one');

    // 0x200: PtrType { Type, Elem } -> namedAddr.
    const ptrAddr = 0x200;
    memory[ptrAddr + rtOffs.tflag] = 32; // DirectIface
    memory[ptrAddr + rtOffs.kind] = 22;  // KindPointer
    view.setInt32(ptrAddr + rtOffs.str, 0x380, true);
    writeABIName(memory, ptrAddr + 0x380, '*pkg.Record');
    word(ptrAddr + baseSize, namedAddr);

    const plugin = new LLGoLanguageExtensionPlugin({
      getWasmLinearMemory: async (offset, length) => memory.slice(offset, offset + length).buffer,
    });
    const module = {
      record: {pointer_size: width},
      layout,
      index: {variables: []},
      types: new Map(types.map(type => [type.id, type])),
      typesByName: new Map(types.map(type => [type.name, type])),
    };
    assert.equal((await plugin.interfaceValueType(module, BigInt(namedAddr), 'pkg.Record', 'stop')).id, 'actual');
    assert.equal((await plugin.interfaceValueType(module, BigInt(ptrAddr), '*pkg.Record', 'stop')).id, 'pointer');

    // Short-name collision must not substitute another package.
    writeABIName(memory, namedAddr + 0x340, 'example.com/missing');
    assert.equal(await plugin.interfaceValueType(module, BigInt(namedAddr), 'pkg.Record', 'stop'), null);

    // Named without uncommon metadata returns null.
    memory[namedAddr + rtOffs.tflag] = 4;
    assert.equal(await plugin.interfaceValueType(module, BigInt(namedAddr), 'pkg.Record', 'stop'), null);

    // Corrupt self-referential pointer metadata returns null cleanly.
    word(ptrAddr + baseSize, ptrAddr);
    assert.equal(await plugin.interfaceValueType(module, BigInt(ptrAddr), '*pkg.Record', 'stop'), null);
  });
}

test('DWARF frame bases retain J64 addresses and Wasm float and signed local values', async () => {
  const index = fixtureIndex(8);
  index.types.push(
    {id: 'int64', name: 'int64', kind: 'integer', size: 8, signed: true, complete: true},
    {id: 'uint32', name: 'uint32', kind: 'integer', size: 4, signed: false, complete: true},
    {id: 'float32', name: 'float32', kind: 'float', size: 4, complete: true},
    {id: 'float64', name: 'float64', kind: 'float', size: 8, complete: true},
  );
  index.variables = [
    {name: 'stacked', scope: 'LOCAL', type: 'int64', depth: 2,
     locations: [{expression: '9170'}], frame_base: [{expression: 'ed00019f'}]},
    {name: 'single', scope: 'LOCAL', type: 'float32', depth: 2, locations: [{expression: 'ed00029f'}]},
    {name: 'double', scope: 'LOCAL', type: 'float64', depth: 2, locations: [{expression: 'ed00039f'}]},
    {name: 'negative', scope: 'LOCAL', type: 'int32', depth: 2, locations: [{expression: 'ed00049f'}]},
    {name: 'unsigned', scope: 'LOCAL', type: 'uint32', depth: 2, locations: [{expression: 'ed00059f'}]},
    {name: 'noFrameBase', scope: 'LOCAL', type: 'int64', depth: 2, locations: [{expression: '9170'}]},
  ];
  const frameBase = 0x100000050n;
  const memory = new ArrayBuffer(8);
  new DataView(memory).setBigInt64(0, -7n, true);
  const reads = [];
  const services = {
    getWasmLocal: async (id, stopId) => {
      assert.equal(stopId, 'j64-stop');
      return {
        1: {type: 'i64', value: frameBase},
        2: {type: 'f32', value: -1.25},
        3: {type: 'f64', value: 1.5e125},
        4: {type: 'i32', value: -7},
        5: {type: 'i32', value: -1},
      }[id];
    },
    getWasmLinearMemory: async (offset, length, stopId) => {
      reads.push([offset, length, stopId]);
      assert.equal(offset, Number(frameBase - 16n));
      assert.equal(length, 8);
      return memory;
    },
  };
  const fetcher = async url => {
    if (String(url).endsWith('/__llgo/debug-index.json')) return response(index);
    if (String(url).endsWith('/__llgo/debug-schema.json')) return response(debuggerSchema);
    if (String(url).endsWith('/__llgo/plugin-ready')) return new Response(null, {status: 204});
    throw new Error(`unexpected URL ${url}`);
  };
  const plugin = new LLGoLanguageExtensionPlugin(services, fetcher);
  await plugin.addRawModule('j64', undefined, {
    url: 'http://127.0.0.1:1234/program.wasm', code: moduleBytes({pointerSize: 8}).buffer,
  });
  const context = {rawModuleId: 'j64', codeOffset: 12};
  for (const [name, expected] of [['stacked', -7], ['single', -1.25], ['double', 1.5e125],
                                  ['negative', -7], ['unsigned', 4294967295]]) {
    const value = await plugin.evaluate(name, context, 'j64-stop');
    assert.equal(value.value, expected, name);
  }
  assert.equal(await plugin.evaluate('noFrameBase', context, 'j64-stop'), null);
  assert.deepEqual(reads, [[Number(frameBase - 16n), 8, 'j64-stop']]);
});

test('direct Wasm pointers use unsigned target width without changing signed integers', async () => {
  for (const pointerSize of [4, 8]) {
    const index = fixtureIndex(pointerSize);
    index.types.push({id: 'pointer', name: '*int32', kind: 'pointer', size: pointerSize,
                      elem: 'int32', complete: true});
    index.variables = [
      {name: 'pointer', scope: 'LOCAL', type: 'pointer', depth: 2, locations: [{expression: 'ed00009f'}]},
      {name: 'integer', scope: 'LOCAL', type: 'int32', depth: 2, locations: [{expression: 'ed00019f'}]},
    ];
    const reads = [];
    const services = {
      getWasmLocal: async id => id === 0 && pointerSize === 8 ? {type: 'i64', value: 0x100000050n} :
                                                                {type: 'i32', value: -2147483648},
      getWasmLinearMemory: async (offset, length) => {
        reads.push([offset, length]);
        const memory = new ArrayBuffer(length);
        new DataView(memory).setInt32(0, 42, true);
        return memory;
      },
    };
    const fetcher = async url => {
      if (String(url).endsWith('/__llgo/debug-index.json')) return response(index);
      if (String(url).endsWith('/__llgo/debug-schema.json')) return response(debuggerSchema);
      if (String(url).endsWith('/__llgo/plugin-ready')) return new Response(null, {status: 204});
      throw new Error(`unexpected URL ${url}`);
    };
    const plugin = new LLGoLanguageExtensionPlugin(services, fetcher);
    await plugin.addRawModule('pointers', undefined, {
      url: 'http://127.0.0.1:1234/program.wasm', code: moduleBytes({pointerSize}).buffer,
    });
    const context = {rawModuleId: 'pointers', codeOffset: 12};
    const pointer = await plugin.evaluate('pointer', context, 'stop');
    const expectedAddress = pointerSize === 4 ? 0x80000000 : 0x100000050;
    assert.equal(pointer.description, `0x${expectedAddress.toString(16)}`);
    assert.equal(pointer.linearMemoryAddress, expectedAddress);
    assert.equal((await plugin.getProperties(pointer.objectId))[0].value.value, 42);
    assert.deepEqual(reads, [[expectedAddress, 4]]);
    assert.equal((await plugin.evaluate('integer', context, 'stop')).value, -2147483648);
  }
});

test('unsupported DWARF constant encodings remain unavailable instead of becoming zero', async () => {
  const index = fixtureIndex();
  index.variables = [
    {name: 'zero', scope: 'LOCAL', type: 'int32', depth: 2, constant: {kind: 'signed', value: '0'}},
    {name: 'raw', scope: 'LOCAL', type: 'int32', depth: 2, constant: {kind: 'bytes', value: '01000000'}},
    {name: 'text', scope: 'LOCAL', type: 'int32', depth: 2, constant: {kind: 'string', value: 'hello'}},
  ];
  const fetcher = async url => {
    if (String(url).endsWith('/__llgo/debug-index.json')) return response(index);
    if (String(url).endsWith('/__llgo/debug-schema.json')) return response(debuggerSchema);
    if (String(url).endsWith('/__llgo/plugin-ready')) return new Response(null, {status: 204});
    throw new Error(`unexpected URL ${url}`);
  };
  const plugin = new LLGoLanguageExtensionPlugin({}, fetcher);
  await plugin.addRawModule('constants', undefined, {
    url: 'http://127.0.0.1:1234/program.wasm', code: moduleBytes().buffer,
  });
  const context = {rawModuleId: 'constants', codeOffset: 12};
  assert.equal((await plugin.evaluate('zero', context, 'stop')).value, 0);
  assert.equal(await plugin.evaluate('raw', context, 'stop'), null);
  assert.equal(await plugin.evaluate('text', context, 'stop'), null);
});

test('code section instruction bytes survive asynchronous transfer of the raw-module buffer', async () => {
  const bytes = new Uint8Array([...moduleBytes(),
    1, 4, 1, 0x60, 0, 0, // () -> ()
    3, 2, 1, 0,          // one function
    10, 6, 1, 4, 0, 0x10, 0, 0x0b]); // call 0
  new WebAssembly.Module(bytes);
  const original = bytes.buffer;
  const plugin = new LLGoLanguageExtensionPlugin({}, async url => {
    if (url.endsWith('/debug-index.json')) {
      structuredClone(original, {transfer: [original]});
      return response(fixtureIndex());
    }
    if (url.endsWith('/debug-schema.json')) return response(debuggerSchema);
    if (url.endsWith('/plugin-ready')) return new Response(null, {status: 204});
    throw new Error(`unexpected URL ${url}`);
  });
  await plugin.addRawModule('module', undefined, {url: 'https://host/app.wasm', code: original});
  assert.equal(original.byteLength, 0);
  const code = plugin.module('module').code;
  assert.equal(code.bytes[code.start + 3], 0x10);
  assert.ok(code.end <= code.bytes.length);
});

test('transport runtime decoder loads modules and resolves types without exposing plugin state', async () => {
  const reads = [];
  const decoder = globalThis.LLGoLanguageExtension.createRuntimeDecoder({
    getWasmLinearMemory: async (address, length, stopId) => {
      reads.push({address, length, stopId});
      return new Uint8Array([99, 0, 0, 0]).buffer;
    },
  }, async url => response(url.endsWith('/debug-index.json') ? fixtureIndex() : debuggerSchema));
  await decoder.loadModule('guest', 'http://host/program.wasm', moduleBytes());
  assert.equal((await decoder.evaluate('guest', 'constant', 'stop', 12)).value, 41);
  assert.equal((await decoder.decodeValue('guest', 'int32', {kind: 'value', value: 42n}, 'stop')).value, 42);
  assert.equal((await decoder.decodeValue('guest', 'int32', {kind: 'address', value: 16n}, 'stop')).value, 99);
  assert.deepEqual(reads, [{address: 16, length: 4, stopId: 'stop'}]);
  await assert.rejects(decoder.decodeValue('guest', 'missing', {kind: 'value', value: 0n}, 'stop'), /unknown LLGo type/);
  await assert.rejects(decoder.decodeValue('absent', 'int32', {kind: 'value', value: 0n}, 'stop'), /unknown LLGo raw module/);
  assert.equal(decoder.modules, undefined);
  await assert.rejects(decoder.loadModule('guest', 'http://host/program.wasm', moduleBytes({marker: false})), /missing LLGo debugger record/);
  await assert.rejects(decoder.decodeValue('guest', 'int32', {kind: 'value', value: 0n}, 'stop'), /unknown LLGo raw module/);
});
