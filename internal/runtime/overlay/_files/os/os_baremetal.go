//go:build llgo && baremetal

// Bare-metal platform layer for os.
//
// GOOS=none selects os's portable files (file.go, dir.go, stat.go, root.go,
// exec.go, proc.go, ...) but none of the platform files they delegate to
// (file_posix.go, file_unix.go, dir_unix.go, stat_unix.go, stat_linux.go,
// exec_posix.go, exec_unix.go, root_unix.go, path_unix.go, ...). This file
// supplies those symbols for a system with no filesystem and no child
// processes:
//
//   - Stdin/Stdout/Stderr exist; writing to fd 1 or 2 reaches the runtime's
//     console hook (runtime.osWriteFD). Other I/O reports ENOSYS.
//   - Path, stat, directory and process operations report ENOSYS.
//   - Root is the path-based implementation (as on plan9 and js/wasm),
//     since there is no openat.

package os

import (
	"errors"
	"internal/filepathlite"
	"internal/poll"
	"runtime"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

// writeConsole writes to the runtime's console (fd 1 or 2); implemented in
// package runtime by the freestanding stdlib hooks.
func writeConsole(fd uintptr, p unsafe.Pointer, n int32) int32

// DevNull is /dev/null on Unix-like systems.
const DevNull = "/dev/null"

const (
	PathSeparator     = '/' // OS-specific path separator
	PathListSeparator = ':' // OS-specific path list separator
)

// IsPathSeparator reports whether c is a directory separator character.
func IsPathSeparator(c uint8) bool {
	return PathSeparator == c
}

// splitPath returns the base name and parent directory.
func splitPath(path string) (string, string) {
	dirname := "."
	for len(path) > 1 && path[0] == '/' && path[1] == '/' {
		path = path[1:]
	}
	i := len(path) - 1
	for ; i > 0 && path[i] == '/'; i-- {
		path = path[:i]
	}
	basename := path
	for i--; i >= 0; i-- {
		if path[i] == '/' {
			if i == 0 {
				dirname = path[:1]
			} else {
				dirname = path[:i]
			}
			basename = path[i+1:]
			break
		}
	}
	return dirname, basename
}

// fixLongPath is a noop on non-Windows platforms.
func fixLongPath(path string) string { return path }

// ---------------------------------------------------------------------------
// file

type file struct {
	pfd         poll.FD
	name        string
	dirinfo     atomic.Pointer[dirInfo] // nil unless directory being read
	nonblock    bool
	stdoutOrErr bool
	appendMode  bool
	inRoot      bool
}

type dirInfo struct{}

func (d *dirInfo) close() {}

type newFileKind int

const (
	kindNewFile newFileKind = iota
	kindOpenFile
	kindPipe
	kindSock
	kindNoPoll
)

// fd is the Unix implementation of Fd.
func (f *File) fd() uintptr {
	if f == nil || f.file == nil {
		return ^(uintptr(0))
	}
	return uintptr(f.pfd.Sysfd)
}

// newFileFromNewFile is called by [NewFile].
func newFileFromNewFile(fd uintptr, name string) *File {
	fdi := int(fd)
	if fdi < 0 {
		return nil
	}
	return newFile(fdi, name, kindNewFile, false)
}

// newFile builds a File for an already-open descriptor. Bare metal only ever
// has the standard streams (0/1/2).
func newFile(fd int, name string, kind newFileKind, nonBlocking bool) *File {
	f := &File{&file{
		pfd:         poll.FD{Sysfd: fd},
		name:        name,
		stdoutOrErr: fd == 1 || fd == 2,
	}}
	runtime.SetFinalizer(f.file, (*file).close)
	return f
}

func openFileNolog(name string, flag int, perm FileMode) (*File, error) {
	return nil, &PathError{Op: "open", Path: name, Err: syscall.ENOSYS}
}

func openDirNolog(name string) (*File, error) {
	return nil, &PathError{Op: "open", Path: name, Err: syscall.ENOSYS}
}

func newDirFile(fd int, name string) (*File, error) {
	return newFile(fd, name, kindNoPoll, false), nil
}

func (file *file) close() error {
	if file == nil {
		return syscall.EINVAL
	}
	if info := file.dirinfo.Swap(nil); info != nil {
		info.close()
	}
	runtime.SetFinalizer(file, nil)
	return nil
}

func (f *File) Close() error {
	if f == nil {
		return ErrInvalid
	}
	return f.file.close()
}

// checkValid checks whether f is valid for use.
func (f *File) checkValid(op string) error {
	if f == nil {
		return ErrInvalid
	}
	return nil
}

func (f *File) read(b []byte) (n int, err error) {
	if err := f.checkValid("read"); err != nil {
		return 0, err
	}
	return 0, f.wrapErr("read", syscall.ENOSYS)
}

func (f *File) pread(b []byte, off int64) (n int, err error) {
	if err := f.checkValid("read"); err != nil {
		return 0, err
	}
	return 0, f.wrapErr("read", syscall.ENOSYS)
}

func (f *File) write(b []byte) (n int, err error) {
	if err := f.checkValid("write"); err != nil {
		return 0, err
	}
	if !f.stdoutOrErr {
		return 0, f.wrapErr("write", syscall.EBADF)
	}
	if len(b) == 0 {
		return 0, nil
	}
	n = int(writeConsole(uintptr(f.pfd.Sysfd), unsafe.Pointer(&b[0]), int32(len(b))))
	if n < 0 {
		return 0, f.wrapErr("write", syscall.EIO)
	}
	return n, nil
}

func (f *File) pwrite(b []byte, off int64) (n int, err error) {
	if err := f.checkValid("write"); err != nil {
		return 0, err
	}
	return 0, f.wrapErr("write", syscall.ENOSYS)
}

func (f *File) seek(offset int64, whence int) (ret int64, err error) {
	if err := f.checkValid("seek"); err != nil {
		return 0, err
	}
	return 0, f.wrapErr("seek", syscall.ESPIPE)
}

func (f *File) Stat() (FileInfo, error) {
	if f == nil {
		return nil, ErrInvalid
	}
	var fs fileStat
	fs.sys.Mode = syscall.S_IFCHR
	fs.modTime = time.Unix(0, 0)
	fillFileStatFromSys(&fs, f.name)
	return &fs, nil
}

func (f *File) chmod(mode FileMode) error {
	if err := f.checkValid("chmod"); err != nil {
		return err
	}
	return f.wrapErr("chmod", syscall.ENOSYS)
}

func (f *File) Chown(uid, gid int) error {
	if err := f.checkValid("chown"); err != nil {
		return err
	}
	return f.wrapErr("chown", syscall.ENOSYS)
}

func (f *File) Truncate(size int64) error {
	if err := f.checkValid("truncate"); err != nil {
		return err
	}
	return f.wrapErr("truncate", syscall.ENOSYS)
}

func (f *File) Sync() error {
	if err := f.checkValid("sync"); err != nil {
		return err
	}
	return f.wrapErr("sync", syscall.ENOSYS)
}

func (f *File) Chdir() error {
	if err := f.checkValid("chdir"); err != nil {
		return err
	}
	return f.wrapErr("chdir", syscall.ENOSYS)
}

func (f *File) setDeadline(t time.Time) error {
	if err := f.checkValid("SetDeadline"); err != nil {
		return err
	}
	return f.wrapErr("SetDeadline", syscall.ENOSYS)
}

func (f *File) setReadDeadline(t time.Time) error {
	if err := f.checkValid("SetReadDeadline"); err != nil {
		return err
	}
	return f.wrapErr("SetReadDeadline", syscall.ENOSYS)
}

func (f *File) setWriteDeadline(t time.Time) error {
	if err := f.checkValid("SetWriteDeadline"); err != nil {
		return err
	}
	return f.wrapErr("SetWriteDeadline", syscall.ENOSYS)
}

func (f *File) readdir(n int, mode readdirMode) (names []string, dirents []DirEntry, infos []FileInfo, err error) {
	if err := f.checkValid("readdirent"); err != nil {
		return nil, nil, nil, err
	}
	return nil, nil, nil, f.wrapErr("readdirent", syscall.ENOSYS)
}

func (f *File) lstatatNolog(name string) (FileInfo, error) {
	return Lstat(f.name + "/" + name)
}

// ---------------------------------------------------------------------------
// stat

func statNolog(name string) (FileInfo, error) {
	return nil, &PathError{Op: "stat", Path: name, Err: syscall.ENOSYS}
}

func lstatNolog(name string) (FileInfo, error) {
	return nil, &PathError{Op: "lstat", Path: name, Err: syscall.ENOSYS}
}

func fillFileStatFromSys(fs *fileStat, name string) {
	fs.name = filepathlite.Base(name)
	fs.size = fs.sys.Size
	fs.modTime = time.Unix(int64(fs.sys.Mtim.Sec), int64(fs.sys.Mtim.Nsec))
	fs.mode = FileMode(fs.sys.Mode & 0777)
	switch fs.sys.Mode & syscall.S_IFMT {
	case syscall.S_IFBLK:
		fs.mode |= ModeDevice
	case syscall.S_IFCHR:
		fs.mode |= ModeDevice | ModeCharDevice
	case syscall.S_IFDIR:
		fs.mode |= ModeDir
	case syscall.S_IFIFO:
		fs.mode |= ModeNamedPipe
	case syscall.S_IFLNK:
		fs.mode |= ModeSymlink
	case syscall.S_IFREG:
		// nothing to do
	case syscall.S_IFSOCK:
		fs.mode |= ModeSocket
	}
	if fs.sys.Mode&syscall.S_ISGID != 0 {
		fs.mode |= ModeSetgid
	}
	if fs.sys.Mode&syscall.S_ISUID != 0 {
		fs.mode |= ModeSetuid
	}
	if fs.sys.Mode&syscall.S_ISVTX != 0 {
		fs.mode |= ModeSticky
	}
}

// ---------------------------------------------------------------------------
// path operations

func ignoringEINTR(fn func() error) error {
	for {
		err := fn()
		if err != syscall.EINTR {
			return err
		}
	}
}

func ignoringEINTR2[T any](fn func() (T, error)) (T, error) {
	for {
		v, err := fn()
		if err != syscall.EINTR {
			return v, err
		}
	}
}

func syscallMode(i FileMode) (o uint32) {
	o |= uint32(i.Perm())
	if i&ModeSetuid != 0 {
		o |= syscall.S_ISUID
	}
	if i&ModeSetgid != 0 {
		o |= syscall.S_ISGID
	}
	if i&ModeSticky != 0 {
		o |= syscall.S_ISVTX
	}
	return
}

func chmod(name string, mode FileMode) error {
	return &PathError{Op: "chmod", Path: name, Err: syscall.ENOSYS}
}

func Chown(name string, uid, gid int) error {
	return &PathError{Op: "chown", Path: name, Err: syscall.ENOSYS}
}

func Lchown(name string, uid, gid int) error {
	return &PathError{Op: "lchown", Path: name, Err: syscall.ENOSYS}
}

func Chtimes(name string, atime time.Time, mtime time.Time) error {
	return &PathError{Op: "chtimes", Path: name, Err: syscall.ENOSYS}
}

func Truncate(name string, size int64) error {
	return &PathError{Op: "truncate", Path: name, Err: syscall.ENOSYS}
}

func rename(oldname, newname string) error {
	return &LinkError{"rename", oldname, newname, syscall.ENOSYS}
}

func Remove(name string) error {
	return &PathError{Op: "remove", Path: name, Err: syscall.ENOSYS}
}

func removeAll(path string) error {
	if path == "" {
		return nil
	}
	for len(path) > 1 && IsPathSeparator(path[len(path)-1]) {
		path = path[:len(path)-1]
	}
	if endsWithDot(path) {
		return &PathError{Op: "RemoveAll", Path: path, Err: syscall.EINVAL}
	}
	err := Remove(path)
	if err == nil || IsNotExist(err) {
		return nil
	}
	return err
}

func tempDir() string { return "/tmp" }

func Link(oldname, newname string) error {
	return &LinkError{"link", oldname, newname, syscall.ENOSYS}
}

func Symlink(oldname, newname string) error {
	return &LinkError{"symlink", oldname, newname, syscall.ENOSYS}
}

func readlink(name string) (string, error) {
	return "", &PathError{Op: "readlink", Path: name, Err: syscall.ENOSYS}
}

func epipecheck(file *File, e error) {}

func isNoFollowErr(err error) bool {
	return err == syscall.ELOOP
}

func Pipe() (r *File, w *File, err error) {
	return nil, nil, NewSyscallError("pipe", syscall.ENOSYS)
}

func executable() (string, error) {
	return "", errors.New("Executable not implemented on bare metal")
}

func hostname() (name string, err error) {
	return "", NewSyscallError("hostname", syscall.ENOSYS)
}

// ---------------------------------------------------------------------------
// processes

var (
	Interrupt Signal = syscall.SIGINT
	Kill      Signal = syscall.SIGKILL
)

func startProcess(name string, argv []string, attr *ProcAttr) (p *Process, err error) {
	return nil, &PathError{Op: "fork/exec", Path: name, Err: syscall.ENOSYS}
}

func findProcess(pid int) (p *Process, err error) {
	return newPIDProcess(pid), nil
}

func convertESRCH(err error) error {
	if err == syscall.ESRCH {
		return ErrProcessDone
	}
	return err
}

func (p *Process) kill() error {
	return p.Signal(Kill)
}

func (p *Process) withHandle(f func(handle uintptr)) error {
	return ErrNoHandle
}

func (p *Process) wait() (ps *ProcessState, err error) {
	return nil, syscall.ENOSYS
}

func (p *Process) pidWait() (*ProcessState, error) {
	return nil, syscall.ENOSYS
}

func (p *Process) signal(sig Signal) error {
	return syscall.ENOSYS
}

func (p *Process) pidSignal(s syscall.Signal) error {
	return syscall.ENOSYS
}

func (p *Process) blockUntilWaitable() (bool, error) {
	return false, syscall.ENOSYS
}

// ProcessState stores information about an exited process.
type ProcessState struct {
	pid int
}

func (p *ProcessState) Pid() int                  { return p.pid }
func (p *ProcessState) exited() bool              { return false }
func (p *ProcessState) success() bool             { return false }
func (p *ProcessState) sys() any                  { return nil }
func (p *ProcessState) sysUsage() any             { return nil }
func (p *ProcessState) String() string            { return "process state unavailable" }
func (p *ProcessState) ExitCode() int             { return -1 }
func (p *ProcessState) userTime() time.Duration   { return 0 }
func (p *ProcessState) systemTime() time.Duration { return 0 }

// ---------------------------------------------------------------------------
// Root (path-based, like plan9 and js/wasm)

type root struct {
	name   string
	closed atomic.Bool
}

func openRootNolog(name string) (*Root, error) {
	r, err := newRoot(name)
	if err != nil {
		return nil, &PathError{Op: "open", Path: name, Err: err}
	}
	return r, nil
}

func openRootInRoot(r *Root, name string) (*Root, error) {
	if err := checkPathEscapes(r, name); err != nil {
		return nil, &PathError{Op: "openat", Path: name, Err: err}
	}
	r, err := newRoot(joinPath(r.root.name, name))
	if err != nil {
		return nil, &PathError{Op: "openat", Path: name, Err: err}
	}
	return r, nil
}

func newRoot(name string) (*Root, error) {
	fi, err := Stat(name)
	if err != nil {
		return nil, err.(*PathError).Err
	}
	if !fi.IsDir() {
		return nil, errors.New("not a directory")
	}
	return &Root{&root{name: name}}, nil
}

func (r *root) Close() error {
	r.closed.Store(true)
	return nil
}

func (r *root) Name() string {
	return r.name
}

func checkPathEscapes(r *Root, name string) error {
	if r.root.closed.Load() {
		return ErrClosed
	}
	if !filepathlite.IsLocal(name) {
		return errPathEscapes
	}
	return nil
}

func checkPathEscapesLstat(r *Root, name string) error {
	return checkPathEscapes(r, name)
}

func rootOpenFileNolog(r *Root, name string, flag int, perm FileMode) (*File, error) {
	if err := checkPathEscapes(r, name); err != nil {
		return nil, &PathError{Op: "openat", Path: name, Err: err}
	}
	f, err := openFileNolog(joinPath(r.root.name, name), flag, perm)
	if err != nil {
		return nil, &PathError{Op: "openat", Path: name, Err: underlyingError(err)}
	}
	return f, nil
}

func rootStat(r *Root, name string, lstat bool) (FileInfo, error) {
	var fi FileInfo
	var err error
	if lstat {
		err = checkPathEscapesLstat(r, name)
		if err == nil {
			fi, err = Lstat(joinPath(r.root.name, name))
		}
	} else {
		err = checkPathEscapes(r, name)
		if err == nil {
			fi, err = Stat(joinPath(r.root.name, name))
		}
	}
	if err != nil {
		return nil, &PathError{Op: "statat", Path: name, Err: underlyingError(err)}
	}
	return fi, nil
}

func rootChmod(r *Root, name string, mode FileMode) error {
	if err := checkPathEscapes(r, name); err != nil {
		return &PathError{Op: "chmodat", Path: name, Err: err}
	}
	if err := Chmod(joinPath(r.root.name, name), mode); err != nil {
		return &PathError{Op: "chmodat", Path: name, Err: underlyingError(err)}
	}
	return nil
}

func rootChown(r *Root, name string, uid, gid int) error {
	if err := checkPathEscapes(r, name); err != nil {
		return &PathError{Op: "chownat", Path: name, Err: err}
	}
	if err := Chown(joinPath(r.root.name, name), uid, gid); err != nil {
		return &PathError{Op: "chownat", Path: name, Err: underlyingError(err)}
	}
	return nil
}

func rootLchown(r *Root, name string, uid, gid int) error {
	if err := checkPathEscapesLstat(r, name); err != nil {
		return &PathError{Op: "lchownat", Path: name, Err: err}
	}
	if err := Lchown(joinPath(r.root.name, name), uid, gid); err != nil {
		return &PathError{Op: "lchownat", Path: name, Err: underlyingError(err)}
	}
	return nil
}

func rootChtimes(r *Root, name string, atime time.Time, mtime time.Time) error {
	if err := checkPathEscapes(r, name); err != nil {
		return &PathError{Op: "chtimesat", Path: name, Err: err}
	}
	if err := Chtimes(joinPath(r.root.name, name), atime, mtime); err != nil {
		return &PathError{Op: "chtimesat", Path: name, Err: underlyingError(err)}
	}
	return nil
}

func rootMkdir(r *Root, name string, perm FileMode) error {
	if err := checkPathEscapes(r, name); err != nil {
		return &PathError{Op: "mkdirat", Path: name, Err: err}
	}
	if name == "" {
		return &PathError{Op: "mkdirat", Path: name, Err: syscall.ENOENT}
	}
	if err := Mkdir(joinPath(r.root.name, name), perm); err != nil {
		return &PathError{Op: "mkdirat", Path: name, Err: underlyingError(err)}
	}
	return nil
}

func rootMkdirAll(r *Root, name string, perm FileMode) error {
	if err := checkPathEscapes(r, name); err == errPathEscapes {
		return &PathError{Op: "mkdirat", Path: name, Err: err}
	}
	if name == "" {
		return &PathError{Op: "mkdirat", Path: name, Err: syscall.ENOENT}
	}
	if err := MkdirAll(joinPath(r.root.name, name), perm); err != nil {
		if pe, ok := err.(*PathError); ok {
			return &PathError{Op: "mkdirat", Path: name, Err: pe.Err}
		}
		return &PathError{Op: "mkdirat", Path: name, Err: underlyingError(err)}
	}
	return nil
}

func rootRemove(r *Root, name string) error {
	if err := checkPathEscapesLstat(r, name); err != nil {
		return &PathError{Op: "removeat", Path: name, Err: err}
	}
	if err := Remove(joinPath(r.root.name, name)); err != nil {
		return &PathError{Op: "removeat", Path: name, Err: underlyingError(err)}
	}
	return nil
}

func rootRemoveAll(r *Root, name string) error {
	if err := checkPathEscapesLstat(r, name); err != nil {
		if err == syscall.ENOTDIR {
			return nil
		}
		return &PathError{Op: "RemoveAll", Path: name, Err: err}
	}
	if err := RemoveAll(joinPath(r.root.name, name)); err != nil {
		return &PathError{Op: "RemoveAll", Path: name, Err: underlyingError(err)}
	}
	return nil
}

func rootReadlink(r *Root, name string) (string, error) {
	if err := checkPathEscapesLstat(r, name); err != nil {
		return "", &PathError{Op: "readlinkat", Path: name, Err: err}
	}
	name, err := Readlink(joinPath(r.root.name, name))
	if err != nil {
		return "", &PathError{Op: "readlinkat", Path: name, Err: underlyingError(err)}
	}
	return name, nil
}

func rootRename(r *Root, oldname, newname string) error {
	if err := checkPathEscapesLstat(r, oldname); err != nil {
		return &PathError{Op: "renameat", Path: oldname, Err: err}
	}
	if err := checkPathEscapesLstat(r, newname); err != nil {
		return &PathError{Op: "renameat", Path: newname, Err: err}
	}
	err := Rename(joinPath(r.root.name, oldname), joinPath(r.root.name, newname))
	if err != nil {
		return &LinkError{"renameat", oldname, newname, underlyingError(err)}
	}
	return nil
}

func rootLink(r *Root, oldname, newname string) error {
	if err := checkPathEscapesLstat(r, oldname); err != nil {
		return &PathError{Op: "linkat", Path: oldname, Err: err}
	}
	if err := checkPathEscapesLstat(r, newname); err != nil {
		return &PathError{Op: "linkat", Path: newname, Err: err}
	}
	err := Link(joinPath(r.root.name, oldname), joinPath(r.root.name, newname))
	if err != nil {
		return &LinkError{"linkat", oldname, newname, underlyingError(err)}
	}
	return nil
}

func rootSymlink(r *Root, oldname, newname string) error {
	if err := checkPathEscapesLstat(r, newname); err != nil {
		return &PathError{Op: "symlinkat", Path: newname, Err: err}
	}
	err := Symlink(oldname, joinPath(r.root.name, newname))
	if err != nil {
		return &LinkError{"symlinkat", oldname, newname, underlyingError(err)}
	}
	return nil
}
