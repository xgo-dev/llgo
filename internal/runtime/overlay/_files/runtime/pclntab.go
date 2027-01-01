//go:build llgo && !freestanding

package runtime

import "unsafe"

// Compact linked .llgo_pcln reader (v1 external and v2 compact embedded),
// virtual inline-frame PC table, and off-heap string join cache for
// runtime.Caller, Callers, CallersFrames, FuncForPC, and Stack.

const (
	rtVirtPoolSize   = 2048
	rtVirtHashSize   = 4096
	rtMaxInlineDepth = 16
)

type (
	rtLogicalFrame struct {
		name, file string
		line       int
		entry      uintptr
		isInl      bool
	}
	rtVirtFrame struct {
		physPC, entry uintptr
		depth         uint32
		file          string
		line          int
		fn            *Func
	}
	pclnInlNode struct {
		idx, parent                 int32
		nameIdx, callFileIdx, cLine uint32
	}
)

var (
	rtVirtLock   rtMutex
	rtVirtCount  uint32
	rtVirtPool   [rtVirtPoolSize]rtVirtFrame
	rtVirtFuncs  [rtVirtPoolSize]Func
	rtVirtHash   [rtVirtHashSize]uint16
	rtGoexitFunc = Func{name: "runtime.goexit"}
	rtGoexitVirt = rtVirtFrame{fn: &rtGoexitFunc}
)

//go:nosplit
func pclnScanRoots() {
	pclnScanSymRoots()
	for i := 0; i < pcCacheSize; i++ {
		if e := &rtPCCache[i]; e.fn != nil {
			gcShade(unsafe.Pointer(e.fn))
			pclnShadeStr(e.fn.name)
		}
		pclnShadeStr(rtPCCache[i].file)
	}
	for i := 0; i < min(int(rtAtomicLoad32(&rtVirtCount)), rtVirtPoolSize); i++ {
		pclnShadeStr(rtVirtPool[i].file)
		pclnShadeStr(rtVirtFuncs[i].name)
	}
}

func rtPCLNLoadExternal() *rtPCLNTable {
	if rtPCLNExternalEnabled() {
		return rtLoadExternalPCLN()
	}
	return nil
}

func rtPCLNBackgroundPreload() {
	_ = rtEnsurePCLNTable()
}

// rtInitPCLNLoad applies non-background external PCLN loading policies at
// program startup before user package initializers and main.main execute:
//   - lazy (0): load on first lookup, soft-failing on missing sidecar.
//   - required (1): load eagerly at startup and abort fatally if unavailable.
//   - none (3): disable runtime sidecar loading while keeping offline sidecars.
func rtInitPCLNLoad(policy uint32) {
	rtAtomicStore32(&rtPCLNLoadPolicy, policy)
	switch policy {
	case pclnLoadPolicyNone:
		if rtAtomicCas32(&rtPCLNInitState, 0, 1) {
			atomicStorePointer(&rtPCLNTablePtr, unsafe.Pointer(&rtPCLNTable{}))
			rtAtomicStore32(&rtPCLNInitState, 2)
			osFutexWake(&rtPCLNInitState, 1<<20)
		}
	case pclnLoadPolicyRequired:
		if !rtPCLNExternalEnabled() {
			return
		}
		tbl := rtEnsurePCLNTable()
		if tbl == nil || tbl.count == 0 {
			rtFatalWrite("fatal error: runtime: failed to load required external pclntab\n")
			osExit(2)
		}
	}
}

// rtInitPCLNBackground starts eager external PCLN preloading on a background
// goroutine using a raw function pointer supplied by the synthesized startup
// entry so package runtime avoids a syntactic `go` statement (which would
// activate loop-preemption IPA in single-goroutine programs).
func rtInitPCLNBackground(fn unsafe.Pointer) {
	rtAtomicStore32(&rtPCLNLoadPolicy, pclnLoadPolicyBackground)
	if !rtPCLNExternalEnabled() || fn == nil {
		return
	}
	newproc(fn, nil)
}

