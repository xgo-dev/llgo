package llvm

import (
	"slices"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/internal/lir"
)

const tlsAddrIntrinsic = "llvm.threadlocal.address.p0"

func isRuntimeCGU(id string) bool {
	return id == "runtime" || strings.HasPrefix(id, "runtime#")
}

func coldTLSHelperSym(tlsSym string) string {
	return "__llgo.tls.cold." + tlsSym
}

func (e *emitter) coldTLSUsePreserveMost() bool {
	return e.rt.isMachO && e.rt.addrSize == 8
}

func (e *emitter) registerColdTLSHelper(tlsSym string) string {
	e.registerIntrinsic(tlsAddrIntrinsic, "ptr", []string{"ptr"}, nil)
	if e.coldTLSHelpers == nil {
		e.coldTLSHelpers = make(map[string]bool, 2)
	}
	e.coldTLSHelpers[tlsSym] = true
	return coldTLSHelperSym(tlsSym)
}

// emitTLSSymAddr materializes the address of a thread-local global.
// In entry block b0 (and on ELF/COFF targets where TLS access is a cheap
// register-relative sequence), it uses @llvm.threadlocal.address.p0 so LLVM
// CSEs and keeps the base pointer in a register across calls.
// On Darwin Mach-O, @llvm.threadlocal.address.p0 lowers to an indirect
// _tlv_get_addr call yet is speculatable+readnone, letting LICM/SimplifyCFG
// hoist it out of cold branches onto TLS-free fast paths. Non-entry blocks on
// Darwin Mach-O therefore route through a module-internal noinline cold helper
// anchored with an empty sideeffect barrier.
func (e *emitter) emitTLSSymAddr(fs *funcState, v *lir.Value) error {
	dst := fs.valExpr[int(v.ID)]
	base := dst
	if v.AuxInt != 0 {
		base = fs.nextTmp("tls")
	}
	if e.rt.isMachO && fs.curBlockIdx != 0 && !isRuntimeCGU(e.cgu.ID) {
		e.emitColdTLSCall(base, v.AuxSym)
	} else {
		e.registerIntrinsic(tlsAddrIntrinsic, "ptr", []string{"ptr"}, nil)
		e.out.WriteString("  ")
		e.out.WriteString(base)
		e.out.WriteString(" = call ptr ")
		e.out.WriteString(quoteSym(tlsAddrIntrinsic))
		e.out.WriteString("(ptr ")
		e.out.WriteString(quoteSym(v.AuxSym))
		e.out.WriteString(")\n")
	}
	if v.AuxInt != 0 {
		e.out.WriteString("  ")
		e.out.WriteString(dst)
		e.out.WriteString(" = getelementptr i8, ptr ")
		e.out.WriteString(base)
		e.out.WriteString(", ")
		e.out.WriteString(e.rt.addrIntType)
		e.out.WriteByte(' ')
		e.out.WriteString(strconv.FormatInt(v.AuxInt, 10))
		e.out.WriteByte('\n')
	}
	return nil
}

func (e *emitter) emitColdTLSCall(dst, tlsSym string) {
	helperSym := e.registerColdTLSHelper(tlsSym)
	e.out.WriteString("  ")
	e.out.WriteString(dst)
	e.out.WriteString(" = call ")
	if e.coldTLSUsePreserveMost() {
		e.out.WriteString("preserve_mostcc ")
	}
	e.out.WriteString("ptr ")
	e.out.WriteString(quoteSym(helperSym))
	e.out.WriteString("() nounwind\n")
}

// tryEmitColdRuntimeTLSPtrCall intercepts non-entry calls to an attached
// available_externally runtime.tlsPtr hook on Darwin Mach-O and routes them
// through the non-speculatable module-internal cold TLS helper so LLVM never
// inlines and hoists @llvm.threadlocal.address.p0 onto a hot fast path or loop
// preheader.
func (e *emitter) tryEmitColdRuntimeTLSPtrCall(fs *funcState, v *lir.Value, callee *lir.Func, isInvoke bool) bool {
	if !e.rt.isMachO || isInvoke || fs.curBlockIdx == 0 {
		return false
	}
	if v.AuxSym != "runtime.tlsPtr" || v.NumArgs() != 0 || v.Type().Kind() != lir.PhysPtr {
		return false
	}
	if !fs.tlsGlobals["runtime.gTLS"] || callee == nil || callee.NumBlocks() == 0 {
		return false
	}
	if callee.Spec.Linkage != lir.LinkAvailableExternally {
		return false
	}
	e.emitColdTLSCall(fs.valExpr[int(v.ID)], "runtime.gTLS")
	return true
}

func (e *emitter) emitColdTLSHelpers() {
	if len(e.coldTLSHelpers) == 0 {
		return
	}
	syms := make([]string, 0, len(e.coldTLSHelpers))
	for sym := range e.coldTLSHelpers {
		syms = append(syms, sym)
	}
	slices.Sort(syms)
	for _, tlsSym := range syms {
		e.out.WriteString("\ndefine internal ")
		if e.coldTLSUsePreserveMost() {
			e.out.WriteString("preserve_mostcc ")
		}
		e.out.WriteString("ptr ")
		e.out.WriteString(quoteSym(coldTLSHelperSym(tlsSym)))
		e.out.WriteString("() noinline nounwind memory(none) {\n")
		e.out.WriteString("entry:\n")
		e.out.WriteString("  %v = call ptr ")
		e.out.WriteString(quoteSym(tlsAddrIntrinsic))
		e.out.WriteString("(ptr ")
		e.out.WriteString(quoteSym(tlsSym))
		e.out.WriteString(")\n")
		e.out.WriteString("  %r = call ptr asm \"\", \"=r,0\"(ptr %v) nounwind memory(none)\n")
		e.out.WriteString("  ret ptr %r\n")
		e.out.WriteString("}\n")
	}
}
