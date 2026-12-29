//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// Per-G LIFO data side-stack (dstack) holding non-escaping local allocations
// whose addresses survive across coroutine suspend points without allocating
// on the Go GC heap. Chunks are allocated lazily on first dstackPush (zero
// cost for goroutines that never use dstack), backed by unmanaged OS pages,
// pooled across goroutines, and scanned precisely by GC via the 64-bit
// per-frame pointer bitmap.

const (
	dstackFrameHeaderSize uintptr = 32
	dstackChunkHeaderSize uintptr = 64
	dstackStdChunkBytes   uintptr = 16384
	dstackMaxPayloadBytes uintptr = 512
	dstackPoolMax         uint32  = 64
)

// dstackFrame prefixes each Per-G LIFO side-stack frame (32B header on 64-bit,
// followed immediately by 16B-aligned payload words).
// Layout MUST match internal/runtime/gc/dstack_abi.go.
type dstackFrame struct {
	prev      *dstackFrame // +0:  previous active frame on this G
	bitmap    uint64       // +8:  bit w == 1 iff 8-byte payload word w is a GC pointer
	nwords    uint32       // +16: payload size in 8-byte words (<= 64)
	chunkMark uint32       // +20: 0 = fast inline pop, 1 = crosses back to prev chunk
	owner     *dstackChunk // +24: owning chunk (enables TLS-free fast pop)
}

// dstackChunk is an unmanaged OS-page bump arena owned exclusively by one G.
// Layout MUST match internal/runtime/gc/dstack_abi.go.
type dstackChunk struct {
	prev    *dstackChunk // +0:  older chunk in LIFO chain
	next    *dstackChunk // +8:  1-chunk reusable lookahead cache
	base    uintptr      // +16: payload start (chunk + 64)
	end     uintptr      // +24: payload end (chunk + osBytes)
	sp      uintptr      // +32: bump pointer (current allocation cursor)
	top     *dstackFrame // +40: active frame chain top
	osBytes uintptr      // +48: mapped OS size
	isStd   uint32       // +56: 1 = standard poolable chunk, 0 = oversized
	_pad    uint32       // +60
}

// Unmanaged globals prefixed with gcDStack so lower/gc_roots.go excludes them
// from Go-heap global root registration.
var (
	gcDStackLock         rtMutex
	gcDStackPool         *dstackChunk
	gcDStackPoolCnt      uint32
	gcDStackMain         *dstackChunk
	gcDStackActiveChunks uint64
	gcDStackAllocs       uint64
	gcDStackFrees        uint64
	gcDStackReuses       uint64
)

// rtGDStackSlot returns the address of gp's lazily initialized *dstackChunk
// pointer without growing runtime.g (232B) or rtGAlloc (256B):
//   - Normal goroutines (gRoleNormal && !isCoro) reuse unused rtGAlloc.coroOwner.
//   - Pull-iterator coroutines (gRoleNormal && isCoro) reuse unused rtGAlloc.creatorPC.
//   - mainG (gRoleMain) uses gcDStackMain.
//   - External C threads (gRoleForeignExt) use gcExtThreadNode.extDStack.
//
//go:nosplit
//go:nowritebarrierrec
func rtGDStackSlot(gp *g) **dstackChunk {
	if gp == nil {
		return &gcDStackMain
	}
	if gp.role == gRoleNormal {
		a := (*rtGAlloc)(unsafe.Pointer(gp))
		if !gp.isCoro {
			return (**dstackChunk)(unsafe.Pointer(&a.coroOwner))
		}
		return (**dstackChunk)(unsafe.Pointer(&a.creatorPC))
	}
	if gp.role == gRoleMain {
		return &gcDStackMain
	}
	if mp := gp.m; mp != nil && mp.extNode != nil {
		return &(*gcExtThreadNode)(mp.extNode).extDStack
	}
	return nil
}

//go:nosplit
//go:nowritebarrierrec
func rtGDStackGet(gp *g) *dstackChunk {
	slot := rtGDStackSlot(gp)
	if slot == nil {
		return nil
	}
	return *slot
}