func pclnScanLinesV2(p uintptr, numFiles, pcOff uint64, pcShift uint, needEnd bool) (initFile uint32, initLine int64, leafFile, leafLine uint32, hasLine bool, nextP uintptr) {
	var curPC, f0 uint64
	if *(*byte)(unsafe.Pointer(p)) == 0 {
		curPC, p = pclnReadULEB128(p + 1)
		curPC <<= pcShift
	}
	ln0, p := pclnReadULEB128(p)
	if numFiles > 1 {
		f0, p = pclnReadULEB128(p)
	}
	initFile, initLine = uint32(f0), int64(ln0)
	var lastLine [16]int32
	curFile, curLine, altFile, altLine := initFile, initLine, ^uint32(0), int64(0)
	if curFile < 16 {
		lastLine[curFile] = int32(curLine)
	}
	done := curPC > pcOff
	if !done {
		hasLine, leafFile, leafLine = true, initFile, uint32(initLine)
	}
	for !done || needEnd {
		op := *(*byte)(unsafe.Pointer(p))
		p++
		if op == 0 {
			break
		}
		if op <= 2 {
			var f uint32
			if op == 1 {
				f, p = pclnReadU32(p)
			}
			if !done {
				if curFile < 16 {
					lastLine[curFile] = int32(curLine)
				}
				if op == 2 {
					altFile, curFile, altLine, curLine = curFile, altFile, curLine, altLine
				} else {
					altFile, altLine, curFile, curLine = curFile, curLine, f, 0
					if curFile < 16 {
						curLine = int64(lastLine[curFile])
					}
				}
			}
			continue
		}
		steps, ld := uint64(0), int64(0)
		if op >= 0x20 {
			steps, ld = uint64((op-0x20)>>4)+1, int64((op-0x20)&15)-4
		} else {
			if steps = uint64(op-4) + 1; op == 3 {
				steps, p = pclnReadULEB128(p)
			}
			var zz uint64
			zz, p = pclnReadULEB128(p)
			ld = int64((zz >> 1) ^ -(zz & 1))
		}
		if !done {
			if nextPC := curPC + (steps << pcShift); nextPC > pcOff {
				done = true
			} else {
				curPC, curLine, leafFile, leafLine = nextPC, curLine+ld, curFile, uint32(curLine+ld)
			}
		}
	}
	return initFile, initLine, leafFile, leafLine, hasLine, p
}

func pclnV2Leaf(e *pclnRawEntry, pcOff uint64, needName, needInl bool) (hdr byte, pcShift uint, fnName string, filesBase, numFiles, inlBase, numInl, p uintptr, initFile uint32, initLine int64, leafFile string, leafLine int) {
	base := uintptr(e.payload)
	hdr = *(*byte)(unsafe.Pointer(base))
	if e.flags&pclnFlagPCShift2 != 0 {
		pcShift = 2
	}
	fnName, p = pclnV2Name(base, needName)
	nf, ni := uint64((hdr>>3)&3), uint64((hdr>>5)&3)
	if nf == 3 {
		nf, p = pclnReadULEB128(p)
	}
	filesBase, numFiles, p = p, uintptr(nf), p+uintptr(nf)*4
	if ni == 3 {
		ni, p = pclnReadULEB128(p)
	}
	inlBase, numInl, p = p, uintptr(ni), p+uintptr(ni)*4
	if hdr&2 == 0 {
		return
	}
	if hdr&0x80 != 0 {
		var ln uint64
		ln, p = pclnReadULEB128(p)
		initLine, leafFile, leafLine = int64(ln), pclnResolveAt(filesBase, numFiles, 0), int(ln)
		return
	}
	var lf, ll uint32
	var ok bool
	initFile, initLine, lf, ll, ok, p = pclnScanLinesV2(p, uint64(numFiles), pcOff, pcShift, needInl)
	if ok {
		leafFile, leafLine = pclnResolveAt(filesBase, numFiles, lf), int(ll)
	}
	return
}

