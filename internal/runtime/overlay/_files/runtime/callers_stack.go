//go:build llgo && !freestanding

package runtime

import "unsafe"

// Single- and multi-goroutine stack trace formatting with Go's 50-head / 50-tail
// frame elision, suspended coroutine frame walking, STW frozen-stack capture,
// and creator PC/goid attribution for runtime.Stack.

const (
	rtStackSmallCap   = 128
	rtStackEdge       = 50
	rtStackSnapMaxG   = 4096
	rtStackSnapMaxPCs = 65536
)

type rtStackSnapRec struct {
	goid        uint64
	creatorGoid uint64
	creatorPC   uintptr
	liveOff     uint32
	liveLen     uint32
	coroOff     uint32
	coroLen     uint32
	status      uint8
	waitReason  uint8
	isSyscall   bool
	_           byte
}

func rtAppendStr(dst []byte, s string) []byte {
	rem := cap(dst) - len(dst)
	if rem <= 0 {
		return dst
	}
	if len(s) > rem {
		s = s[:rem]
	}
	return append(dst, s...)
}

func rtAppendBytes(dst, src []byte) []byte {
	rem := cap(dst) - len(dst)
	if rem <= 0 {
		return dst
	}
	if len(src) > rem {
		src = src[:rem]
	}
	return append(dst, src...)
}

func rtAppendUint(dst []byte, v uint64) []byte {
	var buf [20]byte
	i := len(buf)
	if v == 0 {
		i--
		buf[i] = '0'
	} else {
		for v > 0 {
			i--
			buf[i] = byte('0' + v%10)
			v /= 10
		}
	}
	return rtAppendBytes(dst, buf[i:])
}

func rtAppendHex(dst []byte, v uintptr) []byte {
	const hex = "0123456789abcdef"
	var tmp [18]byte
	tmp[0] = '0'
	tmp[1] = 'x'
	if v == 0 {
		tmp[2] = '0'
		return rtAppendBytes(dst, tmp[:3])
	}
	var digits [16]byte
	i := len(digits)
	for v > 0 {
		i--
		digits[i] = hex[v&0xf]
		v >>= 4
	}
	n := copy(tmp[2:], digits[i:])
	return rtAppendBytes(dst, tmp[:2+n])
}

func rtAppendFrameLocation(out []byte, fr Frame) []byte {
	out = rtAppendStr(out, "\n\t")
	if fr.File != "" {
		out = rtAppendStr(out, fr.File)
	} else {
		out = rtAppendStr(out, "???")
	}
	out = rtAppendStr(out, ":")
	if fr.Line > 0 {
		out = rtAppendUint(out, uint64(fr.Line))
	} else {
		out = rtAppendStr(out, "0")
	}
	out = rtAppendStr(out, " +")
	dispPC := fr.PC
	if vf := rtLookupVirtFrame(fr.PC); vf != nil {
		dispPC = vf.physPC
	}
	if fr.Entry != 0 && dispPC >= fr.Entry {
		out = rtAppendHex(out, dispPC+1-fr.Entry)
	} else {
		out = rtAppendHex(out, dispPC)
	}
	return rtAppendStr(out, "\n")
}

func rtAppendStackFrame(out []byte, fr Frame) []byte {
	name := fr.Function
	if name == "" {
		name = "unknown"
	}
	out = rtAppendStr(out, name)
	out = rtAppendStr(out, "()")
	return rtAppendFrameLocation(out, fr)
}

func rtAppendCreator(out []byte, creatorPC uintptr, creatorGoid uint64) []byte {
	if creatorPC == 0 {
		return out
	}
	fr := rtResolveFrame(creatorPC, true)
	name := fr.Function
	if name == "" {
		name = "unknown"
	}
	out = rtAppendStr(out, "created by ")
	out = rtAppendStr(out, name)
	if creatorGoid != 0 {
		out = rtAppendStr(out, " in goroutine ")
		out = rtAppendUint(out, creatorGoid)
	}
	return rtAppendFrameLocation(out, fr)
}

