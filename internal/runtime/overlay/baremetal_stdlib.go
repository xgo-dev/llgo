package overlay

import (
	"os"
	"path/filepath"
	"strings"
)

// addBareMetalStdlibOverlays adds minimal GOOS="none" stdlib overlays under
// cfg.GOROOT/src when targeting bare-metal embedded boards. Standard Go's
// GOROOT has no GOOS="none" files for internal/goos, syscall, time, or os;
// these compact overlays let unmodified stdlib packages (fmt, reflect, sync,
// encoding/json, time, etc.) compile and link across Go 1.24+ with minimal
// Flash/RAM footprint and zero GOROOT source patches.
func addBareMetalStdlibOverlays(ov map[string][]byte, goroot string) {
	addBareMetalGOOSOverlay(ov, goroot)
	addBareMetalAtomicOverlay(ov, goroot)
	addBareMetalSyncAtomicOverlay(ov, goroot)
	addBareMetalMapsOverlay(ov, goroot)
	addBareMetalSyscallOverlay(ov, goroot)
	addBareMetalTimeOverlay(ov, goroot)
	addBareMetalOSOverlay(ov, goroot)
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

func addBareMetalMapsOverlay(ov map[string][]byte, goroot string) {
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
	ov[filepath.Join(dir, "llgo_overlay_maps_none.go")] = []byte(bareMetalMapsNoneSrc)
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

func addBareMetalOSOverlay(ov map[string][]byte, goroot string) {
	dir := filepath.Join(goroot, "src", "os")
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
	ov[filepath.Join(dir, "llgo_overlay_os_none.go")] = []byte(bareMetalOSNoneSrc)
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

const bareMetalMapsNoneSrc = `package maps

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

func (it *Iter) Init(typ *abi.MapType, m *Map) {
	it.key = nil
	it.elem = nil
	it.typ = unsafe.Pointer(typ)
	it.m = m
	it.idx = -1
	it.inited = true
}

func (it *Iter) Initialized() bool { return it.inited }
func (it *Iter) Map() *Map         { return it.m }
func (it *Iter) Key() unsafe.Pointer  { return it.key }
func (it *Iter) Elem() unsafe.Pointer { return it.elem }
func (it *Iter) Next()             { bmIterNext(unsafe.Pointer(it)) }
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

func Read(fd int, p []byte) (int, error)                { _, _ = fd, p; return 0, ENOSYS }
func Open(path string, mode int, perm uint32) (int, error) { _, _, _ = path, mode, perm; return -1, ENOSYS }
func Close(fd int) error                                { _ = fd; return ENOSYS }
func Seek(fd int, offset int64, whence int) (int64, error) { _, _, _ = fd, offset, whence; return 0, ENOSYS }
func Stat(path string, st *Stat_t) error                { _, _ = path, st; return ENOSYS }
func Lstat(path string, st *Stat_t) error               { _, _ = path, st; return ENOSYS }
func Fstat(fd int, st *Stat_t) error                    { _, _ = fd, st; return ENOSYS }
func Unlink(path string) error                          { _ = path; return ENOSYS }
func Mkdir(path string, mode uint32) error              { _, _ = path, mode; return ENOSYS }
func Rmdir(path string) error                           { _ = path; return ENOSYS }
func Rename(from, to string) error                      { _, _ = from, to; return ENOSYS }
func Chdir(path string) error                           { _ = path; return ENOSYS }
func Getwd() (string, error)                            { return "", ENOSYS }
func Getpid() int                                       { return 1 }
func Getppid() int                                      { return 0 }
func Getuid() int                                       { return 0 }
func Geteuid() int                                      { return 0 }
func Getgid() int                                       { return 0 }
func Getegid() int                                      { return 0 }
func Getgroups() ([]int, error)                         { return nil, ENOSYS }
func Kill(pid int, sig Signal) error                    { _, _ = pid, sig; return ENOSYS }
func Getenv(key string) (string, bool)                  { _ = key; return "", false }
func Setenv(key, value string) error                    { _, _ = key, value; return ENOSYS }
func Unsetenv(key string) error                         { _ = key; return ENOSYS }
func Clearenv()                                         {}
func Environ() []string                                 { return nil }
`

const bareMetalTimeNoneSrc = `package time

import "syscall"

var platformZoneSources = []string{}

func initLocal() {
	localLoc.name = "Local"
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

const bareMetalOSNoneSrc = `package os

import (
	"errors"
	"io"
	"io/fs"
	"syscall"
	"time"
)

const (
	O_RDONLY int = syscall.O_RDONLY
	O_WRONLY int = syscall.O_WRONLY
	O_RDWR   int = syscall.O_RDWR
	O_APPEND int = syscall.O_APPEND
	O_CREATE int = syscall.O_CREAT
	O_EXCL   int = syscall.O_EXCL
	O_SYNC   int = syscall.O_SYNC
	O_TRUNC  int = syscall.O_TRUNC

	SEEK_SET int = 0
	SEEK_CUR int = 1
	SEEK_END int = 2

	PathSeparator     = '/'
	PathListSeparator = ':'
	DevNull           = "/dev/null"
)

type (
	FileInfo  = fs.FileInfo
	FileMode  = fs.FileMode
	DirEntry  = fs.DirEntry
	PathError = fs.PathError
)

const (
	ModeDir        = fs.ModeDir
	ModeAppend     = fs.ModeAppend
	ModeExclusive  = fs.ModeExclusive
	ModeTemporary  = fs.ModeTemporary
	ModeSymlink    = fs.ModeSymlink
	ModeDevice     = fs.ModeDevice
	ModeNamedPipe  = fs.ModeNamedPipe
	ModeSocket     = fs.ModeSocket
	ModeSetuid     = fs.ModeSetuid
	ModeSetgid     = fs.ModeSetgid
	ModeCharDevice = fs.ModeCharDevice
	ModeSticky     = fs.ModeSticky
	ModeIrregular  = fs.ModeIrregular
	ModeType       = fs.ModeType
	ModePerm       = fs.ModePerm
)

var (
	ErrInvalid          = fs.ErrInvalid
	ErrPermission       = fs.ErrPermission
	ErrExist            = fs.ErrExist
	ErrNotExist         = fs.ErrNotExist
	ErrClosed           = fs.ErrClosed
	ErrNoDeadline       = errors.New("file type does not support deadline")
	ErrDeadlineExceeded = errors.New("i/o timeout")
	ErrProcessDone      = errors.New("os: process already finished")
)

type SyscallError struct {
	Syscall string
	Err     error
}

func (e *SyscallError) Error() string { return e.Syscall + ": " + e.Err.Error() }
func (e *SyscallError) Unwrap() error { return e.Err }
func (e *SyscallError) Timeout() bool {
	t, ok := e.Err.(interface{ Timeout() bool })
	return ok && t.Timeout()
}

func NewSyscallError(syscall string, err error) error {
	if err == nil {
		return nil
	}
	return &SyscallError{Syscall: syscall, Err: err}
}

type LinkError struct {
	Op  string
	Old string
	New string
	Err error
}

func (e *LinkError) Error() string { return e.Op + " " + e.Old + " " + e.New + ": " + e.Err.Error() }
func (e *LinkError) Unwrap() error { return e.Err }

type Signal interface {
	String() string
	Signal()
}

var (
	Interrupt Signal = syscall.SIGINT
	Kill      Signal = syscall.SIGKILL
)

type File struct {
	fd   uintptr
	name string
}

var (
	Stdin  = NewFile(uintptr(syscall.Stdin), "/dev/stdin")
	Stdout = NewFile(uintptr(syscall.Stdout), "/dev/stdout")
	Stderr = NewFile(uintptr(syscall.Stderr), "/dev/stderr")
	Args   []string
)

func NewFile(fd uintptr, name string) *File {
	return &File{fd: fd, name: name}
}

func (f *File) Name() string {
	if f == nil {
		return ""
	}
	return f.name
}

func (f *File) Fd() uintptr {
	if f == nil {
		return ^uintptr(0)
	}
	return f.fd
}

func (f *File) Write(b []byte) (int, error) {
	if f == nil {
		return 0, ErrInvalid
	}
	if len(b) == 0 {
		return 0, nil
	}
	n, err := syscall.Write(int(f.fd), b)
	if err != nil {
		return n, &PathError{Op: "write", Path: f.name, Err: err}
	}
	if n < len(b) {
		return n, io.ErrShortWrite
	}
	return n, nil
}

func (f *File) WriteString(s string) (int, error) {
	if f == nil {
		return 0, ErrInvalid
	}
	if len(s) == 0 {
		return 0, nil
	}
	return f.Write([]byte(s))
}

func (f *File) Read(b []byte) (int, error) {
	if f == nil {
		return 0, ErrInvalid
	}
	n, err := syscall.Read(int(f.fd), b)
	if err != nil {
		return n, &PathError{Op: "read", Path: f.name, Err: err}
	}
	if n == 0 && len(b) > 0 {
		return 0, io.EOF
	}
	return n, nil
}

func (f *File) Close() error {
	if f == nil {
		return ErrInvalid
	}
	return nil
}

func (f *File) Stat() (FileInfo, error) { return nil, &PathError{Op: "stat", Path: f.Name(), Err: syscall.ENOSYS} }
func (f *File) Sync() error             { return nil }
func (f *File) Seek(offset int64, whence int) (int64, error) {
	_, _ = offset, whence
	return 0, &PathError{Op: "seek", Path: f.Name(), Err: syscall.ENOSYS}
}
func (f *File) Truncate(size int64) error {
	_ = size
	return &PathError{Op: "truncate", Path: f.Name(), Err: syscall.ENOSYS}
}
func (f *File) ReadAt(b []byte, off int64) (int, error) {
	_, _ = b, off
	return 0, &PathError{Op: "read", Path: f.Name(), Err: syscall.ENOSYS}
}
func (f *File) WriteAt(b []byte, off int64) (int, error) {
	_, _ = b, off
	return 0, &PathError{Op: "write", Path: f.Name(), Err: syscall.ENOSYS}
}
func (f *File) Chmod(mode FileMode) error {
	_ = mode
	return &PathError{Op: "chmod", Path: f.Name(), Err: syscall.ENOSYS}
}
func (f *File) Chown(uid, gid int) error {
	_, _ = uid, gid
	return &PathError{Op: "chown", Path: f.Name(), Err: syscall.ENOSYS}
}
func (f *File) SetDeadline(t time.Time) error      { _ = t; return ErrNoDeadline }
func (f *File) SetReadDeadline(t time.Time) error  { _ = t; return ErrNoDeadline }
func (f *File) SetWriteDeadline(t time.Time) error { _ = t; return ErrNoDeadline }

func Exit(code int) { syscall.Exit(code) }

func IsPathSeparator(c uint8) bool { return c == PathSeparator }
func IsExist(err error) bool       { return errors.Is(err, ErrExist) }
func IsNotExist(err error) bool    { return errors.Is(err, ErrNotExist) }
func IsPermission(err error) bool  { return errors.Is(err, ErrPermission) }
func IsTimeout(err error) bool {
	t, ok := err.(interface{ Timeout() bool })
	return ok && t.Timeout()
}

func Open(name string) (*File, error) {
	return OpenFile(name, O_RDONLY, 0)
}

func Create(name string) (*File, error) {
	return OpenFile(name, O_RDWR|O_CREATE|O_TRUNC, 0o666)
}

func OpenFile(name string, flag int, perm FileMode) (*File, error) {
	_, _ = flag, perm
	return nil, &PathError{Op: "open", Path: name, Err: syscall.ENOSYS}
}

func ReadFile(name string) ([]byte, error) {
	return nil, &PathError{Op: "open", Path: name, Err: syscall.ENOSYS}
}

func WriteFile(name string, data []byte, perm FileMode) error {
	_, _ = data, perm
	return &PathError{Op: "open", Path: name, Err: syscall.ENOSYS}
}

func Stat(name string) (FileInfo, error)  { return nil, &PathError{Op: "stat", Path: name, Err: syscall.ENOSYS} }
func Lstat(name string) (FileInfo, error) { return nil, &PathError{Op: "lstat", Path: name, Err: syscall.ENOSYS} }
func Remove(name string) error            { return &PathError{Op: "remove", Path: name, Err: syscall.ENOSYS} }
func RemoveAll(path string) error         { return &PathError{Op: "remove", Path: path, Err: syscall.ENOSYS} }
func Rename(oldpath, newpath string) error {
	return &LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.ENOSYS}
}
func Mkdir(name string, perm FileMode) error {
	_ = perm
	return &PathError{Op: "mkdir", Path: name, Err: syscall.ENOSYS}
}
func MkdirAll(path string, perm FileMode) error {
	_ = perm
	return &PathError{Op: "mkdir", Path: path, Err: syscall.ENOSYS}
}
func Chdir(dir string) error         { return &PathError{Op: "chdir", Path: dir, Err: syscall.ENOSYS} }
func Getwd() (string, error)         { return "", syscall.ENOSYS }
func TempDir() string                { return "/tmp" }
func UserHomeDir() (string, error)   { return "", syscall.ENOSYS }
func UserCacheDir() (string, error)  { return "", syscall.ENOSYS }
func UserConfigDir() (string, error) { return "", syscall.ENOSYS }
func Hostname() (string, error)      { return "", syscall.ENOSYS }
func Getpid() int                    { return syscall.Getpid() }
func Getppid() int                   { return syscall.Getppid() }
func Getuid() int                    { return syscall.Getuid() }
func Geteuid() int                   { return syscall.Geteuid() }
func Getgid() int                    { return syscall.Getgid() }
func Getegid() int                   { return syscall.Getegid() }
func Getpagesize() int               { return syscall.Getpagesize() }

func Getenv(key string) string            { v, _ := LookupEnv(key); return v }
func LookupEnv(key string) (string, bool) { return syscall.Getenv(key) }
func Setenv(key, value string) error      { return syscall.Setenv(key, value) }
func Unsetenv(key string) error           { return syscall.Unsetenv(key) }
func Clearenv()                           { syscall.Clearenv() }
func Environ() []string                   { return syscall.Environ() }

type Process struct{ Pid int }
type ProcessState struct{}
type ProcAttr struct {
	Dir   string
	Env   []string
	Files []*File
	Sys   *syscall.SysProcAttr
}

func FindProcess(pid int) (*Process, error) { return &Process{Pid: pid}, nil }
func StartProcess(name string, argv []string, attr *ProcAttr) (*Process, error) {
	_, _ = argv, attr
	return nil, &PathError{Op: "fork/exec", Path: name, Err: syscall.ENOSYS}
}
`
