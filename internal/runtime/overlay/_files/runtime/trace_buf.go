//go:build llgo && !freestanding

package runtime

import "unsafe"

// Execution and user-annotation trace buffer (Go 1.25/1.26+ tracev2 format)
// for unmodified GOROOT runtime/trace and FlightRecorder.
//
// ReadTrace, StopTrace, and traceAdvance use //go:nosplit leaf suspension so
// they synchronize cleanly with runtime/trace's reader goroutine at 0 Hz idle
// wait under both GOMAXPROCS=1 and multi-M without emitting runtime $resume
// functions.

const (
	rtTraceEvEventChunk      byte = 1
	rtTraceEvStrings         byte = 4
	rtTraceEvString          byte = 5
	rtTraceEvFrequency       byte = 8
	rtTraceEvProcStatus      byte = 13
	rtTraceEvGoStatus        byte = 25
	rtTraceEvUserTaskBegin   byte = 40
	rtTraceEvUserTaskEnd     byte = 41
	rtTraceEvUserRegionBegin byte = 42
	rtTraceEvUserRegionEnd   byte = 43
	rtTraceEvUserLog         byte = 44
	rtTraceEvSync            byte = 50
	rtTraceEvClockSnapshot   byte = 51
	rtTraceEvEndOfGen        byte = 52

	rtTraceProcRunning uint64 = 1
	rtTraceGoRunning   uint64 = 2
	rtTraceNoThread    uint64 = ^uint64(0)

	rtTraceMaxStringLen = 1024
	rtTraceBufCap       = 32768
	rtTraceQueueCap     = 64
)

type rtTraceFlushWaiter struct {
	g         *g
	next      *rtTraceFlushWaiter
	targetSeq uint64
	waitEOF   bool
	direct    bool
	woken     uint32
}

type leafTraceFlushFrame struct {
	hdr coroFrameHeader
	w   *rtTraceFlushWaiter
}

var (
	rtTraceLock       rtMutex
	rtTraceFlushBusy  uint32
	rtTraceEnabledVal uint32 // fast atomic check for user annotation hooks
	rtTraceBufActive  bool
	rtTraceStopping   bool
	rtTraceEOFVal     uint32

	rtTraceGen        uint64
	rtTraceGenStartTs uint64
	rtTraceLastTs     uint64
	rtTraceNextStrID  uint64

	rtTraceHeader126  = [16]byte{'g', 'o', ' ', '1', '.', '2', '6', ' ', 't', 'r', 'a', 'c', 'e', 0, 0, 0}
	rtTraceHeader125  = [16]byte{'g', 'o', ' ', '1', '.', '2', '5', ' ', 't', 'r', 'a', 'c', 'e', 0, 0, 0}
	rtTraceEndGenByte = [1]byte{rtTraceEvEndOfGen}

	// Active generation buffers (protected by rtTraceLock).
	rtTraceStrBuf   [rtTraceBufCap]byte
	rtTraceStrLen   int
	rtTraceEvBuf    [rtTraceBufCap]byte
	rtTraceEvLen    int
	rtTraceEvInited bool

	// Snapshot buffers (protected by rtTraceFlushBusy, copied outside rtTraceLock).
	rtTraceSnapSync [128]byte
	rtTraceSnapStr  [rtTraceBufCap]byte
	rtTraceSnapEv   [rtTraceBufCap]byte

	// Pre-allocated chunk queue (GC-tracked global; protected by rtTraceLock).
	rtTraceQueue        [rtTraceQueueCap][]byte
	rtTraceQHead        int
	rtTraceQCount       int
	rtTraceEnqSeq       uint64
	rtTracePoppedSeq    uint64
	rtTraceDeliveredSeq uint64

	rtTraceReaderG  *g
	rtTraceWaitHead *rtTraceFlushWaiter
)

