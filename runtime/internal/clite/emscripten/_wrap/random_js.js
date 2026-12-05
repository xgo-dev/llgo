// Copyright (c) 2026 The XGo Authors (xgo.dev). All rights reserved.
// Use of this source code is governed by the Apache License 2.0.

addToLibrary({
  $llgoRandomFill: (view, fill) => {
    // Web Crypto rejects views backed by resizable or shared buffers.
    var copy = view.buffer.resizable || view.buffer.growable ||
      (typeof SharedArrayBuffer !== 'undefined' && view.buffer instanceof SharedArrayBuffer);
    for (var offset = 0; offset < view.length; offset += 65536) {
      // getRandomValues accepts at most 65536 bytes per call.
      var chunk = view.subarray(offset, offset + 65536);
      var bytes = copy ? new Uint8Array(chunk.length) : chunk;
      var errno = fill(bytes);
      if (errno) return errno;
      if (copy) chunk.set(bytes);
    }
    return 0;
  },

  // Preserve Emscripten's host RNG selection and WASI return convention.
  // The libc getentropy call used at LLGo startup reaches this import.
  random_get__deps: ['$llgoRandomFill', '$randomFill'],
  random_get: (buffer, size) => {
    var start = Number(buffer);
    return llgoRandomFill(HEAPU8.subarray(start, start + Number(size)), randomFill);
  },
});
