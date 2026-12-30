//go:build llgo && baremetal && !nogc && esp && (tinygo.riscv32 || (xtensa && llgo.baremetal.fiber && esp32s3))

package runtime

// Early panic diagnostics for the ESP baremetal targets (RISC-V esp32c3 /
// esp32s31 and Xtensa esp32s3): the first thing every fatal path prints,
// through the architecture's polled console writer (_wrap/earlypanic_riscv32.c
// for RISC-V, _wrap/earlypanic_xtensa.c for Xtensa), before any stdio,
// allocator, lock or interrupt machinery is touched. Panics during package
// initialization - before clite's Stdout/Stderr vars are even initialized -
// still produce output, which is exactly the window where the old path died
// silently (print → newlib fputc on a nil FILE → abort → semihosting exit).
//
// Every fatal path on these targets routes through here:
//
//   - Go panics: Rethrow's terminal branch calls earlyPanicReport before
//     the stdio-backed TracePanic, so the banner, goroutine summary and
//     scanned chain are printed even when stdio is not ready yet; with
//     panicParksForJTAG the core then parks with the state frozen for a
//     JTAG attach instead of entering the fatal exit path.
//   - C-level faults (wild pointer writes, illegal instructions): the
//     architecture's trap handler captures the exception CSRs/registers and
//     calls llgoEarlyFaultReport. RISC-V chains onward to the device file's
//     handler so the semihosting exit path is untouched; Xtensa enters from
//     the exception vector directly (see earlypanic_xtensa.go).
//
// The call chain is a filtered stack scan, not an FP walk: baremetal Go
// code is deliberately compiled without frame pointers
// (ssa.Program.NeedsFramePointer returns false for named targets - the
// attribute both costs text size and was observed to retain stale stack
// slots under the conservative collector on ESP32-C3), so no FP chain
// exists to walk. Each stack word is reported as a frame when it lies in
// the linked text range and the instruction immediately before it decodes
// as a call (jal/jalr/c.jr/c.jalr on RISC-V; call0/4/8/12 and
// callx0/4/8/12 on Xtensa, whose return addresses also carry the
// call-window size in their top two bits), which is the return-address
// fingerprint. The result is an ordered, symbolizable superset of the call
// chain: real frames dominate, and false positives (locals holding text
// pointers, e.g. setjmp buffers) still resolve to real code under the
// symbolizer.
//
// Output format (one line each):
//
//	llgo panic: <panic value, best effort without allocation>
//	at sp=0x...
//	goroutine <goid> [running]:
//	#N pc=0x...
//	llgo fault: mcause=... mepc=... mtval=... s0=... sp=...   (RISC-V)
//	llgo fault: exccause=... excvaddr=... epc1=... ps=... sp=... (Xtensa)
//
// Host-side symbolization (the linked ELF keeps all symbols):
//
//	llvm-symbolizer --obj=app.elf 0x2f0049d2
//
// The report never allocates: strings pass through by header, numbers
// render into c.Alloca scratch, and the goroutine dump walks the scheduler
// lists with plain pointer reads. It also never trusts a single load:
// every stack read is bounded by the fiber's stackHi (the bootstrap stack's
// linker symbols before the scheduler runs), and the walk stops after
// maxEarlyFrames entries. A reentrancy guard keeps a fault inside the
// report from looping.

import (
	"unsafe"

	"github.com/xgo-dev/llgo/runtime/abi"
	c "github.com/xgo-dev/llgo/runtime/internal/clite"
)

// The architecture-specific files supply the writer binding (earlyWrite),
// the text-range/call-site fingerprint helpers, and the fault-report export:
// earlypanic_riscv32.go for RISC-V and earlypanic_xtensa.go for Xtensa.

//go:linkname earlyWrite C.llgo_early_write
func earlyWrite(p unsafe.Pointer, n uint32)

// maxEarlyFrames caps every stack scan so a corrupt or oversized stack
// cannot turn the report into an endless stream.
const maxEarlyFrames = 32

// earlyReporting guards against reentry: a fault raised while the report
// itself runs must not recurse into the report.
var earlyReporting bool