//go:nosplit
func rtTraceMakeSlice(ptr unsafe.Pointer, n int) []byte {
	var s []byte
	hdr := (*rtSliceHdr)(unsafe.Pointer(&s))
	hdr.Data = ptr
	hdr.Len = n
	hdr.Cap = n
	return s
}

//go:nosplit
func rtTracePutByte(base unsafe.Pointer, pos, capN int, b byte) int {
	if pos >= capN {
		return pos
	}
	*(*byte)(unsafe.Add(base, uintptr(pos))) = b
	return pos + 1
}

//go:nosplit
func rtTracePutUvarint(base unsafe.Pointer, pos, capN int, v uint64) int {
	for v >= 0x80 {
		if pos >= capN {
			return pos
		}
		*(*byte)(unsafe.Add(base, uintptr(pos))) = byte(v) | 0x80
		pos++
		v >>= 7
	}
	if pos < capN {
		*(*byte)(unsafe.Add(base, uintptr(pos))) = byte(v)
		pos++
	}
	return pos
}

//go:nosplit
func rtTracePutBytes(base unsafe.Pointer, pos, capN int, src unsafe.Pointer, n int) int {
	if n <= 0 || src == nil || pos >= capN {
		return pos
	}
	if pos+n > capN {
		n = capN - pos
	}
	memmove(unsafe.Add(base, uintptr(pos)), src, uintptr(n))
	return pos + n
}

//go:nosplit
func rtTraceQueueSlot(idx int) *[]byte {
	return (*[]byte)(unsafe.Add(unsafe.Pointer(&rtTraceQueue[0]), uintptr(idx)*unsafe.Sizeof([]byte(nil))))
}

// Caller holds rtTraceLock.
//
//go:nosplit
func rtTraceEnqueueLocked(chunk []byte) {
	if rtTraceQCount >= rtTraceQueueCap {
		// Drop oldest unread non-header chunk only if completely full.
		rtTraceQHead = (rtTraceQHead + 1) & (rtTraceQueueCap - 1)
		rtTraceQCount--
	}
	tail := (rtTraceQHead + rtTraceQCount) & (rtTraceQueueCap - 1)
	*rtTraceQueueSlot(tail) = chunk
	rtTraceQCount++
	rtTraceEnqSeq++
}

// Caller holds rtTraceLock.
//
//go:nosplit
func rtTracePopLocked() ([]byte, bool) {
	if rtTraceQCount == 0 {
		return nil, false
	}
	slot := rtTraceQueueSlot(rtTraceQHead)
	chunk := *slot
	*slot = nil
	rtTraceQHead = (rtTraceQHead + 1) & (rtTraceQueueCap - 1)
	rtTraceQCount--
	rtTracePoppedSeq++
	return chunk, true
}

// Caller holds rtTraceLock.
//
//go:nosplit
func rtTraceInternStringLocked(s string) uint64 {
	n := len(s)
	if n > rtTraceMaxStringLen {
		n = rtTraceMaxStringLen
	}
	// Reserve worst-case room: 1 + 10 + 10 + n bytes.
	if rtTraceStrLen+21+n > rtTraceBufCap {
		return 0
	}
	rtTraceNextStrID++
	id := rtTraceNextStrID
	base := unsafe.Pointer(&rtTraceStrBuf[0])
	pos := rtTraceStrLen
	pos = rtTracePutByte(base, pos, rtTraceBufCap, rtTraceEvString)
	pos = rtTracePutUvarint(base, pos, rtTraceBufCap, id)
	pos = rtTracePutUvarint(base, pos, rtTraceBufCap, uint64(n))
	if n > 0 {
		pos = rtTracePutBytes(base, pos, rtTraceBufCap, unsafe.Pointer(unsafe.StringData(s)), n)
	}
	rtTraceStrLen = pos
	return id
}

