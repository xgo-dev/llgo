package llvm

import (
	"bytes"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/internal/lir"
)

func (e *emitter) emitParamHomeReload(fs *funcState, h *paramHome, locID int, dstName string) string {
	ptrExpr := h.slot
	if h.isIndirectPtr {
		pTmp := fs.nextTmp("dbg.rp")
		e.out.WriteString("  ")
		e.out.WriteString(pTmp)
		e.out.WriteString(" = load ptr, ptr ")
		e.out.WriteString(h.slot)
		e.out.WriteString(", align ")
		e.out.WriteString(strconv.FormatInt(e.rt.addrSize, 10))
		e.out.WriteString(", !dbg !")
		e.out.WriteString(strconv.Itoa(locID))
		e.out.WriteByte('\n')
		ptrExpr = pTmp
	}
	tmp := dstName
	if tmp == "" {
		tmp = fs.nextTmp("dbg.r")
	}
	e.out.WriteString("  ")
	e.out.WriteString(tmp)
	e.out.WriteString(" = load ")
	e.out.WriteString(h.tyStr)
	e.out.WriteString(", ptr ")
	e.out.WriteString(ptrExpr)
	e.out.WriteString(", align ")
	e.out.WriteString(strconv.FormatInt(max(h.align, 1), 10))
	e.out.WriteString(", !dbg !")
	e.out.WriteString(strconv.Itoa(locID))
	e.out.WriteByte('\n')
	return tmp
}

func (e *emitter) reloadHomedParamArgs(fs *funcState, argIDs []int, locID int) func() {
	if fs.dbg == nil || len(fs.dbg.paramHomes) == 0 || len(argIDs) == 0 {
		return nil
	}
	type savedExpr struct {
		id   int
		expr string
	}
	var saved []savedExpr
	for _, id := range argIDs {
		h, ok := fs.dbg.paramHomes[id]
		if !ok || !h.needsReload {
			continue
		}
		already := false
		for _, s := range saved {
			if s.id == id {
				already = true
				break
			}
		}
		if already {
			continue
		}
		reloaded := e.emitParamHomeReload(fs, h, locID, "")
		saved = append(saved, savedExpr{id: id, expr: fs.valExpr[id]})
		fs.valExpr[id] = reloaded
	}
	if len(saved) == 0 {
		return nil
	}
	return func() {
		for _, s := range saved {
			fs.valExpr[s.id] = s.expr
		}
	}
}

func (e *emitter) reloadHomedValArgs(fs *funcState, vid lir.ValueID, locID int) func() {
	if fs.dbg == nil || len(fs.dbg.paramHomes) == 0 {
		return nil
	}
	nArgs := fs.fn.NumValueArgs(vid)
	if nArgs == 0 {
		return nil
	}
	argIDs := make([]int, nArgs)
	for ai := 0; ai < nArgs; ai++ {
		argIDs[ai] = int(fs.fn.ValueArg(vid, ai))
	}
	return e.reloadHomedParamArgs(fs, argIDs, locID)
}

func (e *emitter) emitPhiParamReloadsForBlock(fs *funcState, bi int, locID int) {
	if fs.dbg == nil || len(fs.dbg.phiParamReloads) == 0 {
		return
	}
	ids := fs.dbg.phiParamReloads[bi]
	for _, id := range ids {
		h := fs.dbg.paramHomes[id]
		if h == nil || !h.needsReload {
			continue
		}
		key := (uint64(uint32(bi)) << 32) | uint64(uint32(id))
		e.emitParamHomeReload(fs, h, locID, fs.dbg.phiReloadName[key])
	}
}

