// Copyright (c) 2026 The XGo Authors (xgo.dev). All rights reserved.
// Licensed under the Apache License, Version 2.0.

const assert = require('node:assert/strict');
const test = require('node:test');
const schema = require('../debugabi/schema_v1.json');
require('./goroutines.js');
require('./plugin.js');

const layoutV4 = schema.runtime_layouts['4'];

function addrExpr(addr, pointerSize) {
  const buf = new Uint8Array(1 + pointerSize);
  buf[0] = 0x03; // DW_OP_addr
  const view = new DataView(buf.buffer);
  if (pointerSize === 8) view.setBigUint64(1, BigInt(addr), true);
  else view.setUint32(1, Number(addr), true);
  return [...buf].map(b => b.toString(16).padStart(2, '0')).join('');
}

function stacklessFixture(pointerSize) {
  const offs = pointerSize === 8 ? layoutV4.goroutine.offsets_64 : layoutV4.goroutine.offsets_32;
  const memory = new Uint8Array(32768);
  const view = new DataView(memory.buffer);
  const u8 = (at, v) => { memory[at] = v & 0xff; };
  const u32 = (at, v) => view.setUint32(at, v, true);
  const i32 = (at, v) => view.setInt32(at, v, true);
  const u64 = (at, v) => view.setBigUint64(at, BigInt(v), true);
  const ptr = (at, v) => pointerSize === 8 ? u64(at, v) : u32(at, v);

  // Memory map:
  //   0x100: runtime.rtSched (mainG at +0, mainInited at +g_size)
  //   0x300: runtime.rtAllGPtr (pointer to allG table at 0x400)
  //   0x310: runtime.rtAllGLen (uint32 = 2)
  //   0x320: runtime.rtAllGBoot (inline bootstrap table)
  //   0x400: allG pointer table -> [0x500 (goid 2), 0x700 (goid 3 dead)]
  //   0x500: worker goroutine (goid=2, waiting, waitReason=chan receive, coro chain 0x1000 -> 0x1100)
  //   0x700: dead goroutine (goid=3, status=dead)
  //   0x900: runtime.mState (cState=0, id=7)
  //   0x920: runtime.rtFuncVal for goid=2 entry fn (code index 11)
  //   0x1000: root coroFrameHeader (child=0x1100, resume=12, state=1, flags=0)
  //   0x1100: active coroFrameHeader (child=0, resume=13, state=3, flags=2)
  const schedAddr = 0x100;
  const allgPtrAddr = 0x300;
  const allgLenAddr = 0x310;
  const allgBootAddr = 0x320;
  const tableAddr = 0x400;
  const g2Addr = 0x500;
  const g3Addr = 0x700;
  const mAddr = 0x900;
  const funcValAddr = 0x920;
  const frameOuter = 0x1000;
  const frameInner = 0x1100;

  // Populate mainG inside rtSched.
  u8(schedAddr + offs.sched_main_inited, 1);
  const mainG = schedAddr + offs.sched_main_g;
  u64(mainG + offs.goid, 1);
  u8(mainG + offs.status, 2); // running
  u8(mainG + offs.wait_reason, 0);
  u8(mainG + offs.role, 1);
  u32(mainG + offs.exec_kind, 1);
  ptr(mainG + offs.m, mAddr);
  i32(mAddr + offs.m_id, 0);

  // Populate rtAllGPtr / rtAllGLen -> [g2Addr, g3Addr].
  ptr(allgPtrAddr, tableAddr);
  u32(allgLenAddr, 2);
  ptr(tableAddr, g2Addr);
  ptr(tableAddr + pointerSize, g3Addr);

  // Populate g2 (waiting coroutine goroutine).
  u64(g2Addr + offs.goid, 2);
  u8(g2Addr + offs.status, 3); // waiting
  u8(g2Addr + offs.wait_reason, 2); // chan receive
  u8(g2Addr + offs.role, 0);
  u32(g2Addr + offs.exec_kind, 1);
  u8(g2Addr + offs.is_func_val, 1);
  u8(g2Addr + offs.is_coro, 1);
  ptr(g2Addr + offs.fn, funcValAddr);
  ptr(funcValAddr, 11);
  ptr(g2Addr + offs.root_frame, frameOuter);
  ptr(g2Addr + offs.active_frame, frameInner);

  // Populate g3 (dead goroutine, filtered by default).
  u64(g3Addr + offs.goid, 3);
  u8(g3Addr + offs.status, 4); // dead

  // Populate stackless coroutine frames: frameOuter -> frameInner.
  ptr(frameOuter + offs.coro_child, frameInner);
  ptr(frameOuter + offs.coro_resume, 12);
  i32(frameOuter + offs.coro_state, 1);
  u32(frameOuter + offs.coro_flags, 0);

  ptr(frameInner + offs.coro_child, 0);
  ptr(frameInner + offs.coro_resume, 13);
  i32(frameInner + offs.coro_state, 3);
  u32(frameInner + offs.coro_flags, 2);

  // Saved coroutine locals in frameInner at offset +32 (0x1120).
  const types = new Map([
    ['i32', {id: 'i32', name: 'int32', kind: 'integer', size: 4, signed: true, complete: true}],
    ['u64', {id: 'u64', name: 'uint64', kind: 'integer', size: 8, signed: false, complete: true}],
    ['arr4', {id: 'arr4', name: '[4]int32', kind: 'array', elem: 'i32', count: 4, size: 16, complete: true}],
  ]);
  for (let i = 0; i < 4; ++i) i32(frameInner + 32 + i * 4, 40 + i);
  i32(frameInner + 48, -9);

  const module = {
    rawModuleId: 'module',
    record: {pointer_size: pointerSize},
    types,
    typesByName: new Map([...types.values()].map(t => [t.name, t])),
    layout: layoutV4,
    functionValues: new Map([
      ['11', {index: 11, name: '__llgo_stub.main.worker$1'}],
      ['12', {index: 12, name: 'main.outer$coro'}],
      ['13', {index: 13, name: 'main.inner$coro'}],
    ]),
    index: {
      functions: [{name: 'main.inner$coro', ranges: [{start: 100, end: 200}]}],
      variables: [
        {name: 'runtime.rtSched', scope: 'GLOBAL', locations: [{expression: addrExpr(schedAddr, pointerSize)}]},
        {name: 'runtime.rtAllGPtr', scope: 'GLOBAL', locations: [{expression: addrExpr(allgPtrAddr, pointerSize)}]},
        {name: 'runtime.rtAllGLen', scope: 'GLOBAL', locations: [{expression: addrExpr(allgLenAddr, pointerSize)}]},
        {name: 'runtime.rtAllGBoot', scope: 'GLOBAL', locations: [{expression: addrExpr(allgBootAddr, pointerSize)}]},
        // Coroutine frame local via DW_OP_plus_uconst +32 (0x23 0x20)
        {name: 'items', function: 'main.inner$coro', scope: 'LOCAL', type: 'arr4',
          ranges: [{start: 100, end: 200}], locations: [{expression: '2320'}]},
        // Coroutine frame local via DW_OP_fbreg +48 (0x91 0x30)
        {name: 'delta', function: 'main.inner$coro', scope: 'LOCAL', type: 'i32',
          ranges: [{start: 100, end: 200}], locations: [{expression: '9130'}]},
      ],
    },
  };

  const reads = [];
  const services = {
    getWasmLinearMemory: async (at, size) => {
      reads.push({at, size});
      assert.ok(at >= 0 && at + size <= memory.length, `out-of-bounds read ${at}+${size}`);
      return memory.slice(at, at + size).buffer;
    },
  };
  const plugin = new globalThis.LLGoLanguageExtension.LLGoLanguageExtensionPlugin(services);
  plugin.modules.set('module', module);
  return {
    plugin, module, memory, offs, u8, u32, i32, u64, ptr, reads,
    addrs: {schedAddr, allgPtrAddr, allgLenAddr, allgBootAddr, tableAddr, g2Addr, g3Addr, mAddr, frameOuter, frameInner},
    context: {rawModuleId: 'module', codeOffset: 0},
  };
}

