// Demand-driven JavaScript helpers for runtime/internal/embind.
// Keeping these in a JS library rather than EM_JS_DEPS lets Full LTO drop
// unused callback/Asyncify/Emval dependencies before jsifier resolves roots.
addToLibrary({
  llgo_emval_install_invoke_worker_js__deps: [
    '$Emval', '$getWasmTableEntry', '$Asyncify', '$Fibers', '$ExitStatus',
    'emscripten_stack_get_base', 'emscripten_stack_get_end', 'emscripten_stack_set_limits',
  ],
  llgo_emval_install_invoke_worker_js(unused_pending_flag, callback, pointer_bytes) {
    const dispatch = Asyncify.instrumentFunction(getWasmTableEntry(Number(callback)));
    Module['_llgo_invoke'] = function(event) {
      if (Asyncify.exportCallStack.length) {
        const handle = Emval.toHandle(event);
        const callStack = Asyncify.exportCallStack;
        const trampolineRunning = Fibers.trampolineRunning;
        const stackBase = _emscripten_stack_get_base();
        const stackEnd = _emscripten_stack_get_end();
        Asyncify.exportCallStack = [];
        Fibers.trampolineRunning = false;
        try {
          dispatch(pointer_bytes === 8 ? BigInt(handle) : handle);
          // Asyncify.doRewind consumes ExitStatus; the suspended caller
          // must not resume after another fiber exits.
          if (ABORT) throw new ExitStatus(EXITSTATUS);
        } catch (error) {
          // ExitStatus can escape from another fiber while this callback
          // is parked. Outer invoke wrappers restore the caller's SP.
          _emscripten_stack_set_limits(stackBase, stackEnd);
          if (typeof ___set_stack_limits === 'function') {
            ___set_stack_limits(stackBase, stackEnd);
          }
          throw error;
        } finally {
          Asyncify.exportCallStack = callStack;
          Fibers.trampolineRunning = trampolineRunning;
        }
        return event.result;
      }
      // With no enclosing Go-to-JS call, run the callback on this realm.
      // A suspended callback returns undefined and resumes asynchronously.
      const handle = Emval.toHandle(event);
      dispatch(pointer_bytes === 8 ? BigInt(handle) : handle);
      return event.result;
    };
  },

  llgo_emval_install_invoke_js__deps: [
    '$Emval', '$getWasmTableEntry', '$Asyncify', '$Fibers', '$ExitStatus',
    'emscripten_stack_get_base', 'emscripten_stack_get_end', 'emscripten_stack_set_limits',
  ],
  llgo_emval_install_invoke_js(pending_flag, callback, pointer_bytes) {
    // Reinstalling would drop queued host events. Keep the first bridge for
    // the life of the module.
    if (Module['_llgo_invoke']) {
      return;
    }
    const pending = [];
    const pendingFlag = Number(pending_flag);
    const dispatch = Asyncify.instrumentFunction(getWasmTableEntry(Number(callback)));
    Module['llgoWasmPendingInvokes'] = pending;
    Module['_llgo_invoke'] = function(event) {
      if (Asyncify.exportCallStack.length) {
        const handle = Emval.toHandle(event);
        // Give reentrant Go its own unwind boundary. Replaying the
        // enclosing JS call would repeat arbitrary host side effects.
        const callStack = Asyncify.exportCallStack;
        const trampolineRunning = Fibers.trampolineRunning;
        const stackBase = _emscripten_stack_get_base();
        const stackEnd = _emscripten_stack_get_end();
        Asyncify.exportCallStack = [];
        Fibers.trampolineRunning = false;
        try {
          dispatch(pointer_bytes === 8 ? BigInt(handle) : handle);
          // Asyncify.doRewind consumes ExitStatus; the suspended caller
          // must not resume after another fiber exits.
          if (ABORT) throw new ExitStatus(EXITSTATUS);
        } catch (error) {
          // ExitStatus can escape from another fiber while this callback
          // is parked. Outer invoke wrappers restore the caller's SP.
          _emscripten_stack_set_limits(stackBase, stackEnd);
          if (typeof ___set_stack_limits === 'function') {
            ___set_stack_limits(stackBase, stackEnd);
          }
          throw error;
        } finally {
          Asyncify.exportCallStack = callStack;
          Fibers.trampolineRunning = trampolineRunning;
        }
        return event.result;
      }
      pending.push(event);
      HEAPU8[pendingFlag] = 1;
      const state = Module['llgoWasmHostWait'];
      if (state !== undefined && state.wake !== undefined) {
        const wake = state.wake;
        delete state.wake;
        // No compiled frames are active. Resume Go before returning the
        // callback result to the event's JavaScript caller.
        wake();
      }
      return event.result;
    };
  },

  // Go strings carry a byte length and may contain embedded NUL characters.
  llgo_emval_string_bytes__deps: ['$Emval', '$UTF8ToString'],
  llgo_emval_string_bytes(str, length, pointer_bytes) {
    const handle = Emval.toHandle(UTF8ToString(Number(str), Number(length), true));
    return pointer_bytes === 8 ? BigInt(handle) : handle;
  },

  llgo_emval_length__deps: ['$Emval'],
  llgo_emval_length(object) {
    const length = parseInt(Emval.toValue(Number(object) || 2).length);
    // wasm_exec.js writes non-finite results through setInt64, which produces
    // zero. Normalize here before Go converts the result to int.
    return Number.isFinite(length) ? length : 0;
  },

  // JavaScript throws cannot be caught by C++ catch(val). Match Go's
  // syscall/js bridge by returning the original thrown value plus an error bit.
  llgo_emval_try_call__deps: ['$Emval', '$UTF8ToString', '$ExitStatus'],
  llgo_emval_try_call(handle, method, method_length, args, nargs, kind, error, pointer_bytes) {
    const argv = [];
    const slots = pointer_bytes === 8 ? HEAPU64 : HEAPU32;
    const first = Number(args) / pointer_bytes;
    for (let i = 0; i < nargs; i++) {
      argv.push(Emval.toValue(Number(slots[first + i]) || 2));
    }
    let result;
    let failed = 0;
    try {
      const value = Emval.toValue(Number(handle) || 2);
      if (method) {
        const name = UTF8ToString(Number(method), Number(method_length), true);
        result = Reflect.apply(Reflect.get(value, name), value, argv);
      } else if (kind === 1) {
        result = Reflect.construct(value, argv);
      } else {
        result = Reflect.apply(value, undefined, argv);
      }
    } catch (thrown) {
      // Emscripten exit/suspension and native Wasm exceptions carry runtime
      // control flow, not syscall/js errors. Keep them with their owner.
      if (thrown === 'unwind' || thrown instanceof ExitStatus ||
          (typeof WebAssembly.Exception === 'function' && thrown instanceof WebAssembly.Exception)) {
        throw thrown;
      }
      failed = 1;
      result = thrown;
    }
    // A callback may grow memory. Use the current heap view after the call.
    HEAP32[Number(error) / 4] = failed;
    const resultHandle = Emval.toHandle(result);
    // EM_VAL is a C pointer even though Emval's JS table uses numeric handles.
    return pointer_bytes === 8 ? BigInt(resultHandle) : resultHandle;
  },

  // Keep the heap view and the JavaScript copy in one host call. Returning a
  // typed_memory_view to Go is unsafe here: preparing a later emval call may grow
  // Wasm memory and detach that view's ArrayBuffer before TypedArray.set runs.
  llgo_emval_copy_bytes__deps: ['$Emval'],
  llgo_emval_copy_bytes(data, length, handle, to_go) {
    const value = Emval.toValue(Number(handle) || 2);
    if (!(value instanceof Uint8Array || value instanceof Uint8ClampedArray)) {
      return -1;
    }
    const address = Number(data);
    const count = Math.min(Number(length), value.length);
    if (to_go) {
      HEAPU8.set(value.subarray(0, count), address);
    } else {
      value.set(HEAPU8.subarray(address, address + count));
    }
    return count;
  },
});
