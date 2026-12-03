import assert from "node:assert/strict";
import fs from "node:fs";
import { pathToFileURL } from "node:url";

import { runEmscriptenModule } from "../../targets/emscripten-exit-status.mjs";

const errors = [
  "ENOSPC", "EPIPE", "ENOLINK", "EADDRNOTAVAIL",
  "constructor", "__proto__", "ELLGOUNKNOWN", undefined, "EINTR",
];
const writes = [];
function write(fd, buf) {
  assert.equal(fd, 1);
  const i = writes.push(Buffer.from(buf).toString()) - 1;
  if (i < errors.length) {
    throw Object.assign(new Error("fixture host write failure"), { code: errors[i] });
  }
  return buf.length;
}

const [artifact, mode] = process.argv.slice(2);
let syncCalls = 0;
if (mode === "sync") {
  globalThis.fs = { writeSync: write };
} else {
  globalThis.fs = {
    write(fd, buf, offset, length, position, callback) {
      assert.equal(position, null);
      assert.equal(offset, 0);
      assert.equal(length, buf.length);
      let err, n;
      try {
        n = write(fd, buf);
      } catch (error) {
        err = error;
      }
      // Cover both a callback completed inline and a callback completed after
      // the Wasm invocation has suspended.
      if (writes.length % 2 === 0) {
        callback(err, n);
      } else {
        setImmediate(callback, err, n);
      }
    },
  };
  if (mode === "mixed") {
    globalThis.fs = {
      ...fs,
      ...globalThis.fs,
      writeSync(fd, buf) {
        syncCalls++;
        return fs.writeSync(fd, buf);
      },
    };
  }
}

const factory = (await import(pathToFileURL(artifact))).default;
await runEmscriptenModule(factory, {
  print: line => assert.fail(`unexpected Module.print(${JSON.stringify(line)})`),
  printErr: line => assert.fail(line),
});
process.on("beforeExit", () => {
  assert.equal(syncCalls, 0);
  assert.deepEqual(writes, [...Array(8).fill("payload\n"), "after-eintr\n", "after-eintr\n"]);
});
