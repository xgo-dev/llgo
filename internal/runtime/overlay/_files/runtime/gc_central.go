//go:build llgo && !(embedded && gc_nogc)

package runtime

// Per-bin sharded central small-span lists.
// Each (class, noscan) bin owns an isolated leaf rtMutex guarding its partial
// span list and per-sweepGen-parity active span lists so concurrent Ms
// refilling and sweeping distinct size classes never serialize on gcHeapLock.
//
// Lock hierarchy: gcCentral[bin].lock is a strict leaf lock (never nested with
// gcHeapLock, gcStatsLock, or another gcCentral bin lock).

type gcCentralBin struct {
	lock    rtMutex
	partial *gcSpan
	all     [2]*gcSpan
	_pad    [gcCentralPadBytes]byte
}

var gcCentral [gcNumBins]gcCentralBin

//go:nosplit
//go:nowritebarrierrec
func gcCentralPushPartialLocked(c *gcCentralBin, sp *gcSpan) {
	if sp.inPartial != 0 {
		return
	}
	sp.partPrev = nil
	sp.partNext = c.partial
	if c.partial != nil {
		c.partial.partPrev = sp
	}
	c.partial = sp
	sp.inPartial = 1
}

//go:nosplit
//go:nowritebarrierrec
func gcCentralPushPartial(bin int, sp *gcSpan) {
	c := &gcCentral[bin]
	c.lock.lock()
	gcCentralPushPartialLocked(c, sp)
	c.lock.unlock()
}

//go:nosplit
//go:nowritebarrierrec
func gcCentralPopPartial(bin int) *gcSpan {
	c := &gcCentral[bin]
	c.lock.lock()
	sp := c.partial
	if sp != nil {
		c.partial = sp.partNext
		if sp.partNext != nil {
			sp.partNext.partPrev = nil
		}
		sp.partPrev = nil
		sp.partNext = nil
		sp.inPartial = 0
	}
	c.lock.unlock()
	return sp
}

//go:nosplit
//go:nowritebarrierrec
func gcCentralLinkSpan(bin, curIdx int, sp *gcSpan) {
	c := &gcCentral[bin]
	c.lock.lock()
	gcLinkSpan(&c.all[curIdx], sp)
	c.lock.unlock()
}

// gcCentralPopUnswept unlinks one unswept small span from bin's old parity list
// and raises gcSweepInFlight BEFORE clearing bin's bit in gcUnsweptSmallMask so
// end-of-sweep detection never observes zero unswept work while a span is still
// in flight.
//
//go:nosplit
//go:nowritebarrierrec
func gcCentralPopUnswept(bin int) (sp *gcSpan, sg uint32, curIdx int) {
	c := &gcCentral[bin]
	c.lock.lock()
	sg = rtAtomicLoadSeq32(&gcSweepGen)
	oldIdx := gcSweepOldIdx(sg)
	curIdx = gcSweepCurIdx(sg)
	sp = c.all[oldIdx]
	if sp == nil {
		rtAtomicAnd64(&gcUnsweptSmallMask, ^(uint64(1) << uint(bin)))
		c.lock.unlock()
		return nil, sg, curIdx
	}
	gcUnlinkSpan(&c.all[oldIdx], sp)
	rtAtomicStore32(&sp.sweepGen, sg-1)
	rtAtomicXadd32(&gcSweepInFlight, 1)
	if c.all[oldIdx] == nil {
		rtAtomicAnd64(&gcUnsweptSmallMask, ^(uint64(1) << uint(bin)))
	}
	c.lock.unlock()
	return sp, sg, curIdx
}

// gcCentralFinishSweep publishes sp's updated sweepGen and links it into bin's
// current parity list (and partial list when pushPartial is true) strictly
// under gcCentral[bin].lock before the caller decrements gcSweepInFlight.
//
//go:nosplit
//go:nowritebarrierrec
func gcCentralFinishSweep(bin, curIdx int, sg uint32, sp *gcSpan, pushPartial bool) {
	c := &gcCentral[bin]
	c.lock.lock()
	rtAtomicStore32(&sp.sweepGen, sg)
	gcLinkSpan(&c.all[curIdx], sp)
	if pushPartial {
		gcCentralPushPartialLocked(c, sp)
	}
	c.lock.unlock()
}

//go:nosplit
func gcUpdateBitRange(bits *[gcBitmapWords]uint64, start, count uint16, set bool) {
	for s, rem := start, count; rem > 0; {
		w := s >> 6
		lo := s & 63
		take := min(rem, 64-lo)
		mask := ^uint64(0)
		if take < 64 {
			mask = ((uint64(1) << uint64(take)) - 1) << uint64(lo)
		}
		old := rtAtomicLoadRelaxed64(&bits[w])
		if set {
			rtAtomicStore64(&bits[w], old|mask)
		} else {
			rtAtomicStore64(&bits[w], old&^mask)
		}
		s += take
		rem -= take
	}
}

//go:nosplit
func gcSetBitRange(bits *[gcBitmapWords]uint64, start, count uint16) {
	gcUpdateBitRange(bits, start, count, true)
}

//go:nosplit
func gcClearBitRange(bits *[gcBitmapWords]uint64, start, count uint16) {
	gcUpdateBitRange(bits, start, count, false)
}

// gcAddAssistDebt records proportional assist debt for pre-committed tail
// slots in a concurrent-mark TLAB refill without hitting an STW safepoint.
//
//go:nosplit
func gcAddAssistDebt(mp *mState, extraBytes uintptr) {
	if mp == nil || mp.locks > 0 || extraBytes == 0 || rtAtomicLoadRelaxed32(&gcConcMarkingFlag) == 0 {
		return
	}
	ratio := rtAtomicLoad64(&gcConcAssistRatio)
	if ratio == 0 {
		ratio = 256
	}
	mp.gcAssistDebt += int64((uint64(extraBytes) * ratio) >> 8)
}
