package main

// LLGoFiles compiles fiber_shim.c, the scheduler primitives the esp32s31
// fiber runtime expects at link time.
const LLGoFiles = "-I${LLGO_PKG_DIR} : fiber_shim.c"
