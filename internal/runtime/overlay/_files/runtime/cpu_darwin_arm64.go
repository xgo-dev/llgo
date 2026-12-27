//go:build llgo && darwin && arm64 && !freestanding

package runtime

import (
	_ "internal/cpu"
	"unsafe"
)

// Darwin arm64 CPU feature initialization: bridges internal/cpu's sysctlbyname
// hooks directly to Apple libSystem.B.dylib and initializes internal/cpu.ARM64
// flags during runtime.init (before stdlib crypto/bytealg initializers run),
// enabling hardware SHA2/AES/CRC32/ATOMICS instructions.

//go:noescape
//llgo:nonblocking
//go:linkname darwinSysctlbyname C.sysctlbyname
func darwinSysctlbyname(name *byte, oldp unsafe.Pointer, oldlenp *uintptr, newp unsafe.Pointer, newlen uintptr) int32

//go:linkname cpuSysctlbynameInt32 internal/cpu.sysctlbynameInt32
func cpuSysctlbynameInt32(name []byte) (int32, int32) {
	if len(name) == 0 {
		return -1, 0
	}
	var out int32
	outLen := uintptr(unsafe.Sizeof(out))
	ret := darwinSysctlbyname(&name[0], unsafe.Pointer(&out), &outLen, nil, 0)
	return ret, out
}

//go:linkname cpuSysctlbynameBytes internal/cpu.sysctlbynameBytes
func cpuSysctlbynameBytes(name, out []byte) int32 {
	if len(name) == 0 || len(out) == 0 {
		return -1
	}
	outLen := uintptr(len(out))
	return darwinSysctlbyname(&name[0], unsafe.Pointer(&out[0]), &outLen, nil, 0)
}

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
}
