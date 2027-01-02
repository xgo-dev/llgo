# LLGo debugger contract

`schema_v1.json` is shared by LLDB, GDB, and portable debugger frontends.
Schema version 1 describes the 16-byte record; runtime layout version 4
describes the stackless coroutine runtime (`internal/abi.Type`, Go 1.24+
SwissMap `internal/runtime/maps.Map`, `runtime.rtChan`, 232-byte `runtime.g`
with explicit `role` and `execKind` fields, and `runtime.rtAllGPtr`/`runtime.rtAllGLen`). Runtime layout changes require a
new version even when the record encoding stays unchanged.

Native debug builds expose `__llgo_debugger_abi_v1`. A legacy marker symbol
alone cannot authorize runtime layout presentation. Adapters require a valid
structured record with matching pointer size and byte order. An unknown
version, malformed record, or missing schema disables runtime presentation
while preserving ordinary debugger commands.

Bytes 12 and 15 of the 16-byte record are reserved and must be zero.
`NewRecord`, `MarshalBinary`, and `ParseRecord` implement the same encoding
for native targets and the WebAssembly `llgo.debugger` custom section.

## Runtime layout v4 summary

- **String**: `{data *uint8, len int}` (`16` bytes on 64-bit, `8` bytes on 32-bit).
- **Slice**: `{data *T, len int, cap int}` (`24` bytes on 64-bit, `12` bytes on 32-bit).
- **Interface**: `{tab unsafe.Pointer, data unsafe.Pointer}`. For empty
  interfaces (`any` / `interface{}`), `tab` points directly to
  `internal/abi.Type`. For non-empty interfaces, `tab` points to
  `internal/abi.ITab` (`{Inter, Type, Hash, Fun}`).
- **Runtime type (`internal/abi.Type`)**: `48` bytes on 64-bit (`32` bytes on
  32-bit). `Str` is an `int32` `abi.NameOff` resolved relative to the
  descriptor address (supporting direct byte offsets, indirect pointer slot
  tag `1<<29`, and dynamic table tag `1<<30`). `TFlagExtraStar` (`1<<1`)
  indicates a leading `'*'` prefix to strip. `DirectIface` is bit `1<<5` in
  `TFlag` on Go 1.26+ (and in `Kind_` on Go 1.24-1.25).
- **Function / closure**: 1-word `*runtime.rtFuncVal` whose offset-0 word
  holds the target entry PC.
- **Map (SwissMap)**: `*internal/runtime/maps.Map` (`48` bytes on 64-bit, `32`
  bytes on 32-bit). When `dirLen == 0` and `dirPtr != nil`, `dirPtr` points
  directly to a single 8-slot group; otherwise `dirPtr` points to `dirLen`
  `*internal/runtime/maps.table` entries whose `groups` array holds 8-slot
  groups (`ctrl uint64` + 8 interleaved `{key, elem}` slots; `0x80` = empty,
  `0xfe` = deleted, `(ctrl & 0x80) == 0` = occupied).
- **Channel (`runtime.rtChan`)**: `88` bytes on 64-bit (`52` bytes on 32-bit)
  with `qcount`, `buf`, `elemSize`, `cap`, `sendIdx`, `recvIdx`, `closed`,
  `elemHasPtr`, `closedFlag`, `recvq`, and `sendq`.
- **Goroutine (`runtime.g`)**: `232`-byte stackless goroutine on 64-bit
  (`164` bytes on 32-bit). Active goroutines are enumerated from
  `runtime.rtSched.mainG` (when `mainInited != 0`) and the dense pointer table
  `runtime.rtAllGPtr[0:runtime.rtAllGLen]` (backed initially by
  `runtime.rtAllGBoot`). Suspended goroutines expose a stackless coroutine
  frame chain starting at `g.coro.rootFrame` (serialized in `schema_v1.json`
  under the unchanged `root_frame` key at offset `+8` on 64-bit / `+4` on
  32-bit; `runtime.coroFrameHeader`: `child`, `resume`, `state`, `flags`).
