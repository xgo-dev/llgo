//go:build llgo && llgo_dsim && !embedded && !wasm

package runtime

import "unsafe"

// Deterministic lockstep GMP scheduler & concurrent GC simulator controller.
// Compiled strictly under -tags=llgo_dsim on hosted OS targets.
//
// All package globals contain pure non-pointer scalars/arrays so the compiler's
// GC root registry never scans simulator metadata and zero write barriers are
// emitted across any simulator path.

const rtDSimOn = true

const (
	dsimPtLoopTop   uint32 = 1
	dsimPtPostSTW1  uint32 = 2
	dsimPtAfterMark uint32 = 3

	dsimSTW1     uint32 = 1
	dsimSTW2     uint32 = 2
	dsimSTWFull  uint32 = 3
	dsimSTWProcs uint32 = 4

	dsimStateUnused   uint32 = 0
	dsimStateSpawning uint32 = 1
	dsimStateReady    uint32 = 2
	dsimStateRunning  uint32 = 3
	dsimStateParked   uint32 = 4
	dsimStateExited   uint32 = 5

	dsimActNone        uint32 = 0
	dsimActRunSysmon   uint32 = 1
	dsimActLostWakeup  uint32 = 2
	dsimActMaxStepsHit uint32 = 3

	dsimMaxMs    = 64
	dsimRingCap  = 256
	dsimRingMask = dsimRingCap - 1
	dsimGMarkCap = 4096

	dsimClockBaseNs int64  = 1_000_000_000
	dsimWallBaseNs  int64  = 1_700_000_000_000_000_000
	dsimFNVOffset64 uint64 = 14695981039346656037
	dsimFNVPrime64  uint64 = 1099511628211

	dsimEvStart       uint32 = 1
	dsimEvSwitch      uint32 = 2
	dsimEvWorkerSpawn uint32 = 3
	dsimEvWorkerStart uint32 = 4
	dsimEvWorkerExit  uint32 = 5
	dsimEvPAttach     uint32 = 6
	dsimEvPRelease    uint32 = 7
	dsimEvSteal       uint32 = 8
	dsimEvGReady      uint32 = 9
	dsimEvGStepIn     uint32 = 10
	dsimEvGStepOut    uint32 = 11
	dsimEvProcsResize uint32 = 12
	dsimEvClockJump   uint32 = 13
	dsimEvSysmon      uint32 = 14
	dsimEvPreempt     uint32 = 15
	dsimEvGCInject    uint32 = 16
	dsimEvSTWEnter    uint32 = 17
	dsimEvSTWExit     uint32 = 18
	dsimEvConcSlice   uint32 = 19
	dsimEvFinalizer   uint32 = 20
	dsimEvFutexPark   uint32 = 21
	dsimEvFutexWake   uint32 = 22
)

type dsimEvent struct {
	seq   uint64
	nowNs int64
	kind  uint32
	mid   int32
	argA  uint64
	argB  uint64
}

type dsimMSlot struct {
	state     uint32
	turnSeq   uint32
	hasToken  uint32
	yieldPark uint32
	parkAddr  uintptr
	parkVal   uint32
	spawnAck  uint32
	parkDeadl int64
	steps     uint64
}

type dsimStateBlock struct {
	lock            uint32
	active          uint32
	inFailure       uint32
	printSummary    uint32
	summaryPrinted  uint32
	gcPendingTrig   uint32
	gcTrigEvery     uint32
	preemptEvery    uint32
	failNoExit      uint32
	violationCount  uint32
	tokenOwner      int32
	highWaterM      int32
	ringHead        uint32
	inSysmonTick    uint32
	sysmonPending   uint32
	seed            uint64
	rng             uint64
	nowNs           int64
	lastSysmonNs    int64
	steps           uint64
	switches        uint64
	clockJumps      uint64
	gcInjected      uint64
	preemptInjected uint64
	sysmonTicks     uint64
	oracleChecks    uint64
	traceDigest     uint64
	eventSeq        uint64
	allocSlowCount  uint64
	maxSteps        uint64
	gMarkEpoch      uint32
	slots           [dsimMaxMs]dsimMSlot
	ring            [dsimRingCap]dsimEvent
	gMark           [dsimGMarkCap]uint32
}

