//go:build llgo && linux && !freestanding

package runtime

import "unsafe"

// Optional weak libc credential and errno hooks on Linux.
// When libc is linked (dynamic builds and CGo binaries), init wires
// syscall.cgo_libc_* so POSIX credential calls synchronize across libc threads
// while pure-Go zero-libc binaries keep zero libc symbol requirements.

//llgo:cdecl
type linuxErrnoLocFn func() *int32

//llgo:cdecl
type linuxSetID1Fn func(uint32) int32

//llgo:cdecl
type linuxSetID2Fn func(uint32, uint32) int32

//llgo:cdecl
type linuxSetID3Fn func(uint32, uint32, uint32) int32

//llgo:cdecl
type linuxSetGroupsFn func(uintptr, unsafe.Pointer) int32

//llgo:cdecl
type linuxCgoArgsetFn func(*rtLinuxCgoArgset)

type rtLinuxCgoArgset struct {
	args   unsafe.Pointer
	retval uintptr
}

//llgointernal:weak
//llgo:nonblocking
//go:linkname linuxWeakErrnoLoc C.__errno_location
func linuxWeakErrnoLoc() *int32

//llgointernal:weak
//llgo:nonblocking
//go:linkname linuxWeakSetuid C.setuid
func linuxWeakSetuid(uid uint32) int32

//llgointernal:weak
//llgo:nonblocking
//go:linkname linuxWeakSeteuid C.seteuid
func linuxWeakSeteuid(euid uint32) int32

//llgointernal:weak
//llgo:nonblocking
//go:linkname linuxWeakSetgid C.setgid
func linuxWeakSetgid(gid uint32) int32

//llgointernal:weak
//llgo:nonblocking
//go:linkname linuxWeakSetegid C.setegid
func linuxWeakSetegid(egid uint32) int32

//llgointernal:weak
//llgo:nonblocking
//go:linkname linuxWeakSetreuid C.setreuid
func linuxWeakSetreuid(ruid, euid uint32) int32

//llgointernal:weak
//llgo:nonblocking
//go:linkname linuxWeakSetregid C.setregid
func linuxWeakSetregid(rgid, egid uint32) int32

//llgointernal:weak
//llgo:nonblocking
//go:linkname linuxWeakSetresuid C.setresuid
func linuxWeakSetresuid(ruid, euid, suid uint32) int32

//llgointernal:weak
//llgo:nonblocking
//go:linkname linuxWeakSetresgid C.setresgid
func linuxWeakSetresgid(rgid, egid, sgid uint32) int32

//go:noescape
//llgointernal:weak
//llgo:nonblocking
//go:linkname linuxWeakSetgroups C.setgroups
func linuxWeakSetgroups(size uintptr, list unsafe.Pointer) int32

var (
	linuxWeakErrnoLocRef  linuxErrnoLocFn  = linuxWeakErrnoLoc
	linuxWeakSetuidRef    linuxSetID1Fn    = linuxWeakSetuid
	linuxWeakSeteuidRef   linuxSetID1Fn    = linuxWeakSeteuid
	linuxWeakSetgidRef    linuxSetID1Fn    = linuxWeakSetgid
	linuxWeakSetegidRef   linuxSetID1Fn    = linuxWeakSetegid
	linuxWeakSetreuidRef  linuxSetID2Fn    = linuxWeakSetreuid
	linuxWeakSetregidRef  linuxSetID2Fn    = linuxWeakSetregid
	linuxWeakSetresuidRef linuxSetID3Fn    = linuxWeakSetresuid
	linuxWeakSetresgidRef linuxSetID3Fn    = linuxWeakSetresgid
	linuxWeakSetgroupsRef linuxSetGroupsFn = linuxWeakSetgroups
)

var (
	linuxCredTokSetuid    byte
	linuxCredTokSeteuid   byte
	linuxCredTokSetgid    byte
	linuxCredTokSetegid   byte
	linuxCredTokSetreuid  byte
	linuxCredTokSetregid  byte
	linuxCredTokSetresuid byte
	linuxCredTokSetresgid byte
	linuxCredTokSetgroups byte
)

//go:linkname syscallCgoLibcSetuid syscall.cgo_libc_setuid
var syscallCgoLibcSetuid unsafe.Pointer

//go:linkname syscallCgoLibcSeteuid syscall.cgo_libc_seteuid
var syscallCgoLibcSeteuid unsafe.Pointer

//go:linkname syscallCgoLibcSetgid syscall.cgo_libc_setgid
var syscallCgoLibcSetgid unsafe.Pointer

//go:linkname syscallCgoLibcSetegid syscall.cgo_libc_setegid
var syscallCgoLibcSetegid unsafe.Pointer

//go:linkname syscallCgoLibcSetreuid syscall.cgo_libc_setreuid
var syscallCgoLibcSetreuid unsafe.Pointer

//go:linkname syscallCgoLibcSetregid syscall.cgo_libc_setregid
var syscallCgoLibcSetregid unsafe.Pointer

//go:linkname syscallCgoLibcSetresuid syscall.cgo_libc_setresuid
var syscallCgoLibcSetresuid unsafe.Pointer

//go:linkname syscallCgoLibcSetresgid syscall.cgo_libc_setresgid
var syscallCgoLibcSetresgid unsafe.Pointer

//go:linkname syscallCgoLibcSetgroups syscall.cgo_libc_setgroups
var syscallCgoLibcSetgroups unsafe.Pointer