//go:noinline
//go:nosplit
//go:nowritebarrierrec
func dstackAllocChunk(needBytes uintptr) *dstackChunk {
	needTotal := dstackChunkHeaderSize + needBytes
	if needTotal <= dstackStdChunkBytes {
		gcDStackLock.lock()
		if ch := gcDStackPool; ch != nil {
			gcDStackPool = ch.next
			gcDStackPoolCnt--
			gcDStackActiveChunks++
			gcDStackAllocs++
			gcDStackReuses++
			gcDStackLock.unlock()
			ch.prev, ch.next = nil, nil
			ch.sp, ch.top = ch.base, nil
			return ch
		}
		gcDStackLock.unlock()
		raw := osAllocPages(dstackStdChunkBytes)
		if raw == nil {
			rtOOM()
		}
		ch := (*dstackChunk)(raw)
		base := uintptr(raw) + dstackChunkHeaderSize
		ch.prev, ch.next = nil, nil
		ch.base, ch.end = base, uintptr(raw)+dstackStdChunkBytes
		ch.sp, ch.top = base, nil
		ch.osBytes, ch.isStd = dstackStdChunkBytes, 1
		gcDStackLock.lock()
		gcDStackActiveChunks++
		gcDStackAllocs++
		gcDStackLock.unlock()
		return ch
	}
	pageSz := dstackStdChunkBytes
	aligned := (needTotal + pageSz - 1) &^ (pageSz - 1)
	if aligned < needTotal {
		rtOOM()
	}
	raw := osAllocPages(aligned)
	if raw == nil {
		rtOOM()
	}
	ch := (*dstackChunk)(raw)
	base := uintptr(raw) + dstackChunkHeaderSize
	ch.prev, ch.next = nil, nil
	ch.base, ch.end = base, uintptr(raw)+aligned
	ch.sp, ch.top = base, nil
	ch.osBytes, ch.isStd = aligned, 0
	gcDStackLock.lock()
	gcDStackActiveChunks++
	gcDStackAllocs++
	gcDStackLock.unlock()
	return ch
}

//go:nosplit
//go:nowritebarrierrec
func dstackFreeOneChunk(ch *dstackChunk) {
	if ch == nil {
		return
	}
	ch.prev, ch.next, ch.top = nil, nil, nil
	ch.sp = ch.base
	if ch.isStd != 0 {
		gcDStackLock.lock()
		if gcDStackActiveChunks > 0 {
			gcDStackActiveChunks--
		}
		gcDStackFrees++
		if gcDStackPoolCnt < dstackPoolMax {
			ch.next = gcDStackPool
			gcDStackPool = ch
			gcDStackPoolCnt++
			gcDStackLock.unlock()
			return
		}
		gcDStackLock.unlock()
	} else {
		gcDStackLock.lock()
		if gcDStackActiveChunks > 0 {
			gcDStackActiveChunks--
		}
		gcDStackFrees++
		gcDStackLock.unlock()
	}
	osFreePages(unsafe.Pointer(ch), ch.osBytes)
}

//go:nosplit
//go:nowritebarrierrec
func dstackReleaseForwardChain(ch *dstackChunk) {
	for ch != nil {
		nxt := ch.next
		dstackFreeOneChunk(ch)
		ch = nxt
	}
}

//go:noinline
//go:nosplit
//go:nowritebarrierrec
func dstackReleaseChainSlow(cur *dstackChunk) {
	if cur.next != nil {
		dstackReleaseForwardChain(cur.next)
		cur.next = nil
	}
	for cur != nil {
		prv := cur.prev
		dstackFreeOneChunk(cur)
		cur = prv
	}
}

// rtDStackReleaseAll releases all dstack chunks attached to gp when gp exits
// or is recycled back to a goroutine freelist.
//
//go:nosplit
//go:nowritebarrierrec
func rtDStackReleaseAll(gp *g) {
	slot := rtGDStackSlot(gp)
	if slot == nil {
		return
	}
	cur := *slot
	if cur == nil {
		return
	}
	*slot = nil
	dstackReleaseChainSlow(cur)
}

