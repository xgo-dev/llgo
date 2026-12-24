//go:build llgo && !freestanding

package runtime

// Stack unwinding and symbol resolution for Callers, Caller, CallersFrames,
// FuncForPC, and Stack.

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
	_, _ = f, pc
	return "", 0
}

// Frames may be used to get function/file/line information for a slice of PCs.
type Frames struct {
	pcs []uintptr
	idx int
}

const pcEntryCacheSize = 256 // power of two

type pcEntryRecord struct {
	pc    uintptr
	entry uintptr
}

var (
	rtPCEntries [pcEntryCacheSize]pcEntryRecord
	rtPCNext    int
)

func rtRecordPCEntry(pc, entry uintptr) {
	if pc == 0 || entry == 0 {
		return
	}
	rtPCEntries[rtPCNext&(pcEntryCacheSize-1)] = pcEntryRecord{pc: pc, entry: entry}
	rtPCNext++
}

func rtLookupCachedEntry(pc uintptr) uintptr {
	if pc == 0 {
		return 0
	}
	for i := 0; i < pcEntryCacheSize; i++ {
		rec := rtPCEntries[i]
		if rec.pc == pc || (rec.pc > 0 && rec.pc-1 == pc) {
			return rec.entry
		}
	}
	return 0
}

func rtResolveFrame(rawPC uintptr, isReturnPC bool) Frame {
	if rawPC == 0 {
		return Frame{}
	}
	queryPC := rawPC
	if isReturnPC && queryPC > 0 {
		queryPC--
	}
	cachedEntry := rtLookupCachedEntry(rawPC)
	symName, symEntry := osSymbolForPC(queryPC)
	entry := cachedEntry
	if symEntry != 0 {
		if entry == 0 || (symEntry >= entry && symEntry <= queryPC) {
			entry = symEntry
		} else {
			// dladdr matched an unrelated preceding global symbol rather than
			// this function's closer unwind region start; drop the mismatched name.
			symName = ""
		}
	}
	var fn *Func
	if symName != "" || entry != 0 {
		fn = &Func{name: symName, entry: entry}
	}
	return Frame{
		PC:       rawPC,
		Func:     fn,
		Function: symName,
		Entry:    entry,
	}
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
	return rtResolveFrame(pc, true), ci.idx < len(ci.pcs)
}

//go:noinline
func Callers(skip int, pc []uintptr) int {
	if len(pc) == 0 {
		return 0
	}
	if !ehBacktraceSupported() {
		pc[0] = 1
		return 1
	}
	if skip < 0 {
		skip = 0
	}
	var entriesBuf [64]uintptr
	// Skip 1 frame for ehBacktrace itself so skip=0 begins at runtime.Callers.
	n := ehBacktrace(skip+1, &pc[0], &entriesBuf[0], len(pc), len(entriesBuf))
	recN := n
	if recN > len(entriesBuf) {
		recN = len(entriesBuf)
	}
	for i := 0; i < recN; i++ {
		rtRecordPCEntry(pc[i], entriesBuf[i])
	}
	return n
}

//go:noinline
func Caller(skip int) (pc uintptr, file string, line int, ok bool) {
	if skip < 0 {
		skip = 0
	}
	var pcs [1]uintptr
	// Skip runtime.Callers (0) and runtime.Caller (1), plus caller's skip.
	if Callers(skip+2, pcs[:]) == 0 {
		return 0, "", 0, false
	}
	f := rtResolveFrame(pcs[0], true)
	return f.PC, f.File, f.Line, true
}

func FuncForPC(pc uintptr) *Func {
	if pc == 0 {
		return nil
	}
	f := rtResolveFrame(pc, false)
	return f.Func
}

func rtAppendStr(dst []byte, s string) []byte {
	if len(dst)+len(s) > cap(dst) {
		rem := cap(dst) - len(dst)
		if rem <= 0 {
			return dst
		}
		return append(dst, s[:rem]...)
	}
	return append(dst, s...)
}

func rtAppendHex(dst []byte, v uintptr) []byte {
	const hex = "0123456789abcdef"
	var tmp [18]byte
	tmp[0] = '0'
	tmp[1] = 'x'
	if v == 0 {
		tmp[2] = '0'
		return rtAppendStr(dst, string(tmp[:3]))
	}
	var digits [16]byte
	i := len(digits)
	for v > 0 {
		i--
		digits[i] = hex[v&0xf]
		v >>= 4
	}
	n := copy(tmp[2:], digits[i:])
	return rtAppendStr(dst, string(tmp[:2+n]))
}

//go:noinline
func Stack(buf []byte, all bool) int {
	_ = all
	if len(buf) == 0 {
		return 0
	}
	var pcs [64]uintptr
	n := Callers(2, pcs[:])
	out := buf[:0]
	out = rtAppendStr(out, "goroutine 1 [running]:\n")
	frames := CallersFrames(pcs[:n])
	for {
		fr, more := frames.Next()
		name := fr.Function
		if name == "" {
			name = "unknown"
		}
		out = rtAppendStr(out, name)
		out = rtAppendStr(out, "()\n\t")
		if fr.File != "" {
			out = rtAppendStr(out, fr.File)
		} else {
			out = rtAppendStr(out, "???")
		}
		out = rtAppendStr(out, ":0 +")
		if fr.Entry != 0 && fr.PC >= fr.Entry {
			out = rtAppendHex(out, fr.PC-fr.Entry)
		} else {
			out = rtAppendHex(out, fr.PC)
		}
		out = rtAppendStr(out, "\n")
		if !more || len(out) >= len(buf) {
			break
		}
	}
	return len(out)
}
