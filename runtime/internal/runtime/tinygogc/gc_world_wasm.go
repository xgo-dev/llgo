//go:build wasm && llgo.wasm.gc.linear

package tinygogc

// Wasm GC targets have no baremetal radio windows: the suspend/resume world
// hooks are structural no-ops (their baremetal counterparts are empirically
// disabled too - see gc_link.go) and collection is never deferred, but the
// gc() fast path references all three, so the wasm side carries its own
// definitions instead of reaching into the baremetal-only gc_link.go.
var gcDeferred bool

func gcWorldSuspend() {}

func gcWorldResume() {}
