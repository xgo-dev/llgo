# Browser filesystem host

Emscripten builds initialize the `syscall/js` filesystem host automatically.
Both Memory32 and Memory64 work with the single-worker scheduler and the bounded
worker pool. Single-worker ES modules built with
`-Oz -lto=full -deadcodedrop -globaldce=false` and default linker settings,
without a source overlay, can import the shared `wasm_fs.js` from the loader
directory. Deploy all files marked `deployment` in the manifest together.
The sidecar is a minified copy of `targets/wasm_fs.js`. The attach API supports
embedding and custom loaders.

Closed executables can omit the Go filesystem bridge and sidecar when they
omit Go startup or when the compiler proves the filesystem snapshot is
unobserved. The second case still runs Go startup. For example, specialized
stdout writes use the host's synchronous or callback-based writer when
provided. In a browser they stream text to `Module.print`. Callback-based
hosts can suspend through Asyncify even when the Go scheduler is omitted.
The loader still exposes the Emscripten `Module.FS` API by default
(`-wasm-fs=full`). Pass `-wasm-fs=auto` to also omit Emscripten's virtual
filesystem (`-sFILESYSTEM=0`) on proven filesystem-free single-worker builds, or
`-wasm-fs=none` to require `-sFILESYSTEM=0` explicitly.

In a browser, Go file operations use the Emscripten runtime thread's `Module.FS`.
Files, file descriptors, and cwd are shared by Go goroutines on different
workers and by C code in the same module. This is Emscripten's virtual
filesystem, normally MEMFS; persistence still requires an application-selected
mount. It is not direct access to the user's host filesystem.

Worker-local Node-shaped methods proxy operations to the runtime thread using
Emscripten's synchronous pthread proxy. Callback values stay in their originating
JS realm. Response buffers are allocated on the requesting worker, because the
browser main thread cannot block on the shared allocator's `Atomics.wait`.
Read/write payloads pass through bounded shared-memory buffers; JSON carries
only metadata. The bridge validates methods and buffer ranges and installs
its worker wrappers once. Read completion copies only the returned bytes into
the caller's requested offset, preserving bytes outside that range.

In the bounded Go scheduler, `syscall/js` uses Go main's worker-zero realm.
Filesystem handles cached in other Go workers' TLS refer to that same realm;
their calls park the calling G and execute on worker zero before entering the
filesystem bridge. The bridge's browser runtime-thread proxy remains necessary
for `Module.FS` and Go/C interoperability.

Node continues using `node:fs`. Its worker `process.cwd/chdir` methods proxy to
the runtime thread so cwd changes are visible across workers. Node's C filesystem
remains Emscripten's virtual filesystem, as before.

`dev/test_wasm_workers.sh` builds and runs the filesystem fixture with both
memory widths and worker counts 1/2 in Node and Chrome. It verifies distinct
scheduler workers, shared files and descriptors, positioned reads, stat after
unlink, ENOENT, cross-worker cwd, GC, and browser Go/C read/write interoperability.
The existing callback and worker tests also verify per-thread bridge installation.
