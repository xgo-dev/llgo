// Copyright (c) 2026 The XGo Authors (xgo.dev). All rights reserved.
// Licensed under the Apache License, Version 2.0.

(() => {
  'use strict';

  const MAX_GOROUTINES = 4096;
  const MAX_STACK_FRAMES = 256;

  function readUint(bytes, offset, size) {
    if (!Number.isInteger(size) || size < 1 || size > 8 ||
        !Number.isInteger(offset) || offset < 0 || offset + size > bytes.length) {
      throw new Error(`unreadable goroutine field at offset ${offset} size ${size}`);
    }
    let value = 0n;
    for (let index = 0; index < size; ++index) {
      value |= BigInt(bytes[offset + index]) << BigInt(index * 8);
    }
    return value;
  }

  function readInt(bytes, offset, size) {
    return BigInt.asIntN(size * 8, readUint(bytes, offset, size));
  }

  function cleanSymbolName(name) {
    if (!name) return '';
    return name.startsWith('__llgo_stub.') ? name.slice('__llgo_stub.'.length) : name;
  }

  function resolveSymbol(module, pc) {
    if (pc === 0n) return '';
    const info = module.functionValues?.get(String(pc));
    if (info?.name) return cleanSymbolName(info.name);
    return `0x${pc.toString(16)}`;
  }

  async function globalAddress(plugin, module, name, context, stopId) {
    if (!name) return null;
    const variable = module.index.variables?.find(v => v.scope === 'GLOBAL' && v.name === name);
    if (!variable) return null;
    const located = await plugin.variableLocation(variable, context.codeOffset, module, stopId);
    if (located?.kind !== 'address') {
      throw new Error(`goroutine symbol ${name} has no linear-memory address`);
    }
    return located.value;
  }

  async function walkCoroFrames(module, memory, rootFrame, pointerSize, offs) {
    const frames = [];
    const visited = new Set();
    let cur = rootFrame;
    while (cur !== 0n) {
      if (visited.has(String(cur)) || frames.length >= MAX_STACK_FRAMES) {
        throw new Error('invalid or cyclic coroutine frame chain');
      }
      visited.add(String(cur));
      const hdr = await memory(cur, offs.coro_hdr_size);
      const child = readUint(hdr, offs.coro_child, pointerSize);
      const resume = readUint(hdr, offs.coro_resume, pointerSize);
      const state = readInt(hdr, offs.coro_state, 4);
      const flags = readUint(hdr, offs.coro_flags, 4);
      const fnName = resolveSymbol(module, resume) || '<nil>';
      frames.push({
        address: String(cur),
        resume: String(resume),
        state: String(state),
        flags: String(flags),
        function: fnName,
      });
      cur = child;
    }
    frames.reverse();
    return frames;
  }

  async function read(plugin, module, context, stopId, options = {}) {
    const spec = module.layout?.goroutine;
    if (!spec || spec.scheduler !== 'stackless') return null;

    const pointerSize = module.record.pointer_size;
    if (pointerSize !== 4 && pointerSize !== 8) {
      throw new Error(`unsupported goroutine pointer size ${pointerSize}`);
    }
    const offs = pointerSize === 8 ? spec.offsets_64 : spec.offsets_32;
    if (!offs) throw new Error(`missing goroutine offsets for pointer size ${pointerSize}`);

    const schedAddr = await globalAddress(plugin, module, spec.sched_symbol, context, stopId);
    const allgPtrAddr = await globalAddress(plugin, module, spec.allg_ptr_symbol, context, stopId);
    const allgLenAddr = await globalAddress(plugin, module, spec.allg_len_symbol, context, stopId);
    const allgBootAddr = await globalAddress(plugin, module, spec.allg_boot_symbol, context, stopId);
    if (schedAddr === null && allgPtrAddr === null && allgBootAddr === null) {
      return null;
    }

    const addrLimit = 1n << BigInt(pointerSize * 8);
    const memory = async (address, size) => {
      if (address < 0n || address >= addrLimit ||
          address > BigInt(Number.MAX_SAFE_INTEGER) ||
          !Number.isInteger(size) || size < 0 || size > MAX_GOROUTINES * 256) {
        throw new Error('invalid debugger memory range');
      }
      const bytes = new Uint8Array(await plugin.languageServices.getWasmLinearMemory(Number(address), size, stopId));
      if (bytes.length !== size) throw new Error('incomplete debugger memory read');
      return bytes;
    };

    const gAddrs = [];
    const seen = new Set();
    const addG = addr => {
      if (addr !== 0n && !seen.has(String(addr))) {
        seen.add(String(addr));
        gAddrs.push(addr);
      }
    };

    if (schedAddr !== null) {
      const initedBytes = await memory(schedAddr + BigInt(offs.sched_main_inited), 1);
      if (initedBytes[0] !== 0) {
        addG(schedAddr + BigInt(offs.sched_main_g));
      }
    }

    if (allgLenAddr !== null) {
      const lenBytes = await memory(allgLenAddr, 4);
      const allgLen = Number(readUint(lenBytes, 0, 4));
      if (allgLen > MAX_GOROUTINES) {
        throw new Error('oversized LLGo goroutine table');
      }
      let tableBase = 0n;
      if (allgPtrAddr !== null) {
        tableBase = readUint(await memory(allgPtrAddr, pointerSize), 0, pointerSize);
      }
      if (tableBase === 0n && allgBootAddr !== null) {
        tableBase = allgBootAddr;
      }
      if (allgLen > 0) {
        if (tableBase === 0n) {
          throw new Error('nil LLGo goroutine table');
        }
        const ptrTable = await memory(tableBase, allgLen * pointerSize);
        for (let idx = 0; idx < allgLen; ++idx) {
          addG(readUint(ptrTable, idx * pointerSize, pointerSize));
        }
      }
    }

    const includeDead = Boolean(options.includeDead);
    const statusNames = spec.status_names || {};
    const waitReasonNames = spec.wait_reason_names || {};
    const results = [];

    for (const gAddr of gAddrs) {
      const gBytes = await memory(gAddr, offs.g_size);
      const goid = readUint(gBytes, offs.goid, 8);
      const status = Number(readUint(gBytes, offs.status, 1));
      if (!includeDead && (status === 0 || status === 4)) {
        continue;
      }
      const waitReason = Number(readUint(gBytes, offs.wait_reason, 1));
      if (offs.role === undefined || offs.exec_kind === undefined) {
        throw new Error('unsupported goroutine layout: missing v4 role/exec_kind offsets');
      }
      const role = gBytes[offs.role];
      const isMain = role === 1;
      const execKind = Number(readUint(gBytes, offs.exec_kind, 4));
      const isFuncVal = gBytes[offs.is_func_val] !== 0;
      const isCoro = gBytes[offs.is_coro] !== 0;
      const fnPtr = readUint(gBytes, offs.fn, pointerSize);
      const rootFrame = readUint(gBytes, offs.root_frame, pointerSize);
      const activeFrame = readUint(gBytes, offs.active_frame, pointerSize);
      const mPtr = readUint(gBytes, offs.m, pointerSize);

      let fnPC = fnPtr;
      if (isFuncVal && fnPC !== 0n) {
        fnPC = readUint(await memory(fnPC, pointerSize), 0, pointerSize);
      }
      let mId = null;
      if (mPtr !== 0n) {
        const mBytes = await memory(mPtr + BigInt(offs.m_id), 4);
        mId = String(readInt(mBytes, 0, 4));
      }
      const frames = await walkCoroFrames(module, memory, rootFrame, pointerSize, offs);
      results.push({
        id: String(goid),
        address: `0x${gAddr.toString(16)}`,
        state: statusNames[String(status)] || `unknown(${status})`,
        waitReason: waitReasonNames[String(waitReason)] || '',
        main: isMain,
        role,
        execKind,
        coro: isCoro,
        m: mId,
        fn: resolveSymbol(module, fnPC) || (isMain ? 'main' : ''),
        rootFrame: rootFrame !== 0n ? `0x${rootFrame.toString(16)}` : null,
        activeFrame: activeFrame !== 0n ? `0x${activeFrame.toString(16)}` : null,
        frames,
      });
    }

    results.sort((left, right) => {
      const a = BigInt(left.id);
      const b = BigInt(right.id);
      return a < b ? -1 : a > b ? 1 : 0;
    });
    return results;
  }

  function decodeFrameRelativeOffset(hex) {
    if (typeof hex !== 'string' || hex.length < 4 || hex.length % 2 !== 0 || !/^[0-9a-f]+$/i.test(hex)) {
      return null;
    }
    const op = Number.parseInt(hex.slice(0, 2), 16);
    const bytes = Uint8Array.from(hex.slice(2).match(/../g), b => Number.parseInt(b, 16));
    if (op === 0x91) { // DW_OP_fbreg (SLEB128)
      let offset = 0n;
      let shift = 0n;
      for (let index = 0; index < bytes.length && index < 10; ++index) {
        const byte = bytes[index];
        offset |= BigInt(byte & 0x7f) << shift;
        shift += 7n;
        if (!(byte & 0x80)) {
          if (index !== bytes.length - 1) return null;
          if (byte & 0x40) offset -= 1n << shift;
          if (offset < -(1n << 63n) || offset >= (1n << 63n)) return null;
          return offset;
        }
      }
      return null;
    }
    if (op === 0x23) { // DW_OP_plus_uconst (ULEB128)
      let offset = 0n;
      let shift = 0n;
      for (let index = 0; index < bytes.length && index < 10; ++index) {
        const byte = bytes[index];
        offset |= BigInt(byte & 0x7f) << shift;
        shift += 7n;
        if (!(byte & 0x80)) {
          if (index !== bytes.length - 1) return null;
          if (offset < 0n || offset >= (1n << 64n)) return null;
          return offset;
        }
      }
      return null;
    }
    return null;
  }

  // Inspect locals saved in a suspended stackless coroutine frame. Never borrow
  // the paused worker's live Wasm locals/operand stack for a parked goroutine.
  async function locals(plugin, module, frame, stopId) {
    const unavailable = message => ({type: 'string', value: `<unavailable: ${message}>`, hasChildren: false});
    const baseStr = frame?.address ?? frame?.base;
    if (!baseStr) {
      return [{name: 'status', value: unavailable('no saved coroutine frame address')}];
    }
    const functions = module.index.functions?.filter(fn => fn.name === frame.function) || [];
    if (functions.length !== 1 || !functions[0].ranges?.length) {
      return [{name: 'status', value: unavailable('no unambiguous coroutine frame')}];
    }
    const ranges = functions[0].ranges;
    const covers = (regions, range) => {
      let start = range.start;
      for (const region of [...(regions || [])].sort((a, b) => a.start - b.start)) {
        if (region.start > start) break;
        if (region.end > start) start = region.end;
        if (start >= range.end) return true;
      }
      return false;
    };
    const variables = (module.index.variables || []).filter(variable => variable.scope !== 'GLOBAL' &&
      (variable.function === frame.function ||
       variable.ranges?.some(v => ranges.some(r => v.start < r.end && r.start < v.end))));
    const names = new Map();
    for (const variable of variables) {
      names.set(variable.name, (names.get(variable.name) || 0) + 1);
    }
    const addrLimit = 1n << BigInt(module.record.pointer_size * 8);
    const frameBase = BigInt(baseStr);
    const properties = [];
    const seen = new Set();
    try {
      for (const variable of variables) {
        if (seen.has(variable.name)) continue;
        seen.add(variable.name);
        let value = unavailable('register location or changing scope');
        if (names.get(variable.name) === 1 &&
            (!variable.ranges?.length || ranges.every(range => covers(variable.ranges, range)))) {
          if (variable.constant) {
            const located = await plugin.variableLocation(variable, ranges[0].start, module, stopId, frameBase);
            if (located) {
              value = await plugin.remoteObject(module, module.types.get(variable.type), located, stopId) ||
                unavailable('unsupported type');
            }
          } else if (variable.locations?.length === 1) {
            const loc = variable.locations[0];
            if ((!loc.start && !loc.end) || ranges.every(range => covers([loc], range))) {
              const offset = decodeFrameRelativeOffset(loc.expression);
              if (offset !== null) {
                const address = frameBase + offset;
                if (address >= 0n && address < addrLimit) {
                  value = await plugin.remoteObject(module, module.types.get(variable.type),
                    {kind: 'address', value: address}, stopId) || unavailable('unsupported type');
                }
              }
            }
          }
        }
        properties.push({name: variable.name, value});
      }
    } catch (error) {
      for (const property of properties) {
        if (property.value.objectId) await plugin.releaseObject(property.value.objectId);
      }
      throw error;
    }
    return properties;
  }

  globalThis.LLGoWasmGoroutines = {read, locals, walkCoroFrames};
})();