// Caller holds rtTraceLock.
//
//go:nosplit
func rtTraceEnsureEvHeaderLocked() {
	if rtTraceEvInited {
		return
	}
	rtTraceEvInited = true
	base := unsafe.Pointer(&rtTraceEvBuf[0])
	pos := rtTraceEvLen
	// EvProcStatus [dt=0, p=0, ProcRunning]
	pos = rtTracePutByte(base, pos, rtTraceBufCap, rtTraceEvProcStatus)
	pos = rtTracePutUvarint(base, pos, rtTraceBufCap, 0)
	pos = rtTracePutUvarint(base, pos, rtTraceBufCap, 0)
	pos = rtTracePutUvarint(base, pos, rtTraceBufCap, rtTraceProcRunning)
	// EvGoStatus [dt=0, g=1, m=0, GoRunning]
	pos = rtTracePutByte(base, pos, rtTraceBufCap, rtTraceEvGoStatus)
	pos = rtTracePutUvarint(base, pos, rtTraceBufCap, 0)
	pos = rtTracePutUvarint(base, pos, rtTraceBufCap, 1)
	pos = rtTracePutUvarint(base, pos, rtTraceBufCap, 0)
	pos = rtTracePutUvarint(base, pos, rtTraceBufCap, rtTraceGoRunning)
	rtTraceEvLen = pos
}

// Caller holds rtTraceLock.
//
//go:nosplit
func rtTraceNextDeltaLocked() uint64 {
	now := uint64(osNanotime())
	if now <= rtTraceLastTs {
		rtTraceLastTs++
		return 1
	}
	dt := now - rtTraceLastTs
	rtTraceLastTs = now
	return dt
}

//go:nosplit
func rtTraceHeaderSlice() []byte {
	if len(defaultGoVersion) >= 6 && defaultGoVersion[4] == '2' && defaultGoVersion[5] == '5' {
		return rtTraceMakeSlice(unsafe.Pointer(&rtTraceHeader125[0]), 16)
	}
	return rtTraceMakeSlice(unsafe.Pointer(&rtTraceHeader126[0]), 16)
}

//go:nosplit
func rtTraceAllocChunk(gen, mID, baseTs uint64, prefixByte byte, hasPrefix bool, payload unsafe.Pointer, payloadLen int) []byte {
	totalPayload := payloadLen
	if hasPrefix {
		totalPayload++
	}
	var hdr [48]byte
	hb := unsafe.Pointer(&hdr[0])
	hpos := 0
	hpos = rtTracePutByte(hb, hpos, len(hdr), rtTraceEvEventChunk)
	hpos = rtTracePutUvarint(hb, hpos, len(hdr), gen)
	hpos = rtTracePutUvarint(hb, hpos, len(hdr), mID)
	hpos = rtTracePutUvarint(hb, hpos, len(hdr), baseTs)
	hpos = rtTracePutUvarint(hb, hpos, len(hdr), uint64(totalPayload))
	total := hpos + totalPayload
	buf := rtAllocZeroed(uintptr(total))
	memmove(buf, hb, uintptr(hpos))
	off := hpos
	if hasPrefix {
		*(*byte)(unsafe.Add(buf, uintptr(off))) = prefixByte
		off++
	}
	if payloadLen > 0 && payload != nil {
		memmove(unsafe.Add(buf, uintptr(off)), payload, uintptr(payloadLen))
	}
	return rtTraceMakeSlice(buf, total)
}

//go:nosplit
func rtTraceWakeFlushWaiters() {
	var wakeHead *rtTraceFlushWaiter
	rtTraceLock.lock()
	delivered := rtAtomicLoad64(&rtTraceDeliveredSeq)
	eof := rtAtomicLoad32(&rtTraceEOFVal) != 0
	var prev *rtTraceFlushWaiter
	cur := rtTraceWaitHead
	for cur != nil {
		next := cur.next
		ready := eof || (!cur.waitEOF && delivered >= cur.targetSeq)
		if ready {
			if prev != nil {
				prev.next = next
			} else {
				rtTraceWaitHead = next
			}
			cur.next = wakeHead
			wakeHead = cur
		} else {
			prev = cur
		}
		cur = next
	}
	rtTraceLock.unlock()

	for wakeHead != nil {
		node := wakeHead
		wakeHead = node.next
		node.next = nil
		gp := node.g
		if node.direct {
			rtWakeDirectFlag(gp, &node.woken, 1, rtDirectWakeDone)
		} else {
			rtAtomicStore32(&node.woken, 1)
			goready(gp)
		}
	}
}

