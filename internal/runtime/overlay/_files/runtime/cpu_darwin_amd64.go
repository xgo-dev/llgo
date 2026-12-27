//go:build llgo && darwin && amd64 && !freestanding

package runtime

import (
	_ "internal/cpu"
	"unsafe"
)

// Darwin amd64 sysctlbyname hooks required by internal/cpu's cpu_x86_darwin.go
// (Rosetta 2 AVX/AVX2 detection via sysctl.proc_translated and kern.osrelease).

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
