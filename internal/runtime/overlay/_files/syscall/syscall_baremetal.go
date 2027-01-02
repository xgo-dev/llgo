//go:build llgo && baremetal

// Minimal bare-metal syscall layer for GOOS=none. GOROOT's syscall package
// has no GOOS=none port: only net.go, syscall.go and time_nofake.go are
// selected, which leaves the types, error numbers and process/file
// primitives referenced by os, time and the rest of the stdlib undefined.
//
// There is no kernel underneath: callers that need real I/O go through the
// os/runtime hooks (llgo_baremetal_write, osNanotime, ...); everything here
// is either a constant table or an errno-returning stub. Getpagesize, Exit
// and runtimeSetenv/Unsetenv/Clearenv are declared in syscall.go and get
// their bodies from the runtime linkname hooks.

package syscall

import (
	"errors"
	"internal/oserror"
	"strconv"
	"sync"
)

// Types referenced by syscall.go (Timespec.Unix/Nano, Timeval.Unix/Nano).

type Timespec struct {
	Sec  int32
	Nsec int32
}

type Timeval struct {
	Sec  int32
	Usec int32
}

type Errno uintptr

const (
	EPERM           Errno = 1
	ENOENT          Errno = 2
	EINTR           Errno = 4
	EIO             Errno = 5
	EAGAIN          Errno = 11
	ENOMEM          Errno = 12
	EACCES          Errno = 13
	EBADF           Errno = 9
	EBUSY           Errno = 16
	EEXIST          Errno = 17
	ENOTDIR         Errno = 20
	EISDIR          Errno = 21
	EINVAL          Errno = 22
	ENFILE          Errno = 23
	EMFILE          Errno = 24
	ENOTTY          Errno = 25
	ESPIPE          Errno = 29
	EROFS           Errno = 30
	EPIPE           Errno = 32
	ERANGE          Errno = 34
	ENAMETOOLONG    Errno = 36
	ENOSYS          Errno = 38
	ENOTEMPTY       Errno = 39
	ELOOP           Errno = 40
	ESRCH           Errno = 3
	ENOTSUP         Errno = 95
	EOPNOTSUPP      Errno = 95
	ETIMEDOUT       Errno = 110
	EWOULDBLOCK     Errno = EAGAIN
	EWINDOWS        Errno = 10000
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
	EPROTONOSUPPORT Errno = 93
	EAFNOSUPPORT    Errno = 97
	EADDRNOTAVAIL   Errno = 99
)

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

var errnoStrings = map[Errno]string{
	EPERM:        "operation not permitted",
	ENOENT:       "no such file or directory",
	EINTR:        "interrupted system call",
	EIO:          "input/output error",
	ESRCH:        "no such process",
	EBADF:        "bad file descriptor",
	EAGAIN:       "resource temporarily unavailable",
	ENOMEM:       "cannot allocate memory",
	EACCES:       "permission denied",
	EBUSY:        "device or resource busy",
	EEXIST:       "file exists",
	ENOTDIR:      "not a directory",
	EISDIR:       "is a directory",
	EINVAL:       "invalid argument",
	ENFILE:       "too many open files in system",
	EMFILE:       "too many open files",
	ENOTTY:       "inappropriate ioctl for device",
	ESPIPE:       "illegal seek",
	EROFS:        "read-only file system",
	EPIPE:        "broken pipe",
	ERANGE:       "numerical result out of range",
	ENAMETOOLONG: "file name too long",
	ENOSYS:       "function not implemented",
	ENOTEMPTY:    "directory not empty",
	ELOOP:        "too many levels of symbolic links",
	ENOTSUP:      "operation not supported",
	ETIMEDOUT:    "connection timed out",
}

func (e Errno) Error() string {
	if s, ok := errnoStrings[e]; ok {
		return s
	}
	return "errno " + strconv.Itoa(int(e))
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
		return e == ENOSYS || e == ENOTSUP || e == EOPNOTSUPP
	}
	return false
}

func (e Errno) Temporary() bool {
	return e == EINTR || e == EMFILE || e == ENFILE || e.Timeout()
}

func (e Errno) Timeout() bool {
	return e == EAGAIN || e == ETIMEDOUT
}

// A Signal is a number describing a process signal.
type Signal int

func (s Signal) Signal() {}