func rtStartTrace() error {
	rtTraceLock.lock()
	if rtTraceBufActive {
		rtTraceLock.unlock()
		return plainError("tracing is already enabled")
	}
	for i := 0; i < rtTraceQueueCap; i++ {
		*rtTraceQueueSlot(i) = nil
	}
	rtTraceQHead = 0
	rtTraceQCount = 0
	rtTraceEnqSeq = 0
	rtTracePoppedSeq = 0
	rtAtomicStore64(&rtTraceDeliveredSeq, 0)
	rtAtomicStore32(&rtTraceEOFVal, 0)
	rtTraceReaderG = nil
	rtTraceStrLen = 0
	rtTraceEvLen = 0
	rtTraceEvInited = false
	rtTraceNextStrID = 0
	rtTraceGen++
	if rtTraceGen == 0 {
		rtTraceGen = 1
	}
	now := uint64(osNanotime())
	if now == 0 {
		now = 1
	}
	rtTraceGenStartTs = now
	rtTraceLastTs = now
	rtTraceBufActive = true
	rtTraceStopping = false
	rtAtomicStore32(&rtTraceEnabledVal, 1)
	rtTraceEnqueueLocked(rtTraceHeaderSlice())
	rtTraceLock.unlock()
	return nil
}

//go:nosplit
func leafTraceReadResume(tls, frame, retOut unsafe.Pointer) int32 {
	_, _ = tls, frame
	rtTraceLock.lock()
	if rtTracePoppedSeq > rtAtomicLoad64(&rtTraceDeliveredSeq) {
		rtAtomicStore64(&rtTraceDeliveredSeq, rtTracePoppedSeq)
	}
	if chunk, ok := rtTracePopLocked(); ok {
		rtTraceLock.unlock()
		rtTraceWakeFlushWaiters()
		if retOut != nil {
			*(*[]byte)(retOut) = chunk
		}
		return coroDone
	}
	if rtTraceStopping {
		rtTraceBufActive = false
		rtAtomicStore32(&rtTraceEnabledVal, 0)
		rtAtomicStore32(&rtTraceEOFVal, 1)
		rtTraceLock.unlock()
		rtTraceWakeFlushWaiters()
		if retOut != nil {
			*(*[]byte)(retOut) = nil
		}
		return coroDone
	}
	rtTraceReaderG = rtCurrentG()
	gopark(waitReasonSema)
	rtTraceLock.unlock()
	rtTraceWakeFlushWaiters()
	return coroSuspended
}

//go:nosplit
func rtReadTrace() []byte {
	for {
		rtTraceLock.lock()
		if rtTracePoppedSeq > rtAtomicLoad64(&rtTraceDeliveredSeq) {
			rtAtomicStore64(&rtTraceDeliveredSeq, rtTracePoppedSeq)
		}
		if chunk, ok := rtTracePopLocked(); ok {
			rtTraceLock.unlock()
			rtTraceWakeFlushWaiters()
			return chunk
		}
		if !rtTraceBufActive || rtTraceStopping {
			rtTraceBufActive = false
			rtAtomicStore32(&rtTraceEnabledVal, 0)
			rtAtomicStore32(&rtTraceEOFVal, 1)
			rtTraceLock.unlock()
			rtTraceWakeFlushWaiters()
			return nil
		}
		mp := rtCurrentM()
		gp := rtCurrentG()
		rtTraceReaderG = gp
		if rtCanSuspend() {
			gopark(waitReasonSema)
			rtTraceLock.unlock()
			rtTraceWakeFlushWaiters()
			frame := coroPoolAlloc(unsafe.Sizeof(coroFrameHeader{}))
			rtPublishLeafFrame(frame, rtResumeCodePtr(leafTraceReadResume))
			return nil
		}
		var parkSeq uint32
		directPark := rtMultiM != 0 && rtNeedsDirectMPark(mp, gp)
		if directPark {
			parkSeq = rtAtomicLoadSeq32(&gp.mParkFutex)
		}
		rtTraceLock.unlock()
		rtTraceWakeFlushWaiters()
		if directPark {
			rtLockedMParkPoll(mp, gp, parkSeq, false)
		} else {
			rtScheduleStep(true)
		}
	}
}