for (const width of [4, 8]) {
  test(`Memory${width * 8} stackless goroutine enumeration, coro frames, and lazy DevTools snapshot`, async () => {
    const {plugin, module, context} = stacklessFixture(width);
    const records = await globalThis.LLGoWasmGoroutines.read(plugin, module, context, 'stop');
    assert.equal(records.length, 2);
    assert.equal(records[0].id, '1');
    assert.equal(records[0].state, 'running');
    assert.equal(records[0].main, true);
    assert.equal(records[0].m, '0');
    assert.equal(records[0].fn, 'main');
    assert.deepEqual(records[0].frames, []);

    assert.equal(records[1].id, '2');
    assert.equal(records[1].state, 'waiting');
    assert.equal(records[1].waitReason, 'chan receive');
    assert.equal(records[1].main, false);
    assert.equal(records[1].coro, true);
    assert.equal(records[1].m, null);
    assert.equal(records[1].fn, 'main.worker$1');
    assert.deepEqual(records[1].frames.map(f => [f.function, f.state]), [
      ['main.inner$coro', '3'],
      ['main.outer$coro', '1'],
    ]);

    const withDead = await globalThis.LLGoWasmGoroutines.read(plugin, module, context, 'stop', {includeDead: true});
    assert.deepEqual(withDead.map(r => [r.id, r.state]), [['1', 'running'], ['2', 'waiting'], ['3', 'dead']]);

    // Verify $goroutines evaluation, lazy child creation, coroutine locals, and release.
    const root = await plugin.evaluate('$goroutines', context, 'stop');
    assert.equal(root.description, '2 Go goroutines');
    assert.equal(plugin.objects.size, 1, 'children are allocated only when expanded');
    const goroutines = await plugin.getProperties(root.objectId);
    assert.match(goroutines[0].value.description, /goroutine 1 \[running\] \[main\] m=0/);
    assert.match(goroutines[1].value.description, /goroutine 2 \[waiting, chan receive\] m=none/);

    const g2Props = await plugin.getProperties(goroutines[1].value.objectId);
    const framesObj = g2Props.find(p => p.name === 'frames').value;
    const frames = await plugin.getProperties(framesObj.objectId);
    assert.equal(frames[0].value.description, 'main.inner$coro (state=3)');
    assert.equal(frames[1].value.description, 'main.outer$coro (state=1)');

    const innerLocals = await plugin.getProperties(frames[0].value.objectId);
    const byName = Object.fromEntries(innerLocals.map(p => [p.name, p.value]));
    assert.equal(byName.delta.value, -9);
    const arrValues = (await plugin.getProperties(byName.items.objectId)).map(p => p.value.value);
    assert.deepEqual(arrValues, [40, 41, 42, 43]);

    const beforeReexpand = plugin.objects.size;
    await plugin.getProperties(root.objectId);
    assert.equal(plugin.objects.size, beforeReexpand, 're-expansion reuses handles');
    await plugin.releaseObject(root.objectId);
    assert.equal(plugin.objects.size, 0, 'releasing snapshot releases all nested handles');
  });

  test(`Memory${width * 8} rtAllGBoot fallback when rtAllGPtr is nil`, async () => {
    const f = stacklessFixture(width);
    f.ptr(f.addrs.allgPtrAddr, 0);
    f.u32(f.addrs.allgLenAddr, 1);
    f.ptr(f.addrs.allgBootAddr, f.addrs.g2Addr);
    f.u8(f.addrs.schedAddr + f.offs.sched_main_inited, 0);
    const records = await globalThis.LLGoWasmGoroutines.read(f.plugin, f.module, f.context, 'stop');
    assert.deepEqual(records.map(r => r.id), ['2']);
  });

  test(`Memory${width * 8} respects updated g_size and sched_main_inited (${width === 8 ? 232 : 164}B)`, async () => {
    const f = stacklessFixture(width);
    const shiftedSize = width === 8 ? 232 : 164;
    const key = width === 8 ? 'offsets_64' : 'offsets_32';
    f.module.layout = {
      ...f.module.layout,
      goroutine: {
        ...f.module.layout.goroutine,
        [key]: {
          ...f.module.layout.goroutine[key],
          g_size: shiftedSize,
          sched_main_inited: shiftedSize,
        },
      },
    };
    // Clear old mainInited slot and set only the shifted +232/+164 slot.
    f.u8(f.addrs.schedAddr + f.offs.sched_main_inited, 0);
    f.u8(f.addrs.schedAddr + shiftedSize, 1);
    f.reads.length = 0;
    const records = await globalThis.LLGoWasmGoroutines.read(f.plugin, f.module, f.context, 'stop');
    assert.deepEqual(records.map(r => r.id), ['1', '2']);
    assert.ok(f.reads.some(r => r.at === f.addrs.schedAddr + shiftedSize && r.size === 1));
    assert.ok(f.reads.some(r => r.at === f.addrs.g2Addr && r.size === shiftedSize));
  });
}