func (s Signal) String() string {
	return "signal " + strconv.Itoa(int(s))
}

// Signals referenced by os (Interrupt/Kill). Numbers follow Linux.
const (
	SIGHUP  Signal = 1
	SIGINT  Signal = 2
	SIGQUIT Signal = 3
	SIGILL  Signal = 4
	SIGTRAP Signal = 5
	SIGABRT Signal = 6
	SIGBUS  Signal = 7
	SIGFPE  Signal = 8
	SIGKILL Signal = 9
	SIGUSR1 Signal = 10
	SIGSEGV Signal = 11
	SIGUSR2 Signal = 12
	SIGPIPE Signal = 13
	SIGALRM Signal = 14
	SIGTERM Signal = 15
)

// File mode bits (POSIX numbering, read by os's fillFileStatFromSys and stat
// callers).
const (
	S_IFMT   = 0o170000
	S_IFSOCK = 0o140000
	S_IFLNK  = 0o120000
	S_IFREG  = 0o100000
	S_IFBLK  = 0o060000
	S_IFDIR  = 0o040000
	S_IFCHR  = 0o020000
	S_IFIFO  = 0o010000

	S_ISUID = 0o4000
	S_ISGID = 0o2000
	S_ISVTX = 0o1000
)

// Stat_t carries the fields os's fileStat reads (Dev/Ino for sameFile).
type Stat_t struct {
	Dev     uint64
	Ino     uint64
	Nlink   uint32
	Mode    uint32
	Uid     uint32
	Gid     uint32
	Rdev    uint64
	Size    int64
	Blksize int32
	Blocks  int64
	Atim    Timespec
	Mtim    Timespec
	Ctim    Timespec
}

// SysProcAttr is referenced by os.Process.Sys (no fields are used on bare metal).
type SysProcAttr struct{}

// Open flags (Linux numbering so newlib and bare-metal callers agree).
const (
	O_RDONLY int = 0
	O_WRONLY int = 1
	O_RDWR   int = 2
	O_APPEND int = 0x400
	O_CREAT  int = 0x40
	O_EXCL   int = 0x80
	O_SYNC   int = 0x101000
	O_TRUNC  int = 0x200
)

// Standard file descriptors.
const (
	Stdin  = 0
	Stdout = 1
	Stderr = 2
)

var (
	// ForkLock is used by os/exec to serialize fork+exec.
	ForkLock sync.RWMutex

	// ImplementsGetwd reports whether Getwd is a real system call.
	ImplementsGetwd = false
)

// Getwd reports that there is no working directory on bare metal.
func Getwd() (string, error) { return "", ENOENT }

func Chdir(path string) error { return ENOENT }

func Mkdir(path string, mode uint32) error { return ENOSYS }

// Environment: bare-metal images start with an empty environment.
var (
	envMu sync.Mutex
	envv  []string
)

func Getenv(key string) (string, bool) {
	envMu.Lock()
	defer envMu.Unlock()
	for _, kv := range envv {
		if len(kv) > len(key) && kv[len(key)] == '=' && kv[:len(key)] == key {
			return kv[len(key)+1:], true
		}
	}
	return "", false
}

func Setenv(key, value string) error {
	envMu.Lock()
	defer envMu.Unlock()
	for i, kv := range envv {
		if len(kv) > len(key) && kv[len(key)] == '=' && kv[:len(key)] == key {
			envv[i] = key + "=" + value
			return nil
		}
	}
	envv = append(envv, key+"="+value)
	return nil
}

func Unsetenv(key string) error {
	envMu.Lock()
	defer envMu.Unlock()
	out := envv[:0]
	for _, kv := range envv {
		if len(kv) > len(key) && kv[len(key)] == '=' && kv[:len(key)] == key {
			continue
		}
		out = append(out, kv)
	}
	envv = out
	return nil
}

func Clearenv() {
	envMu.Lock()
	envv = nil
	envMu.Unlock()
}

func Environ() []string {
	envMu.Lock()
	defer envMu.Unlock()
	return append([]string(nil), envv...)
}

func Getuid() int  { return 0 }
func Geteuid() int { return 0 }
func Getgid() int  { return 0 }
func Getegid() int { return 0 }

func Getgroups() ([]int, error) { return nil, EWINDOWS }

func Getpid() int  { return 1 }
func Getppid() int { return 0 }
