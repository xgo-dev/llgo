package cwrap

import "unsafe"

type Char = int8
type Int = int32
type Long = int32
type LongLong = int64
type SizeT = uintptr
type SsizeT = int
type Float = float32
type Double = float64
type FilePtr = unsafe.Pointer

//go:linkname Printf C.printf
func Printf(format *Char, __llgo_va_list ...any) Int

//go:linkname Fflush C.fflush
func Fflush(stream FilePtr) Int

//go:linkname Strlen C.strlen
func Strlen(s *Char) SizeT

// Str returns a NUL-terminated C string pointer for s.
// If s already terminates with NUL, it avoids heap allocation.
func Str(s string) *Char {
	if len(s) > 0 && s[len(s)-1] == 0 {
		return (*Char)(unsafe.Pointer(unsafe.StringData(s)))
	}
	buf := make([]byte, len(s)+1)
	copy(buf, s)
	return (*Char)(unsafe.Pointer(&buf[0]))
}

func GoString(s *Char) string {
	if s == nil {
		return ""
	}
	return unsafe.String((*byte)(unsafe.Pointer(s)), int(Strlen(s)))
}

func Index(s *Char, i int) Char {
	return *(*Char)(unsafe.Add(unsafe.Pointer(s), uintptr(i)))
}