var rtDSim dsimStateBlock

//go:nosplit
//go:nowritebarrierrec
func rtDSimEnabled() bool { return true }

//go:nosplit
//go:nowritebarrierrec
func dsimActive() bool { return rtAtomicLoadRelaxed32(&rtDSim.active) != 0 }

//go:nosplit
//go:nowritebarrierrec
func dsimLockAcquire() {
	for !rtAtomicCas32(&rtDSim.lock, 0, 1) {
		rtProcPause()
	}
}

//go:nosplit
//go:nowritebarrierrec
func dsimLockRelease() {
	rtAtomicStoreSeq32(&rtDSim.lock, 0)
}

//go:nosplit
//go:nowritebarrierrec
func dsimSplitMix64(x uint64) uint64 {
	x += 0x9e3779b97f4a7c15
	x = (x ^ (x >> 30)) * 0xbf58476d1ce4e5b9
	x = (x ^ (x >> 27)) * 0x94d049bb133111eb
	return x ^ (x >> 31)
}

//go:nosplit
//go:nowritebarrierrec
func dsimRandLocked() uint64 {
	x := rtDSim.rng
	if x == 0 {
		x = dsimSplitMix64(rtDSim.seed ^ 0x2545f4914f6cdd1d)
		if x == 0 {
			x = 0x2545f4914f6cdd1d
		}
	}
	x ^= x >> 12
	x ^= x << 25
	x ^= x >> 27
	rtDSim.rng = x
	return x * 0x2545f4914f6cdd1d
}

//go:nosplit
//go:nowritebarrierrec
func dsimSeedForM(seed uint64, mid int32) uint64 {
	v := dsimSplitMix64(seed ^ (uint64(uint32(mid+1)) * 0x9e3779b97f4a7c15))
	if v == 0 {
		v = 0x2545f4914f6cdd1d
	}
	return v
}

//go:nosplit
//go:nowritebarrierrec
func dsimMixHashLocked(v uint64) {
	h := rtDSim.traceDigest
	h ^= v
	h *= dsimFNVPrime64
	rtDSim.traceDigest = h
}

//go:nosplit
//go:nowritebarrierrec
func dsimRecordEventLocked(kind uint32, mid int32, argA, argB uint64) {
	seq := rtDSim.eventSeq
	rtDSim.eventSeq = seq + 1
	idx := rtDSim.ringHead & dsimRingMask
	rtDSim.ringHead++
	rtDSim.ring[idx] = dsimEvent{
		seq:   seq,
		nowNs: rtDSim.nowNs,
		kind:  kind,
		mid:   mid,
		argA:  argA,
		argB:  argB,
	}
	dsimMixHashLocked((uint64(kind) << 32) | uint64(uint32(mid)))
	dsimMixHashLocked(argA)
	dsimMixHashLocked(argB)
}

//go:nosplit
//go:nowritebarrierrec
func dsimHasToken(mp *mState) bool {
	if mp == nil || mp.id < 0 || mp.id >= dsimMaxMs {
		return false
	}
	return rtAtomicLoadSeq32(&rtDSim.slots[mp.id].hasToken) != 0
}