func rtGoroutineStatusStr(status, waitReason uint8, isSyscall bool) string {
	if isSyscall {
		return "syscall"
	}
	switch status {
	case gRunning:
		return "running"
	case gRunnable:
		return "runnable"
	case gWaiting:
		switch waitReason {
		case waitReasonChanSend:
			return "chan send"
		case waitReasonChanRecv:
			return "chan receive"
		case waitReasonSelect:
			return "select"
		case waitReasonSleep:
			return "sleep"
		case waitReasonSema:
			return "semacquire"
		case waitReasonNotifyList:
			return "sync.Cond.Wait"
		case waitReasonNetpoll:
			return "IO wait"
		case waitReasonCoroutine:
			return "coroutine"
		case waitReasonGosched:
			return "runnable"
		default:
			return "waiting"
		}
	default:
		return "runnable"
	}
}

func rtIsSchedBoundaryFunc(name string) bool {
	switch name {
	case "runtime.rtCallResume",
		"runtime.rtCallFuncVal0",
		"runtime.rtCallRawFn0",
		"runtime.rtCallRawFn1",
		"runtime.rtCoroRunInitial",
		"runtime.rtCoroRunResume",
		"runtime.rtStepGRunInitial",
		"runtime.rtStepGResume",
		"runtime.rtRunCoroChain",
		"runtime.rtStepG",
		"runtime.rtWorkerLoop",
		"runtime.rtWorkerEntry",
		"runtime.rtRunMain",
		"runtime.main",
		"runtime.goexit":
		return true
	}
	return false
}

func rtIsSTWParkLeadFunc(name string) bool {
	switch name {
	case "runtime.rtSaveSTWFrame", "runtime.gcSTWPark", "runtime.gcSTWCheck",
		"runtime.rtPreemptCheck", "runtime.preemptCheck", "runtime.preemptPoll",
		"runtime.rtLockedMParkWaitFlag", "runtime.rtLockedMParkPoll",
		"runtime.rtLockedMYield", "runtime.rtTryYieldPForWaiter",
		"runtime.rtEnsurePForGo", "runtime.rtAcquirePForForeignPin":
		return true
	}
	return false
}

//go:nosplit
//go:nowritebarrierrec
func rtIsInternalCoroResume(resumePC uintptr, flags uint32) bool {
	if resumePC == 0 || (flags&(cframeFlagLeaf|cframeFlagDeferUnwind)) != 0 {
		return true
	}
	return resumePC == rtLoadPC(&rtCompletedChildResumePC) ||
		resumePC == rtLoadPC(&rtForwardWrapResumePC) ||
		resumePC == rtLoadPC(&rtRecoverWrapResumePC) ||
		resumePC == rtLoadPC(&rtRethrowChildResumePC) ||
		resumePC == rtLoadPC(&rtCoroSwitchWaitResumePC) ||
		resumePC == rtLoadPC(&rtPanicDeferResumePC) ||
		resumePC == rtLoadPC(&rtGoexitDeferResumePC)
}

// rtCollectCoroChainPCs walks [root, stopAt) along coroFrameHeader.child,
// skips leaf and internal cursor trampolines, and writes (resumePC+1) into
// dst[0:maxN] in innermost-first order.
//
//go:nosplit
//go:nowritebarrierrec
func rtCollectCoroChainPCs(root, stopAt unsafe.Pointer, dst *uintptr, maxN int) int {
	if root == nil || dst == nil || maxN <= 0 {
		return 0
	}
	const ptrSz = unsafe.Sizeof(uintptr(0))
	base := unsafe.Pointer(dst)
	n := 0
	for f := root; f != nil && f != stopAt && n < maxN; {
		hdr := (*coroFrameHeader)(f)
		if !rtIsInternalCoroResume(hdr.resume, hdr.flags) {
			*(*uintptr)(unsafe.Add(base, uintptr(n)*ptrSz)) = hdr.resume + 1
			n++
		}
		next := hdr.child
		if next == f {
			break
		}
		f = next
	}
	for i, j := 0, n-1; i < j; i, j = i+1, j-1 {
		pi := (*uintptr)(unsafe.Add(base, uintptr(i)*ptrSz))
		pj := (*uintptr)(unsafe.Add(base, uintptr(j)*ptrSz))
		*pi, *pj = *pj, *pi
	}
	return n
}