//go:noinline
//go:nosplit
//go:nowritebarrierrec
func dstackPushSlow(payloadBytes uintptr, bitmap uint64) unsafe.Pointer {
	payAligned := (payloadBytes + 7) &^ 7
	totalAligned := (dstackFrameHeaderSize + payAligned + 15) &^ 15
	t := &gTLS
	gp := (*g)(t.curG)
	if gp == nil {
		gp = rtResolveCurrentG(t, t.m)
	}
	slot := rtGDStackSlot(gp)
	if slot == nil {
		rtOOM()
	}
	oldCh := *slot
	// Fast in-chunk bump for pull-coros and foreign C threads that fell into slow path.
	if oldCh != nil && oldCh.end-oldCh.sp >= totalAligned {
		frame := (*dstackFrame)(unsafe.Pointer(oldCh.sp))
		frame.prev = oldCh.top
		frame.bitmap = bitmap
		frame.nwords = uint32(payAligned >> 3)
		frame.chunkMark = 0
		frame.owner = oldCh
		if payAligned > 0 {
			memclrNoHeapPointers(unsafe.Add(unsafe.Pointer(frame), dstackFrameHeaderSize), payAligned)
		}
		oldCh.sp += totalAligned
		oldCh.top = frame
		return unsafe.Pointer(frame)
	}
	var oldTop *dstackFrame
	if oldCh != nil {
		oldTop = oldCh.top
	}
	var nc *dstackChunk
	if oldCh != nil && oldCh.next != nil && oldCh.next.end-oldCh.next.base >= totalAligned {
		nc = oldCh.next
		nc.sp = nc.base
		nc.top = nil
	} else {
		if oldCh != nil && oldCh.next != nil {
			dstackReleaseForwardChain(oldCh.next)
			oldCh.next = nil
		}
		nc = dstackAllocChunk(totalAligned)
		nc.prev = oldCh
		if oldCh != nil {
			oldCh.next = nc
		}
	}
	frame := (*dstackFrame)(unsafe.Pointer(nc.base))
	frame.prev = oldTop
	frame.bitmap = bitmap
	frame.nwords = uint32(payAligned >> 3)
	if oldCh != nil {
		frame.chunkMark = 1
	} else {
		frame.chunkMark = 0
	}
	frame.owner = nc
	if payAligned > 0 {
		memclrNoHeapPointers(unsafe.Add(unsafe.Pointer(frame), dstackFrameHeaderSize), payAligned)
	}
	nc.sp = nc.base + totalAligned
	nc.top = frame
	*slot = nc
	return unsafe.Pointer(frame)
}

//go:nosplit
//go:nowritebarrierrec
func dstackPush(payloadBytes uintptr, bitmap uint64) unsafe.Pointer {
	gp := (*g)(gTLS.curG)
	var ch *dstackChunk
	if gp != nil {
		if gp.role == gRoleNormal && !gp.isCoro {
			ch = *(**dstackChunk)(unsafe.Pointer(&(*rtGAlloc)(unsafe.Pointer(gp)).coroOwner))
		} else if gp.role == gRoleMain {
			ch = gcDStackMain
		}
	}
	if ch != nil {
		payAligned := (payloadBytes + 7) &^ 7
		totalAligned := (dstackFrameHeaderSize + payAligned + 15) &^ 15
		sp := ch.sp
		nextSp := sp + totalAligned
		if nextSp <= ch.end {
			frame := (*dstackFrame)(unsafe.Pointer(sp))
			frame.prev = ch.top
			frame.bitmap = bitmap
			frame.nwords = uint32(payAligned >> 3)
			frame.chunkMark = 0
			frame.owner = ch
			if payAligned > 0 {
				memclrNoHeapPointers(unsafe.Add(unsafe.Pointer(frame), dstackFrameHeaderSize), payAligned)
			}
			ch.sp = nextSp
			ch.top = frame
			return unsafe.Pointer(frame)
		}
	}
	return dstackPushSlow(payloadBytes, bitmap)
}

// dstackPushOff pushes an extended dstack frame (>512B, up to 1024B) whose GC
// pointer words lie within a 64-word window starting at ptrBaseWord. The base
// word offset is stored in the upper 16 bits of frame.nwords while preserving
// the 32-byte dstackFrame ABI and zero-overhead <=512B dstackPush fast path.
//
//go:noinline
//go:nosplit
//go:nowritebarrierrec
func dstackPushOff(payloadBytes uintptr, bitmap uint64, ptrBaseWord uint32) unsafe.Pointer {
	frame := (*dstackFrame)(dstackPush(payloadBytes, bitmap))
	frame.nwords = (frame.nwords & 0xffff) | (ptrBaseWord << 16)
	return unsafe.Pointer(frame)
}

