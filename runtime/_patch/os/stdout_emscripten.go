//go:build llgo && js && wasm && llgo.wasm.emscripten && llgo.size.emscripten && !llgo.wasm.workers

package os

import (
	"io"
	"syscall"
	"unsafe"
)

const llgoStdoutMaxWrite = 1 << 30

// Single-worker Emscripten builds run without concurrent OS threads and write
// raw bytes directly through the demand-driven JS stdout host bridge when
// os.Stdout and syscall's descriptor table are unobserved.
func llgoWriteStdoutEmscripten(data unsafe.Pointer, size uintptr) (uintptr, uint32)

func llgoWriteStdoutDescriptor(s string) (int, error) {
	return llgoWriteStdoutDescriptorBytes(unsafe.Slice(unsafe.StringData(s), len(s)))
}

func llgoWriteStdoutDescriptorBytes(data []byte) (int, error) {
	var written int
	for {
		p := data[written:]
		if len(p) > llgoStdoutMaxWrite {
			p = p[:llgoStdoutMaxWrite]
		}
		var ptr unsafe.Pointer
		if len(p) > 0 {
			ptr = unsafe.Pointer(&p[0])
		}
		n, errno := llgoWriteStdoutEmscripten(ptr, uintptr(len(p)))
		if errno == 27 { // __WASI_ERRNO_INTR
			continue
		}
		if errno == 0 {
			if n > uintptr(len(p)) {
				panic("invalid return from write: got " + llgoFormatStdoutInt(int(n)) + " from a write of " + llgoFormatStdoutInt(len(p)))
			}
			written += int(n)
			if written == len(data) {
				return written, nil
			}
			if n == 0 {
				return written, &PathError{Op: "write", Path: "/dev/stdout", Err: io.ErrUnexpectedEOF}
			}
			continue
		}
		return written, &PathError{Op: "write", Path: "/dev/stdout", Err: llgoEmscriptenWASIErrno(errno)}
	}
}

func llgoEmscriptenWASIErrno(errno uint32) syscall.Errno {
	switch errno {
	case 6: // __WASI_ERRNO_AGAIN
		return syscall.EAGAIN
	case 8: // __WASI_ERRNO_BADF
		return syscall.EBADF
	case 28: // __WASI_ERRNO_INVAL
		return syscall.EINVAL
	case 29: // __WASI_ERRNO_IO
		return syscall.EIO
	case 52: // __WASI_ERRNO_NOSYS
		return syscall.ENOSYS
	case 64: // __WASI_ERRNO_PIPE
		return syscall.EPIPE
	default:
		return syscall.Errno(errno)
	}
}

func llgoFormatStdoutInt(v int) string {
	if v == 0 {
		return "0"
	}
	var buf [24]byte
	i := len(buf)
	neg := v < 0
	var u uint64
	if neg {
		u = uint64(-(v + 1)) + 1
	} else {
		u = uint64(v)
	}
	for u > 0 {
		i--
		buf[i] = byte(u%10) + '0'
		u /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
