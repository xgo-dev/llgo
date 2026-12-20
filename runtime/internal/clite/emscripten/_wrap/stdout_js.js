// Demand-driven byte-exact stdout writer for single-worker Emscripten builds
// whose os.Stdout and syscall descriptor table are unobserved.
// Emscripten's no-filesystem fd_write routes through printChar, which treats
// NUL (0x00) as a line terminator; writing through the host FS or a streaming
// TextDecoder that splits only on '\n' (browser)
// preserves exact byte semantics without pulling in wasm_fs.js or embind.
// Error codes map directly to Go's js/wasm syscall.Errno constants
// (syscall/tables_js.go) so host write errors such as ENOSPC/EPIPE/EFBIG are
// preserved verbatim.
addToLibrary({
  $llgoStdoutState: null,
  // Keep this in sync with syscall.errnoByCode (checked against GOROOT).
  $llgoStdoutErrno: {
    'EPERM': 1, 'ENOENT': 2, 'ESRCH': 3, 'EINTR': 4, 'EIO': 5, 'ENXIO': 6,
    'E2BIG': 7, 'ENOEXEC': 8, 'EBADF': 9, 'ECHILD': 10, 'EAGAIN': 11,
    'EWOULDBLOCK': 11, 'ENOMEM': 12, 'EACCES': 13, 'EFAULT': 14,
    'EBUSY': 16, 'EEXIST': 17, 'EXDEV': 18, 'ENODEV': 19, 'ENOTDIR': 20,
    'EISDIR': 21, 'EINVAL': 22, 'ENFILE': 23, 'EMFILE': 24, 'ENOTTY': 25,
    'EFBIG': 27, 'ENOSPC': 28, 'ESPIPE': 29, 'EROFS': 30, 'EMLINK': 31,
    'EPIPE': 32, 'EDOM': 33, 'ERANGE': 34, 'EDEADLK': 35, 'EDEADLOCK': 35,
    'ENAMETOOLONG': 36, 'ENOLCK': 37, 'ENOSYS': 38, 'ENOTEMPTY': 39,
    'ELOOP': 40, 'ENOMSG': 42, 'EIDRM': 43, 'ECHRNG': 44, 'EL2NSYNC': 45,
    'EL3HLT': 46, 'EL3RST': 47, 'ELNRNG': 48, 'EUNATCH': 49, 'ENOCSI': 50,
    'EL2HLT': 51, 'EBADE': 52, 'EBADR': 53, 'EXFULL': 54, 'ENOANO': 55,
    'EBADRQC': 56, 'EBADSLT': 57, 'EBFONT': 59, 'ENOSTR': 60,
    'ENODATA': 61, 'ETIME': 62, 'ENOSR': 63, 'ENONET': 64, 'ENOPKG': 65,
    'EREMOTE': 66, 'ENOLINK': 67, 'EADV': 68, 'ESRMNT': 69, 'ECOMM': 70,
    'EPROTO': 71, 'EMULTIHOP': 72, 'EDOTDOT': 73, 'EBADMSG': 74,
    'EOVERFLOW': 75, 'ENOTUNIQ': 76, 'EBADFD': 77, 'EREMCHG': 78,
    'ELIBACC': 79, 'ELIBBAD': 80, 'ELIBSCN': 81, 'ELIBMAX': 82,
    'ELIBEXEC': 83, 'EILSEQ': 84, 'EUSERS': 87, 'ENOTSOCK': 88,
    'EDESTADDRREQ': 89, 'EMSGSIZE': 90, 'EPROTOTYPE': 91,
    'ENOPROTOOPT': 92, 'EPROTONOSUPPORT': 93, 'ESOCKTNOSUPPORT': 94,
    'ENOTSUP': 95, 'EOPNOTSUPP': 95, 'EPFNOSUPPORT': 96,
    'EAFNOSUPPORT': 97, 'EADDRINUSE': 98, 'EADDRNOTAVAIL': 99,
    'ENETDOWN': 100, 'ENETUNREACH': 101, 'ENETRESET': 102,
    'ECONNABORTED': 103, 'ECONNRESET': 104, 'ENOBUFS': 105, 'EISCONN': 106,
    'ENOTCONN': 107, 'ESHUTDOWN': 108, 'ETOOMANYREFS': 109,
    'ETIMEDOUT': 110, 'ECONNREFUSED': 111, 'EHOSTDOWN': 112,
    'EHOSTUNREACH': 113, 'EALREADY': 114, 'EINPROGRESS': 115,
    'ESTALE': 116, 'EDQUOT': 122, 'ENOMEDIUM': 123, 'ECANCELED': 125,
    'ELBIN': 2048, 'EFTYPE': 2049, 'ENMFILE': 2050, 'EPROCLIM': 2051,
    'ENOSHARE': 2052, 'ECASECLASH': 2053,
  },
  $llgoStdoutErrorCode__deps: ['$llgoStdoutErrno'],
  $llgoStdoutErrorCode: (error) => {
    var code = error && error['code'];
    if (typeof code == 'string' && Object.prototype.hasOwnProperty.call(llgoStdoutErrno, code)) {
      return llgoStdoutErrno[code];
    }
    return 5; // EIO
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

  llgo_emscripten_stdout_write__deps: [
    '$llgoStdoutState', '$llgoStdoutFlush', '$llgoStdoutErrorCode',
#if ASYNCIFY
    '$Asyncify',
#endif
  ],
#if ASYNCIFY
  llgo_emscripten_stdout_write__async: true,
#endif
  llgo_emscripten_stdout_write__postset: () => addAtExit('llgoStdoutFlush()'),
  llgo_emscripten_stdout_write: (data, size, written) => {
    var start = Number(data);
    var count = size >>> 0;
    var outPtr = Number(written);
    var bytes = HEAPU8.subarray(start, start + count);
    var hostFS = globalThis['fs'];
    var result;
#if ASYNCIFY
    if (Asyncify.state === Asyncify.State.Rewinding) {
      result = Asyncify.handleSleep();
    } else if (hostFS && typeof hostFS['write'] == 'function') {
      // Go's js/wasm syscall.Write uses the host's callback-based writer.
      result = Asyncify.handleSleep((wakeUp) => {
        // The callback can run after memory growth or stack unwinding.
        var buf = bytes.slice();
        var complete = false;
        var done = (error, n) => {
          if (complete) return;
          complete = true;
          wakeUp(error == null ? n : -llgoStdoutErrorCode(error));
        };
        try {
          hostFS['write'](1, buf, 0, count, null, done);
        } catch (error) {
          if (complete) throw error;
          done(error);
        }
      });
    } else
#endif
    if (hostFS && typeof hostFS['writeSync'] == 'function') {
      if (typeof SharedArrayBuffer != 'undefined' && bytes.buffer instanceof SharedArrayBuffer) {
        bytes = bytes.slice();
      }
      try {
        result = hostFS['writeSync'](1, bytes);
      } catch (error) {
        result = -llgoStdoutErrorCode(error);
      }
    }
#if ASYNCIFY
    if (Asyncify.state === Asyncify.State.Unwinding) return 0;
#endif
    if (result !== undefined) {
      var n = result < 0 ? 0 : result;
      {{{ makeSetValue('outPtr', 0, 'n', 'i32') }}};
      return result < 0 ? -result : 0;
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