//go:nosplit
//go:nowritebarrierrec
func dsimParseU64(s string) (uint64, bool) {
	if len(s) == 0 {
		return 0, false
	}
	base := uint64(10)
	i := 0
	if len(s) > 2 && s[0] == '0' && (s[1] == 'x' || s[1] == 'X') {
		base = 16
		i = 2
	}
	if i >= len(s) {
		return 0, false
	}
	var val uint64
	for ; i < len(s); i++ {
		c := s[i]
		var d uint64
		switch {
		case c >= '0' && c <= '9':
			d = uint64(c - '0')
		case base == 16 && c >= 'a' && c <= 'f':
			d = uint64(c-'a') + 10
		case base == 16 && c >= 'A' && c <= 'F':
			d = uint64(c-'A') + 10
		default:
			return 0, false
		}
		if val > (^uint64(0)-d)/base {
			return 0, false
		}
		val = val*base + d
	}
	return val, true
}

//go:nosplit
//go:nowritebarrierrec
func dsimEnvValue(envs []string, key string) (string, bool) {
	klen := len(key)
	for i := 0; i < len(envs); i++ {
		s := envs[i]
		if len(s) <= klen || s[klen] != '=' {
			continue
		}
		match := true
		for j := 0; j < klen; j++ {
			if s[j] != key[j] {
				match = false
				break
			}
		}
		if match {
			return s[klen+1:], true
		}
	}
	return "", false
}

//go:nosplit
func dsimInitFromEnv(envs []string) {
	seedStr, ok := dsimEnvValue(envs, "LLGO_DSIM_SEED")
	if !ok {
		return
	}
	seed, valid := dsimParseU64(seedStr)
	if !valid {
		return
	}
	var gcEvery, preemptEvery uint32
	var maxSteps uint64
	if v, vok := dsimEnvValue(envs, "LLGO_DSIM_GC_EVERY"); vok {
		if n, nOk := dsimParseU64(v); nOk {
			gcEvery = uint32(n)
		}
	}
	if v, vok := dsimEnvValue(envs, "LLGO_DSIM_PREEMPT_EVERY"); vok {
		if n, nOk := dsimParseU64(v); nOk {
			preemptEvery = uint32(n)
		}
	}
	if v, vok := dsimEnvValue(envs, "LLGO_DSIM_MAX_STEPS"); vok {
		if n, nOk := dsimParseU64(v); nOk {
			maxSteps = n
		}
	}
	printSum := false
	if v, vok := dsimEnvValue(envs, "LLGO_DSIM_TRACE_SUMMARY"); vok && v != "" && v != "0" {
		printSum = true
	}
	dsimStartImpl(seed, gcEvery, preemptEvery, maxSteps, printSum)
}

//go:nosplit
func dsimStartImpl(seed uint64, gcEvery, preemptEvery uint32, maxSteps uint64, printSummary bool) bool {
	rtInitMainThread()
	curM := rtCurrentM()
	if curM == nil || curM.id < 0 || curM.id >= dsimMaxMs {
		return false
	}
	dsimLockAcquire()
	for i := 0; i < dsimMaxMs; i++ {
		seq := rtDSim.slots[i].turnSeq
		rtDSim.slots[i] = dsimMSlot{turnSeq: seq + 1}
	}
	rtDSim.inFailure = 0
	rtDSim.summaryPrinted = 0
	if printSummary {
		rtDSim.printSummary = 1
	} else {
		rtDSim.printSummary = 0
	}
	rtDSim.gcPendingTrig = 0
	rtDSim.inSysmonTick = 0
	rtDSim.sysmonPending = 0
	rtDSim.violationCount = 0
	rtDSim.seed = seed
	rtDSim.rng = dsimSplitMix64(seed ^ 0x517cc1b727220a95)
	if rtDSim.rng == 0 {
		rtDSim.rng = 0x2545f4914f6cdd1d
	}
	if gcEvery == 0 {
		gcEvery = 14 + uint32(dsimRandLocked()%22)
	}
	if preemptEvery == 0 {
		preemptEvery = 10 + uint32(dsimRandLocked()%18)
	}
	rtDSim.gcTrigEvery = gcEvery
	rtDSim.preemptEvery = preemptEvery
	rtDSim.maxSteps = maxSteps
	rtDSim.nowNs = dsimClockBaseNs
	rtDSim.lastSysmonNs = dsimClockBaseNs
	rtDSim.steps = 0
	rtDSim.switches = 0
	rtDSim.clockJumps = 0
	rtDSim.gcInjected = 0
	rtDSim.preemptInjected = 0
	rtDSim.sysmonTicks = 0
	rtDSim.oracleChecks = 0
	rtDSim.traceDigest = dsimFNVOffset64
	rtDSim.eventSeq = 0
	rtDSim.allocSlowCount = 0
	rtDSim.ringHead = 0

	curID := curM.id
	rtDSim.tokenOwner = curID
	rtDSim.highWaterM = curID + 1
	rtDSim.slots[curID].state = dsimStateRunning
	rtAtomicStoreSeq32(&rtDSim.slots[curID].hasToken, 1)

	for mp := (*mState)(rtAtomicLoadPtr(&rtAllM)); mp != nil; mp = mp.allNext {
		if mp.id >= 0 && mp.id < dsimMaxMs {
			mp.randState = dsimSeedForM(seed, mp.id)
			if mp.id+1 > rtDSim.highWaterM {
				rtDSim.highWaterM = mp.id + 1
			}
		}
	}
	rtAtomicStoreRelaxed64(&rtSchedClockNs, uint64(dsimClockBaseNs))
	dsimRecordEventLocked(dsimEvStart, curID, seed, (uint64(gcEvery)<<32)|uint64(preemptEvery))
	rtAtomicStoreSeq32(&rtDSim.active, 1)
	dsimLockRelease()
	return true
}

