//go:build llgo && (amd64 || 386) && !freestanding

package runtime

import (
	_ "internal/cpu"
	_ "unsafe"
)

// x86 (amd64/386) CPU feature initialization: invokes internal/cpu.doinit and
// internal/cpu.processOptions directly (avoiding the indirect doDerived call
// inside internal/cpu.Initialize so runtime.init stays strictly non-suspending),
// then computes derived x86 flags (HasAVX512) before stdlib/archsimd code runs.

//go:linkname cpuDoinit internal/cpu.doinit
func cpuDoinit()

//go:linkname cpuProcessOptions internal/cpu.processOptions
func cpuProcessOptions(env string)

func init() {
	cpuDoinit()
	godebugEnsureEnv()
	if godebugEnvVal != "" {
		cpuProcessOptions(godebugEnvVal)
	}
	cpuInitDerivedX86()
}
