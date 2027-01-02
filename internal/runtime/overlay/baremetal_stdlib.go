package overlay

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/xgo-dev/llgo/target"
)

// addBareMetalStdlibOverlays adds minimal GOOS="none" stdlib overlays under
// cfg.GOROOT/src when targeting bare-metal embedded boards. Standard Go's
// GOROOT has no GOOS="none" files for internal/goos, syscall, time, or os (and
// omits non-standard bare-metal GOARCH definitions such as riscv32/avr); these
// compact overlays let unmodified stdlib packages (fmt, reflect, sync,
// encoding/json, time, etc.) compile and link across Go 1.24+ with minimal
// Flash/RAM footprint and zero GOROOT source patches.
func addBareMetalStdlibOverlays(ov map[string][]byte, goroot string, spec *target.Spec, goMinor int) {
	addBareMetalGOOSOverlay(ov, goroot)
	addBareMetalGOARCHOverlay(ov, goroot, spec)
	addBareMetalCPUOverlay(ov, goroot, spec)
	addBareMetalAtomicOverlay(ov, goroot)
	addBareMetalSyncAtomicOverlay(ov, goroot)
	addBareMetalMapsOverlay(ov, goroot, goMinor)
	addBareMetalSyscallOverlay(ov, goroot)
	addBareMetalTimeOverlay(ov, goroot)
	addBareMetalOSOverlay(ov, goroot)
}

// addBareMetalGOARCHOverlay synthesizes missing internal/goarch files for
// bare-metal architectures absent from GOROOT (such as GOARCH="riscv32",
// GOARCH="riscv" lacking goarch_riscv.go, or GOARCH="avr").
func addBareMetalGOARCHOverlay(ov map[string][]byte, goroot string, spec *target.Spec) {
	if spec == nil {
		return
	}
	arch := strings.TrimSpace(spec.GOARCH)
	if arch == "" {
		return
	}
	goarchDir := filepath.Join(goroot, "src", "internal", "goarch")
	if _, err := os.Stat(goarchDir); err != nil {
		return
	}

	if _, err := os.Stat(filepath.Join(goarchDir, "zgoarch_"+arch+".go")); err != nil {
		if raw, rerr := os.ReadFile(filepath.Join(goarchDir, "zgoarch_arm.go")); rerr == nil {
			src := string(stripLeadingBuildTag(raw))
			src = strings.ReplaceAll(src, "`arm`", "`"+arch+"`")
			src = strings.ReplaceAll(src, `"arm"`, `"`+arch+`"`)
			src = strings.ReplaceAll(src, "= 1", "= 0")
			if arch == "riscv32" {
				src = strings.Replace(src, "const IsRiscv = 0", "const IsRiscv = 1", 1)
			}
			ov[filepath.Join(goarchDir, "llgo_overlay_zgoarch_"+arch+".go")] = []byte(src)
		}
	}

	if _, err := os.Stat(filepath.Join(goarchDir, "goarch_"+arch+".go")); err != nil {
		family := "ARM"
		pcQuantum := 4
		minFrame := "PtrSize"
		switch arch {
		case "riscv", "riscv32":
			family = "RISCV64"
			pcQuantum = 2
			if arch == "riscv32" {
				minFrame = "8"
			}
		case "xtensa":
			// Xtensa instructions are variable-width and have no fixed
			// minimum frame; keep the values validated by ESP builds.
			family = "ARM"
			pcQuantum = 1
			minFrame = "0"
		case "avr":
			family = "ARM"
			pcQuantum = 2
			minFrame = "0"
		}
		src := fmt.Sprintf(`package goarch

const (
	_ArchFamily          = %s
	_DefaultPhysPageSize = 4096
	_PCQuantum           = %d
	_MinFrameSize        = %s
	_StackAlign          = PtrSize
)
`, family, pcQuantum, minFrame)
		ov[filepath.Join(goarchDir, "llgo_overlay_goarch_"+arch+".go")] = []byte(src)
	}
}