func pclnDecodeInlV2(p uintptr, initFile uint32, initLine int64, pcOff uint64, pcShift uint, fnName, leafFile string, leafLine int, filesBase, numFiles, inlBase, numInl, fnAddr uintptr, out *[rtMaxInlineDepth]rtLogicalFrame) int {
	numNodes, p := pclnReadULEB128(p)
	var stackNodes [256]pclnInlNode
	var extNodes unsafe.Pointer
	var allocSz uintptr
	if numNodes > 256 {
		allocSz = pclnPageAlign(uintptr(numNodes) * unsafe.Sizeof(pclnInlNode{}))
		if extNodes = osAllocPages(allocSz); extNodes == nil {
			out[0] = rtLogicalFrame{name: fnName, file: leafFile, line: leafLine, entry: fnAddr}
			return 1
		}
	}
	curCF, prevCL := initFile, initLine
	for i := uint64(0); i < numNodes; i++ {
		tag := *(*byte)(unsafe.Pointer(p))
		p++
		par, nIdx, ld := int32(-1), uint32((tag>>2)&7), int64(tag&3)
		if pm := (tag >> 5) & 3; pm == 1 {
			par = int32(i) - 1
		} else if pm == 2 {
			var pv uint32
			pv, p = pclnReadU32(p)
			par = int32(pv)
		}
		if tag&0x80 == 0 {
			curCF, p = pclnReadU32(p)
		}
		if nIdx == 7 {
			nIdx, p = pclnReadU32(p)
		}
		if ld == 3 {
			var zz uint64
			zz, p = pclnReadULEB128(p)
			ld = int64((zz >> 1) ^ -(zz & 1))
		}
		prevCL += ld
		node := pclnInlNode{int32(i), par, nIdx, curCF, uint32(prevCL)}
		if extNodes == nil {
			stackNodes[i] = node
		} else {
			*(*pclnInlNode)(unsafe.Add(extNodes, uintptr(i)*unsafe.Sizeof(pclnInlNode{}))) = node
		}
	}
	numRanges, p := pclnReadULEB128(p)
	var prevHi uint64
	prevNid, matched := int32(-1), int32(-1)
	for i := uint64(0); i < numRanges; i++ {
		op := *(*byte)(unsafe.Pointer(p))
		p++
		var gap, rlen uint64
		nid := prevNid
		if op < 0x80 {
			nid, gap, rlen = prevNid+int32(op>>6), uint64((op>>3)&7), uint64(op&7)+1
		} else {
			if op < 0xfd {
				gap, rlen = uint64((op-0x80)>>3), uint64(op&7)+1
			} else {
				gap, p = pclnReadULEB128(p)
				rlen, p = pclnReadULEB128(p)
			}
			if op == 0xfe {
				nid = prevNid + 1
			} else if op != 0xfd {
				var nv uint32
				nv, p = pclnReadU32(p)
				nid = int32(nv)
			}
		}
		lo := prevHi + gap
		prevHi, prevNid = lo+rlen, nid
		if pcOff < (prevHi << pcShift) {
			if pcOff >= (lo<<pcShift) && nid >= 0 && uint64(nid) < numNodes {
				matched = nid
			}
			break
		}
	}
	count, curFile, curLine := 0, leafFile, leafLine
	for cur := matched; cur >= 0 && uint64(cur) < numNodes && count < rtMaxInlineDepth-1; {
		var nd pclnInlNode
		if extNodes == nil {
			nd = stackNodes[cur]
		} else {
			nd = *(*pclnInlNode)(unsafe.Add(extNodes, uintptr(cur)*unsafe.Sizeof(pclnInlNode{})))
		}
		out[count] = rtLogicalFrame{name: pclnResolveAt(inlBase, numInl, nd.nameIdx), file: curFile, line: curLine, entry: fnAddr, isInl: true}
		count++
		curFile, curLine = pclnResolveAt(filesBase, numFiles, nd.callFileIdx), int(nd.cLine)
		if nd.parent >= cur {
			break
		}
		cur = nd.parent
	}
	out[count] = rtLogicalFrame{name: fnName, file: curFile, line: curLine, entry: fnAddr}
	if allocSz > 0 {
		osFreePages(extNodes, allocSz)
	}
	return count + 1
}

func pclnReadV1Range(p uintptr, idx int32) pclnInlNode {
	nIdx, p := pclnReadU32(p)
	cfIdx, p := pclnReadU32(p)
	cLn, p := pclnReadU32(p)
	parP1, _ := pclnReadU32(p)
	return pclnInlNode{idx, int32(parP1) - 1, nIdx, cfIdx, cLn}
}