//go:noinline
//go:nosplit
//go:nowritebarrierrec
func dstackPopSlow(frameRaw unsafe.Pointer) {
	if frameRaw == nil {
		return
	}
	frame := (*dstackFrame)(frameRaw)
	nc := frame.owner
	t := &gTLS
	gp := (*g)(t.curG)
	if gp == nil {
		gp = rtResolveCurrentG(t, t.m)
	}
	slot := rtGDStackSlot(gp)
	if nc != nil && nc.prev != nil {
		prv := nc.prev
		// Keep 1 lookahead chunk (nc) attached to prv.next to avoid page
		// thrashing across a chunk boundary, releasing any deeper chain.
		if nc.next != nil {
			dstackReleaseForwardChain(nc.next)
			nc.next = nil
		}
		nc.sp = nc.base
		nc.top = nil
		prv.top = frame.prev
		if slot != nil {
			*slot = prv
		}
	} else if nc != nil {
		nc.top = frame.prev
		nc.sp = nc.base
	}
}

//go:nosplit
//go:nowritebarrierrec
func dstackPop(frameRaw unsafe.Pointer) {
	if frameRaw == nil {
		return
	}
	frame := (*dstackFrame)(frameRaw)
	if frame.chunkMark != 0 {
		dstackPopSlow(frameRaw)
		return
	}
	ch := frame.owner
	ch.top = frame.prev
	ch.sp = uintptr(frameRaw)
}

//go:noinline
//go:nosplit
//go:nowritebarrierrec
func dstackTopSlow() unsafe.Pointer {
	t := &gTLS
	gp := (*g)(t.curG)
	if gp == nil {
		gp = rtResolveCurrentG(t, t.m)
	}
	ch := rtGDStackGet(gp)
	if ch == nil {
		return nil
	}
	return unsafe.Pointer(ch.top)
}

//go:nosplit
//go:nowritebarrierrec
func dstackTop() unsafe.Pointer {
	gp := (*g)(gTLS.curG)
	if gp != nil {
		var ch *dstackChunk
		if gp.role == gRoleNormal && !gp.isCoro {
			ch = *(**dstackChunk)(unsafe.Pointer(&(*rtGAlloc)(unsafe.Pointer(gp)).coroOwner))
		} else if gp.role == gRoleMain {
			ch = gcDStackMain
		} else {
			return dstackTopSlow()
		}
		if ch == nil {
			return nil
		}
		return unsafe.Pointer(ch.top)
	}
	return dstackTopSlow()
}

// dstackUnwindTo pops all active dstack frames strictly above target on the
// current goroutine. Validates that target is nil or an ancestor of cur before
// unwinding so stale anchors can never corrupt another chain.
//
//go:noinline
//go:nosplit
//go:nowritebarrierrec
func dstackUnwindTo(targetRaw unsafe.Pointer) {
	t := &gTLS
	gp := (*g)(t.curG)
	if gp == nil {
		gp = rtResolveCurrentG(t, t.m)
	}
	ch := rtGDStackGet(gp)
	if ch == nil {
		return
	}
	target := (*dstackFrame)(targetRaw)
	cur := ch.top
	if cur == target {
		return
	}
	if target != nil {
		found := false
		for probe := cur; probe != nil; probe = probe.prev {
			if probe == target {
				found = true
				break
			}
		}
		if !found {
			return
		}
	}
	for cur != nil && cur != target {
		if cur.chunkMark != 0 {
			dstackPopSlow(unsafe.Pointer(cur))
		} else {
			ow := cur.owner
			ow.top = cur.prev
			ow.sp = uintptr(unsafe.Pointer(cur))
		}
		ch = rtGDStackGet(gp)
		if ch == nil {
			return
		}
		cur = ch.top
	}
}