// addBareMetalCPUOverlay supplies CacheLinePadSize and doinit() for bare-metal
// GOARCH values absent from GOROOT/src/internal/cpu (such as riscv32, riscv, avr).
func addBareMetalCPUOverlay(ov map[string][]byte, goroot string, spec *target.Spec) {
	if spec == nil {
		return
	}
	arch := strings.TrimSpace(spec.GOARCH)
	switch arch {
	case "", "386", "amd64", "arm", "arm64", "loong64", "mips", "mipsle",
		"mips64", "mips64le", "ppc64", "ppc64le", "riscv64", "s390x", "wasm":
		return
	}
	// Suppress Plan 9 stub/test .s files in stdlib packages so bare-metal
	// GOARCH values unsupported by plan9asm (riscv32, riscv, avr) do not
	// invoke the Plan 9 assembler on empty linker-permission or test stubs.
	for _, relDir := range []string{
		"internal/abi",
		"internal/cpu",
		"internal/reflectlite",
		"internal/runtime/sys",
		"runtime/debug",
		"crypto/internal/boring/bcache",
		"os/signal",
	} {
		dir := filepath.Join(goroot, "src", filepath.FromSlash(relDir))
		if entries, err := os.ReadDir(dir); err == nil {
			for _, ent := range entries {
				if !ent.IsDir() && strings.HasSuffix(ent.Name(), ".s") {
					ov[filepath.Join(dir, ent.Name())] = nil
				}
			}
		}
	}
	// internal/bytealg/compare_generic.go is selected on non-standard GOARCH
	// values (riscv32, riscv, avr) and linknames runtime.cmpstring with a Go
	// string signature that collides with LLGo's runtime.cmpstring. Drop only
	// that linkname directive so bytealg.CompareString stays local.
	cmpGen := filepath.Join(goroot, "src", "internal", "bytealg", "compare_generic.go")
	if raw, err := os.ReadFile(cmpGen); err == nil {
		patched := strings.ReplaceAll(string(raw), "//go:linkname runtime_cmpstring runtime.cmpstring", "// runtime.cmpstring is provided by LLGo runtime")
		ov[cmpGen] = []byte(patched)
	}

	cpuDir := filepath.Join(goroot, "src", "internal", "cpu")
	if _, err := os.Stat(cpuDir); err != nil {
		return
	}
	if _, err := os.Stat(filepath.Join(cpuDir, "cpu_"+arch+".go")); err == nil {
		return
	}
	ov[filepath.Join(cpuDir, "llgo_overlay_cpu_"+arch+".go")] = []byte(`package cpu

const CacheLinePadSize = 32

func doinit() {}
`)
}

func addBareMetalSyncAtomicOverlay(ov map[string][]byte, goroot string) {
	dir := filepath.Join(goroot, "src", "sync", "atomic")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, ent := range entries {
		if !ent.IsDir() && strings.HasSuffix(ent.Name(), ".s") {
			ov[filepath.Join(dir, ent.Name())] = nil
		}
	}
}

func addBareMetalMapsOverlay(ov map[string][]byte, goroot string, goMinor int) {
	dir := filepath.Join(goroot, "src", "internal", "runtime", "maps")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		name := ent.Name()
		if strings.HasSuffix(name, ".go") || strings.HasSuffix(name, ".s") || strings.HasSuffix(name, ".h") {
			ov[filepath.Join(dir, name)] = nil
		}
	}
	// Go 1.24 and 1.25 define abi.SwissMapType; Go 1.26+ renamed it to abi.MapType.
	mapTypeName := "abi.MapType"
	if goMinor < 26 {
		mapTypeName = "abi.SwissMapType"
	}
	ov[filepath.Join(dir, "llgo_overlay_maps_none.go")] = []byte(fmt.Sprintf(bareMetalMapsNoneTmpl, mapTypeName))
}

func addBareMetalAtomicOverlay(ov map[string][]byte, goroot string) {
	dir := filepath.Join(goroot, "src", "internal", "runtime", "atomic")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		name := ent.Name()
		if strings.HasSuffix(name, ".s") ||
			(strings.HasPrefix(name, "atomic_") && strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, "_test.go")) {
			ov[filepath.Join(dir, name)] = nil
		}
	}
	ov[filepath.Join(dir, "llgo_overlay_atomic_none.go")] = []byte(bareMetalAtomicNoneSrc)
}

func addBareMetalSyscallOverlay(ov map[string][]byte, goroot string) {
	dir := filepath.Join(goroot, "src", "syscall")
	if _, err := os.Stat(dir); err != nil {
		return
	}
	ov[filepath.Join(dir, "llgo_overlay_syscall_none.go")] = []byte(bareMetalSyscallNoneSrc)
}