func rtPCLNExpandAt(e *pclnRawEntry, queryPC uintptr, out *[rtMaxInlineDepth]rtLogicalFrame) int {
	if e == nil || e.payload == nil || queryPC < e.fnAddr {
		return 0
	}
	pcOff := uint64(queryPC - e.fnAddr)
	if e.flags&pclnFlagCompact != 0 {
		hdr, pcShift, fnName, filesBase, numFiles, inlBase, numInl, p, initFile, initLine, leafFile, leafLine := pclnV2Leaf(e, pcOff, true, true)
		if hdr&4 == 0 {
			out[0] = rtLogicalFrame{name: fnName, file: leafFile, line: leafLine, entry: e.fnAddr}
			return 1
		}
		return pclnDecodeInlV2(p, initFile, initLine, pcOff, pcShift, fnName, leafFile, leafLine, filesBase, numFiles, inlBase, numInl, e.fnAddr, out)
	}
	fnName, p := pclnReadString(uintptr(e.payload))
	numFiles, filesBase := pclnReadULEB128(p)
	numLines, p := pclnReadULEB128(pclnSkipStrings(filesBase, numFiles))
	curPC, lf, ll := uint64(0), ^uint64(0), uint64(0)
	for i := uint64(0); i < numLines; i++ {
		delta, p1 := pclnReadULEB128(p)
		if curPC += delta; curPC > pcOff {
			p = pclnSkipULEB128(p1, 2+(numLines-1-i)*3)
			break
		}
		lf, p1 = pclnReadULEB128(p1)
		ll, p = pclnReadULEB128(p1)
	}
	leafFile := pclnStringAt(filesBase, numFiles, lf)
	numInlNames, inlNamesBase := pclnReadULEB128(p)
	numInlRanges, rangesBase := pclnReadULEB128(pclnSkipStrings(inlNamesBase, numInlNames))
	p = rangesBase
	var matched [rtMaxInlineDepth]pclnInlNode
	mCount := 0
	for i := uint64(0); i < numInlRanges; i++ {
		sOff, p1 := pclnReadULEB128(p)
		eOff, p2 := pclnReadULEB128(p1)
		if pcOff >= sOff && pcOff < eOff && mCount < rtMaxInlineDepth {
			matched[mCount] = pclnReadV1Range(p2, int32(i))
			mCount++
		}
		p = pclnSkipULEB128(p2, 4)
	}
	if mCount == 0 {
		out[0] = rtLogicalFrame{name: fnName, file: leafFile, line: int(ll), entry: e.fnAddr}
		return 1
	}
	deepest, deepestDepth := 0, -1
	for j := 0; j < mCount; j++ {
		d, prev := 0, matched[j].idx
		for cur := matched[j].parent; cur >= 0 && cur < prev && uint64(cur) < numInlRanges && d < rtMaxInlineDepth; d++ {
			prev, cur = cur, pclnReadV1Range(pclnSkipULEB128(rangesBase, uint64(cur)*6+2), cur).parent
		}
		if d > deepestDepth {
			deepestDepth, deepest = d, j
		}
	}
	count, curFile, curLine, r := 0, leafFile, int(ll), matched[deepest]
	for count < rtMaxInlineDepth-1 {
		out[count] = rtLogicalFrame{name: pclnStringAt(inlNamesBase, numInlNames, uint64(r.nameIdx)), file: curFile, line: curLine, entry: e.fnAddr, isInl: true}
		count++
		curFile, curLine = pclnStringAt(filesBase, numFiles, uint64(r.callFileIdx)), int(r.cLine)
		if r.parent < 0 || r.parent >= r.idx || uint64(r.parent) >= numInlRanges {
			break
		}
		r = pclnReadV1Range(pclnSkipULEB128(rangesBase, uint64(r.parent)*6+2), r.parent)
	}
	out[count] = rtLogicalFrame{name: fnName, file: curFile, line: curLine, entry: e.fnAddr}
	return count + 1
}

func rtGoexitVirtPC() uintptr { return uintptr(unsafe.Pointer(&rtGoexitVirt)) }