func earlyPuts(s string) {
	hdr := (*String)(unsafe.Pointer(&s))
	if hdr.len == 0 {
		return
	}
	earlyWrite(hdr.data, uint32(hdr.len))
	// Flush per call: the USB-Serial/JTAG FIFO holds only 64 bytes and a
	// full panic report overflows it, so the report streams out line by
	// line. On targets whose writer does not need an explicit kick
	// (UART0, Xtensa USB-Serial/JTAG) earlyFlush is a no-op.
	earlyFlush()
}

func earlyPutUint(v uint64) {
	// uint64 needs at most 20 decimal digits, printHex-style stack scratch.
	buf := c.Alloca(20)
	i := uintptr(20)
	for {
		i--
		*(*byte)(unsafe.Add(buf, i)) = '0' + byte(v%10)
		v /= 10
		if v == 0 {
			break
		}
	}
	earlyWrite(unsafe.Add(buf, i), uint32(20-i))
}

func earlyPutHex(v uintptr) {
	buf := c.Alloca(10) // 8 hex digits and the 0x prefix
	i := uintptr(10)
	for {
		i--
		digit := byte(v & 15)
		if digit < 10 {
			digit += '0'
		} else {
			digit += 'a' - 10
		}
		*(*byte)(unsafe.Add(buf, i)) = digit
		v >>= 4
		if v == 0 {
			break
		}
	}
	i -= 2
	*(*byte)(unsafe.Add(buf, i)) = '0'
	*(*byte)(unsafe.Add(buf, i+1)) = 'x'
	earlyWrite(unsafe.Add(buf, i), uint32(10-i))
}

// earlyPanicValue renders the panic payload without running user code or
// allocating: string values (plain and named, e.g. the runtime errorString
// boxes) read the header directly, and the numeric cases follow
// printanycustomtype's boxed-value layout. Anything else - error values
// whose Error() builds a new string, structs, slices - prints nothing
// rather than risking a nested fault.
func earlyPanicValue(arg any) {
	if arg == nil {
		earlyPuts("nil")
		return
	}
	e := (*eface)(unsafe.Pointer(&arg))
	t := e._type
	if t == nil {
		earlyPuts("nil")
		return
	}
	switch t.Kind() {
	case abi.String:
		earlyPuts(*(*string)(e.data))
	case abi.Int, abi.Int8, abi.Int16, abi.Int32, abi.Int64:
		var v int64
		if isDirectIface(t) {
			v = int64(uintptr(e.data))
		} else {
			v = *(*int64)(e.data)
		}
		negative := v < 0
		u := uint64(v)
		if negative {
			u = 0 - u
			earlyPuts("-")
		}
		earlyPutUint(u)
	case abi.Uint, abi.Uint8, abi.Uint16, abi.Uint32, abi.Uint64, abi.Uintptr:
		var v uint64
		if isDirectIface(t) {
			v = uint64(uintptr(e.data))
		} else {
			v = *(*uint64)(e.data)
		}
		earlyPutUint(v)
	}
}

func earlyGStatusName(status uint32) string {
	switch status {
	case _Grunnable:
		return "runnable"
	case _Grunning:
		return "running"
	case _Gwaiting:
		return "waiting"
	case _Gdead:
		return "dead"
	}
	return "unknown"
}

func earlyGoroutineLine(gp *g) {
	earlyPuts("goroutine ")
	earlyPutUint(gp.goid)
	earlyPuts(" [")
	earlyPuts(earlyGStatusName(readgstatus(gp)))
	earlyPuts("]:\n")
}

// earlyStackBoundsFor returns the [lo, hi) stack range a report should
// scan: the running G's fiber bounds when one exists, else the bootstrap
// stack's linker symbols (the scheduler G before any fiber exists, or code
// running before the scheduler was configured). Requiring lo keeps a
// corrupted sp from turning the scan into an unbounded memory walk.
func earlyStackBoundsFor(gp *g) (lo, hi uintptr) {
	if gp != nil && gp.context != nil {
		fc := &gp.context.platform.context
		if fc.stackHi != 0 && fc.stackLo != 0 {
			return fc.stackLo, fc.stackHi
		}
	}
	return uintptr(unsafe.Pointer(&baremetalStackEnd)), uintptr(unsafe.Pointer(&baremetalStackTop))
}

