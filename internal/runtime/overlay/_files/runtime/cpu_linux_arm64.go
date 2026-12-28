//go:build llgo && linux && arm64 && !freestanding

package runtime

import "internal/cpu"

// Linux arm64 CPU feature initialization: reads AT_HWCAP from /proc/self/auxv
// via linuxEnsureAuxv (zero libc) and invokes internal/cpu.doinit during
// runtime.init so internal/cpu.ARM64 flags (including HasATOMICS/LSE, AES,
// SHA2, CRC32) are populated before stdlib sync/atomic and crypto initializers.

const linuxAtHWCap = 16

//go:linkname cpuDoinit internal/cpu.doinit
func cpuDoinit()

//go:linkname cpuProcessOptions internal/cpu.processOptions
func cpuProcessOptions(env string)

func linuxReadAuxvHWCap() (uint, bool) {
	vec := linuxEnsureAuxv()
	for i := 0; i+1 < len(vec); i += 2 {
		if vec[i] == linuxAtHWCap {
			return uint(vec[i+1]), true
		}
	}
	return 0, false
}

func init() {
	if hwcap, ok := linuxReadAuxvHWCap(); ok {
		cpu.HWCap = hwcap
	}
	cpuDoinit()
	godebugEnsureEnv()
	if godebugEnvVal != "" {
		cpuProcessOptions(godebugEnvVal)
	}
}