func (e *emitter) ensureInlSite(fds *funcDebugState, idx, depth int) int {
	if fds.inlCallLocIDs[idx] > 0 {
		return fds.inlCallLocIDs[idx]
	}
	ds := e.dbg
	sp := fds.sp
	inl := sp.InlSites[idx]
	if fds.inlScopeIDs[idx] == 0 {
		fds.inlScopeIDs[idx] = ds.internInlinedSubprogram(inl.CalleeSym, inl.CalleeLoc)
		fds.inlFileIDs[idx] = ds.mdFileForIdx(inl.CalleeLoc.FileIdx)
	}
	callLine := inl.CallLoc.Line
	if callLine == 0 {
		callLine = inl.Line
	}
	scope := fds.spID
	baseFile := fds.fileID
	inlinedAt := -1
	if inl.Parent >= 0 && int(inl.Parent) < len(sp.InlSites) && depth < len(sp.InlSites) {
		pIdx := int(inl.Parent)
		inlinedAt = e.ensureInlSite(fds, pIdx, depth+1)
		scope = fds.inlScopeIDs[pIdx]
		baseFile = fds.inlFileIDs[pIdx]
	} else if inl.CallScope > 0 && !e.lineTableOnly {
		scope = fds.scopeMDFor(inl.CallScope)
		baseFile = fds.scopeFileIDFor(inl.CallScope)
	}
	scope = ds.internFileScope(scope, inl.CallLoc.FileIdx, baseFile)
	locID := ds.internLoc(callLine, inl.CallLoc.Col, scope, inlinedAt)
	fds.inlCallLocIDs[idx] = locID
	return locID
}

func (e *emitter) debugLocFor(fs *funcState, loc lir.SrcLoc, inlSite, lexicalScope int32) int {
	if fs.dbg == nil {
		return -1
	}
	fds := fs.dbg
	scope := fds.spID
	baseFileID := fds.fileID
	inlinedAt := -1
	if inlSite > 0 && int(inlSite) <= len(fds.inlScopeIDs) {
		idx := int(inlSite) - 1
		inlinedAt = e.ensureInlSite(fds, idx, 0)
		scope = fds.inlScopeIDs[idx]
		baseFileID = fds.inlFileIDs[idx]
	} else if lexicalScope > 0 && !e.lineTableOnly {
		scope = fds.scopeMDFor(lexicalScope)
		baseFileID = fds.scopeFileIDFor(lexicalScope)
	}
	if !loc.IsValid() {
		if inlinedAt >= 0 {
			return e.dbg.internLoc(0, 0, scope, inlinedAt)
		}
		if lexicalScope > 0 && !e.lineTableOnly {
			return fds.scopeLine0LocFor(lexicalScope)
		}
		return fds.line0LocID
	}
	scope = e.dbg.internFileScope(scope, loc.FileIdx, baseFileID)
	return e.dbg.internLoc(loc.Line, loc.Col, scope, inlinedAt)
}

// isNonStackRuntimeGlueSym reports whether sym is a low-level runtime GC/TLS/
// coroutine glue helper that never unwinds or appears on user Go stack traces.
func isNonStackRuntimeGlueSym(sym string) bool {
	if strings.HasPrefix(sym, "__llgo.inline.") {
		return true
	}
	switch sym {
	case "runtime.tlsPtr", "runtime.getClosureCtx", "runtime.setClosureCtx",
		"runtime.gcPush", "runtime.gcPush1", "runtime.gcPush2",
		"runtime.gcPush3", "runtime.gcPush4", "runtime.gcPushN", "runtime.gcPop",
		"runtime.gcWriteBarrier", "runtime.gcWriteBarrierRange",
		"runtime.dstackPush", "runtime.dstackPushOff", "runtime.dstackPop",
		"runtime.coroAllocFrame", "runtime.coroAllocFrameDesc", "runtime.coroFreeFrame", "runtime.coroSuspend",
		"runtime.ehEnterWrap", "runtime.ehLeaveWrap", "runtime.keepAlive",
		"__llgo.pm.gcPop", "__llgo.pm.gcPush", "__llgo.pm.gcPush1", "__llgo.pm.gcPush2",
		"__llgo.pm.gcPush3", "__llgo.pm.gcPush4", "__llgo.pm.gcPushN",
		"__llgo.pm.gcWriteBarrier", "__llgo.pm.gcWriteBarrierCheck",
		"__llgo.pm.gcWriteBarrierRange", "__llgo.pm.gcWriteBarrierRangeCheck",
		"__llgo.pm.gcShadeCheck", "__llgo.pm.gcDelCheck",
		"__llgo.pm.coroAllocFrame", "__llgo.pm.coroFreeFrame", "__llgo.pm.coroAllocFrameDesc",
		"__llgo.coro.ensureFrame":
		return true
	}
	return false
}

