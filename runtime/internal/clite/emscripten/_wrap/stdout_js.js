// Demand-driven byte-exact stdout writer for single-worker Emscripten builds
// whose os.Stdout and syscall descriptor table are unobserved.
// Emscripten's no-filesystem fd_write routes through printChar, which treats
// NUL (0x00) as a line terminator; writing directly to globalThis.fs.writeSync
// (Node / host FS) or a streaming TextDecoder that splits only on '\n' (browser)
// preserves exact byte semantics without pulling in wasm_fs.js or embind.
addToLibrary({
  $llgoStdoutState__internal: true,
  $llgoStdoutState: null,
  $llgoStdoutFlush__internal: true,
  $llgoStdoutFlush__deps: ['$llgoStdoutState'],
  $llgoStdoutFlush: () => {
    var st = llgoStdoutState;
    if (!st) return;
    if (st.decoder) {
      try {
        st.pending += st.decoder.decode();
      } catch (_) {}
    }
    if (st.pending) {
      out(st.pending);
      st.pending = '';
    }
  },

  llgo_emscripten_stdout_write__deps: ['$llgoStdoutState', '$llgoStdoutFlush'],
  llgo_emscripten_stdout_write__postset: () => addAtExit('llgoStdoutFlush()'),
  llgo_emscripten_stdout_write: (data, size, written) => {
    var start = Number(data);
    var count = size >>> 0;
    var outPtr = Number(written);
    var bytes = HEAPU8.subarray(start, start + count);
    var hostFS = typeof globalThis != 'undefined' ? globalThis['fs'] : null;
    if (hostFS && typeof hostFS['writeSync'] == 'function') {
      if (typeof SharedArrayBuffer != 'undefined' && bytes.buffer instanceof SharedArrayBuffer) {
        bytes = bytes.slice();
      }
      try {
        var n = hostFS['writeSync'](1, bytes);
        {{{ makeSetValue('outPtr', 0, 'n', 'i32') }}};
        return 0;
      } catch (e) {
        {{{ makeSetValue('outPtr', 0, '0', 'i32') }}};
        var code = e && e['code'];
        if (code == 'EAGAIN') return 6;
        if (code == 'EBADF') return 8;
        if (code == 'EINTR') return 27;
        if (code == 'EINVAL') return 28;
        if (code == 'EIO') return 29;
        if (code == 'ENOSYS') return 52;
        if (code == 'EPIPE') return 64;
        return 29;
      }
    }
    var st = llgoStdoutState;
    if (!st) {
      st = llgoStdoutState = {
        decoder: typeof TextDecoder == 'function' ? new TextDecoder('utf-8') : null,
        pending: '',
      };
    }
    var chunk = bytes;
    if (typeof SharedArrayBuffer != 'undefined' && chunk.buffer instanceof SharedArrayBuffer) {
      chunk = chunk.slice();
    }
    var text;
    if (st.decoder) {
      text = st.decoder.decode(chunk, { stream: true });
    } else {
      text = '';
      for (var i = 0; i < chunk.length; i++) text += String.fromCharCode(chunk[i] & 0xff);
    }
    st.pending += text;
    if (text.indexOf('\n') != -1) {
      var nl = st.pending.lastIndexOf('\n');
      var complete = st.pending.substring(0, nl);
      st.pending = st.pending.substring(nl + 1);
      var lines = complete.split('\n');
      for (var j = 0; j < lines.length; j++) out(lines[j]);
    } else if (st.pending.length >= 65536) {
      out(st.pending);
      st.pending = '';
    }
    {{{ makeSetValue('outPtr', 0, 'count', 'i32') }}};
    return 0;
  },
});