//go:nosplit
func leafTraceFlushResume(tls, frame, retOut unsafe.Pointer) int32 {
	_, _ = tls, retOut
	f := (*leafTraceFlushFrame)(frame)
	w := f.w
	if w == nil || rtAtomicLoad32(&w.woken) == 0 {
		gopark(waitReasonSema)
		return coroSuspended
	}
	f.w = nil
	return coroDone
}

//go:nosplit
func rtTraceAdvance(stopTrace bool) {
	for !rtAtomicCas32(&rtTraceFlushBusy, 0, 1) {
		osYield()
	}

	rtTraceLock.lock()
	if !rtTraceBufActive {
		rtTraceLock.unlock()
		rtAtomicStore32(&rtTraceFlushBusy, 0)
		return
	}
	gen := rtTraceGen
	baseTs := rtTraceGenStartTs
	if baseTs == 0 {
		baseTs = 1
	}
	mono := uint64(osNanotime())
	if mono < baseTs {
		mono = baseTs
	}
	wall := osWalltimeNs()
	if wall < 0 {
		wall = 0
	}
	sec := uint64(wall / 1_000_000_000)
	nsec := uint64(wall % 1_000_000_000)

	strLen := rtTraceStrLen
	if strLen > 0 {
		memmove(unsafe.Pointer(&rtTraceSnapStr[0]), unsafe.Pointer(&rtTraceStrBuf[0]), uintptr(strLen))
		rtTraceStrLen = 0
	}
	rtTraceNextStrID = 0

	rtTraceEnsureEvHeaderLocked()
	evLen := rtTraceEvLen
	if evLen > 0 {
		memmove(unsafe.Pointer(&rtTraceSnapEv[0]), unsafe.Pointer(&rtTraceEvBuf[0]), uintptr(evLen))
		rtTraceEvLen = 0
	}
	rtTraceEvInited = false

	if !stopTrace {
		rtTraceGen++
		if rtTraceGen == 0 {
			rtTraceGen = 1
		}
		rtTraceGenStartTs = mono
		rtTraceLastTs = mono
	}
	rtTraceLock.unlock()

	// Build sync, strings, events, and end-of-generation chunks strictly
	// outside rtTraceLock so rtTraceLock never nests with gcHeapLock.
	sb := unsafe.Pointer(&rtTraceSnapSync[0])
	spos := 0
	spos = rtTracePutByte(sb, spos, len(rtTraceSnapSync), rtTraceEvSync)
	spos = rtTracePutByte(sb, spos, len(rtTraceSnapSync), rtTraceEvFrequency)
	spos = rtTracePutUvarint(sb, spos, len(rtTraceSnapSync), 1_000_000_000)
	spos = rtTracePutByte(sb, spos, len(rtTraceSnapSync), rtTraceEvClockSnapshot)
	spos = rtTracePutUvarint(sb, spos, len(rtTraceSnapSync), 0)
	spos = rtTracePutUvarint(sb, spos, len(rtTraceSnapSync), mono)
	spos = rtTracePutUvarint(sb, spos, len(rtTraceSnapSync), sec)
	spos = rtTracePutUvarint(sb, spos, len(rtTraceSnapSync), nsec)

	syncChunk := rtTraceAllocChunk(gen, rtTraceNoThread, baseTs, 0, false, sb, spos)
	var strChunk []byte
	if strLen > 0 {
		strChunk = rtTraceAllocChunk(gen, rtTraceNoThread, baseTs, rtTraceEvStrings, true, unsafe.Pointer(&rtTraceSnapStr[0]), strLen)
	}
	evChunk := rtTraceAllocChunk(gen, 0, baseTs, 0, false, unsafe.Pointer(&rtTraceSnapEv[0]), evLen)
	endChunk := rtTraceMakeSlice(unsafe.Pointer(&rtTraceEndGenByte[0]), 1)

	w := (*rtTraceFlushWaiter)(rtAllocZeroed(unsafe.Sizeof(rtTraceFlushWaiter{})))
	w.g = rtCurrentG()
	w.waitEOF = stopTrace

	rtTraceLock.lock()
	rtTraceEnqueueLocked(syncChunk)
	if strLen > 0 {
		rtTraceEnqueueLocked(strChunk)
	}
	rtTraceEnqueueLocked(evChunk)
	rtTraceEnqueueLocked(endChunk)
	targetSeq := rtTraceEnqSeq
	w.targetSeq = targetSeq
	if stopTrace {
		rtTraceStopping = true
	}
	readerG := rtTraceReaderG
	rtTraceReaderG = nil

	alreadyDone := rtAtomicLoad32(&rtTraceEOFVal) != 0 ||
		(!stopTrace && rtAtomicLoad64(&rtTraceDeliveredSeq) >= targetSeq)
	if alreadyDone {
		rtTraceLock.unlock()
		rtAtomicStore32(&rtTraceFlushBusy, 0)
		if readerG != nil {
			goready(readerG)
		}
		return
	}
	w.next = rtTraceWaitHead
	rtTraceWaitHead = w
	w.direct = !rtCanSuspend()
	if !w.direct {
		gopark(waitReasonSema)
		rtTraceLock.unlock()
		rtAtomicStore32(&rtTraceFlushBusy, 0)
		if readerG != nil {
			goready(readerG)
		}
		frame := (*leafTraceFlushFrame)(coroPoolAlloc(unsafe.Sizeof(leafTraceFlushFrame{})))
		frame.w = w
		rtPublishLeafFrame(unsafe.Pointer(frame), rtResumeCodePtr(leafTraceFlushResume))
		return
	}
	rtTraceLock.unlock()
	rtAtomicStore32(&rtTraceFlushBusy, 0)
	if readerG != nil {
		goready(readerG)
	}
	rtMainWaitFlag(&w.woken)
	rtWaitDirectWakeDone(&w.woken, rtDirectWakeDone)
}

