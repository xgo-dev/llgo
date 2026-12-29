//go:build llgo && baremetal && llgo.baremetal.fiber && !nogc && xtensa

package runtime

// Fiber helper C file for the Xtensa fiber targets.
const fiberLLGoFiles = "; _wrap/context_xtensa.c"