//go:nosplit
func rtDSimIsEnabled() bool { return true }

//go:nosplit
func rtDSimStart(seed uint64, gcEvery, preemptEvery uint32, maxSteps uint64) bool {
	return dsimStartImpl(seed, gcEvery, preemptEvery, maxSteps, false)
}

//go:nosplit
func rtDSimStop() {
	if rtAtomicLoadSeq32(&rtDSim.active) == 0 {
		return
	}
	var wakeIDs [dsimMaxMs]int32
	nWake := 0
	dsimLockAcquire()
	rtAtomicStoreSeq32(&rtDSim.active, 0)
	rtDSim.tokenOwner = -1
	hw := rtDSim.highWaterM
	if hw > dsimMaxMs {
		hw = dsimMaxMs
	}
	for i := int32(0); i < hw; i++ {
		s := &rtDSim.slots[i]
		rtAtomicStoreSeq32(&s.hasToken, 0)
		rtAtomicStoreSeq32(&s.yieldPark, 0)
		if s.state == dsimStateReady || s.state == dsimStateParked || s.state == dsimStateSpawning {
			rtAtomicXadd32(&s.turnSeq, 1)
			wakeIDs[nWake] = i
			nWake++
		}
		if s.state == dsimStateSpawning {
			rtAtomicStoreSeq32(&s.spawnAck, 2)
		}
		s.state = dsimStateUnused
	}
	dsimLockRelease()
	for i := 0; i < nWake; i++ {
		s := &rtDSim.slots[wakeIDs[i]]
		dsimOSFutexWake(&s.turnSeq, 1)
		dsimOSFutexWake(&s.spawnAck, 1)
	}
	rtSysmonWakeSpawn()
}

//go:nosplit
func rtDSimReadStats(out *[12]uint64) {
	if out == nil {
		return
	}
	dsimLockAcquire()
	out[0] = rtDSim.seed
	out[1] = rtDSim.traceDigest
	out[2] = rtDSim.steps
	out[3] = rtDSim.switches
	out[4] = rtDSim.clockJumps
	out[5] = rtDSim.gcInjected
	out[6] = rtDSim.preemptInjected
	out[7] = rtDSim.sysmonTicks
	out[8] = rtDSim.oracleChecks
	if rtDSim.nowNs >= dsimClockBaseNs {
		out[9] = uint64(rtDSim.nowNs - dsimClockBaseNs)
	} else {
		out[9] = 0
	}
	out[10] = rtDSim.eventSeq
	out[11] = uint64(rtDSim.violationCount)
	dsimLockRelease()
}

