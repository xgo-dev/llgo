// Demand-driven byte-exact stdout writer for single-worker Emscripten builds
// whose os.Stdout and syscall descriptor table are unobserved.
// Emscripten's no-filesystem fd_write routes through printChar, which treats
// NUL (0x00) as a line terminator; writing directly to globalThis.fs.writeSync
// (Node / host FS) or a streaming TextDecoder that splits only on '\n' (browser)
// preserves exact byte semantics without pulling in wasm_fs.js or embind.
// Error codes map directly to Go's js/wasm syscall.Errno constants
// (syscall/tables_js.go) so host write errors such as ENOSPC/EPIPE/EFBIG are
// preserved verbatim.
addToLibrary({
  $llgoStdoutState: null,
  $llgoStdoutErrno: {
    'EPERM': 1, 'ENOENT': 2, 'ESRCH': 3, 'EINTR': 4, 'EIO': 5, 'ENXIO': 6,
    'E2BIG': 7, 'ENOEXEC': 8, 'EBADF': 9, 'ECHILD': 10, 'EAGAIN': 11,
    'EWOULDBLOCK': 11, 'ENOMEM': 12, 'EACCES': 13, 'EFAULT': 14, 'EBUSY': 16,
    'EEXIST': 17, 'EXDEV': 18, 'ENODEV': 19, 'ENOTDIR': 20, 'EISDIR': 21,
    'EINVAL': 22, 'ENFILE': 23, 'EMFILE': 24, 'ENOTTY': 25, 'EFBIG': 27,
    'ENOSPC': 28, 'ESPIPE': 29, 'EROFS': 30, 'EMLINK': 31, 'EPIPE': 32,
    'EDOM': 33, 'ERANGE': 34, 'EDEADLK': 35, 'EDEADLOCK': 35,
    'ENAMETOOLONG': 36, 'ENOLCK': 37, 'ENOSYS': 38, 'ENOTEMPTY': 39,
    'ELOOP': 40, 'ENOMSG': 42, 'EIDRM': 43, 'EPROTO': 71, 'EBADMSG': 74,
    'EOVERFLOW': 75, 'EBADFD': 77, 'EILSEQ': 84, 'ENOTSOCK': 88,
    'EDESTADDRREQ': 89, 'EMSGSIZE': 90, 'EOPNOTSUPP': 95, 'ENOTSUP': 95,
    'ENETDOWN': 100, 'ENETUNREACH': 101, 'ENETRESET': 102, 'ECONNABORTED': 103,
    'ECONNRESET': 104, 'ENOBUFS': 105, 'EISCONN': 106, 'ENOTCONN': 107,
    'ESHUTDOWN': 108, 'ETIMEDOUT': 110, 'ECONNREFUSED': 111, 'EHOSTDOWN': 112,
    'EHOSTUNREACH': 113, 'EALREADY': 114, 'EINPROGRESS': 115, 'ESTALE': 116,
    'EDQUOT': 122, 'ENOMEDIUM': 123, 'ECANCELED': 125,
  },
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

  llgo_emscripten_stdout_write__deps: ['$llgoStdoutState', '$llgoStdoutFlush', '$llgoStdoutErrno'],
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
        // Accept only own table entries so inherited names such as
        // 'constructor' or 'toString' fall back to EIO.
        if (typeof code == 'string' && Object.prototype.hasOwnProperty.call(llgoStdoutErrno, code)) {
          return llgoStdoutErrno[code];
        }
        return 5;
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