func addBareMetalTimeOverlay(ov map[string][]byte, goroot string) {
	dir := filepath.Join(goroot, "src", "time")
	if _, err := os.Stat(dir); err != nil {
		return
	}
	ov[filepath.Join(dir, "llgo_overlay_time_none.go")] = []byte(bareMetalTimeNoneSrc)
}

const bareMetalAtomicNoneSrc = `package atomic

import "unsafe"

// Bodyless declarations resolved to runtime's LLVM-native atomic_linknames.go
// definitions, avoiding host ARMv7-A/x86/etc. Plan 9 assembly on bare-metal
// targets (e.g. Thumb-only Cortex-M3/M0, RV32, AVR).

func Load(ptr *uint32) uint32
func Loadp(ptr unsafe.Pointer) unsafe.Pointer
func LoadAcq(ptr *uint32) uint32
func LoadAcq64(ptr *uint64) uint64
func LoadAcquintptr(ptr *uintptr) uintptr
func Load8(ptr *uint8) uint8
func Load64(ptr *uint64) uint64
func Store(ptr *uint32, val uint32)
func StoreRel(ptr *uint32, val uint32)
func StoreRel64(ptr *uint64, val uint64)
func StoreReluintptr(ptr *uintptr, val uintptr)
func Store8(ptr *uint8, val uint8)
func Store64(ptr *uint64, val uint64)
func StorepNoWB(ptr unsafe.Pointer, val unsafe.Pointer)
func Xadd(ptr *uint32, delta int32) uint32
func Xadd64(ptr *uint64, delta int64) uint64
func Xadduintptr(ptr *uintptr, delta uintptr) uintptr
func Xchg(ptr *uint32, new uint32) uint32
func Xchg8(ptr *uint8, new uint8) uint8
func Xchg64(ptr *uint64, new uint64) uint64
func Xchguintptr(ptr *uintptr, new uintptr) uintptr
func Cas64(ptr *uint64, old, new uint64) bool
func CasRel(ptr *uint32, old, new uint32) bool
func And8(ptr *uint8, val uint8)
func Or8(ptr *uint8, val uint8)
func And(ptr *uint32, val uint32)
func Or(ptr *uint32, val uint32)
func And32(ptr *uint32, val uint32) uint32
func Or32(ptr *uint32, val uint32) uint32
func And64(ptr *uint64, val uint64) uint64
func Or64(ptr *uint64, val uint64) uint64
func Anduintptr(ptr *uintptr, val uintptr) uintptr
func Oruintptr(ptr *uintptr, val uintptr) uintptr
`

const bareMetalMapsNoneTmpl = `package maps

import (
	"internal/abi"
	"unsafe"
)

// Freestanding bare-metal map bridge aligning reflect's internal/runtime/maps
// references with runtime's compact fsMap/fsMapIter (zero SwissMap code bloat
// and zero duplicate runtime.mapaccess* symbol conflicts).
type Map struct{}

type Iter struct {
	key    unsafe.Pointer
	elem   unsafe.Pointer
	typ    unsafe.Pointer
	m      *Map
	idx    int
	inited bool
}

func bmIterNext(it unsafe.Pointer)

func (it *Iter) Init(typ *%s, m *Map) {
	it.key = nil
	it.elem = nil
	it.typ = unsafe.Pointer(typ)
	it.m = m
	it.idx = -1
	it.inited = true
}

func (it *Iter) Initialized() bool    { return it.inited }
func (it *Iter) Map() *Map            { return it.m }
func (it *Iter) Key() unsafe.Pointer  { return it.key }
func (it *Iter) Elem() unsafe.Pointer { return it.elem }
func (it *Iter) Next()                { bmIterNext(unsafe.Pointer(it)) }
`