//go:nosplit
func dsimBeforeExit(code int) {
	if rtAtomicLoadSeq32(&rtDSim.printSummary) != 0 && rtAtomicCas32(&rtDSim.summaryPrinted, 0, 1) {
		var st [12]uint64
		rtDSimReadStats(&st)
		dsimWriteSummaryLine(&st, code)
	}
	rtDSimStop()
}

// --- Virtual Clock & Deterministic Randomness ---

//go:nosplit
//go:nowritebarrierrec
func dsimNanotime() (int64, bool) {
	if rtAtomicLoadRelaxed32(&rtDSim.active) == 0 {
		return 0, false
	}
	ns := int64(rtAtomicLoadRelaxed64((*uint64)(unsafe.Pointer(&rtDSim.nowNs))))
	if ns <= 0 {
		ns = dsimClockBaseNs
	}
	return ns, true
}

//go:nosplit
//go:nowritebarrierrec
func dsimWalltimeNs() (int64, bool) {
	ns, ok := dsimNanotime()
	if !ok {
		return 0, false
	}
	return dsimWallBaseNs + (ns - dsimClockBaseNs), true
}

//go:nosplit
//go:nowritebarrierrec
func dsimGetRandom(dst *byte, n uintptr) bool {
	if rtAtomicLoadRelaxed32(&rtDSim.active) == 0 || dst == nil || n == 0 {
		return false
	}
	dsimLockAcquire()
	if rtAtomicLoadRelaxed32(&rtDSim.active) == 0 {
		dsimLockRelease()
		return false
	}
	var cur uint64
	var rem uintptr
	for off := uintptr(0); off < n; off++ {
		if rem == 0 {
			cur = dsimRandLocked()
			rem = 8
		}
		*(*byte)(unsafe.Add(unsafe.Pointer(dst), off)) = byte(cur)
		cur >>= 8
		rem--
	}
	dsimLockRelease()
	return true
}

//go:nosplit
//go:nowritebarrierrec
func dsimSleepNs(ns int64) bool {
	if rtAtomicLoadRelaxed32(&rtDSim.active) == 0 {
		return false
	}
	if ns <= 0 {
		return true
	}
	mp := gTLS.m
	if mp == nil || !dsimHasToken(mp) || mp.locks > 0 {
		return false
	}
	dsimLockAcquire()
	rtDSim.nowNs += ns
	rtDSim.clockJumps++
	rtAtomicStoreRelaxed64(&rtSchedClockNs, uint64(rtDSim.nowNs))
	dsimRecordEventLocked(dsimEvClockJump, mp.id, uint64(ns), uint64(rtDSim.nowNs))
	dsimLockRelease()
	return true
}

//go:nosplit
func dsimYield() bool {
	if rtAtomicLoadRelaxed32(&rtDSim.active) == 0 {
		return false
	}
	mp := gTLS.m
	if mp == nil || !dsimHasToken(mp) || mp.locks > 0 || mp.poolPinDepth > 0 ||
		rtAtomicLoadSeq32(&gcInProgress) != 0 || rtAtomicLoadSeq32(&gcSTWRequested) != 0 {
		return false
	}
	dsimYieldTurnCore(mp)
	return true
}

// --- Deterministic Worker Lifecycle Synchronization ---