//go:nosplit
//go:nowritebarrierrec
func rtGEntryPC(gp *g) uintptr {
	if gp == nil || gp.fn == nil || gp.hasFlag(gFlagHasCachedSelect) {
		return 0
	}
	if gp.isFuncVal {
		return (*rtFuncVal)(gp.fn).fn
	}
	return uintptr(gp.fn)
}

func rtAppendGoroutineStack(
	out []byte, maxLen int,
	goid uint64, statusStr string,
	livePCs, coroPCs []uintptr,
	stripSTWLead bool,
	creatorPC uintptr, creatorGoid uint64,
) []byte {
	out = rtAppendStr(out, "goroutine ")
	out = rtAppendUint(out, goid)
	out = rtAppendStr(out, " [")
	out = rtAppendStr(out, statusStr)
	out = rtAppendStr(out, "]:\n")
	if len(out) >= maxLen {
		return out
	}

	var tail [rtStackEdge]Frame
	total := 0

	if len(livePCs) > 0 {
		frames := CallersFrames(livePCs)
		for {
			fr, more := frames.Next()
			if stripSTWLead && total == 0 && rtIsSTWParkLeadFunc(fr.Function) {
				if !more {
					break
				}
				continue
			}
			if rtIsSchedBoundaryFunc(fr.Function) {
				break
			}
			if total < rtStackEdge {
				out = rtAppendStackFrame(out, fr)
				if len(out) >= maxLen {
					return out
				}
			} else {
				tail[total%rtStackEdge] = fr
			}
			total++
			if !more {
				break
			}
		}
	}

	if len(coroPCs) > 0 {
		frames := CallersFrames(coroPCs)
		for {
			fr, more := frames.Next()
			if rtIsSkipLogicalFunc(fr.Function) {
				if !more {
					break
				}
				continue
			}
			if total < rtStackEdge {
				out = rtAppendStackFrame(out, fr)
				if len(out) >= maxLen {
					return out
				}
			} else {
				tail[total%rtStackEdge] = fr
			}
			total++
			if !more {
				break
			}
		}
	}

	if total > rtStackEdge {
		if total <= rtStackEdge*2 {
			for i := rtStackEdge; i < total && len(out) < maxLen; i++ {
				out = rtAppendStackFrame(out, tail[i%rtStackEdge])
			}
		} else {
			out = rtAppendStr(out, "...")
			out = rtAppendUint(out, uint64(total-rtStackEdge*2))
			out = rtAppendStr(out, " frames elided...\n")
			for i := total - rtStackEdge; i < total && len(out) < maxLen; i++ {
				out = rtAppendStackFrame(out, tail[i%rtStackEdge])
			}
		}
	}
	if len(out) < maxLen && creatorPC != 0 {
		out = rtAppendCreator(out, creatorPC, creatorGoid)
	}
	return out
}

//go:noinline
func rtCaptureSelfPCs(skip int, small *[rtStackSmallCap]uintptr) []uintptr {
	pcs := small[:]
	n := Callers(skip, pcs)
	if n == len(pcs) {
		capN := 512
		for {
			big := make([]uintptr, capN)
			n = Callers(skip, big)
			pcs = big
			if n < capN || capN >= rtMaxUnwindFrames {
				break
			}
			capN *= 4
			if capN > rtMaxUnwindFrames {
				capN = rtMaxUnwindFrames
			}
		}
	}
	return pcs[:n]
}

func rtIsCoroBoundaryEntry(fnAddr uintptr, flags uint32) bool {
	if flags&pclnFlagCoroBoundary != 0 {
		return true
	}
	return fnAddr != 0 && (fnAddr == rtLoadPC(&rtCoroRunInitialPC) || fnAddr == rtLoadPC(&rtCoroRunResumePC))
}