// dstackUnwindIncluding pops target and all frames strictly above it on the
// current goroutine if target is still in the active dstack chain.
//
//go:noinline
//go:nosplit
//go:nowritebarrierrec
func dstackUnwindIncluding(target *dstackFrame) {
	if target == nil {
		return
	}
	t := &gTLS
	gp := (*g)(t.curG)
	if gp == nil {
		gp = rtResolveCurrentG(t, t.m)
	}
	ch := rtGDStackGet(gp)
	if ch == nil {
		return
	}
	for probe := ch.top; probe != nil; probe = probe.prev {
		if probe == target {
			dstackUnwindTo(unsafe.Pointer(target.prev))
			return
		}
	}
}

// rtUnwindCoroFrameDStackIf pops a user coroutine frame's owned dstack frame
// when the frame is discarded without resuming (panic unwind or Goexit kill).
//
//go:nosplit
//go:nowritebarrierrec
func rtUnwindCoroFrameDStackIf(frame unsafe.Pointer, flags uint32) {
	if frame != nil && (flags&cframeFlagHasDStack) != 0 {
		off := uintptr((flags&cframeLeafSizeMask)>>cframeLeafSizeShift) * unsafe.Sizeof(uintptr(0))
		slot := (**dstackFrame)(unsafe.Add(frame, off))
		if ds := *slot; ds != nil {
			*slot = nil
			dstackUnwindIncluding(ds)
		}
	}
}

// dstackPopOnRecover pops frameRaw when exiting a defer landingpad after
// recover() or suspended-defer wrapping. If a deferred call suspended during
// unwind/recover, ownership of popping frameRaw is transferred onto the
// active panicDeferWrapFrame or rtRecoverWrapFrame so dstack slots remain
// live until the suspended defer finishes.
//
//go:noinline
//go:nosplit
func dstackPopOnRecover(coroFrame, frameRaw unsafe.Pointer) {
	if coroFrame != nil {
		(*coroFrameHeader)(coroFrame).flags &^= cframeFlagHasDStack
	}
	if frameRaw == nil {
		return
	}
	frame := (*dstackFrame)(frameRaw)
	if coroFrame != nil && rtForwardWrapResumePC != 0 {
		hdr := (*coroFrameHeader)(coroFrame)
		if hdr.resume == rtForwardWrapResumePC && hdr.child != nil &&
			rtRecoverWrapResumePC != 0 && (*coroFrameHeader)(hdr.child).resume == rtRecoverWrapResumePC {
			(*rtRecoverWrapFrame)(hdr.child).dstackPop = frame
			return
		}
	}
	if susp := gTLS.suspFrame; susp != nil {
		if ehAttachDStackPopIf(susp, frameRaw) {
			return
		}
		if rtRecoverWrapResumePC != 0 && (*coroFrameHeader)(susp).resume == rtRecoverWrapResumePC {
			(*rtRecoverWrapFrame)(susp).dstackPop = frame
			return
		}
		// Void initial-call post-recover suspended defer: rtWrapRecoveredSuspend
		// returned nil because retSz == 0, so wrap susp now to retain frame.
		if coroFrame == nil && cframeHasHeader() {
			if pc := rtGetRecoverWrapResumePC(); pc != 0 {
				wrap := (*rtRecoverWrapFrame)(coroAllocFrame(unsafe.Sizeof(rtRecoverWrapFrame{})))
				wrap.hdr.child = susp
				wrap.hdr.resume = pc
				wrap.hdr.state = coroSuspended
				wrap.hdr.flags = cframeFlagCFrame
				wrap.dstackPop = frame
				cframeSetParent(susp, unsafe.Pointer(wrap))
				gTLS.suspFrame = unsafe.Pointer(wrap)
				return
			}
		}
	}
	dstackPop(frameRaw)
}

// rtDStackStats exports dstack telemetry for runtime leak & reuse tests.
//
//go:nosplit
func rtDStackStats(activeChunks, allocs, frees, reuses *uint64) {
	gcDStackLock.lock()
	if activeChunks != nil {
		*activeChunks = gcDStackActiveChunks
	}
	if allocs != nil {
		*allocs = gcDStackAllocs
	}
	if frees != nil {
		*frees = gcDStackFrees
	}
	if reuses != nil {
		*reuses = gcDStackReuses
	}
	gcDStackLock.unlock()
}