// valueNeedsLineTableDebugLoc reports whether v can appear on a runtime call
// stack or synchronously trap, requiring exact !dbg / inlinedAt metadata in
// lineTableOnly mode and preventing MachineOutliner from stripping its call or
// trap site DebugLoc under -Os/-Oz. Pure arithmetic, address calculations,
// non-stack runtime glue, and non-faulting loads/stores return false so
// lineTableOnly IR stays compact and pure leaf functions remain outlinable.
func valueNeedsLineTableDebugLoc(v *lir.Value, asyncUnwind bool) bool {
	switch v.Op {
	case lir.OpCall:
		return !isNonStackRuntimeGlueSym(v.AuxSym)
	case lir.OpCallIndirect, lir.OpInlineAsm, lir.OpResume,
		lir.OpSDiv, lir.OpUDiv, lir.OpSRem, lir.OpURem:
		return true
	case lir.OpLLVMIntrinsic:
		return v.AuxSym == "llvm.trap" || v.AuxSym == "llvm.ubsantrap" || v.AuxSym == "llvm.debugtrap"
	case lir.OpLoad, lir.OpStore, lir.OpAtomicLoad, lir.OpAtomicStore,
		lir.OpAtomicRMW, lir.OpAtomicCmpXchg, lir.OpMemcpy, lir.OpMemmove, lir.OpMemset:
		return asyncUnwind
	default:
		return false
	}
}

// valueNeedsLineTableInlChain reports whether v can appear on a runtime call
// stack or synchronously trap, requiring !dbg / inlinedAt metadata in
// lineTableOnly mode.
func (e *emitter) valueNeedsLineTableInlChain(fs *funcState, v *lir.Value) bool {
	async := e.opts.AsyncUnwind || fs.fn.Spec.HasAttr(lir.AttrUWTableAsync) ||
		(e.opts.DisableShrinkWrap && fs.fn.Spec.HasAttr(lir.AttrUWTableSync))
	return valueNeedsLineTableDebugLoc(v, async)
}

func (e *emitter) debugLocForValue(fs *funcState, v *lir.Value) int {
	if fs.dbg == nil || v == nil {
		return -1
	}
	if e.lineTableOnly {
		if !e.valueNeedsLineTableInlChain(fs, v) {
			// LLVM's Verifier strips all debug info from the module if a
			// function with a DISubprogram contains a debug-location-free call
			// to an inlinable defined callee that itself carries a DISubprogram.
			if v.Op == lir.OpCall {
				if callee := e.definedFuncs[v.AuxSym]; callee != nil &&
					!callee.Spec.HasAttr(lir.AttrNoInline) &&
					e.funcDebugSubprogram(callee) != nil {
					return fs.dbg.line0LocID
				}
			}
			return -1
		}
	}
	return e.debugLocFor(fs, v.Loc, v.InlSite, v.Scope)
}

func (e *emitter) debugLocForBlock(fs *funcState, b *lir.Block) int {
	if fs.dbg == nil || b == nil {
		return -1
	}
	if b.Kind() == lir.BlockInvoke && b.NumControls() > 0 {
		var cv lir.Value
		fs.fn.FillValue(b.Control(0), &cv)
		return e.debugLocForValue(fs, &cv)
	}
	if e.lineTableOnly {
		return -1
	}
	return e.debugLocFor(fs, b.TermLoc(), b.TermInlSite(), b.TermScope())
}