func rtIsSchedResumeEntry(fnAddr uintptr) bool {
	return fnAddr != 0 && fnAddr == rtStepGResumeEntryPC()
}

// rtAppendResumedGoroutineTail splices suspended coroutine ancestor frames
// from [gp.rootFrame, gp.activeFrame) plus runtime.goexit when Callers stops
// at runtime.rtStepGResume, matching Go's logical goroutine stack regardless
// of which OS thread (gMainM vs worker M) resumed gp.
func rtAppendResumedGoroutineTail(pc []uintptr, remSkip, written *int) {
	gp := rtCurrentG()
	if gp != nil && !gp.isCoro && gp.rootFrame != nil && gp.activeFrame != nil && gp.rootFrame != gp.activeFrame {
		var small [rtStackSmallCap]uintptr
		n := rtCollectCoroChainPCs(gp.rootFrame, gp.activeFrame, &small[0], len(small))
		pcs := small[:n]
		if n == len(small) {
			big := make([]uintptr, rtMaxUnwindFrames)
			n = rtCollectCoroChainPCs(gp.rootFrame, gp.activeFrame, &big[0], len(big))
			pcs = big[:n]
		}
		for i := 0; i < len(pcs); i++ {
			if !rtAppendCallerPC(pc, remSkip, written, pcs[i], 0) {
				return
			}
		}
	}
	_ = rtAppendCallerPC(pc, remSkip, written, rtGoexitVirtPC()+1, 0)
}

func rtStopAtCoroOrSchedResume(fnAddr uintptr, flags uint32, pc []uintptr, remSkip, written *int) bool {
	if rtIsCoroBoundaryEntry(fnAddr, flags) {
		return true
	}
	if rtIsSchedResumeEntry(fnAddr) {
		rtAppendResumedGoroutineTail(pc, remSkip, written)
		return true
	}
	return false
}

func rtCaptureSelfCoroAncestors(gp *g, small *[rtStackSmallCap]uintptr) []uintptr {
	if gp == nil || gp.rootFrame == nil || gp.activeFrame == nil || gp.rootFrame == gp.activeFrame {
		return nil
	}
	n := rtCollectCoroChainPCs(gp.rootFrame, gp.activeFrame, &small[0], len(small))
	if n < len(small) {
		return small[:n]
	}
	big := make([]uintptr, rtMaxUnwindFrames)
	n = rtCollectCoroChainPCs(gp.rootFrame, gp.activeFrame, &big[0], len(big))
	return big[:n]
}

//go:noinline
func rtFormatStack(out []byte, maxLen int) int {
	var smallLive [rtStackSmallCap]uintptr
	var smallCoro [rtStackSmallCap]uintptr
	// Skip Callers (0), rtCaptureSelfPCs (1), rtFormatStack (2), Stack (3).
	livePCs := rtCaptureSelfPCs(4, &smallLive)
	gp := rtCurrentG()
	goid := uint64(1)
	var creatorPC uintptr
	var creatorGoid uint64
	if gp != nil {
		if gp.goid != 0 {
			goid = gp.goid
		}
		creatorPC, creatorGoid = rtGetGCreator(gp)
	}
	var coroPCs []uintptr
	if gp != nil && gp.isCoro {
		coroPCs = rtCaptureSelfCoroAncestors(gp, &smallCoro)
	}
	out = rtAppendGoroutineStack(out, maxLen, goid, "running", livePCs, coroPCs, false, creatorPC, creatorGoid)
	return len(out)
}

//go:nosplit
//go:nowritebarrierrec
func rtFindRunningMForG(gp *g, self *mState) *mState {
	for mp := (*mState)(rtAtomicLoadPtr(&rtAllM)); mp != nil; mp = mp.allNext {
		if mp == self {
			continue
		}
		if t := mp.tls; t != nil && (*g)(t.curG) == gp {
			return mp
		}
	}
	return nil
}