//go:nosplit
//go:nowritebarrierrec
func dsimPreSpawnWorker(mp *mState) {
	if rtAtomicLoadRelaxed32(&rtDSim.active) == 0 || mp == nil || mp.id <= 0 || mp.id >= dsimMaxMs {
		return
	}
	dsimLockAcquire()
	if rtAtomicLoadRelaxed32(&rtDSim.active) != 0 {
		s := &rtDSim.slots[mp.id]
		s.state = dsimStateSpawning
		s.parkAddr = 0
		s.parkDeadl = 0
		rtAtomicStoreSeq32(&s.hasToken, 0)
		rtAtomicStoreSeq32(&s.spawnAck, 0)
		if mp.id+1 > rtDSim.highWaterM {
			rtDSim.highWaterM = mp.id + 1
		}
		dsimRecordEventLocked(dsimEvWorkerSpawn, rtDSim.tokenOwner, uint64(mp.id), 0)
	}
	dsimLockRelease()
}

//go:nosplit
//go:nowritebarrierrec
func dsimCancelSpawnWorker(mp *mState) {
	if mp == nil || mp.id <= 0 || mp.id >= dsimMaxMs {
		return
	}
	dsimLockAcquire()
	s := &rtDSim.slots[mp.id]
	if s.state == dsimStateSpawning {
		s.state = dsimStateUnused
		rtAtomicStoreSeq32(&s.spawnAck, 2)
	}
	dsimLockRelease()
	dsimOSFutexWake(&rtDSim.slots[mp.id].spawnAck, 1)
}

//go:nosplit
//go:nowritebarrierrec
func dsimWaitWorkerSpawned(mp *mState) {
	if rtAtomicLoadRelaxed32(&rtDSim.active) == 0 || mp == nil || mp.id <= 0 || mp.id >= dsimMaxMs {
		return
	}
	s := &rtDSim.slots[mp.id]
	for rtAtomicLoadSeq32(&s.spawnAck) == 0 && rtAtomicLoadSeq32(&rtDSim.active) != 0 {
		dsimOSFutexWait(&s.spawnAck, 0, 1_000_000)
	}
}

//go:nosplit
//go:nowritebarrierrec
func dsimOnWorkerStarted(mp *mState) {
	if rtAtomicLoadRelaxed32(&rtDSim.active) == 0 || mp == nil || mp.id <= 0 || mp.id >= dsimMaxMs {
		return
	}
	rtAtomicStoreSeq32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateIdle))
	dsimLockAcquire()
	if rtAtomicLoadRelaxed32(&rtDSim.active) == 0 {
		dsimLockRelease()
		rtExitIdleM(mp)
		return
	}
	mp.randState = dsimSeedForM(rtDSim.seed, mp.id)
	s := &rtDSim.slots[mp.id]
	s.state = dsimStateReady
	s.parkAddr = 0
	s.parkDeadl = 0
	if mp.id+1 > rtDSim.highWaterM {
		rtDSim.highWaterM = mp.id + 1
	}
	waitSeq := rtAtomicLoadSeq32(&s.turnSeq)
	dsimRecordEventLocked(dsimEvWorkerStart, mp.id, 0, 0)
	rtAtomicStoreSeq32(&s.spawnAck, 1)
	dsimLockRelease()

	dsimOSFutexWake(&s.spawnAck, 1)

	for rtAtomicLoadSeq32(&s.hasToken) == 0 && rtAtomicLoadSeq32(&rtDSim.active) != 0 {
		curSeq := rtAtomicLoadSeq32(&s.turnSeq)
		if curSeq != waitSeq {
			waitSeq = curSeq
			if rtAtomicLoadSeq32(&s.hasToken) != 0 || rtAtomicLoadSeq32(&rtDSim.active) == 0 {
				break
			}
		}
		dsimOSFutexWait(&s.turnSeq, waitSeq, -1)
	}
	rtExitIdleM(mp)
}

//go:nosplit
//go:nowritebarrierrec
func dsimOnWorkerExit(mp *mState) {
	if rtAtomicLoadRelaxed32(&rtDSim.active) == 0 || mp == nil || mp.id <= 0 || mp.id >= dsimMaxMs {
		return
	}
	if !dsimHasToken(mp) {
		return
	}
	dsimHandoffToken(mp, mp.id, dsimStateExited, 0, 0, 0)
}