test('stackless goroutine decoder rejects corrupt, cyclic, oversized, and incomplete memory', async t => {
  const cases = [
    ['oversized allg_len', f => f.u32(f.addrs.allgLenAddr, 4097), /oversized LLGo goroutine table/],
    ['nil allg table with nonzero len', f => {
      f.ptr(f.addrs.allgPtrAddr, 0);
      f.module.index.variables = f.module.index.variables.filter(v => v.name !== 'runtime.rtAllGBoot');
    }, /nil LLGo goroutine table/],
    ['cyclic coroutine frames', f => f.ptr(f.addrs.frameInner + f.offs.coro_child, f.addrs.frameOuter), /cyclic coroutine frame/],
    ['incomplete read', f => {
      const read = f.plugin.languageServices.getWasmLinearMemory;
      f.plugin.languageServices.getWasmLinearMemory = async (at, size) => (await read(at, size)).slice(0, size - 1);
    }, /incomplete debugger memory read/],
    ['legacy v3 offsets without v4 role/exec_kind', f => {
      const v3Offs = {...f.module.layout.goroutine.offsets_32};
      delete v3Offs.role;
      delete v3Offs.exec_kind;
      v3Offs.is_main = 64;
      v3Offs.is_main_coro = 36;
      f.module.layout = {
        ...f.module.layout,
        goroutine: {...f.module.layout.goroutine, offsets_32: v3Offs},
      };
    }, /missing v4 role\/exec_kind offsets/],
  ];
  for (const [name, mutate, pattern] of cases) {
    await t.test(name, async () => {
      const f = stacklessFixture(4);
      mutate(f);
      await assert.rejects(f.plugin.evaluate('$goroutines', f.context, 'stop'), pattern);
      assert.equal(f.plugin.objects.size, 0);
    });
  }
});