// rtLocalSymProbeAnchor is lowered with LinkInternal + VisHidden and referenced
// solely by rtFormatStackAll (co-located in the same shard), so it is stripped
// whenever local symbols are stripped (including Darwin c-shared strip -x and
// -ldflags="-s -w") and resolved accurately by dladdr only when local symbols
// survive intact.
var rtLocalSymProbeAnchor uintptr = 0x51a7c0de

//go:nosplit
//go:nowritebarrierrec
func rtSnapRecordG(
	gp *g, self *mState,
	recsBase unsafe.Pointer, recCount *int,
	pcsBase unsafe.Pointer, flagsBase unsafe.Pointer, pcUsed *int,
	dropMarked bool,
) {
	if gp == nil || *recCount >= rtStackSnapMaxG {
		return
	}
	if gp.status == gDead || gp.status == gIdle || gp.isCoro {
		return
	}
	const ptrSz = unsafe.Sizeof(uintptr(0))
	rec := (*rtStackSnapRec)(unsafe.Add(recsBase, uintptr(*recCount)*unsafe.Sizeof(rtStackSnapRec{})))
	goid := gp.goid
	if goid == 0 && gp.role == gRoleMain {
		goid = 1
	}
	creatorPC, creatorGoid := rtGetGCreator(gp)
	rec.goid = goid
	rec.creatorGoid = creatorGoid
	rec.creatorPC = creatorPC
	rec.status = gp.status
	rec.waitReason = gp.waitReason
	rec.isSyscall = false
	rec.liveOff = uint32(*pcUsed)
	rec.liveLen = 0
	rec.coroOff = uint32(*pcUsed)
	rec.coroLen = 0

	rem := rtStackSnapMaxPCs - *pcUsed
	if rem > rtMaxUnwindFrames {
		rem = rtMaxUnwindFrames
	}

	if gp.status == gRunning {
		if mp := rtFindRunningMForG(gp, self); mp != nil {
			cSt := int32(rtAtomicLoadRelaxed32((*uint32)(unsafe.Pointer(&mp.cState))))
			if (cSt == mCStateSTWParked || ((cSt == mCStateDetachedSTW || cSt == mCStateDetachedBoth) && mp.stwFP != 0)) && rem > 0 {
				dst := (*uintptr)(unsafe.Add(pcsBase, uintptr(*pcUsed)*ptrSz))
				var flg *byte
				if flagsBase != nil {
					flg = (*byte)(unsafe.Add(flagsBase, uintptr(*pcUsed)))
				}
				n := rtWalkSTWMStack(mp, dst, flg, rem, dropMarked)
				rec.liveLen = uint32(n)
				*pcUsed += n
				rem -= n
			} else if cSt == mCStateDetachedSTW || cSt == mCStateDetachedBoth {
				rec.isSyscall = true
			}
		}
		if gp.rootFrame != nil && rem > 0 {
			rec.coroOff = uint32(*pcUsed)
			stopAt := gp.activeFrame
			if rec.liveLen == 0 {
				stopAt = nil
			}
			dst := (*uintptr)(unsafe.Add(pcsBase, uintptr(*pcUsed)*ptrSz))
			n := rtCollectCoroChainPCs(gp.rootFrame, stopAt, dst, rem)
			rec.coroLen = uint32(n)
			*pcUsed += n
			rem -= n
		}
	} else if gp.status == gWaiting {
		if gp.usesDirectPark() && rem > 0 {
			if mp := rtFindRunningMForG(gp, self); mp != nil && mp.stwFP != 0 {
				dst := (*uintptr)(unsafe.Add(pcsBase, uintptr(*pcUsed)*ptrSz))
				var flg *byte
				if flagsBase != nil {
					flg = (*byte)(unsafe.Add(flagsBase, uintptr(*pcUsed)))
				}
				n := rtWalkSTWMStack(mp, dst, flg, rem, dropMarked)
				rec.liveLen = uint32(n)
				*pcUsed += n
				rem -= n
			}
		}
		if gp.rootFrame != nil && rem > 0 {
			rec.coroOff = uint32(*pcUsed)
			stopAt := unsafe.Pointer(nil)
			if rec.liveLen > 0 {
				stopAt = gp.activeFrame
			}
			dst := (*uintptr)(unsafe.Add(pcsBase, uintptr(*pcUsed)*ptrSz))
			n := rtCollectCoroChainPCs(gp.rootFrame, stopAt, dst, rem)
			rec.coroLen = uint32(n)
			*pcUsed += n
			rem -= n
		}
	} else if gp.rootFrame != nil && rem > 0 {
		rec.coroOff = uint32(*pcUsed)
		dst := (*uintptr)(unsafe.Add(pcsBase, uintptr(*pcUsed)*ptrSz))
		n := rtCollectCoroChainPCs(gp.rootFrame, nil, dst, rem)
		rec.coroLen = uint32(n)
		*pcUsed += n
		rem -= n
	}

	if rec.liveLen == 0 && rec.coroLen == 0 && rem > 0 {
		if epc := rtGEntryPC(gp); epc != 0 {
			rec.coroOff = uint32(*pcUsed)
			*(*uintptr)(unsafe.Add(pcsBase, uintptr(*pcUsed)*ptrSz)) = epc + 1
			rec.coroLen = 1
			*pcUsed++
		}
	}
	*recCount++
}