//go:nosplit
func rtStopTrace() {
	rtTraceAdvance(true)
}

func rtTraceUserTaskCreate(id, parentID uint64, taskType string) {
	if rtAtomicLoad32(&rtTraceEnabledVal) == 0 {
		return
	}
	rtTraceLock.lock()
	if !rtTraceBufActive || rtTraceStopping {
		rtTraceLock.unlock()
		return
	}
	rtTraceEnsureEvHeaderLocked()
	nameID := rtTraceInternStringLocked(taskType)
	dt := rtTraceNextDeltaLocked()
	base := unsafe.Pointer(&rtTraceEvBuf[0])
	if rtTraceEvLen+56 <= rtTraceBufCap {
		pos := rtTraceEvLen
		pos = rtTracePutByte(base, pos, rtTraceBufCap, rtTraceEvUserTaskBegin)
		pos = rtTracePutUvarint(base, pos, rtTraceBufCap, dt)
		pos = rtTracePutUvarint(base, pos, rtTraceBufCap, id)
		pos = rtTracePutUvarint(base, pos, rtTraceBufCap, parentID)
		pos = rtTracePutUvarint(base, pos, rtTraceBufCap, nameID)
		pos = rtTracePutUvarint(base, pos, rtTraceBufCap, 0)
		rtTraceEvLen = pos
	}
	rtTraceLock.unlock()
}