test('missing runtime goroutine globals returns explicit unavailable status', async () => {
  const f = stacklessFixture(4);
  f.module.index.variables = [];
  const res = await f.plugin.evaluate('$goroutines', f.context, 'stop');
  assert.match(res.value, /goroutine inspection unavailable/);
  assert.equal(res.hasChildren, false);
});

test('suspended coroutine locals reject Wasm register locations, stale stops, and malformed ops', async t => {
  for (const [name, expr] of [
    ['Wasm local register', 'ed00019f'],
    ['truncated fbreg', '9180'],
    ['extra trailing op', '91209f'],
    ['truncated plus_uconst', '2380'],
    ['unsupported op', '0310000000'],
  ]) {
    await t.test(name, async () => {
      const f = stacklessFixture(4);
      for (const fnName of ['getWasmLocal', 'getWasmOp', 'getWasmGlobal']) {
        f.plugin.languageServices[fnName] = async () => assert.fail('must not inspect current Wasm registers');
      }
      const deltaVar = f.module.index.variables.find(v => v.name === 'delta');
      deltaVar.locations = [{expression: expr}];
      const locals = await globalThis.LLGoWasmGoroutines.locals(
          f.plugin, f.module, {function: 'main.inner$coro', address: String(f.addrs.frameInner)}, 'stop');
      const delta = locals.find(p => p.name === 'delta');
      assert.match(delta.value.value, /unavailable/);
    });
  }

  // Worker stop invalidation rejects expanding parked coroutine frames after resume.
  const f = stacklessFixture(4);
  let stopId = 7;
  f.module.index.worker_control = true;
  f.module.rawModule = {url: 'http://127.0.0.1/module.wasm'};
  f.plugin.fetcher = async () => ({ok: true, json: async () => ({enabled: true, ready: true, paused: true, stopId})});
  const root = await f.plugin.evaluate('$goroutines', f.context, 'stop');
  const goroutines = await f.plugin.getProperties(root.objectId);
  const g2Props = await f.plugin.getProperties(goroutines[1].value.objectId);
  const frames = await f.plugin.getProperties(g2Props.find(p => p.name === 'frames').value.objectId);
  stopId++;
  await assert.rejects(f.plugin.getProperties(frames[0].value.objectId), /workers resumed or changed/);
  await f.plugin.releaseObject(root.objectId);
  assert.equal(f.plugin.objects.size, 0);
});