// earlyScanChain prints every return address on [sp, stackHi) (bounded by
// stackLo as well): the deepest call site sits at the lowest address, so #N
// grows toward main. Loads are bounded by the stack range, text-range
// filtered, and call-site verified.
// The architecture supplies earlyNormalizePC (Xtensa return addresses carry
// the call-window size in their top bits), earlyInText and earlyIsCallSite.
func earlyScanChain(sp, stackLo, stackHi uintptr) {
	if stackHi == 0 || sp == 0 || sp < stackLo || sp >= stackHi {
		return
	}
	frames := 0
	for w := sp &^ 3; w+4 <= stackHi && frames < maxEarlyFrames; w += 4 {
		raw := *(*uintptr)(unsafe.Pointer(w))
		pc := earlyNormalizePC(raw)
		if !earlyInText(pc) {
			continue
		}
		if !earlyIsCallSite(pc, raw) {
			continue
		}
		earlyPuts("#")
		earlyPutUint(uint64(frames))
		earlyPuts(" pc=")
		earlyPutHex(pc)
		earlyPuts("\n")
		frames++
	}
}

// earlyReportChain prints the running goroutine's line and scanned chain
// followed by the parked goroutines, sharing the exact shape between the Go
// panic path and the fault reporter.
func earlyReportChain(sp uintptr) {
	gp := currentGRaw()
	if gp != nil {
		earlyGoroutineLine(gp)
	}
	lo, hi := earlyStackBoundsFor(gp)
	earlyScanChain(sp, lo, hi)
	earlyDumpParkedGs(gp)
}

// earlyDumpParkedGs reports every other registered goroutine with the call
// chain preserved on its parked fiber: the fiber swap frame keeps the return
// address of the yielding function at [sp] and its frame pointer at [sp+4],
// so a scan from the saved sp reads the same shape as a live stack. Parked
// stacks cannot change while the report runs (single hart, cooperative
// scheduler, interrupts excluded from reporting).
func earlyDumpParkedGs(skip *g) {
	if !baremetalSched.started {
		return
	}
	for current := baremetalSched.all; current != nil; current = current.context.platform.allNext {
		if current == skip || current.context == nil {
			continue
		}
		fc := &current.context.platform.context
		if fc.sp == 0 || fc.stackLo == 0 || fc.sp <= fc.stackLo || fc.sp >= fc.stackHi {
			continue
		}
		earlyGoroutineLine(current)
		earlyScanChain(fc.sp, fc.stackLo, fc.stackHi)
	}
}

// panicParksForJTAG selects the terminal panic policy for the ESP
// baremetal targets: true parks forever after the early report (the state
// a JTAG attach needs stays pristine - TinyGo's own fatal path hangs the
// same way), false returns into the stdio-backed fatal path and its exit
// semantics.
const panicParksForJTAG = true

// earlyPanicReport is the front of the baremetal panic path: it prints the
// banner, the goroutine summary and the scanned chain before the stdio
// path gets a chance to fail. With panicParksForJTAG it then parks the core
// with the panicking state frozen; otherwise it returns into the usual
// TracePanic/fatal flow.
func earlyPanicReport(arg any) {
	if earlyReporting {
		return
	}
	earlyReporting = true
	ep := uintptr(baremetalGetSP())
	earlyPuts("llgo panic: ")
	earlyPanicValue(arg)
	earlyPuts("\nat sp=")
	earlyPutHex(ep)
	earlyPuts("\n")
	earlyReportChain(ep)
	if !panicParksForJTAG {
		earlyReporting = false
		return
	}
	// Park instead of returning into the fatal path: the exit sequence
	// churns the panicking goroutine's stack, destroying the very tear
	// evidence a JTAG attach would want. Everything above stays pristine.
	earlyReporting = false
	earlyPuts("\n[panic-park] state frozen for JTAG attach\n")
	earlyFlush()
	for {
	}
}
