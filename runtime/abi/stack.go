package abi

// SmallStackBufferSize is the shared compiler/runtime contract for caller-owned
// temporary buffers: bytes for slices/strings, rune slots for UTF-8 decoding.
const SmallStackBufferSize = 32

// SelectInlineCases is the number of cases whose poll and lock orders fit
// in the runtime's inline storage.
const SelectInlineCases = 8
