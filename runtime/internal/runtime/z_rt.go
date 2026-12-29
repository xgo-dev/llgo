/*
 * Copyright (c) 2024 The XGo Authors (xgo.dev). All rights reserved.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package runtime

import (
	"unsafe"

	"github.com/xgo-dev/llgo/runtime/internal/clite/setjmp"
)

// -----------------------------------------------------------------------------

// panicNode is LLGo's longjmp-backed counterpart of the standard runtime's
// _panic record. prev is the _panic.link equivalent; defer_ records the
// explicit defer frame currently owning the unwind.
type panicNode struct {
	prev   unsafe.Pointer
	arg    any
	defer_ *Defer
}

type recoverState struct {
	frame  unsafe.Pointer
	panic_ unsafe.Pointer
}

// movePanicToDefer advances a panic and the goroutine's unwind cursor to the
// next defer frame. A longjmp can reach a parent's rethrow block before the
// child's normal defer cleanup restores gp.defer_, so both cursors are updated
// here. A panic already unwinding that frame has been replaced by this newer
// panic and must not resume if the newer panic is recovered farther down the
// defer chain.
func (gp *g) movePanicToDefer(node *panicNode, link *Defer) {
	for node.prev != nil {
		prev := (*panicNode)(node.prev)
		if prev.defer_ != link {
			break
		}
		node.prev = prev.prev
		if gp.recoverPanic == unsafe.Pointer(prev) {
			gp.recoverPanic = nil
		}
		FreeRoot(unsafe.Pointer(prev))
	}
	node.defer_ = link
	gp.defer_ = link
}

// Recover recovers a panic.
//
// Keep Recover as a distinct frame: Win64 SEH recoverFrameMarks unwinds a
// fixed depth (recoverFrameMarks -> recoverMark -> Recover -> deferred fn)
// to identify the recovering deferred function.
//
//go:noinline
func Recover(token unsafe.Pointer) (ret any) {
	gp := getg()
	if token == nil || token != gp.recoverFrame {
		return nil
	}
	ptr := gp.recoverPanic
	if ptr == nil || ptr != gp.panic_ {
		return nil
	}
	ret = recoverActive(gp, ptr)
	// The deferred function that recovers keeps observing the panic
	// stack until it returns (gc runs defers on top of it). The public
	// runtime marks its frame so the pc snapshot stays spliceable that
	// long; the mark reads the frame-pointer chain, which after
	// siglongjmp can reach a stale/unmapped slot, so the guarded read
	// lives in the package that has a page probe (RecoverMark). Nil
	// when lib/runtime is not linked — no snapshot machinery, nothing
	// to mark.
	if RecoverMark != nil {
		RecoverMark()
	}
	return
}

//go:noinline
func recoverActive(gp *g, ptr unsafe.Pointer) (ret any) {
	node := (*panicNode)(ptr)
	gp.panic_ = node.prev
	// Keep the activation token until its deferred call returns, so a
	// same-value repanic can reuse the original snapshot. Clearing the
	// eligible panic still prevents any subsequent recover from succeeding.
	gp.recoverPanic = nil
	ret = node.arg
	FreeRoot(unsafe.Pointer(node))
	if panicCallerSnapshotAvailable() {
		gp.panicPCs.recovered = recoveredPanic{value: ret, frame: gp.recoverFrame}
	}
	return
}

// StartRecoverFrame enables direct recover calls made by the deferred function
// currently being invoked from frame. The eligible panic is captured here,
// while the runtime is still executing the defer frame that selected it. A
// nested defer frame can then distinguish its own panic from an outer panic
// suspended in the direct deferred activation. This is LLGo's explicit-defer
// counterpart to gorecover locating the matching _panic through stack frames.
func StartRecoverFrame(frame unsafe.Pointer) recoverState {
	gp := getg()
	old := recoverState{frame: gp.recoverFrame, panic_: gp.recoverPanic}
	gp.recoverFrame = frame
	gp.recoverPanic = nil
	if ptr := gp.panic_; ptr != nil && (*panicNode)(ptr).defer_ == gp.defer_ {
		gp.recoverPanic = ptr
	}
	return old
}

// EndRecoverFrame restores direct recover permission after a deferred call.
func EndRecoverFrame(state recoverState) {
	gp := getg()
	if gp.panicPCs.recovered.frame == gp.recoverFrame {
		gp.panicPCs.recovered = recoveredPanic{}
		clearPanicCallerSnapshot()
	}
	gp.recoverFrame = state.frame
	gp.recoverPanic = state.panic_
}

// BindRecoverFrame replaces a deferred function's code token with the unique
// stack token for this invocation. A recursive invocation of the same function
// sees the already-bound outer token and is therefore not allowed to recover.
func BindRecoverFrame(function, activation unsafe.Pointer) {
	gp := getg()
	if gp.recoverFrame == function {
		gp.recoverFrame = activation
	}
}

// StartRecoverFrameAlias maps a direct deferred transparent wrapper to the
// wrapped function while the wrapper calls into it. This is the explicit-defer
// analogue of gorecover ignoring abi.FuncIDWrapper frames.
func StartRecoverFrameAlias(from, to unsafe.Pointer) unsafe.Pointer {
	gp := getg()
	old := gp.recoverFrame
	if old == from {
		gp.recoverFrame = to
	}
	return old
}

// EndRecoverFrameAlias restores only the direct-call token. Transparent
// wrappers share their caller's eligible panic rather than opening a nested
// defer scope.
func EndRecoverFrameAlias(frame unsafe.Pointer) {
	gp := getg()
	// The wrapped activation has returned too; do not retain its recovered
	// value when restoring the transparent wrapper's direct-call token.
	if gp.recoverFrame != frame && gp.panicPCs.recovered.frame == gp.recoverFrame {
		gp.panicPCs.recovered = recoveredPanic{}
		clearPanicCallerSnapshot()
	}
	gp.recoverFrame = frame
}

// panicIsSuspended reports whether ptr belongs to an outer panic whose direct
// deferred function is still running. It must not resume from one of that
// function's nested defer frames; the outer dispatcher resumes it after the
// direct call returns and restores its caller's recover scope.
func (gp *g) panicIsSuspended(ptr unsafe.Pointer) bool {
	return ptr != nil && ptr == gp.recoverPanic
}

// abortPanics discards panics superseded by Goexit. The standard runtime
// represents Goexit by a goexit _panic that aborts the linked panic records
// while unwinding. LLGo stores Goexit separately on g, so it performs the
// equivalent state transition before starting its longjmp unwind.
func (gp *g) abortPanics() {
	for gp.panic_ != nil {
		node := (*panicNode)(gp.panic_)
		gp.panic_ = node.prev
		FreeRoot(unsafe.Pointer(node))
	}
	gp.recoverFrame = nil
	gp.recoverPanic = nil
	gp.panicPCs.recovered = recoveredPanic{}
	clearPanicCallerSnapshot()
}

// RecoverMark, set by the public runtime package, records the recovering
// frame for panic-snapshot splicing.
var RecoverMark func()

const (
	// LLGoFiles: the frame-pointer helper must live in the runtime core —
	// programs that never import "runtime" still link Recover.
	LLGoFiles = "_wrap/fp.c; _wrap/synctest_heap.c; _wrap/gc_diag_arena.c" + tracebackLLGoFiles + platformSetjmpLLGoFiles + platformFaultLLGoFiles + platformLLGoFiles + maxprocsLLGoFiles + softAtomicLLGoFiles + wasiGCLLGoFiles + aesCPULLGoFiles + chanSignalLLGoFiles + atomicRiscv32LLGoFiles + fiberLLGoFiles + clockBaremetalLLGoFiles + memmoveRiscv32LLGoFiles + divRiscv32LLGoFiles + earlyPanicLLGoFiles + idleWaitLLGoFiles + hartRiscv32LLGoFiles
)

//go:linkname c_framepointer C.llgo_framepointer
func c_framepointer() unsafe.Pointer

// Panic panics with a value.
func Panic(v any) {
	if v == nil {
		v = &PanicNilError{}
	}
	capturePanicCallerFrames(v)
	if PanicPCSnapshot != nil {
		PanicPCSnapshot(v)
	}
	gp := getg()
	// A longjmp discards the argument's original stack roots. Keep the panic
	// payload in scanned, explicitly owned storage until recovery or exit.
	// Plain C malloc is invisible to the collector, even on native targets.
	ptr := (*panicNode)(AllocRoot(unsafe.Sizeof(panicNode{})))
	ptr.prev = gp.panic_
	ptr.arg = v
	ptr.defer_ = gp.defer_
	gp.panic_ = unsafe.Pointer(ptr)

	Rethrow(gp.defer_)
}
func Goexit() {
	if wasmSchedulerProof {
		requireWasmScheduler()
	}
	gp := getg()
	gp.abortPanics()
	gp.goexit = true
	Rethrow(gp.defer_)
}

// Supplied by the entry module, as in Go's linker/runtime contract:
// https://github.com/golang/go/blob/go1.27.3/src/runtime/runtime2.go#L1499-L1503
//
//llgo:link islibrary C.runtime.islibrary
var islibrary bool

//llgo:link isarchive C.runtime.isarchive
var isarchive bool

// llgoRuntimeMultiThread stays true in shared runtime archives. A closed
// single-goroutine native executable overrides it to false at the final link
// so LTO can omit unused thread-lifecycle teardown and itab mutex locking.
var llgoRuntimeMultiThread bool

func init() {
	gp := getg()
	gp.isMain = true
	if !islibrary && !isarchive {
		markTracebackOwned(gp)
	}
}

// -----------------------------------------------------------------------------

// TracePanic prints panic message.
func TracePanic(v any) {
	print("panic: ")
	printany(v)
	println("\n")
}

// PanicTraceback, when set by the public runtime package, prints a
// Go-style stack trace for an unrecovered panic and reports whether it
// printed anything; the clite frame dump remains the fallback.
var PanicTraceback func(skip int) bool

// PanicSignal converts a hardware signal into the same Go panic the
// legacy signal handler raised.
func PanicSignal(sig int) {
	switch sig {
	case 8: // SIGFPE
		panic(errorString("integer divide by zero"))
	default: // SIGSEGV, SIGBUS
		panic(errorString("invalid memory address or nil pointer dereference"))
	}
}

/*
func stringTracef(fp c.FilePtr, format *c.Char, s String) {
	cs := c.Alloca(uintptr(s.len) + 1)
	c.Fprintf(fp, format, CStrCopy(cs, s))
}
*/

// -----------------------------------------------------------------------------

// New allocates memory and initializes it to zero.
func New(t *Type) unsafe.Pointer {
	return allocZTyped(t.Size_, uintptr(t.Align_), t.Pointers())
}

// NewArray allocates memory for an array and initializes it to zero.
func NewArray(t *Type, n int) unsafe.Pointer {
	return newarray(t, n)
}

// -----------------------------------------------------------------------------

// TODO(xsw): check this
// must match declarations in runtime/map.go.
const MaxZero = 1024

var ZeroVal [MaxZero]byte

// -----------------------------------------------------------------------------

type SigjmpBuf struct {
	Unused [setjmp.SigjmpBufSize]byte
}

// -----------------------------------------------------------------------------