var (
	dbgPrefix2Spaces  = []byte("  ")
	dbgPrefix4Spaces  = []byte("    ")
	dbgPrefixToLabel  = []byte("          to label ")
	dbgPrefixCatch    = []byte("          catch ")
	dbgLineCleanup    = []byte("          cleanup")
	dbgSepAssign      = []byte(" = ")
	dbgLineCloseBrack = []byte("]")
	dbgPrefixSwitch   = []byte("switch ")
	dbgPrefixInvoke   = []byte("invoke ")
	dbgPrefixLandPad  = []byte("landingpad ")
	dbgPrefixAlloca   = []byte("alloca ")
	dbgPrefixPhi      = []byte("phi ")
)

// emitOutlineLocAnchor emits a zero-byte sideeffecting inline-asm marker
// carrying !dbg !<locID> and a unique comment keyed by locID. LLVM's
// MachineOutliner treats inline asm as an outlining barrier and preserves the
// exact DWARF .loc and DW_TAG_inlined_subroutine range for outlined calls while
// memory(inaccessiblemem: readwrite) keeps program memory analysis unimpeded.
func (e *emitter) emitOutlineLocAnchor(locID int) {
	e.out.WriteString(`  call void asm sideeffect "/*`)
	e.out.WriteInt(int64(locID))
	e.out.WriteString(`*/", ""() nounwind memory(inaccessiblemem: readwrite), !dbg !`)
	e.out.WriteInt(int64(locID))
	e.out.WriteByte('\n')
}

// emitWithDbgLoc runs fn while capturing its emitted LLVM IR into e.dbgBuf,
// then appends `, !dbg !<locID>` to every emitted instruction line (respecting
// multi-line invoke, switch, and landingpad syntax and skipping labels/allocas).
func (e *emitter) emitWithDbgLoc(locID int, fn func() error) error {
	if locID < 0 {
		return fn()
	}
	e.dbgBuf.Reset()
	e.out, e.dbgBuf = e.dbgBuf, e.out
	err := fn()
	e.out, e.dbgBuf = e.dbgBuf, e.out
	if err != nil {
		return err
	}
	e.writeWithDbgLoc(e.dbgBuf.Bytes(), locID)
	return nil
}

func (e *emitter) writeWithDbgLoc(chunk []byte, locID int) {
	if len(chunk) == 0 {
		return
	}
	var suffixBuf [32]byte
	suffix := append(suffixBuf[:0], ", !dbg !"...)
	suffix = strconv.AppendInt(suffix, int64(locID), 10)

	rest := chunk
	for len(rest) > 0 {
		nl := bytes.IndexByte(rest, '\n')
		var line, nextRest []byte
		if nl < 0 {
			line = rest
			nextRest = nil
		} else {
			line = rest[:nl]
			nextRest = rest[nl+1:]
		}
		if len(nextRest) == 0 && nl < 0 && len(line) == 0 {
			break
		}
		attach := false
		if bytes.HasPrefix(line, dbgPrefix2Spaces) {
			if bytes.HasPrefix(line, dbgPrefix4Spaces) {
				// Continuation line of invoke, landingpad, or switch case.
				if bytes.HasPrefix(line, dbgPrefixToLabel) || bytes.HasPrefix(line, dbgPrefixCatch) {
					attach = true
				} else if bytes.Equal(line, dbgLineCleanup) {
					nextIsCatch := bytes.HasPrefix(nextRest, dbgPrefixCatch)
					attach = !nextIsCatch
				}
			} else {
				trimmed := line[2:]
				rhs := trimmed
				if eq := bytes.Index(trimmed, dbgSepAssign); eq >= 0 {
					rhs = trimmed[eq+3:]
				}
				switch {
				case bytes.Equal(trimmed, dbgLineCloseBrack):
					attach = true
				case bytes.HasPrefix(rhs, dbgPrefixSwitch),
					bytes.HasPrefix(rhs, dbgPrefixInvoke),
					bytes.HasPrefix(rhs, dbgPrefixLandPad),
					bytes.HasPrefix(rhs, dbgPrefixAlloca),
					bytes.HasPrefix(rhs, dbgPrefixPhi):
					attach = false
				default:
					attach = true
				}
			}
		}
		e.out.Write(line)
		if attach {
			e.out.Write(suffix)
		}
		e.out.WriteByte('\n')
		rest = nextRest
	}
}