func rtLookupVirtFrame(pc uintptr) *rtVirtFrame {
	if pc == uintptr(unsafe.Pointer(&rtGoexitVirt)) {
		return &rtGoexitVirt
	}
	if vf := rtLookupFallbackVirtFrame(pc); vf != nil {
		return vf
	}
	base, stride, n := uintptr(unsafe.Pointer(&rtVirtPool[0])), unsafe.Sizeof(rtVirtFrame{}), uintptr(rtAtomicLoad32(&rtVirtCount))
	if n == 0 || pc < base || pc >= base+n*stride || (pc-base)%stride != 0 {
		return nil
	}
	return (*rtVirtFrame)(unsafe.Pointer(pc))
}

func rtInternVirtFrame(physPC uintptr, depth uint32, lf rtLogicalFrame) uintptr {
	slot := uint32(pclnMixHash(physPC, uintptr(depth))) & (rtVirtHashSize - 1)
	rtVirtLock.lock()
	for v := rtVirtHash[slot]; v != 0; v = rtVirtHash[slot] {
		if vf := &rtVirtPool[v-1]; vf.physPC == physPC && vf.depth == depth {
			rtVirtLock.unlock()
			return uintptr(unsafe.Pointer(vf))
		}
		slot = (slot + 1) & (rtVirtHashSize - 1)
	}
	n := rtVirtCount
	if n >= rtVirtPoolSize {
		rtVirtLock.unlock()
		return physPC
	}
	fn, vf := &rtVirtFuncs[n], &rtVirtPool[n]
	fn.name, fn.entry = lf.name, lf.entry
	*vf, rtVirtHash[slot] = rtVirtFrame{physPC, lf.entry, depth, lf.file, lf.line, fn}, uint16(n+1)
	rtAtomicStore32(&rtVirtCount, n+1)
	rtVirtLock.unlock()
	return uintptr(unsafe.Pointer(vf))
}

func rtIsSingleBodyResumeFunc(name string) bool {
	n := len(name)
	return n > 10 && name[n-10:] == "$sb$resume"
}

func rtIsDeferUnwindSymName(name string) bool {
	n := len(name)
	if (n > 12 && name[n-12:] == "$deferUnwind") ||
		(n > 13 && name[n-13:] == "$resumeUnwind") ||
		(n > 12 && name[n-12:] == ".$deferChain") {
		return true
	}
	for i := 0; i+13 <= n; i++ {
		if name[i:i+13] == "$deferUnwind$" || name[i:i+13] == ".$deferChain$" {
			return true
		}
	}
	return false
}

func rtIsSkipLogicalFunc(name string) bool {
	switch name {
	case "runtime.rtRuntimeErrorPanic", "runtime.rtRangeFuncPanic", "runtime.checkNil", "runtime.checkBounds", "runtime.checkSliceBounds", "runtime.panicdivide", "runtime.panicoverflow", "runtime.panicshift",
		"runtime.panicSliceConvert", "runtime.panicunsafeslicelen", "runtime.panicunsafeslicenilptr", "runtime.panicunsafestringlen", "runtime.panicunsafestringnilptr",
		"runtime.ehBacktrace", "runtime.ehBacktraceCallback", "runtime.ehRaisePanicVal", "runtime.ehRaiseFaultVal", "runtime.rtPanicFault", "runtime.rtArm64FaultTrampoline", "runtime.rtCapturePanicStack", "__llgo_rt_capture_panic_stack",
		"runtime.panicDeferResume", "runtime.ehDrivePanicDeferChild", "runtime.goexitDeferResume",
		"runtime.rtCallResume":
		return true
	}
	return false
}

func rtPCLNFileLineForPC(pc uintptr) (file string, line int) {
	if pc == 0 {
		return "", 0
	}
	if vf := rtLookupVirtFrame(pc); vf != nil {
		return vf.file, vf.line
	}
	if file, line, ok := rtLookupPCFileLine(pc); ok {
		return file, line
	}
	if e := rtPCLNFindEntry(pc); e != nil && e.payload != nil && pc >= e.fnAddr {
		if e.flags&pclnFlagCompact != 0 {
			_, _, _, _, _, _, _, _, _, _, file, line = pclnV2Leaf(e, uint64(pc-e.fnAddr), false, false)
		} else if out := [rtMaxInlineDepth]rtLogicalFrame{}; rtPCLNExpandAt(e, pc, &out) > 0 {
			file, line = out[0].file, out[0].line
		}
		rtStorePCFileLine(pc, e.fnAddr, file, line)
	}
	return file, line
}