func init() {
	if !linuxUsesLibcPthread() {
		return
	}
	if linuxWeakSetuidRef != nil {
		syscallCgoLibcSetuid = unsafe.Pointer(&linuxCredTokSetuid)
	}
	if linuxWeakSeteuidRef != nil {
		syscallCgoLibcSeteuid = unsafe.Pointer(&linuxCredTokSeteuid)
	}
	if linuxWeakSetgidRef != nil {
		syscallCgoLibcSetgid = unsafe.Pointer(&linuxCredTokSetgid)
	}
	if linuxWeakSetegidRef != nil {
		syscallCgoLibcSetegid = unsafe.Pointer(&linuxCredTokSetegid)
	}
	if linuxWeakSetreuidRef != nil {
		syscallCgoLibcSetreuid = unsafe.Pointer(&linuxCredTokSetreuid)
	}
	if linuxWeakSetregidRef != nil {
		syscallCgoLibcSetregid = unsafe.Pointer(&linuxCredTokSetregid)
	}
	if linuxWeakSetresuidRef != nil {
		syscallCgoLibcSetresuid = unsafe.Pointer(&linuxCredTokSetresuid)
	}
	if linuxWeakSetresgidRef != nil {
		syscallCgoLibcSetresgid = unsafe.Pointer(&linuxCredTokSetresgid)
	}
	if linuxWeakSetgroupsRef != nil {
		syscallCgoLibcSetgroups = unsafe.Pointer(&linuxCredTokSetgroups)
	}
}

//go:nosplit
func rtSaveLibcErrno() (int32, bool) {
	if linuxWeakErrnoLocRef == nil {
		return 0, false
	}
	if p := linuxWeakErrnoLoc(); p != nil {
		return *p, true
	}
	return 0, false
}

//go:nosplit
func rtRestoreLibcErrno(val int32) {
	if linuxWeakErrnoLocRef == nil {
		return
	}
	if p := linuxWeakErrnoLoc(); p != nil {
		*p = val
	}
}

//go:nosplit
func linuxCredResult(rc int32) uintptr {
	if rc == 0 {
		return 0
	}
	if errVal, ok := rtSaveLibcErrno(); ok && errVal > 0 {
		return uintptr(errVal)
	}
	return linuxENOTSUP
}

//go:linkname syscallCgoCaller syscall.cgocaller
//go:uintptrescapes
func syscallCgoCaller(fn unsafe.Pointer, args ...uintptr) uintptr {
	if fn == nil {
		return linuxENOTSUP
	}
	switch fn {
	case unsafe.Pointer(&linuxCredTokSetuid):
		if linuxWeakSetuidRef == nil || len(args) < 1 {
			return linuxENOTSUP
		}
		return linuxCredResult(linuxWeakSetuid(uint32(args[0])))
	case unsafe.Pointer(&linuxCredTokSeteuid):
		if linuxWeakSeteuidRef == nil || len(args) < 1 {
			return linuxENOTSUP
		}
		return linuxCredResult(linuxWeakSeteuid(uint32(args[0])))
	case unsafe.Pointer(&linuxCredTokSetgid):
		if linuxWeakSetgidRef == nil || len(args) < 1 {
			return linuxENOTSUP
		}
		return linuxCredResult(linuxWeakSetgid(uint32(args[0])))
	case unsafe.Pointer(&linuxCredTokSetegid):
		if linuxWeakSetegidRef == nil || len(args) < 1 {
			return linuxENOTSUP
		}
		return linuxCredResult(linuxWeakSetegid(uint32(args[0])))
	case unsafe.Pointer(&linuxCredTokSetreuid):
		if linuxWeakSetreuidRef == nil || len(args) < 2 {
			return linuxENOTSUP
		}
		return linuxCredResult(linuxWeakSetreuid(uint32(args[0]), uint32(args[1])))
	case unsafe.Pointer(&linuxCredTokSetregid):
		if linuxWeakSetregidRef == nil || len(args) < 2 {
			return linuxENOTSUP
		}
		return linuxCredResult(linuxWeakSetregid(uint32(args[0]), uint32(args[1])))
	case unsafe.Pointer(&linuxCredTokSetresuid):
		if linuxWeakSetresuidRef == nil || len(args) < 3 {
			return linuxENOTSUP
		}
		return linuxCredResult(linuxWeakSetresuid(uint32(args[0]), uint32(args[1]), uint32(args[2])))
	case unsafe.Pointer(&linuxCredTokSetresgid):
		if linuxWeakSetresgidRef == nil || len(args) < 3 {
			return linuxENOTSUP
		}
		return linuxCredResult(linuxWeakSetresgid(uint32(args[0]), uint32(args[1]), uint32(args[2])))
	case unsafe.Pointer(&linuxCredTokSetgroups):
		if linuxWeakSetgroupsRef == nil || len(args) < 2 {
			return linuxENOTSUP
		}
		return linuxCredResult(linuxWeakSetgroups(args[0], *(*unsafe.Pointer)(unsafe.Pointer(&args[1]))))
	}
	var as rtLinuxCgoArgset
	if len(args) > 0 {
		as.args = unsafe.Pointer(&args[0])
	}
	call := *(*linuxCgoArgsetFn)(unsafe.Pointer(&fn))
	entersyscall()
	call(&as)
	exitsyscall()
	return as.retval
}