const bareMetalSyscallNoneSrc = `package syscall

import (
	"errors"
	"internal/oserror"
	"unsafe"
)

type Timespec struct {
	Sec  int64
	Nsec int64
}

type Timeval struct {
	Sec  int64
	Usec int64
}

type Errno uintptr

const (
	EPERM     Errno = 1
	ENOENT    Errno = 2
	EINTR     Errno = 4
	EIO       Errno = 5
	EBADF     Errno = 9
	EAGAIN    Errno = 11
	ENOMEM    Errno = 12
	EACCES    Errno = 13
	EEXIST    Errno = 17
	EXDEV     Errno = 18
	ENODEV    Errno = 19
	ENOTDIR   Errno = 20
	EISDIR    Errno = 21
	EINVAL    Errno = 22
	EMFILE    Errno = 24
	ENOTTY    Errno = 25
	EPIPE     Errno = 32
	ERANGE    Errno = 34
	ENOSYS    Errno = 38
	ENOTEMPTY Errno = 39
	ETIMEDOUT Errno = 110

	// Extended bare-metal/Linux errno values used by the lwIP net bridge and
	// timing/process stubs. Numbers follow Linux for consistency with newlib.
	EBUSY           Errno = 16
	ESRCH           Errno = 3
	ENFILE          Errno = 23
	ESPIPE          Errno = 29
	EROFS           Errno = 30
	ENAMETOOLONG    Errno = 36
	ELOOP           Errno = 40
	EPROTONOSUPPORT Errno = 93
	ENOTSUP         Errno = 95
	EOPNOTSUPP      Errno = 95
	EAFNOSUPPORT    Errno = 97
	EADDRNOTAVAIL   Errno = 99
	ECONNRESET      Errno = 104
	ENOBUFS         Errno = 105
	ESHUTDOWN       Errno = 108
	ECONNREFUSED    Errno = 111
	EADDRINUSE      Errno = 112
	ECONNABORTED    Errno = 113
	ENETUNREACH     Errno = 114
	EHOSTUNREACH    Errno = 118
	EINPROGRESS     Errno = 119
	EALREADY        Errno = 120
	EISCONN         Errno = 127
	ENOTCONN        Errno = 128
	EWOULDBLOCK     Errno = EAGAIN
	EWINDOWS        Errno = 10000
)

func (e Errno) Error() string {
	switch e {
	case EPERM:
		return "operation not permitted"
	case ENOENT:
		return "no such file or directory"
	case EINTR:
		return "interrupted system call"
	case EIO:
		return "input/output error"
	case EBADF:
		return "bad file descriptor"
	case EAGAIN:
		return "resource temporarily unavailable"
	case ENOMEM:
		return "cannot allocate memory"
	case EACCES:
		return "permission denied"
	case EEXIST:
		return "file exists"
	case ENOTDIR:
		return "not a directory"
	case EISDIR:
		return "is a directory"
	case EINVAL:
		return "invalid argument"
	case EMFILE:
		return "too many open files"
	case EPIPE:
		return "broken pipe"
	case ENOSYS:
		return "function not implemented"
	case ENOTEMPTY:
		return "directory not empty"
	case ETIMEDOUT:
		return "connection timed out"
	default:
		return "errno"
	}
}

func (e Errno) Is(target error) bool {
	switch target {
	case oserror.ErrPermission:
		return e == EACCES || e == EPERM
	case oserror.ErrExist:
		return e == EEXIST || e == ENOTEMPTY
	case oserror.ErrNotExist:
		return e == ENOENT
	case errors.ErrUnsupported:
		return e == ENOSYS
	}
	return false
}

func (e Errno) Temporary() bool {
	return e == EINTR || e == EMFILE || e.Timeout()
}

func (e Errno) Timeout() bool {
	return e == EAGAIN || e == ETIMEDOUT
}

// Socket address types and constants used by the bare-metal net overlay.
type Sockaddr interface{ sockaddr() }

type SockaddrInet4 struct {
	Port int
	Addr [4]byte
}

func (sa *SockaddrInet4) sockaddr() {}

type SockaddrInet6 struct {
	Port   int
	Addr   [16]byte
	ZoneId uint32
}

func (sa *SockaddrInet6) sockaddr() {}

type SockaddrUnix struct{ Name string }

func (sa *SockaddrUnix) sockaddr() {}

const (
	AF_UNIX        = 1
	AF_INET        = 2
	AF_INET6       = 10
	SOCK_STREAM    = 1
	SOCK_DGRAM     = 2
	SOCK_RAW       = 3
	SOCK_SEQPACKET = 5
	SHUT_RD        = 0
	SHUT_WR        = 1
	SHUT_RDWR      = 2
	IPPROTO_TCP    = 6
	IPPROTO_UDP    = 17
)

type Signal int

const (
	SIGINT  Signal = 2
	SIGKILL Signal = 9
	SIGPIPE Signal = 13
	SIGTERM Signal = 15
)

func (s Signal) Signal() {}

func (s Signal) String() string {
	switch s {
	case SIGINT:
		return "interrupt"
	case SIGKILL:
		return "killed"
	case SIGPIPE:
		return "broken pipe"
	case SIGTERM:
		return "terminated"
	default:
		return "signal"
	}
}

const (
	Stdin  = 0
	Stdout = 1
	Stderr = 2

	O_RDONLY = 0x0
	O_WRONLY = 0x1
	O_RDWR   = 0x2
	O_CREAT  = 0x40
	O_EXCL   = 0x80
	O_TRUNC  = 0x200
	O_APPEND = 0x400
	O_SYNC   = 0x101000

	SEEK_SET = 0
	SEEK_CUR = 1
	SEEK_END = 2
)

type WaitStatus uint32

func (w WaitStatus) Exited() bool    { return true }
func (w WaitStatus) ExitStatus() int { return int(w) }

type Rusage struct{}
type Stat_t struct {
	Size int64
	Mode uint32
}
type SysProcAttr struct{}
type ProcAttr struct {
	Dir   string
	Env   []string
	Files []uintptr
	Sys   *SysProcAttr
}

func bmWriteFD(fd uintptr, p unsafe.Pointer, n int32) int32

func Write(fd int, p []byte) (int, error) {
	if fd != Stdout && fd != Stderr {
		return 0, ENOSYS
	}
	if len(p) == 0 {
		return 0, nil
	}
	n := bmWriteFD(uintptr(fd), unsafe.Pointer(&p[0]), int32(len(p)))
	if n < 0 {
		return 0, EIO
	}
	return int(n), nil
}

func Read(fd int, p []byte) (int, error)                   { _, _ = fd, p; return 0, ENOSYS }
func Open(path string, mode int, perm uint32) (int, error) { _, _, _ = path, mode, perm; return -1, ENOSYS }
func Close(fd int) error                                   { _ = fd; return ENOSYS }
func Seek(fd int, offset int64, whence int) (int64, error) { _, _, _ = fd, offset, whence; return 0, ENOSYS }
func Stat(path string, st *Stat_t) error                   { _, _ = path, st; return ENOSYS }
func Lstat(path string, st *Stat_t) error                  { _, _ = path, st; return ENOSYS }
func Fstat(fd int, st *Stat_t) error                       { _, _ = fd, st; return ENOSYS }
func Unlink(path string) error                             { _ = path; return ENOSYS }
func Mkdir(path string, mode uint32) error                 { _, _ = path, mode; return ENOSYS }
func Rmdir(path string) error                              { _ = path; return ENOSYS }
func Rename(from, to string) error                         { _, _ = from, to; return ENOSYS }
func Chdir(path string) error                              { _ = path; return ENOSYS }
func Getwd() (string, error)                               { return "", ENOSYS }
func Getpid() int                                          { return 1 }
func Getppid() int                                         { return 0 }
func Getuid() int                                          { return 0 }
func Geteuid() int                                         { return 0 }
func Getgid() int                                          { return 0 }
func Getegid() int                                         { return 0 }
func Getgroups() ([]int, error)                            { return nil, ENOSYS }
func Kill(pid int, sig Signal) error                       { _, _ = pid, sig; return ENOSYS }
func Getenv(key string) (string, bool)                     { _ = key; return "", false }
func Setenv(key, value string) error                       { _, _ = key, value; return ENOSYS }
func Unsetenv(key string) error                            { _ = key; return ENOSYS }
func Clearenv()                                            {}
func Environ() []string                                    { return nil }
`

const bareMetalTimeNoneSrc = `package time

import "syscall"

var platformZoneSources = []string{}

func initLocal() {
	localLoc.name = "UTC"
}

func interrupt() {}

func open(name string) (uintptr, error) {
	_ = name
	return 0, syscall.ENOSYS
}

func read(fd uintptr, buf []byte) (int, error) {
	_, _ = fd, buf
	return 0, syscall.ENOSYS
}

func closefd(fd uintptr) {
	_ = fd
}

func preadn(fd uintptr, buf []byte, off int) error {
	_, _, _ = fd, buf, off
	return syscall.ENOSYS
}
`
