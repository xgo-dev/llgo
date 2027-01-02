package overlay

import (
	"os"
	"path/filepath"
	"strings"
)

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
	fd     uintptr
	name   string
	closed bool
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
	if f == nil || f.closed {
		return ^uintptr(0)
	}
	return f.fd
}

func (f *File) Write(b []byte) (int, error) {
	if f == nil {
		return 0, ErrInvalid
	}
	if f.closed {
		return 0, &PathError{Op: "write", Path: f.name, Err: ErrClosed}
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
	if f.closed {
		return 0, &PathError{Op: "write", Path: f.name, Err: ErrClosed}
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
	if f.closed {
		return 0, &PathError{Op: "read", Path: f.name, Err: ErrClosed}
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
	if f.closed {
		return &PathError{Op: "close", Path: f.name, Err: ErrClosed}
	}
	f.closed = true
	return nil
}

func (f *File) checkClosed(op string) error {
	if f == nil {
		return ErrInvalid
	}
	if f.closed {
		return &PathError{Op: op, Path: f.name, Err: ErrClosed}
	}
	return nil
}

func (f *File) Stat() (FileInfo, error) {
	if err := f.checkClosed("stat"); err != nil {
		return nil, err
	}
	return nil, &PathError{Op: "stat", Path: f.name, Err: syscall.ENOSYS}
}

func (f *File) Sync() error {
	return f.checkClosed("sync")
}

func (f *File) Seek(offset int64, whence int) (int64, error) {
	_, _ = offset, whence
	if err := f.checkClosed("seek"); err != nil {
		return 0, err
	}
	return 0, &PathError{Op: "seek", Path: f.name, Err: syscall.ENOSYS}
}

func (f *File) Truncate(size int64) error {
	_ = size
	if err := f.checkClosed("truncate"); err != nil {
		return err
	}
	return &PathError{Op: "truncate", Path: f.name, Err: syscall.ENOSYS}
}

func (f *File) ReadAt(b []byte, off int64) (int, error) {
	_, _ = b, off
	if err := f.checkClosed("read"); err != nil {
		return 0, err
	}
	return 0, &PathError{Op: "read", Path: f.name, Err: syscall.ENOSYS}
}

func (f *File) WriteAt(b []byte, off int64) (int, error) {
	_, _ = b, off
	if err := f.checkClosed("write"); err != nil {
		return 0, err
	}
	return 0, &PathError{Op: "write", Path: f.name, Err: syscall.ENOSYS}
}

func (f *File) Chmod(mode FileMode) error {
	_ = mode
	if err := f.checkClosed("chmod"); err != nil {
		return err
	}
	return &PathError{Op: "chmod", Path: f.name, Err: syscall.ENOSYS}
}

func (f *File) Chown(uid, gid int) error {
	_, _ = uid, gid
	if err := f.checkClosed("chown"); err != nil {
		return err
	}
	return &PathError{Op: "chown", Path: f.name, Err: syscall.ENOSYS}
}

func (f *File) Readdir(n int) ([]FileInfo, error) {
	_ = n
	if err := f.checkClosed("readdir"); err != nil {
		return nil, err
	}
	return nil, &PathError{Op: "readdir", Path: f.name, Err: syscall.ENOSYS}
}

func (f *File) Readdirnames(n int) ([]string, error) {
	_ = n
	if err := f.checkClosed("readdirnames"); err != nil {
		return nil, err
	}
	return nil, &PathError{Op: "readdirnames", Path: f.name, Err: syscall.ENOSYS}
}

func (f *File) ReadDir(n int) ([]DirEntry, error) {
	_ = n
	if err := f.checkClosed("readdirent"); err != nil {
		return nil, err
	}
	return nil, &PathError{Op: "readdirent", Path: f.name, Err: syscall.ENOSYS}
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

// ReadDir and Readlink are filepath.Walk/WalkDir and symlink helpers; a
// bare-metal image has no filesystem tree.
func ReadDir(name string) ([]DirEntry, error) {
	return nil, &PathError{Op: "readdirent", Path: name, Err: syscall.ENOSYS}
}

func Readlink(name string) (string, error) {
	return "", &PathError{Op: "readlink", Path: name, Err: syscall.ENOSYS}
}

// dirFS is the minimal fs.FS returned by DirFS so net/http's FileServer
// compiles; every operation reports ENOSYS on bare metal.
type dirFS string

func (dir dirFS) Open(name string) (fs.File, error) {
	return nil, &PathError{Op: "open", Path: name, Err: syscall.ENOSYS}
}

func DirFS(dir string) fs.FS { return dirFS(dir) }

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

func CreateTemp(dir, pattern string) (*File, error) {
	if dir == "" {
		dir = TempDir()
	}
	return nil, &PathError{Op: "createtemp", Path: dir + "/" + pattern, Err: syscall.ENOSYS}
}

func MkdirTemp(dir, pattern string) (string, error) {
	if dir == "" {
		dir = TempDir()
	}
	return "", &PathError{Op: "mkdirtemp", Path: dir + "/" + pattern, Err: syscall.ENOSYS}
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
