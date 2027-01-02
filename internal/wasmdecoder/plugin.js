// Copyright (c) 2026 The XGo Authors (xgo.dev). All rights reserved.
// Licensed under the Apache License, Version 2.0.

(() => {
  'use strict';

  const INDEX_CONTRACT = 'llgo.browser.debug';
  const INDEX_VERSION = 1;
  const RECORD_MAGIC = [0x4c, 0x4c, 0x47, 0x4f, 0x44, 0x42, 0x47, 0x00];
  const RECORD_SIZE = 16;
  const MAX_CHILDREN = 100;
  const MAX_CONTAINER_SCAN_GROUPS = 4096;
  const MAX_TYPE_NAME_BYTES = 4096;

  function readULEB(bytes, cursor) {
    let value = 0n;
    let shift = 0n;
    for (let count = 0; count < 10; ++count) {
      if (cursor.offset >= bytes.length) throw new Error('truncated varuint');
      const current = bytes[cursor.offset++];
      value |= BigInt(current & 0x7f) << shift;
      if ((current & 0x80) === 0) return value;
      shift += 7n;
    }
    throw new Error('invalid varuint');
  }

  function readSLEB(bytes, cursor) {
    let value = 0n;
    let shift = 0n;
    let current = 0;
    for (let count = 0; count < 10; ++count) {
      if (cursor.offset >= bytes.length) throw new Error('truncated varint');
      current = bytes[cursor.offset++];
      value |= BigInt(current & 0x7f) << shift;
      shift += 7n;
      if ((current & 0x80) === 0) {
        if ((current & 0x40) !== 0) value |= (-1n) << shift;
        return value;
      }
    }
    throw new Error('invalid varint');
  }

  function readName(bytes, cursor) {
    const size = Number(readULEB(bytes, cursor));
    if (cursor.offset + size > bytes.length) throw new Error('truncated WebAssembly name');
    const value = new TextDecoder().decode(bytes.subarray(cursor.offset, cursor.offset + size));
    cursor.offset += size;
    return value;
  }

  function customSections(moduleBytes) {
    const bytes = moduleBytes instanceof Uint8Array ? moduleBytes : new Uint8Array(moduleBytes);
    if (bytes.length < 8 || bytes[0] !== 0 || bytes[1] !== 0x61 || bytes[2] !== 0x73 || bytes[3] !== 0x6d) {
      throw new Error('invalid WebAssembly module');
    }
    const result = new Map();
    const cursor = {offset: 8};
    while (cursor.offset < bytes.length) {
      const id = bytes[cursor.offset++];
      const size = Number(readULEB(bytes, cursor));
      const end = cursor.offset + size;
      if (end > bytes.length) throw new Error('truncated WebAssembly section');
      if (id === 0) {
        const name = readName(bytes.subarray(0, end), cursor);
        if (result.has(name)) throw new Error(`multiple ${name} custom sections`);
        result.set(name, bytes.slice(cursor.offset, end));
      }
      cursor.offset = end;
    }
    return result;
  }

  // V8 Error.stack PCs are module byte offsets; DWARF and the language
  // extension use offsets relative to the code section payload.
  function codeSection(moduleBytes) {
    const bytes = moduleBytes instanceof Uint8Array ? moduleBytes : new Uint8Array(moduleBytes);
    const owned = bytes.slice();
    const cursor = {offset: 8};
    while (cursor.offset < bytes.length) {
      const id = bytes[cursor.offset++];
      const size = Number(readULEB(bytes, cursor));
      const start = cursor.offset;
      const end = start + size;
      if (!Number.isSafeInteger(end) || end > bytes.length) throw new Error('truncated WebAssembly section');
      if (id === 10) return {start, end, bytes: owned};
      cursor.offset = end;
    }
    return null;
  }

  function debuggerRecord(sections) {
    const bytes = sections.get('llgo.debugger');
    if (!bytes) return null;
    if (bytes.length !== RECORD_SIZE) throw new Error('invalid LLGo debugger record size');
    for (let index = 0; index < RECORD_MAGIC.length; ++index) {
      if (bytes[index] !== RECORD_MAGIC[index]) throw new Error('invalid LLGo debugger record magic');
    }
    if (bytes[12] !== 0 || bytes[15] !== 0) throw new Error('invalid LLGo debugger record reserved byte');
    return {
      record_version: bytes[8],
      schema_version: bytes[9],
      runtime_layout_version: bytes[10],
      llgo_abi_version: bytes[11],
      pointer_size: bytes[13],
      byte_order: bytes[14],
    };
  }

  function buildID(sections) {
    const bytes = sections.get('build_id');
    if (!bytes) return null;
    const cursor = {offset: 0};
    const size = Number(readULEB(bytes, cursor));
    if (size !== bytes.length - cursor.offset) throw new Error('invalid WebAssembly build_id');
    return [...bytes.subarray(cursor.offset)].map(value => value.toString(16).padStart(2, '0')).join('');
  }

  function inRanges(offset, ranges) {
    return !ranges || ranges.length === 0 || ranges.some(range =>
      ((!range.start && !range.end) || (offset >= range.start && offset < range.end)));
  }

  function bytesFromHex(value) {
    if (value.length % 2 !== 0) throw new Error('invalid hexadecimal DWARF expression');
    const result = new Uint8Array(value.length / 2);
    for (let index = 0; index < result.length; ++index) {
      result[index] = Number.parseInt(value.slice(index * 2, index * 2 + 2), 16);
    }
    return result;
  }

  function sameRecord(left, right) {
    return left.record_version === right.record_version &&
        left.schema_version === right.schema_version &&
        left.runtime_layout_version === right.runtime_layout_version &&
        left.llgo_abi_version === right.llgo_abi_version &&
        left.pointer_size === right.pointer_size && left.byte_order === right.byte_order;
  }

  function offsetsFor(spec, pointerSize) {
    return (pointerSize === 8 ? spec?.offsets_64 : spec?.offsets_32) || {};
  }

  function alignUp(value, align) {
    if (align <= 1) return value;
    return Math.ceil(value / align) * align;
  }

  function cleanSymbolName(name) {
    if (!name) return '';
    return name.startsWith('__llgo_stub.') ? name.slice('__llgo_stub.'.length) : name;
  }

  function parseMapTypeName(typeName) {
    if (!typeName || !typeName.startsWith('map[')) return [null, null];
    let depth = 0;
    for (let idx = 3; idx < typeName.length; ++idx) {
      const ch = typeName[idx];
      if (ch === '[') depth++;
      else if (ch === ']') {
        depth--;
        if (depth === 0) {
          return [typeName.slice(4, idx).trim(), typeName.slice(idx + 1).trim()];
        }
      }
    }
    return [null, null];
  }

  function parseChanElemName(typeName) {
    if (!typeName) return null;
    for (const prefix of ['chan<- ', '<-chan ', 'chan ']) {
      if (typeName.startsWith(prefix)) return typeName.slice(prefix.length).trim();
    }
    return null;
  }

  function typeAlignment(module, type, pointerSize, depth = 0) {
    if (!type || depth > 16) return 1;
    const resolved = resolveType(module, type);
    if (!resolved) return 1;
    if (resolved.kind === 'pointer' || resolved.kind === 'function') return pointerSize;
    if (resolved.kind === 'array') {
      return typeAlignment(module, module.types.get(resolved.elem), pointerSize, depth + 1);
    }
    if (resolved.kind === 'struct') {
      if (!resolved.fields || resolved.fields.length === 0) return 1;
      let maxAlign = 1;
      for (const field of resolved.fields) {
        const a = typeAlignment(module, module.types.get(field.type), pointerSize, depth + 1);
        if (a > maxAlign) maxAlign = a;
      }
      return Math.min(pointerSize, maxAlign);
    }
    const sz = Number.isSafeInteger(resolved.size) && resolved.size > 0 ? resolved.size : 1;
    return Math.max(1, Math.min(pointerSize, sz));
  }

  function swissMapSlotLayout(module, keyType, elemType, pointerSize, spec) {
    const maxKey = spec.max_key_bytes ?? 128;
    const maxElem = spec.max_elem_bytes ?? 128;
    const keySize = keyType.size;
    const elemSize = elemType.size;
    const indirectKey = keySize > maxKey;
    const indirectElem = elemSize > maxElem;
    const storedKeySize = indirectKey ? pointerSize : keySize;
    const storedElemSize = indirectElem ? pointerSize : elemSize;
    const keyAlign = indirectKey ? pointerSize : typeAlignment(module, keyType, pointerSize);
    const elemAlign = indirectElem ? pointerSize : typeAlignment(module, elemType, pointerSize);
    const elemOff = alignUp(storedKeySize, elemAlign);
    const slotAlign = Math.max(keyAlign, elemAlign);
    let rawEnd = elemOff + storedElemSize;
    if (storedElemSize === 0 && elemOff > 0) rawEnd += 1;
    const slotSize = alignUp(rawEnd, slotAlign);
    const ctrlSize = spec.ctrl_size ?? 8;
    const groupSlots = spec.group_slots ?? 8;
    const keysOff = alignUp(ctrlSize, slotAlign);
    const groupAlign = Math.max(pointerSize, slotAlign);
    const slotsTotal = groupSlots * slotSize;
    const rawGroupEnd = keysOff + slotsTotal + (slotsTotal === 0 ? 1 : 0);
    const groupSize = alignUp(rawGroupEnd, groupAlign);
    return {indirectKey, indirectElem, keysOff, elemOff, slotSize, groupSize, groupSlots, ctrlSize};
  }

  class LLGoLanguageExtensionPlugin {
    constructor(languageServices, fetcher = globalThis.fetch.bind(globalThis)) {
      this.languageServices = languageServices;
      this.fetcher = fetcher;
      this.modules = new Map();
      this.objects = new Map();
      this.nextObject = 1;
      this.schema = null;
      this.addRawModuleCalls = 0;
      this.lastAddRawModuleError = null;
    }

    async addRawModule(rawModuleId, symbolsURL, rawModule) {
      ++this.addRawModuleCalls;
      try {
        return await this.loadRawModule(rawModuleId, symbolsURL, rawModule);
      } catch (error) {
        this.lastAddRawModuleError = String(error && error.stack || error);
        throw error;
      }
    }

    async loadRawModule(rawModuleId, symbolsURL, rawModule) {
      let code = rawModule.code;
      if (!code) {
        const response = await this.fetcher(rawModule.url);
        if (!response.ok) throw new Error(`load WebAssembly module: HTTP ${response.status}`);
        code = await response.arrayBuffer();
      }
      const sections = customSections(new Uint8Array(code));
      const record = debuggerRecord(sections);
      // A dedicated LLGo session must leave non-LLGo modules usable as raw
      // WebAssembly instead of claiming source presentation for them.
      if (!record) return [];
      // Own the validated instruction bytes before any asynchronous service
      // calls can detach or reuse the incoming protocol buffer.
      const executableCode = codeSection(code);
      const id = buildID(sections);
      if (!id) throw new Error('LLGo WebAssembly module has no build_id');

      const indexURL = new URL('/__llgo/debug-index.json', rawModule.url).href;
      const response = await this.fetcher(indexURL, {cache: 'no-store'});
      if (response.status === 424 || response.status === 404) {
        let missing = symbolsURL ? [symbolsURL] : [];
        try {
          const details = await response.json();
          if (Array.isArray(details.missing_symbol_files)) missing = details.missing_symbol_files;
        } catch (_) {
        }
        return {missingSymbolFiles: missing};
      }
      if (!response.ok) throw new Error(`load LLGo browser debug index: HTTP ${response.status}`);
      const index = await response.json();
      if (index.contract !== INDEX_CONTRACT || index.version !== INDEX_VERSION) {
        throw new Error(`unsupported LLGo browser debug index ${index.contract || '<missing>'} v${index.version}`);
      }
      if (index.build_id !== id) throw new Error('LLGo browser debug index build_id mismatch');
      if (!sameRecord(record, index.record)) throw new Error('LLGo browser debug index record mismatch');
      const schema = await this.loadSchema(rawModule.url);
      if (record.schema_version !== schema.schema_version ||
          record.runtime_layout_version !== schema.runtime_layout_version ||
          record.llgo_abi_version !== schema.llgo_abi_version) {
        throw new Error(`unsupported LLGo debugger schema/runtime/ABI ${record.schema_version}/${record.runtime_layout_version}/${record.llgo_abi_version}`);
      }

      const sources = new Map();
      const sourceByURL = new Map();
      for (const source of index.sources) {
        const resolved = {...source, resolvedURL: new URL(source.url, rawModule.url).href};
        sources.set(source.id, resolved);
        sourceByURL.set(resolved.resolvedURL, resolved);
      }
      const types = new Map(index.types.map(type => [type.id, type]));
      const typesByName = new Map();
      for (const type of index.types) {
        if (type.name && !typesByName.has(type.name)) typesByName.set(type.name, type);
      }
      const runtimeLayouts = schema.runtime_layouts || {};
      const layout = runtimeLayouts[String(record.runtime_layout_version)] || null;
      this.modules.set(rawModuleId, {
        rawModuleId, rawModule, symbolsURL, record, index, sources, sourceByURL, types, typesByName, layout,
        code: executableCode,
        functionValues: new Map((index.function_values || []).map(value => [String(value.index), value])),
      });
      const ready = await this.fetcher(new URL('/__llgo/plugin-ready', rawModule.url).href, {
        cache: 'no-store',
      });
      if (!ready.ok) throw new Error(`report LLGo browser debugger readiness: HTTP ${ready.status}`);
      return [...sources.values()].filter(source => source.local).map(source => source.resolvedURL);
    }

    async loadSchema(moduleURL) {
      if (!this.schema) {
        const schemaURL = new URL('/__llgo/debug-schema.json', moduleURL).href;
        const response = await this.fetcher(schemaURL, {cache: 'no-store'});
        if (!response.ok) throw new Error(`load LLGo debugger schema: HTTP ${response.status}`);
        this.schema = await response.json();
      }
      return this.schema;
    }

    async removeRawModule(rawModuleId) {
      this.modules.delete(rawModuleId);
      for (const [id, object] of this.objects) {
        if (object.rawModuleId === rawModuleId) this.objects.delete(id);
      }
    }

    module(rawModuleId) {
      const module = this.modules.get(rawModuleId);
      if (!module) throw new Error(`unknown LLGo raw module ${rawModuleId}`);
      return module;
    }

    async sourceLocationToRawLocation(location) {
      const module = this.module(location.rawModuleId);
      const source = module.sourceByURL.get(location.sourceFileURL);
      if (!source) return [];
      return module.index.lines
          .filter(line => line.source === source.id && line.line === location.lineNumber)
          .map(line => ({rawModuleId: location.rawModuleId, startOffset: line.start, endOffset: line.end}));
    }

    async rawLocationToSourceLocation(location) {
      const module = this.module(location.rawModuleId);
      return module.index.lines.filter(line => location.codeOffset >= line.start && location.codeOffset < line.end)
          .map(line => {
            const source = module.sources.get(line.source);
            return source ? {
              rawModuleId: location.rawModuleId,
              sourceFileURL: source.resolvedURL,
              lineNumber: line.line,
              columnNumber: line.column,
            } : null;
          }).filter(Boolean);
    }

    async getMappedLines(rawModuleId, sourceFileURL) {
      const module = this.module(rawModuleId);
      const source = module.sourceByURL.get(sourceFileURL);
      if (!source) return undefined;
      return [...new Set(module.index.lines.filter(line => line.source === source.id).map(line => line.line))]
          .sort((left, right) => left - right);
    }

    async getScopeInfo(type) {
      const names = {GLOBAL: 'Global', LOCAL: 'Local', PARAMETER: 'Parameter'};
      if (!names[type]) throw new Error(`unknown LLGo scope ${type}`);
      return {type, typeName: names[type], icon: 'data:null'};
    }

    activeVariables(module, codeOffset) {
      const active = module.index.variables.filter(variable => inRanges(codeOffset, variable.ranges) &&
          (variable.constant || variable.locations.some(location => inRanges(codeOffset, [location]))));
      active.sort((left, right) => right.depth - left.depth);
      const names = new Set();
      return active.filter(variable => {
        if (names.has(variable.name)) return false;
        names.add(variable.name);
        return true;
      });
    }

    async listVariablesInScope(location) {
      const module = this.module(location.rawModuleId);
      return this.activeVariables(module, location.codeOffset).map(variable => ({
        scope: variable.scope,
        name: variable.name,
        type: module.types.get(variable.type)?.name || '<unknown>',
      }));
    }

    async getFunctionInfo(location) {
      const module = this.module(location.rawModuleId);
      const matches = module.index.functions.filter(fn => inRanges(location.codeOffset, fn.ranges));
      matches.sort((left, right) => rangeWidth(left.ranges) - rangeWidth(right.ranges));
      return {frames: matches.map(fn => ({name: fn.name})), missingSymbolFiles: []};
    }

    async getInlinedFunctionRanges() { return []; }
    async getInlinedCalleesRanges() { return []; }

    async evaluate(expression, context, stopId) {
      const module = this.module(context.rawModuleId);
      return this.withWorkerStop(module, () => this.evaluateAtStop(expression, context, stopId));
    }

    async workerStop(module, expected) {
      if (!module.index.worker_control) return null;
      const url = new URL('/__llgo/worker-state', module.rawModule.url).href;
      for (let attempt = 0; ; ++attempt) {
        const response = await this.fetcher(url, {cache: 'no-store'});
        if (!response.ok) throw new Error('Cannot read browser worker control state');
        const state = await response.json();
        if (state.error) throw new Error(`Browser worker control: ${state.error}`);
        if (!state.enabled) return null;
        if (expected !== undefined && (!state.paused || state.stopId !== expected)) {
          throw new Error('Browser workers resumed or changed; inspect the current stop again');
        }
        if (state.ready && state.paused) return state.stopId;
        if (attempt === 100) throw new Error('Waiting for all browser workers to pause');
        await new Promise(resolve => setTimeout(resolve, 50));
      }
    }

    async withWorkerStop(module, inspect, expected) {
      const stop = await this.workerStop(module, expected);
      const result = await inspect();
      if (stop !== null) {
        const values = Array.isArray(result) ? result.map(property => property.value) : [result];
        try {
          await this.workerStop(module, stop);
        } catch (error) {
          // These handles were never returned to DevTools, which therefore
          // cannot release them after a worker changed during the read.
          for (const value of values) {
            if (value?.objectId) await this.releaseObject(value.objectId);
          }
          throw error;
        }
        for (const value of values) {
          const object = value?.objectId && this.objects.get(value.objectId);
          if (object) object.workerStop = stop;
        }
      }
      return result;
    }

    async evaluateAtStop(expression, context, stopId) {
      const trimmed = expression.trim();
      if (!trimmed) return null;
      const module = this.module(context.rawModuleId);
      if (trimmed === '$goroutines') {
        const records = await globalThis.LLGoWasmGoroutines.read(this, module, context, stopId);
        if (records === null) {
          return {
            type: 'string',
            value: 'goroutine inspection unavailable: runtime goroutine symbols not present',
            hasChildren: false,
          };
        }
        const properties = records.map(record => {
          const stateText = record.waitReason ? `${record.state}, ${record.waitReason}` : record.state;
          const mainTag = record.main ? ' [main]' : '';
          const mText = record.m !== null ? record.m : 'none';
          const props = [
            {name: 'id', value: {type: 'string', value: record.id, hasChildren: false}},
            {name: 'state', value: {type: 'string', value: stateText, hasChildren: false}},
            {name: 'main', value: {type: 'boolean', value: record.main, description: String(record.main), hasChildren: false}},
            {name: 'm', value: {type: 'string', value: mText, hasChildren: false}},
            {name: 'fn', value: {type: 'string', value: record.fn || '<unknown>', hasChildren: false}},
            {name: 'frames', value: {
              type: 'array',
              description: `${record.frames.length} coroutine frames`,
              properties: record.frames.map((frame, index) => ({
                name: String(index),
                value: frame.address ? {
                  type: 'object',
                  description: `${frame.function} (state=${frame.state})`,
                  parkedFrame: frame,
                  stopId,
                } : {
                  type: 'string',
                  value: `${frame.function} (state=${frame.state})`,
                  hasChildren: false,
                },
              })),
            }},
          ];
          return {
            name: String(record.id),
            value: {
              type: 'object',
              className: 'Go goroutine',
              description: `goroutine ${record.id} [${stateText}]${mainTag} m=${mText}`,
              properties: props,
            },
          };
        });
        return this.snapshotObject(module, {type: 'array', description: `${records.length} Go goroutines`}, properties);
      }
      const variables = this.activeVariables(module, context.codeOffset);
      const variable = variables.filter(item => trimmed === item.name || trimmed.startsWith(item.name + '.'))
          .sort((left, right) => right.name.length - left.name.length)[0];
      if (!variable) return null;
      const suffix = trimmed.slice(variable.name.length);
      const path = suffix ? suffix.slice(1).split('.').filter(Boolean) : [];
      let type = module.types.get(variable.type);
      if (!type) return null;
      let located = await this.variableLocation(variable, context.codeOffset, module, stopId);
      if (!located) return null;
      for (const fieldName of path) {
        const resolved = resolveType(module, type);
        if (located.kind !== 'address' || !resolved.fields) return null;
        const field = resolved.fields.find(item => item.name === fieldName);
        if (!field) return null;
        located = {kind: 'address', value: located.value + BigInt(field.offset)};
        type = module.types.get(field.type);
        if (!type) return null;
      }
      return this.remoteObject(module, type, located, stopId);
    }

    async variableLocation(variable, codeOffset, module, stopId, savedBase) {
      if (variable.constant) {
        const value = constantToValue(variable.constant);
        return value === null ? null : {kind: 'value', value};
      }
      const location = variable.locations.find(item => inRanges(codeOffset, [item]));
      if (!location) return null;
      const frameBase = variable.frame_base?.find(item => inRanges(codeOffset, [item]));
      return this.evaluateDWARF(bytesFromHex(location.expression), module, stopId, frameBase?.expression, savedBase);
    }

    async evaluateDWARF(bytes, module, stopId, frameBase, savedBase) {
      const cursor = {offset: 0};
      const stack = [];
      let stackValue = false;
      const pop = () => {
        if (!stack.length) throw new Error('invalid empty DWARF expression stack');
        return stack.pop();
      };
      while (cursor.offset < bytes.length) {
        const op = bytes[cursor.offset++];
        if (op >= 0x30 && op <= 0x4f) {
          stack.push(BigInt(op - 0x30));
          continue;
        }
        switch (op) {
          case 0x03: stack.push(readFixed(bytes, cursor, module.record.pointer_size, false)); break; // DW_OP_addr
          case 0x06: {
            const address = pop();
            stack.push(await this.readUnsigned(address, module.record.pointer_size, stopId));
            break;
          }
          case 0x08: stack.push(readFixed(bytes, cursor, 1, false)); break;
          case 0x09: stack.push(readFixed(bytes, cursor, 1, true)); break;
          case 0x0a: stack.push(readFixed(bytes, cursor, 2, false)); break;
          case 0x0b: stack.push(readFixed(bytes, cursor, 2, true)); break;
          case 0x0c: stack.push(readFixed(bytes, cursor, 4, false)); break;
          case 0x0d: stack.push(readFixed(bytes, cursor, 4, true)); break;
          case 0x0e: stack.push(readFixed(bytes, cursor, 8, false)); break;
          case 0x0f: stack.push(readFixed(bytes, cursor, 8, true)); break;
          case 0x10: stack.push(readULEB(bytes, cursor)); break;
          case 0x11: stack.push(readSLEB(bytes, cursor)); break;
          case 0x12: stack.push(stack[stack.length - 1]); break;
          case 0x13: pop(); break;
          case 0x14: stack.push(stack[stack.length - 2]); break;
          case 0x1a: { const right = pop(); stack.push(pop() & right); break; }
          case 0x1b: { const right = pop(); stack.push(pop() / right); break; }
          case 0x1c: { const right = pop(); stack.push(pop() - right); break; }
          case 0x1d: { const right = pop(); stack.push(pop() % right); break; }
          case 0x1e: { const right = pop(); stack.push(pop() * right); break; }
          case 0x21: { const right = pop(); stack.push(pop() | right); break; }
          case 0x22: { const right = pop(); stack.push(pop() + right); break; }
          case 0x23: stack.push(pop() + readULEB(bytes, cursor)); break;
          case 0x24: { const right = pop(); stack.push(pop() << right); break; }
          case 0x25: { const right = pop(); stack.push(pop() >> right); break; }
          case 0x27: { const right = pop(); stack.push(pop() ^ right); break; }
          case 0x91: { // DW_OP_fbreg: locations of O0 locals and address-backed parameters.
            if (savedBase !== undefined) {
              stack.push(savedBase + readSLEB(bytes, cursor));
              break;
            }
            if (!frameBase) return null;
            const base = await this.evaluateDWARF(bytesFromHex(frameBase), module, stopId);
            if (!base) return null;
            stack.push(base.value + readSLEB(bytes, cursor));
            break;
          }
          case 0x9f: stackValue = true; break;
          case 0xed: {
            // A parked coroutine has no saved Wasm registers/operand stack. Its
            // current worker's machine state belongs to another goroutine.
            if (savedBase !== undefined) return null;
            if (cursor.offset >= bytes.length) throw new Error('truncated DW_OP_WASM_location');
            const kind = bytes[cursor.offset++];
            const index = kind === 3 ? Number(readFixed(bytes, cursor, 4, false)) : Number(readULEB(bytes, cursor));
            let wasm;
            if (kind === 0) wasm = await this.languageServices.getWasmLocal(index, stopId);
            else if (kind === 1 || kind === 3) wasm = await this.languageServices.getWasmGlobal(index, stopId);
            else if (kind === 2) wasm = await this.languageServices.getWasmOp(index, stopId);
            else throw new Error(`unsupported DW_OP_WASM_location kind ${kind}`);
            if (wasm.type === 'reftype') return null;
            stack.push(wasm.type === 'f32' || wasm.type === 'f64' ? wasm.value : BigInt(wasm.value));
            break;
          }
          default:
            if (savedBase !== undefined) return null;
            throw new Error(`unsupported DWARF expression opcode 0x${op.toString(16)}`);
        }
      }
      if (stack.length !== 1) throw new Error('invalid DWARF expression result');
      return {kind: stackValue ? 'value' : 'address', value: stack[0]};
    }

    async remoteObject(module, originalType, located, stopId) {
      const type = resolveType(module, originalType);
      if (!type) return null;
      if (located.kind === 'value' && isScalar(type)) return scalarRemote(type, located.value);
      const address = located.value;
      if (isScalar(type)) {
        const value = await this.readScalar(type, address, stopId);
        return scalarRemote(type, value);
      }
      const stringSpec = module.layout?.string;
      if (stringSpec && runtimeTypeMatches(originalType, type, stringSpec.type_name)) {
        return this.stringRemote(module, type, address, stopId, stringSpec);
      }
      const sliceSpec = module.layout?.slice;
      if (sliceSpec && runtimeTypeMatches(originalType, type, sliceSpec.type_pattern, true)) {
        return this.sliceRemote(module, type, address, stopId, sliceSpec);
      }
      const interfaceSpec = module.layout?.interface;
      if (interfaceSpec && runtimeTypeMatches(originalType, type, interfaceSpec.type_pattern, true)) {
        return this.interfaceRemote(module, originalType, type, address, stopId, interfaceSpec);
      }
      const functionSpec = module.layout?.function;
      if (functionSpec && runtimeTypeMatches(originalType, type, functionSpec.type_pattern, true)) {
        return this.functionRemote(module, originalType, type, located, stopId, functionSpec);
      }
      const mapSpec = module.layout?.map;
      if (mapSpec && runtimeTypeMatches(originalType, type, mapSpec.type_pattern, true)) {
        return this.mapRemote(module, originalType, type, located, stopId, mapSpec);
      }
      const channelSpec = module.layout?.channel;
      if (channelSpec && runtimeTypeMatches(originalType, type, channelSpec.type_pattern, true)) {
        return this.channelRemote(module, originalType, type, located, stopId, channelSpec);
      }
      if (type.kind === 'pointer') {
        const pointer = await this.runtimePointerValue(module, type, located, stopId);
        const object = this.storeObject(module, type, pointer, stopId, 'pointer');
        return {
          type: 'object', className: originalType.name || type.name,
          description: pointer === 0n ? 'nil' : `0x${pointer.toString(16)}`,
          objectId: object, hasChildren: pointer !== 0n,
          linearMemoryAddress: numberAddress(pointer), linearMemorySize: 0,
        };
      }
      const objectId = this.storeObject(module, type, address, stopId, 'aggregate');
      return {
        type: type.kind === 'array' ? 'array' : 'object', className: originalType.name || type.name,
        description: originalType.name || type.name, objectId, hasChildren: true,
        linearMemoryAddress: numberAddress(address), linearMemorySize: Math.max(0, type.size),
      };
    }

    async stringRemote(module, type, address, stopId, spec) {
      const ps = module.record.pointer_size;
      const offs = offsetsFor(spec, ps);
      const dataField = fieldByName(type, spec.data);
      const lengthField = fieldByName(type, spec.length);
      const pointer = dataField ?
        await this.readNamedUnsigned(module, type, address, spec.data, stopId) :
        await this.readUnsigned(address + BigInt(offs.data ?? 0), ps, stopId);
      const length = lengthField ?
        await this.readNamedUnsigned(module, type, address, spec.length, stopId) :
        await this.readUnsigned(address + BigInt(offs.len ?? ps), ps, stopId);
      if (pointer === null || length === null) return null;
      const size = Number(length > 4096n ? 4096n : length);
      const raw = size ? await this.languageServices.getWasmLinearMemory(numberAddress(pointer), size, stopId) : new ArrayBuffer(0);
      const text = new TextDecoder().decode(raw);
      const truncated = length > 4096n ? '...' : '';
      return {
        type: 'string', className: type.name, value: text,
        description: JSON.stringify(text + truncated), hasChildren: false,
        linearMemoryAddress: numberAddress(pointer), linearMemorySize: Number(length),
      };
    }

    async sliceRemote(module, type, address, stopId, spec) {
      const ps = module.record.pointer_size;
      const offs = offsetsFor(spec, ps);
      const dataField = fieldByName(type, spec.data);
      const lengthField = fieldByName(type, spec.length);
      const capacityField = fieldByName(type, spec.capacity);
      const pointer = dataField ?
        await this.readNamedUnsigned(module, type, address, spec.data, stopId) :
        await this.readUnsigned(address + BigInt(offs.data ?? 0), ps, stopId);
      const length = lengthField ?
        await this.readNamedUnsigned(module, type, address, spec.length, stopId) :
        await this.readUnsigned(address + BigInt(offs.len ?? ps), ps, stopId);
      const capacity = capacityField ?
        await this.readNamedUnsigned(module, type, address, spec.capacity, stopId) :
        await this.readUnsigned(address + BigInt(offs.cap ?? ps * 2), ps, stopId);
      if (pointer === null || length === null || capacity === null) return null;
      const objectId = this.storeObject(module, type, address, stopId, 'slice', {pointer, length});
      return {
        type: 'array', className: type.name, description: `${type.name} len=${length} cap=${capacity}`,
        objectId, hasChildren: length !== 0n,
        linearMemoryAddress: numberAddress(pointer), linearMemorySize: 0,
      };
    }

    async readABITypeHeader(module, address, stopId) {
      if (!address) return null;
      const rtSpec = module.layout?.runtime_type;
      if (!rtSpec) return null;
      const ps = module.record.pointer_size;
      const offs = offsetsFor(rtSpec, ps);
      const size = offs.size ?? (4 * ps + 16);
      const raw = new Uint8Array(await this.languageServices.getWasmLinearMemory(numberAddress(address), size, stopId));
      if (raw.length < size) return null;
      const view = new DataView(raw.buffer, raw.byteOffset, raw.byteLength);
      const tflag = raw[offs.tflag];
      const kindRaw = raw[offs.kind];
      const kind = kindRaw & (rtSpec.kind_mask ?? 0x1f);
      const strOff = view.getInt32(offs.str, true);
      const sizeVal = ps === 8 ? view.getBigUint64(offs.size_field, true) : BigInt(view.getUint32(offs.size_field, true));
      return {size: sizeVal, tflag, kindRaw, kind, strOff};
    }

    async resolveReflectOff(module, baseAddr, off, stopId) {
      if (!off) return null;
      const rtSpec = module.layout?.runtime_type;
      if (!rtSpec) return null;
      const ps = module.record.pointer_size;
      const dynamicTag = rtSpec.reflect_off_dynamic_tag ?? (1 << 30);
      const indirTag = rtSpec.reflect_off_indir_tag ?? (1 << 29);
      if (off > 0 && (off & dynamicTag) !== 0) {
        const idx = off & (dynamicTag - 1);
        if (idx <= 0) return null;
        const ptrsVar = module.index.variables?.find(v => v.scope === 'GLOBAL' &&
            v.name === (rtSpec.reflect_off_ptrs_symbol || 'runtime.reflectOffPtrs'));
        const nextVar = module.index.variables?.find(v => v.scope === 'GLOBAL' &&
            v.name === (rtSpec.reflect_off_next_symbol || 'runtime.reflectOffNext'));
        if (!ptrsVar || !nextVar) return null;
        const ptrsLoc = await this.variableLocation(ptrsVar, 0, module, stopId);
        const nextLoc = await this.variableLocation(nextVar, 0, module, stopId);
        if (ptrsLoc?.kind !== 'address' || nextLoc?.kind !== 'address') return null;
        const limit = await this.readUnsigned(nextLoc.value, 4, stopId);
        const table = await this.readUnsigned(ptrsLoc.value, ps, stopId);
        if (!table || BigInt(idx) >= limit) return null;
        return this.readUnsigned(table + BigInt(idx) * BigInt(ps), ps, stopId);
      }
      if (!baseAddr) return null;
      if (off > 0 && (off & indirTag) !== 0) {
        const slotOff = off & (indirTag - 1);
        return this.readUnsigned(baseAddr + BigInt(slotOff), ps, stopId);
      }
      return baseAddr + BigInt(off);
    }

    async readABIName(address, stopId) {
      if (!address) return null;
      const head = new Uint8Array(await this.languageServices.getWasmLinearMemory(numberAddress(address), 6, stopId));
      if (head.length < 2) return null;
      let length = 0;
      let shift = 0;
      let pos = 1;
      while (pos < head.length) {
        const b = head[pos++];
        length |= (b & 0x7f) << shift;
        if ((b & 0x80) === 0) break;
        shift += 7;
        if (shift > 28) return null;
      }
      if (length < 0 || length > MAX_TYPE_NAME_BYTES) return null;
      if (length === 0) return '';
      const raw = await this.languageServices.getWasmLinearMemory(numberAddress(address + BigInt(pos)), length, stopId);
      return new TextDecoder().decode(raw);
    }

    async runtimeTypeName(module, address, stopId) {
      if (!address) return null;
      const rtSpec = module.layout?.runtime_type;
      if (!rtSpec) return null;
      const hdr = await this.readABITypeHeader(module, address, stopId);
      if (!hdr) return null;
      const nameAddr = await this.resolveReflectOff(module, address, hdr.strOff, stopId);
      if (!nameAddr) return null;
      let name = await this.readABIName(nameAddr, stopId);
      if (name === null) return null;
      const extraStar = rtSpec.extra_star_flag ?? 2;
      if ((hdr.tflag & extraStar) !== 0) {
        if (rtSpec.extra_star_strips_prefix !== false) {
          if (name.startsWith('*')) name = name.slice(1);
        } else {
          name = `*${name}`;
        }
      }
      return name;
    }

    async looksLikeITab(module, tabAddress, stopId) {
      const ifaceSpec = module.layout?.interface;
      const rtSpec = module.layout?.runtime_type;
      if (!ifaceSpec || !rtSpec || !tabAddress) return null;
      const ps = module.record.pointer_size;
      const offs = offsetsFor(ifaceSpec, ps);
      const interPtr = await this.readUnsigned(tabAddress + BigInt(offs.itab_inter ?? 0), ps, stopId);
      const typePtr = await this.readUnsigned(tabAddress + BigInt(offs.itab_type ?? ps), ps, stopId);
      if (!interPtr || !typePtr) return null;
      const interHdr = await this.readABITypeHeader(module, interPtr, stopId);
      if (!interHdr || interHdr.kind !== (rtSpec.interface_kind ?? 20)) return null;
      const typeHdr = await this.readABITypeHeader(module, typePtr, stopId);
      if (!typeHdr || typeHdr.kind < 1 || typeHdr.kind > (rtSpec.vector_kind ?? 27)) return null;
      return typePtr;
    }

    async interfaceRemote(module, originalType, type, address, stopId, spec) {
      const ps = module.record.pointer_size;
      const offs = offsetsFor(spec, ps);
      const tabField = fieldByName(type, spec.tab);
      const dataField = fieldByName(type, spec.data);
      const tabOffset = tabField ? tabField.offset : (offs.tab ?? 0);
      const dataOffset = dataField ? dataField.offset : (offs.data ?? ps);
      let typePointer = await this.readUnsigned(address + BigInt(tabOffset), ps, stopId);
      const dataPointer = await this.readUnsigned(address + BigInt(dataOffset), ps, stopId);
      if (typePointer === 0n) {
        return {type: 'null', value: null, description: 'nil', hasChildren: false};
      }
      const displayType = originalType.name || type.name;
      const canonical = runtimeTypeName(type);
      const emptyTypes = new Set(spec.empty_types || ['any', 'interface{}', 'interface']);
      if (canonical !== 'any' && canonical !== 'interface{}') {
        const concrete = await this.looksLikeITab(module, typePointer, stopId);
        if (concrete !== null) {
          typePointer = concrete;
        } else if (!emptyTypes.has(canonical)) {
          const concretePtr = await this.readUnsigned(typePointer + BigInt(offs.itab_type ?? ps), ps, stopId);
          if (concretePtr === 0n) return null;
          typePointer = concretePtr;
        }
      }
      const hdr = await this.readABITypeHeader(module, typePointer, stopId);
      const dynamicName = await this.runtimeTypeName(module, typePointer, stopId);
      const dynamicType = dynamicName ? await this.interfaceValueType(module, typePointer, dynamicName, stopId) : null;
      const rtSpec = module.layout?.runtime_type;
      // Direct interfaces store their value directly in the interface data word
      // (bit 1<<5 in TFlag on Go 1.26+, or in Kind_ on Go 1.24-1.25).
      const direct = hdr !== null && rtSpec ?
          ((hdr.tflag & (rtSpec.tflag_direct_iface_flag ?? 32)) !== 0 ||
           (hdr.kindRaw & (rtSpec.kind_direct_iface_flag ?? 32)) !== 0) : null;
      const valueAddress = direct === null ? null :
          direct ? address + BigInt(dataOffset) : dataPointer;
      const objectId = this.storeObject(module, type, address, stopId, 'interface', {
        valueAddress, dynamicType,
      });
      return {
        type: 'object', className: displayType,
        description: `type=${dynamicName || `0x${typePointer.toString(16)}`}`,
        objectId, hasChildren: !!dynamicType && valueAddress !== null && valueAddress !== 0n,
        linearMemoryAddress: numberAddress(address), linearMemorySize: Math.max(0, type.size || offs.size || ps * 2),
      };
    }

    async interfaceValueType(module, address, name, stopId, depth = 0) {
      const rtSpec = module.layout?.runtime_type;
      if (!rtSpec) return lookupType(module, name);
      if (depth > 16) return null;
      const hdr = await this.readABITypeHeader(module, address, stopId);
      if (!hdr) return null;
      const ps = module.record.pointer_size;
      const rtOffs = offsetsFor(rtSpec, ps);
      const baseSize = rtOffs.size ?? (4 * ps + 16);
      const kindTypeName = rtSpec.kind_types?.[String(hdr.kind)];
      const kindLayout = kindTypeName ? resolveType(module, lookupType(module, kindTypeName)) : null;
      // Reflection uses package names; DWARF uses import paths. Resolve named
      // types through UncommonType.PkgPath (abi.NameOff relative to abi.Type).
      if ((hdr.tflag & (rtSpec.named_flag ?? 4)) !== 0) {
        if ((hdr.tflag & (rtSpec.uncommon_flag ?? 1)) === 0) return null;
        const typeStructSize = kindLayout?.size || baseSize;
        const uncommon = resolveType(module, lookupType(module, rtSpec.uncommon_type));
        const pkgField = fieldByName(uncommon, rtSpec.package_path);
        const pkgFieldOff = pkgField ? pkgField.offset : 0;
        const pkgOffRaw = await this.readUnsigned(address + BigInt(typeStructSize + pkgFieldOff), 4, stopId);
        const pkgOff = Number(BigInt.asIntN(32, pkgOffRaw));
        if (!pkgOff) return lookupType(module, name);
        const pkgAddr = await this.resolveReflectOff(module, address, pkgOff, stopId);
        if (!pkgAddr) return null;
        const pkgPath = await this.readABIName(pkgAddr, stopId);
        if (pkgPath === null) return null;
        const dot = name.indexOf('.');
        return lookupType(module, pkgPath && dot >= 0 ? pkgPath + name.slice(dot) : name);
      }
      if (hdr.kind === (rtSpec.pointer_kind ?? 22)) {
        const elemField = fieldByName(kindLayout, rtSpec.pointer_element);
        const elemOffset = elemField ? elemField.offset : baseSize;
        const element = await this.readUnsigned(address + BigInt(elemOffset), ps, stopId);
        if (!element || element === address) return null;
        const elementName = await this.runtimeTypeName(module, element, stopId);
        const elementType = elementName && await this.interfaceValueType(module, element, elementName, stopId, depth + 1);
        if (!elementType) return null;
        return lookupType(module, '*' + runtimeTypeName(elementType));
      }
      return lookupType(module, name);
    }

    async functionRemote(module, originalType, type, located, stopId, spec) {
      const ps = module.record.pointer_size;
      const funcValPtr = await this.runtimePointerValue(module, type, located, stopId);
      if (funcValPtr === null) return null;
      if (funcValPtr === 0n) return {type: 'null', value: null, description: 'nil', hasChildren: false};
      const codeOffset = BigInt(spec.code_offset ?? 0);
      const code = await this.readUnsigned(funcValPtr + codeOffset, ps, stopId);
      if (code === 0n) return {type: 'null', value: null, description: 'nil', hasChildren: false};
      // Join through the final module's indirect-call table, never treat a table
      // index as a DWARF code offset. Unknown entries keep their raw func[N] view.
      const info = module.functionValues?.get(String(code));
      let label = `func[${code}]`;
      if (info?.name) {
        const clean = cleanSymbolName(info.name);
        let suffix = '';
        if ((spec.bound_symbol_suffix && clean.endsWith(spec.bound_symbol_suffix)) ||
            (spec.bound_symbol_pattern && new RegExp(spec.bound_symbol_pattern).test(clean))) {
          suffix = ' (bound method)';
        } else if (spec.closure_symbol_pattern && new RegExp(spec.closure_symbol_pattern).test(clean)) {
          suffix = ' (closure)';
        }
        label = `func[${code}] ${clean}${suffix}`;
      }
      const environment = info?.environment && resolvePointee(module, module.types.get(info.environment));
      // Runtime layout v3 stores captured closure fields inline immediately
      // after the offset-0 target code word in *runtime.rtFuncVal.
      const envAddress = funcValPtr + BigInt(ps);
      const objectId = this.storeObject(module, type, funcValPtr, stopId, 'function', {
        code,
        symbol: info?.name ? cleanSymbolName(info.name) : '',
        environment: environment?.kind === 'struct' && environment.complete ? environment : null,
        envAddress,
      });
      return {
        type: 'object', className: originalType.name || type.name, description: label,
        objectId, hasChildren: true,
        linearMemoryAddress: numberAddress(funcValPtr), linearMemorySize: ps,
      };
    }

    async mapRemote(module, originalType, type, located, stopId, spec) {
      const ps = module.record.pointer_size;
      const pointer = await this.runtimePointerValue(module, type, located, stopId);
      if (pointer === null) return null;
      if (pointer === 0n) return {type: 'null', value: null, description: 'nil', hasChildren: false};
      const offs = offsetsFor(spec, ps);
      const used = await this.readUnsigned(pointer + BigInt(offs.used ?? 0), 8, stopId);
      const dirPtr = await this.readUnsigned(pointer + BigInt(offs.dir_ptr ?? (ps === 8 ? 16 : 12)), ps, stopId);
      const dirLenRaw = await this.readUnsigned(pointer + BigInt(offs.dir_len ?? (ps === 8 ? 24 : 16)), ps, stopId);
      const dirLen = BigInt.asIntN(ps * 8, dirLenRaw);
      if (dirLen < 0n) return null;
      const canonical = runtimeTypeName(originalType) || runtimeTypeName(type);
      const [keyName, elemName] = parseMapTypeName(canonical);
      const keyType = keyName ? lookupType(module, keyName) : null;
      const elemType = elemName ? lookupType(module, elemName) : null;
      const objectId = this.storeObject(module, type, pointer, stopId, 'map', {
        used, dirPtr, dirLen, keyType, elemType, spec,
      });
      return {
        type: 'object', className: originalType.name || type.name, description: `len=${used}`,
        objectId, hasChildren: used !== 0n && dirPtr !== 0n && hasStorageSize(keyType) && hasStorageSize(elemType),
        linearMemoryAddress: numberAddress(pointer), linearMemorySize: offs.map_size ?? (ps === 8 ? 48 : 32),
      };
    }

    async channelRemote(module, originalType, type, located, stopId, spec) {
      const ps = module.record.pointer_size;
      const pointer = await this.runtimePointerValue(module, type, located, stopId);
      if (pointer === null) return null;
      if (pointer === 0n) return {type: 'null', value: null, description: 'nil', hasChildren: false};
      const offs = offsetsFor(spec, ps);
      const length = await this.readUnsigned(pointer + BigInt(offs.qcount ?? 4), 4, stopId);
      const buffer = await this.readUnsigned(pointer + BigInt(offs.buf ?? 8), ps, stopId);
      const elemSize = await this.readUnsigned(pointer + BigInt(offs.elem_size ?? (ps === 8 ? 16 : 12)), ps, stopId);
      const capacity = BigInt.asIntN(ps * 8, await this.readUnsigned(pointer + BigInt(offs.cap ?? (ps === 8 ? 24 : 16)), ps, stopId));
      const receiveIndex = BigInt.asIntN(ps * 8, await this.readUnsigned(pointer + BigInt(offs.recv_idx ?? (ps === 8 ? 40 : 24)), ps, stopId));
      const closedByte = await this.readUnsigned(pointer + BigInt(offs.closed ?? (ps === 8 ? 48 : 28)), 1, stopId);
      const closedFlag = await this.readUnsigned(pointer + BigInt(offs.closed_flag ?? (ps === 8 ? 52 : 32)), 4, stopId);
      if (capacity < 0n || length > capacity ||
          (capacity > 0n && (receiveIndex < 0n || receiveIndex >= capacity)) ||
          (length > 0n && elemSize > 0n && buffer === 0n)) {
        return null;
      }
      const isClosed = closedByte !== 0n || closedFlag !== 0n;
      const canonical = runtimeTypeName(originalType) || runtimeTypeName(type);
      const elemName = parseChanElemName(canonical);
      let elementType = elemName ? lookupType(module, elemName) : null;
      if (!elementType) {
        elementType = channelElementType(module, resolvePointee(module, type), spec);
      }
      const objectId = this.storeObject(module, type, pointer, stopId, 'channel', {
        length, capacity, buffer, receiveIndex, elemSize, elementType,
      });
      return {
        type: 'array', className: originalType.name || type.name,
        description: `len=${length} cap=${capacity}${isClosed ? ' closed' : ''}`,
        objectId, hasChildren: length !== 0n && buffer !== 0n && hasStorageSize(elementType),
        linearMemoryAddress: numberAddress(buffer), linearMemorySize: 0,
      };
    }

    async runtimePointerValue(module, type, located, stopId) {
      if (located.kind === 'value') {
        return BigInt.asUintN(module.record.pointer_size * 8, BigInt(located.value));
      }
      return type.kind === 'pointer' || type.kind === 'function' ?
        this.readUnsigned(located.value, Math.max(1, type.size || module.record.pointer_size), stopId) : located.value;
    }

    async readNamedUnsigned(module, type, address, name, stopId) {
      const field = fieldByName(type, name);
      if (!field) return null;
      const fieldType = resolveType(module, module.types.get(field.type));
      const size = fieldType?.kind === 'pointer' ? module.record.pointer_size : fieldType?.size;
      if (!size || size < 1 || size > 8) return null;
      return this.readUnsigned(address + BigInt(field.offset), size, stopId);
    }

    storeObject(module, type, address, stopId, kind, extra = {}) {
      const id = `llgo:${this.nextObject++}`;
      this.objects.set(id, {rawModuleId: module.rawModuleId, type, address, stopId, kind, ...extra});
      return id;
    }

    snapshotObject(module, summary, properties) {
      const objectId = this.storeObject(module, null, null, null, 'snapshot', {properties});
      return {...summary, objectId, hasChildren: properties.length !== 0};
    }

    async getProperties(objectId) {
      const object = this.objects.get(objectId);
      if (!object) return [];
      const module = this.module(object.rawModuleId);
      const properties = await this.withWorkerStop(module, () => this.getPropertiesAtStop(objectId), object.workerStop);
      object.children = [...new Set([...(object.children || []),
        ...properties.map(property => property.value?.objectId).filter(Boolean)])];
      return properties;
    }

    async getPropertiesAtStop(objectId) {
      const object = this.objects.get(objectId);
      if (!object) return [];
      const module = this.module(object.rawModuleId);
      if (object.kind === 'snapshot') {
        if (!object.resolvedProperties) {
          object.children = [];
          object.resolvedProperties = object.properties.map(property => {
            if (property.value.parkedFrame) {
              const {parkedFrame, stopId, ...summary} = property.value;
              const child = this.storeObject(module, null, null, stopId, 'parked-frame', {frame: parkedFrame});
              object.children.push(child);
              return {...property, value: {...summary, objectId: child, hasChildren: true}};
            }
            if (!property.value.properties) return property;
            const {properties, ...summary} = property.value;
            const value = this.snapshotObject(module, summary, properties);
            object.children.push(value.objectId);
            return {...property, value};
          });
        }
        return object.resolvedProperties;
      }
      if (object.kind === 'parked-frame') {
        if (!object.resolvedProperties) {
          object.resolvedProperties = await globalThis.LLGoWasmGoroutines.locals(this, module, object.frame, object.stopId);
          object.children = object.resolvedProperties.map(property => property.value.objectId).filter(Boolean);
        }
        return object.resolvedProperties;
      }
      const type = resolveType(module, object.type);
      if (object.kind === 'pointer') {
        if (object.address === 0n) return [];
        const elem = module.types.get(type.elem);
        return [{name: '*', value: await this.remoteObject(module, elem, {kind: 'address', value: object.address}, object.stopId)}];
      }
      if (object.kind === 'slice') {
        const dataField = type.fields?.find(field => field.name === module.layout.slice.data);
        const pointerType = dataField ? resolveType(module, module.types.get(dataField.type)) : null;
        let elem = pointerType?.elem ? module.types.get(pointerType.elem) : null;
        if (!elem && runtimeTypeName(type)?.startsWith('[]')) {
          elem = lookupType(module, runtimeTypeName(type).slice(2));
        }
        if (!hasStorageSize(elem)) return [];
        const count = Number(object.length > BigInt(MAX_CHILDREN) ? BigInt(MAX_CHILDREN) : object.length);
        const result = [];
        for (let index = 0; index < count; ++index) {
          result.push({
            name: String(index),
            value: await this.remoteObject(module, elem, {
              kind: 'address', value: object.pointer + BigInt(index) * BigInt(elem.size),
            }, object.stopId),
          });
        }
        return result;
      }
      if (object.kind === 'interface') {
        if (!object.dynamicType || object.valueAddress === null || object.valueAddress === 0n) return [];
        return [{name: 'value', value: await this.remoteObject(
          module, object.dynamicType, {kind: 'address', value: object.valueAddress}, object.stopId)}];
      }
      if (object.kind === 'function') {
        const result = [
          {name: 'fn', value: {type: 'string', value: object.symbol || `func[${object.code}]`, hasChildren: false}},
          {name: 'funcval', value: {type: 'string', value: `0x${object.address.toString(16)}`, hasChildren: false}},
        ];
        if (object.environment && object.envAddress !== 0n) {
          result.push({
            name: 'captures',
            value: await this.remoteObject(module, object.environment,
              {kind: 'address', value: object.envAddress}, object.stopId),
          });
        }
        return result;
      }
      if (object.kind === 'map') return this.mapProperties(module, object);
      if (object.kind === 'channel') return this.channelProperties(module, object);
      if (type.kind === 'array') {
        const elem = module.types.get(type.elem);
        if (!hasStorageSize(elem)) return [];
        const count = Math.min(type.count, MAX_CHILDREN);
        const result = [];
        for (let index = 0; index < count; ++index) {
          result.push({name: String(index), value: await this.remoteObject(module, elem, {
            kind: 'address', value: object.address + BigInt(index) * BigInt(elem.size),
          }, object.stopId)});
        }
        return result;
      }
      const result = [];
      for (const field of type.fields || []) {
        const fieldType = module.types.get(field.type);
        if (!fieldType) continue;
        result.push({name: field.name, value: await this.remoteObject(module, fieldType, {
          kind: 'address', value: object.address + BigInt(field.offset),
        }, object.stopId)});
      }
      return result;
    }

    async channelProperties(module, object) {
      const {length, capacity, buffer, receiveIndex, elemSize, elementType} = object;
      if (!hasStorageSize(elementType) || capacity === 0n || buffer === 0n) return [];
      const stride = elemSize > 0n ? elemSize : BigInt(elementType.size);
      const count = Number(length > BigInt(MAX_CHILDREN) ? BigInt(MAX_CHILDREN) : length);
      const result = [];
      for (let index = 0; index < count; ++index) {
        const slot = (receiveIndex + BigInt(index)) % capacity;
        result.push({name: String(index), value: await this.remoteObject(module, elementType, {
          kind: 'address', value: buffer + slot * stride,
        }, object.stopId)});
      }
      return result;
    }

    async mapProperties(module, object) {
      const {used, dirPtr, dirLen, keyType, elemType, spec} = object;
      if (used === 0n || dirPtr === 0n || !hasStorageSize(keyType) || !hasStorageSize(elemType)) return [];
      const ps = module.record.pointer_size;
      const offs = offsetsFor(spec, ps);
      const groupRuns = [];
      if (dirLen === 0n) {
        groupRuns.push([dirPtr, 1]);
      } else {
        const seenTables = new Set();
        const dirCount = Number(dirLen > BigInt(MAX_CONTAINER_SCAN_GROUPS) ? BigInt(MAX_CONTAINER_SCAN_GROUPS) : dirLen);
        for (let idx = 0; idx < dirCount; ++idx) {
          const tablePtr = await this.readUnsigned(dirPtr + BigInt(idx) * BigInt(ps), ps, object.stopId);
          if (tablePtr === 0n || seenTables.has(String(tablePtr))) continue;
          seenTables.add(String(tablePtr));
          const dataPtr = await this.readUnsigned(tablePtr + BigInt(offs.table_groups_data ?? (ps === 8 ? 16 : 12)), ps, object.stopId);
          const lengthMask = await this.readUnsigned(tablePtr + BigInt(offs.table_groups_length_mask ?? (ps === 8 ? 24 : 16)), 8, object.stopId);
          if (dataPtr === 0n) continue;
          const groupCount = Number(lengthMask + 1n > BigInt(MAX_CONTAINER_SCAN_GROUPS) ? BigInt(MAX_CONTAINER_SCAN_GROUPS) : lengthMask + 1n);
          groupRuns.push([dataPtr, groupCount]);
        }
      }
      const layout = swissMapSlotLayout(module, keyType, elemType, ps, spec);
      const occupiedMask = spec.ctrl_occupied_mask ?? 0x80;
      const maxEntries = Number(used > BigInt(MAX_CHILDREN) ? BigInt(MAX_CHILDREN) : used);
      const result = [];
      for (const [baseAddr, groupCount] of groupRuns) {
        for (let gidx = 0; gidx < groupCount && result.length < maxEntries * 2; ++gidx) {
          const groupAddr = baseAddr + BigInt(gidx) * BigInt(layout.groupSize);
          const ctrl = new Uint8Array(await this.languageServices.getWasmLinearMemory(
              numberAddress(groupAddr), layout.ctrlSize, object.stopId));
          if (ctrl.length < layout.ctrlSize) return result;
          for (let sidx = 0; sidx < layout.groupSlots && result.length < maxEntries * 2; ++sidx) {
            if ((ctrl[sidx] & occupiedMask) !== 0) continue;
            const slotAddr = groupAddr + BigInt(layout.keysOff + sidx * layout.slotSize);
            let kAddr = slotAddr;
            let eAddr = slotAddr + BigInt(layout.elemOff);
            if (layout.indirectKey) {
              kAddr = await this.readUnsigned(kAddr, ps, object.stopId);
              if (kAddr === 0n) continue;
            }
            if (layout.indirectElem) {
              eAddr = await this.readUnsigned(eAddr, ps, object.stopId);
              if (eAddr === 0n) continue;
            }
            const pairIdx = result.length / 2;
            result.push({
              name: `key[${pairIdx}]`,
              value: await this.remoteObject(module, keyType, {kind: 'address', value: kAddr}, object.stopId),
            });
            result.push({
              name: `value[${pairIdx}]`,
              value: await this.remoteObject(module, elemType, {kind: 'address', value: eAddr}, object.stopId),
            });
          }
        }
      }
      return result;
    }

    async releaseObject(objectId) {
      const object = this.objects.get(objectId);
      this.objects.delete(objectId);
      for (const child of object?.children || []) await this.releaseObject(child);
    }

    async readUnsigned(address, size, stopId) {
      const raw = await this.languageServices.getWasmLinearMemory(numberAddress(address), size, stopId);
      const bytes = new Uint8Array(raw);
      let result = 0n;
      for (let index = 0; index < bytes.length; ++index) result |= BigInt(bytes[index]) << BigInt(index * 8);
      return result;
    }

    async readScalar(type, address, stopId) {
      const raw = await this.languageServices.getWasmLinearMemory(numberAddress(address), type.size, stopId);
      const view = new DataView(raw);
      if (type.kind === 'float') return type.size === 4 ? view.getFloat32(0, true) : view.getFloat64(0, true);
      let value = 0n;
      const bytes = new Uint8Array(raw);
      for (let index = 0; index < bytes.length; ++index) value |= BigInt(bytes[index]) << BigInt(index * 8);
      return signedValue(type, value);
    }
  }

  function runtimeTypeMatches(originalType, resolvedType, pattern, regexp = false) {
    if (!pattern) return false;
    const names = new Set([runtimeTypeName(originalType), runtimeTypeName(resolvedType)].filter(Boolean));
    if (!regexp) return names.has(pattern);
    const expression = new RegExp(pattern);
    return [...names].some(name => expression.test(name));
  }

  function runtimeTypeName(type) {
    // debug/dwarf renders named DW_TAG_structure_type entries as "struct X".
    // LLGo's runtime names (string, []T, interface{}, map[K]V) refer to X.
    return type?.kind === 'struct' ? type.name?.replace(/^struct /, '') : type?.name;
  }

  function hasStorageSize(type) {
    // Zero-sized Go values still occupy logical container slots. An incomplete
    // DWARF declaration must not be mistaken for a known empty value.
    return type && Number.isSafeInteger(type.size) && type.size >= 0 &&
        (type.size !== 0 || type.complete === true);
  }

  function lookupType(module, name) {
    if (!name) return null;
    return module.typesByName.get(name) || module.typesByName.get(`struct ${name}`) || null;
  }

  function resolvePointee(module, type) {
    type = resolveType(module, type);
    return type?.kind === 'pointer' ? resolveType(module, module.types.get(type.elem)) : null;
  }

  function fieldByName(type, name) {
    return name && type?.fields ? type.fields.find(field => field.name === name) || null : null;
  }

  function channelElementType(module, channelType, spec) {
    const queueField = fieldByName(channelType, spec.receive_queue);
    const queueType = resolveType(module, module.types.get(queueField?.type));
    const headField = fieldByName(queueType, spec.queue_head);
    const waiterPointer = resolveType(module, module.types.get(headField?.type));
    const waiterType = resolvePointee(module, waiterPointer);
    const elementField = fieldByName(waiterType, spec.waiter_element);
    const elementPointer = resolveType(module, module.types.get(elementField?.type));
    return resolvePointee(module, elementPointer);
  }

  function resolveType(module, type) {
    const seen = new Set();
    while (type && (type.kind === 'typedef' || type.kind === 'qualified')) {
      if (seen.has(type.id)) return null;
      seen.add(type.id);
      type = module.types.get(type.elem);
    }
    return type;
  }

  function isScalar(type) {
    return ['bool', 'integer', 'float', 'enum'].includes(type.kind);
  }

  function signedValue(type, value) {
    if (type.size <= 0) return value;
    // Wasm locals can already be signed and readScalar may have normalized a
    // memory value. Width conversion must be idempotent for both paths.
    const bits = type.size * 8;
    return type.signed ? BigInt.asIntN(bits, value) : BigInt.asUintN(bits, value);
  }

  function scalarRemote(type, raw) {
    if (type.kind === 'bool') {
      const value = raw !== 0n && raw !== 0;
      return {type: 'boolean', value, description: String(value), hasChildren: false};
    }
    if (typeof raw === 'number') {
      return {type: 'number', value: raw, description: String(raw), hasChildren: false};
    }
    const value = signedValue(type, raw);
    if (value <= BigInt(Number.MAX_SAFE_INTEGER) && value >= BigInt(Number.MIN_SAFE_INTEGER)) {
      return {type: 'number', value: Number(value), description: value.toString(), hasChildren: false};
    }
    return {type: 'bigint', value, description: `${value}n`, hasChildren: false};
  }

  function constantToValue(constant) {
    if (constant.kind === 'signed' || constant.kind === 'unsigned') return BigInt(constant.value || '0');
    // DW_AT_const_value can also encode strings and raw bytes. Until those
    // encodings are interpreted using the variable type, report unavailable.
    return null;
  }

  function readFixed(bytes, cursor, size, signed) {
    if (cursor.offset + size > bytes.length) throw new Error('truncated fixed-width DWARF operand');
    let result = 0n;
    for (let index = 0; index < size; ++index) result |= BigInt(bytes[cursor.offset++]) << BigInt(index * 8);
    if (signed) {
      const bits = BigInt(size * 8);
      const sign = 1n << (bits - 1n);
      if ((result & sign) !== 0n) result -= 1n << bits;
    }
    return result;
  }

  function numberAddress(value) {
    if (value < 0n || value > BigInt(Number.MAX_SAFE_INTEGER)) throw new Error(`invalid linear-memory address ${value}`);
    return Number(value);
  }

  function rangeWidth(ranges) {
    return (ranges || []).reduce((total, range) => total + Math.max(0, range.end - range.start), 0);
  }

  // Transport-facing API: consumers supply bytes, memory reads and a stop ID;
  // module/type indexes and Chrome's plugin protocol stay encapsulated here.
  function createRuntimeDecoder(services, fetcher) {
    const plugin = new LLGoLanguageExtensionPlugin(services, fetcher);
    return {
      async loadModule(id, url, code) {
        await plugin.removeRawModule(id);
        await plugin.addRawModule(id, '', {url, code});
        if (!plugin.modules.has(id)) throw new Error('missing LLGo debugger record');
      },
      evaluate(id, expression, stopId, codeOffset = -1) {
        return plugin.evaluate(expression, {rawModuleId: id, codeOffset}, stopId);
      },
      async decodeValue(id, typeID, location, stopId) {
        const module = plugin.module(id);
        const type = module.types.get(typeID);
        if (!type) throw new Error(`unknown LLGo type ${typeID}`);
        return plugin.remoteObject(module, type, location, stopId);
      },
      getProperties: id => plugin.getProperties(id),
      releaseObject: id => plugin.releaseObject(id),
    };
  }

  globalThis.LLGoLanguageExtension = {
    LLGoLanguageExtensionPlugin,
    createRuntimeDecoder,
    customSections,
    debuggerRecord,
    buildID,
    bytesFromHex,
  };

  if (globalThis.chrome?.devtools?.languageServices) {
    const languageServices = globalThis.chrome.devtools.languageServices;
    const plugin = new LLGoLanguageExtensionPlugin(languageServices);
    globalThis.__llgoLanguageExtensionPlugin = plugin;
    globalThis.__llgoLanguageExtensionRegistration = languageServices.registerLanguageExtensionPlugin(
        plugin, 'LLGo WebAssembly Debugger',
        {language: 'WebAssembly', symbol_types: ['EmbeddedDWARF', 'ExternalDWARF']})
        .then(() => new Promise(resolve => {
          // A Wasm module that is instantiated before DevTools has installed the
          // language plugin may not be offered to the plugin. Tell the inspected
          // LLGo launcher that registration is complete before it instantiates.
          chrome.devtools.inspectedWindow.eval(
              `globalThis.__llgoLanguageExtensionReady = true;
               globalThis.dispatchEvent(new Event('__llgoLanguageExtensionReady'));`,
              () => resolve());
        }))
        .catch(error => {
          console.error('LLGo language extension registration failed', error);
          throw error;
        });
  }
})();
