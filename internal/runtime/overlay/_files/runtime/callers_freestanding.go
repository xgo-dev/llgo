//go:build llgo && freestanding

package runtime

// Stack frame types and stubs for freestanding targets (WebAssembly and
// bare-metal) where native DWARF/PCLN stack unwinding is unavailable.

// Frame is the information returned by Frames for each call frame.
type Frame struct {
	PC       uintptr
	Func     *Func
	Function string
	File     string
	Line     int
	Entry    uintptr
}

// Func represents a Go function in the binary.
type Func struct {
	name  string
	entry uintptr
}

func (f *Func) Name() string {
	if f == nil {
		return ""
	}
	return f.name
}

func (f *Func) Entry() uintptr {
	if f == nil {
		return 0
	}
	return f.entry
}

func (f *Func) FileLine(pc uintptr) (file string, line int) {
	_ = f
	_ = pc
	return "", 0
}

// Frames may be used to get function/file/line information for a slice of PCs.
type Frames struct {
	pcs []uintptr
	idx int
}

func CallersFrames(callers []uintptr) *Frames {
	return &Frames{pcs: callers}
}

func (ci *Frames) Next() (frame Frame, more bool) {
	if ci == nil || ci.idx >= len(ci.pcs) {
		return Frame{}, false
	}
	pc := ci.pcs[ci.idx]
	ci.idx++
	return Frame{PC: pc}, ci.idx < len(ci.pcs)
}

//go:noinline
func Callers(skip int, pc []uintptr) int {
	_, _ = skip, pc
	return 0
}

//go:noinline
func Caller(skip int) (pc uintptr, file string, line int, ok bool) {
	_ = skip
	return 0, "", 0, false
}

func FuncForPC(pc uintptr) *Func {
	_ = pc
	return nil
}

// Stack writes a minimal goroutine header ("goroutine <id> [running]:\n") into
// buf on freestanding targets where DWARF/PCLN frame unwinding is unavailable,
// preserving standard goroutine ID parsing on WebAssembly and bare-metal targets.
//
//go:noinline
func Stack(buf []byte, all bool) int {
	_ = all
	if len(buf) == 0 {
		return 0
	}
	goid := rtCurrentGoid()
	var tmp [48]byte
	n := copy(tmp[:], "goroutine ")
	var digits [20]byte
	di := len(digits)
	for v := goid; ; {
		di--
		digits[di] = byte('0' + v%10)
		v /= 10
		if v == 0 {
			break
		}
	}
	n += copy(tmp[n:], digits[di:])
	n += copy(tmp[n:], " [running]:\n")
	return copy(buf, tmp[:n])
}