//go:nosplit
//go:nowritebarrierrec
func rtSnapshotAllGSTW(self *mState, selfG *g, recsBase, pcsBase, flagsBase unsafe.Pointer, dropMarked bool) int {
	recCount := 0
	pcUsed := 0
	if rtSched.mainInited && &rtSched.mainG != selfG {
		rtSnapRecordG(&rtSched.mainG, self, recsBase, &recCount, pcsBase, flagsBase, &pcUsed, dropMarked)
	}
	if rtAllGPtr != nil {
		nAll := rtAllGLen
		for i := uint32(0); i < nAll && recCount < rtStackSnapMaxG; i++ {
			gp := rtAllGAt(i)
			if gp == nil || gp == selfG || gp == &rtSched.mainG {
				continue
			}
			rtSnapRecordG(gp, self, recsBase, &recCount, pcsBase, flagsBase, &pcUsed, dropMarked)
		}
	}
	return recCount
}

//go:noinline
func rtFormatStackAll(out []byte, maxLen int) int {
	var smallLive [rtStackSmallCap]uintptr
	var smallCoro [rtStackSmallCap]uintptr
	// Skip Callers (0), rtCaptureSelfPCs (1), rtFormatStackAll (2), Stack (3).
	livePCs := rtCaptureSelfPCs(4, &smallLive)
	selfG := rtCurrentG()
	selfGoid := uint64(1)
	var selfCreatorPC uintptr
	var selfCreatorGoid uint64
	if selfG != nil {
		if selfG.goid != 0 {
			selfGoid = selfG.goid
		}
		selfCreatorPC, selfCreatorGoid = rtGetGCreator(selfG)
	}
	selfCoroPCs := rtCaptureSelfCoroAncestors(selfG, &smallCoro)

	self := rtCurrentM()
	if self != nil && self.locks > 0 {
		out = rtAppendGoroutineStack(out, maxLen, selfGoid, "running", livePCs, selfCoroPCs, false, selfCreatorPC, selfCreatorGoid)
		return len(out)
	}

	recsBytes := uintptr(rtStackSnapMaxG) * unsafe.Sizeof(rtStackSnapRec{})
	pcsBytes := uintptr(rtStackSnapMaxPCs) * unsafe.Sizeof(uintptr(0))
	flagsBytes := uintptr(rtStackSnapMaxPCs)
	totalBytes, ok := rtAlignUp(recsBytes+pcsBytes+flagsBytes, 4096)
	var snapRaw unsafe.Pointer
	if ok {
		snapRaw = osAllocPages(totalBytes)
	}
	if snapRaw == nil {
		out = rtAppendGoroutineStack(out, maxLen, selfGoid, "running", livePCs, selfCoroPCs, false, selfCreatorPC, selfCreatorGoid)
		return len(out)
	}
	recsBase := snapRaw
	pcsBase := unsafe.Add(snapRaw, recsBytes)
	flagsBase := unsafe.Add(pcsBase, pcsBytes)

	// Probe outside STW whether osSymbolNameViewForPC resolves genuinely local
	// (LinkInternal) symbols. When false (stripped -s -w, c-shared strip -x, or
	// ELF without local dynsyms), drop marked $sb$resume frames directly inside
	// STW so they never consume dst/pcUsed budget or get misnamed by dladdr.
	probeAddr := uintptr(unsafe.Pointer(&rtLocalSymProbeAnchor))
	sName, sEnt := osSymbolNameViewForPC(probeAddr)
	hasLocalSyms := probeAddr != 0 && sEnt == probeAddr && sName == "runtime.rtLocalSymProbeAnchor"
	dropMarked := !hasLocalSyms

	// Acquire STW exclusion cooperating cleanly with GC and GOMAXPROCS shrink.
	for !rtAtomicCas32(&gcInProgress, 0, 1) {
		if rtAtomicLoadSeq32(&gcSTWRequested) != 0 {
			gcSTWPark()
		} else {
			osYield()
		}
	}
	rtSTWSnapPrepare()
	var prevPanic unsafe.Pointer
	if self != nil {
		prevPanic = self.activePanic
		self.activePanic = ehActivePanicPtr()
	}
	gcStopTheWorld(self)

	recCount := rtSnapshotAllGSTW(self, selfG, recsBase, pcsBase, flagsBase, dropMarked)

	gcStartTheWorld(self)
	if self != nil {
		self.activePanic = prevPanic
	}
	rtSTWSnapRelease()
	rtAtomicStoreSeq32(&gcInProgress, 0)

	// Format calling goroutine first, then every snapshotted goroutine outside STW.
	out = rtAppendGoroutineStack(out, maxLen, selfGoid, "running", livePCs, selfCoroPCs, false, selfCreatorPC, selfCreatorGoid)
	allPCs := unsafe.Slice((*uintptr)(pcsBase), rtStackSnapMaxPCs)
	allFlags := unsafe.Slice((*byte)(flagsBase), rtStackSnapMaxPCs)
	for i := 0; i < recCount && len(out) < maxLen; i++ {
		rec := (*rtStackSnapRec)(unsafe.Add(recsBase, uintptr(i)*unsafe.Sizeof(rtStackSnapRec{})))
		out = rtAppendStr(out, "\n")
		if len(out) >= maxLen {
			break
		}
		var gLive, gCoro []uintptr
		if rec.liveLen > 0 {
			gLive = allPCs[rec.liveOff : rec.liveOff+rec.liveLen]
			if !dropMarked {
				gFlags := allFlags[rec.liveOff : rec.liveOff+rec.liveLen]
				w := 0
				for j := 0; j < len(gLive); j++ {
					if gFlags[j] != 0 {
						q := gLive[j]
						if q > 1 {
							q--
						}
						symName, _ := osSymbolNameViewForPC(q)
						if symName == "" ||
							(gFlags[j] == byte(ehWrapKindSingleBody) && rtIsSingleBodyResumeFunc(symName)) ||
							(gFlags[j] == byte(ehWrapKindDeferUnwind) && rtIsDeferUnwindSymName(symName)) {
							continue
						}
					}
					gLive[w] = gLive[j]
					w++
				}
				gLive = gLive[:w]
			}
		}
		if rec.coroLen > 0 {
			gCoro = allPCs[rec.coroOff : rec.coroOff+rec.coroLen]
		}
		stStr := rtGoroutineStatusStr(rec.status, rec.waitReason, rec.isSyscall)
		out = rtAppendGoroutineStack(out, maxLen, rec.goid, stStr, gLive, gCoro, rec.liveLen > 0, rec.creatorPC, rec.creatorGoid)
	}

	osFreePages(snapRaw, totalBytes)
	return len(out)
}
