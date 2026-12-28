//go:build llgo && !(embedded && sched_none) && !baremetal && !embedded && (!wasm || llgo.wasm.workers)

package runtime

const rtMaxP = 64