func rtTraceUserTaskEnd(id uint64) {
	if rtAtomicLoad32(&rtTraceEnabledVal) == 0 {
		return
	}
	rtTraceLock.lock()
	if !rtTraceBufActive || rtTraceStopping {
		rtTraceLock.unlock()
		return
	}
	rtTraceEnsureEvHeaderLocked()
	dt := rtTraceNextDeltaLocked()
	base := unsafe.Pointer(&rtTraceEvBuf[0])
	if rtTraceEvLen+36 <= rtTraceBufCap {
		pos := rtTraceEvLen
		pos = rtTracePutByte(base, pos, rtTraceBufCap, rtTraceEvUserTaskEnd)
		pos = rtTracePutUvarint(base, pos, rtTraceBufCap, dt)
		pos = rtTracePutUvarint(base, pos, rtTraceBufCap, id)
		pos = rtTracePutUvarint(base, pos, rtTraceBufCap, 0)
		rtTraceEvLen = pos
	}
	rtTraceLock.unlock()
}

func rtTraceUserRegion(id, mode uint64, regionType string) {
	if rtAtomicLoad32(&rtTraceEnabledVal) == 0 {
		return
	}
	rtTraceLock.lock()
	if !rtTraceBufActive || rtTraceStopping {
		rtTraceLock.unlock()
		return
	}
	rtTraceEnsureEvHeaderLocked()
	nameID := rtTraceInternStringLocked(regionType)
	dt := rtTraceNextDeltaLocked()
	ev := rtTraceEvUserRegionBegin
	if mode != 0 {
		ev = rtTraceEvUserRegionEnd
	}
	base := unsafe.Pointer(&rtTraceEvBuf[0])
	if rtTraceEvLen+48 <= rtTraceBufCap {
		pos := rtTraceEvLen
		pos = rtTracePutByte(base, pos, rtTraceBufCap, ev)
		pos = rtTracePutUvarint(base, pos, rtTraceBufCap, dt)
		pos = rtTracePutUvarint(base, pos, rtTraceBufCap, id)
		pos = rtTracePutUvarint(base, pos, rtTraceBufCap, nameID)
		pos = rtTracePutUvarint(base, pos, rtTraceBufCap, 0)
		rtTraceEvLen = pos
	}
	rtTraceLock.unlock()
}

func rtTraceUserLog(id uint64, category, message string) {
	if rtAtomicLoad32(&rtTraceEnabledVal) == 0 {
		return
	}
	rtTraceLock.lock()
	if !rtTraceBufActive || rtTraceStopping {
		rtTraceLock.unlock()
		return
	}
	rtTraceEnsureEvHeaderLocked()
	catID := rtTraceInternStringLocked(category)
	msgID := rtTraceInternStringLocked(message)
	dt := rtTraceNextDeltaLocked()
	base := unsafe.Pointer(&rtTraceEvBuf[0])
	if rtTraceEvLen+56 <= rtTraceBufCap {
		pos := rtTraceEvLen
		pos = rtTracePutByte(base, pos, rtTraceBufCap, rtTraceEvUserLog)
		pos = rtTracePutUvarint(base, pos, rtTraceBufCap, dt)
		pos = rtTracePutUvarint(base, pos, rtTraceBufCap, id)
		pos = rtTracePutUvarint(base, pos, rtTraceBufCap, catID)
		pos = rtTracePutUvarint(base, pos, rtTraceBufCap, msgID)
		pos = rtTracePutUvarint(base, pos, rtTraceBufCap, 0)
		rtTraceEvLen = pos
	}
	rtTraceLock.unlock()
}
