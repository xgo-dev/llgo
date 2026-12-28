package gc_test

import (
	"fmt"
	"testing"
)

// Exhaustive BFS model of the foreign C thread (mp.id < 0) TLS lifecycle across
// outermost and nested Go->C->Go callbacks (depth 0 -> 1 -> 2 -> 1 -> 0, both
// normal exit and unwind), Darwin _tlv_exit deallocation, OS thread-exit
// destructor synchronization, and STW GC (rtPreemptSetSTW, root scanning,
// rtPreemptClearSTW).
//
// Models mp.tls (tlsPtr) and gcExtThreadNode.tlsGate (tlsGate) as TWO separate
// ordered state words matching runtime/cgo_ext_thread.go and runtime/preempt.go:
//   - rtExtPublishTLS: StorePtr(mp.tls, &gTLS) -> StoreSeq(tlsGate, 1) -> Dekker Load(gcSTWRequested)
//   - rtExtClearTLS:   CAS(tlsGate, 1->0) -> StorePtr(mp.tls, nil) -> StoreSeq(cState, Idle)
//   - rtPreemptSetSTW: CAS(tlsGate, 1->2) -> LoadPtr(mp.tls) -> Or(preemptFlag) -> StoreSeq(tlsGate, 1)
//   - Nested depth-2 exit/unwind: transitions cState=InC (exitsyscall/entersyscall)
//     WITHOUT calling rtExtClearTLS so outer depth-1 roots remain visible to STW.

const (
	extCIdle uint8 = iota
	extCGo
	extCInC
	extCSTWParked
	extCDetachedSTW
)

const (
	extGateClosed uint8 = iota // 0: detached
	extGateActive              // 1: active
	extGatePinned              // 2: pinned by rtPreemptSetSTW
)

const (
	extFIdleInC uint8 = iota
	extFEnterStoreTLS
	extFEnterOpenGate
	extFEnterDekkerCheck
	extFRunningGo
	extFInNestedC
	extFSTWParked
	extFNestedExit
	extFExitCloseGate
	extFExitClearPtr
	extFExitStoreIdle
	extFTLVFreed
	extFDtorSync
	extFDone
)

const (
	extCCollIdle uint8 = iota
	extCCollPublishSTW
	extCCollSetSTWPin
	extCCollSetSTWLoadPtr
	extCCollSetSTWWrite
	extCCollWaitStopped
	extCCollScanRoots
	extCCollClearSTWLoad
	extCCollClearSTWWrite
	extCCollReleaseSTW
	extCCollDone
)

type extTLSMutant uint8

const (
	extMutantNone extTLSMutant = iota
	extMutantBaselineLeaveTLSOnIdle
	extMutantSetSTWNoPinGate
	extMutantClearSTWAfterRelease
	extMutantSetSTWBeforePublishSTW
	extMutantNestedExitClearsTLS
)

type extTLSState struct {
	fPC        uint8
	cState     uint8
	cbDepth    uint8 // 0=in C, 1=outermost Go callback, 2=nested Go->C->Go callback
	tlsPtr     bool  // mp.tls != nil
	tlsGate    uint8 // gcExtThreadNode.tlsGate (0/1/2)
	tlvAlive   bool
	preemptBit bool
	reentered  bool
	didNested  bool

	cPC          uint8
	stwRequested bool
	cHeldTLS     bool
}

func checkExtTLSModel(t *testing.T, mutant extTLSMutant) (states int, violation string) {
	t.Helper()

	initRunning := extTLSState{
		fPC:      extFRunningGo,
		cState:   extCGo,
		cbDepth:  1,
		tlsPtr:   true,
		tlsGate:  extGateActive,
		tlvAlive: true,
		cPC:      extCCollIdle,
	}
	initIdle := extTLSState{
		fPC:      extFIdleInC,
		cState:   extCIdle,
		cbDepth:  0,
		tlsPtr:   false,
		tlsGate:  extGateClosed,
		tlvAlive: true,
		cPC:      extCCollIdle,
	}
	if mutant == extMutantBaselineLeaveTLSOnIdle {
		initIdle.tlsPtr = true
		initIdle.tlsGate = extGateActive
	}

	starts := []extTLSState{initRunning, initIdle}
	visited := make(map[extTLSState]bool, 8192)
	queue := make([]extTLSState, 0, 8192)
	adj := make(map[extTLSState][]extTLSState, 8192)
	for _, st := range starts {
		visited[st] = true
		queue = append(queue, st)
	}

	var firstViolation string
	recordViolation := func(msg string) {
		if firstViolation == "" {
			firstViolation = msg
		}
	}

	for head := 0; head < len(queue); head++ {
		s := queue[head]
		var nexts []extTLSState
		emit := func(ns extTLSState) {
			nexts = append(nexts, ns)
			if !visited[ns] {
				visited[ns] = true
				queue = append(queue, ns)
			}
		}

		// --- Foreign thread transitions ---
		switch s.fPC {
		case extFRunningGo:
			// Option 1: observe STW preemption or gcSTWRequested and park.
			if s.preemptBit || s.stwRequested {
				ns := s
				ns.fPC = extFSTWParked
				ns.cState = extCSTWParked
				emit(ns)
			}
			// Option 2: at depth 1, call into C (entersyscall -> mCStateInC) for nested callback.
			if s.cbDepth == 1 && !s.didNested {
				ns := s
				ns.didNested = true
				ns.cState = extCInC
				ns.fPC = extFInNestedC
				emit(ns)
			}
			// Option 3: exit current callback (normal exit or unwind).
			if s.cbDepth == 2 {
				ns := s
				ns.fPC = extFNestedExit
				emit(ns)
			} else {
				ns := s
				ns.fPC = extFExitCloseGate
				emit(ns)
			}

		case extFInNestedC:
			// Option 1: C invokes a nested Go callback (depth 1 -> 2, exitsyscall).
			if !s.stwRequested && (s.cState == extCInC || s.cState == extCDetachedSTW) {
				if s.cbDepth == 1 {
					nsNested := s
					nsNested.cState = extCGo
					nsNested.cbDepth = 2
					nsNested.fPC = extFRunningGo
					emit(nsNested)
				}
				// Option 2: C returns to outer Go callback depth 1 (exitsyscall).
				nsRet := s
				nsRet.cState = extCGo
				nsRet.cbDepth = 1
				nsRet.fPC = extFRunningGo
				emit(nsRet)
			}

		case extFNestedExit:
			// Nested depth-2 cgocallbackExit / cgocallbackUnwind: restores
			// cState=mCStateInC and depth=1 WITHOUT clearing mp.tls/tlsGate.
			if mutant == extMutantNestedExitClearsTLS {
				if s.tlsGate != extGatePinned {
					ns := s
					ns.tlsGate = extGateClosed
					ns.tlsPtr = false
					ns.cbDepth = 1
					ns.cState = extCInC
					ns.fPC = extFInNestedC
					emit(ns)
				}
			} else {
				ns := s
				ns.cbDepth = 1
				ns.cState = extCInC
				ns.fPC = extFInNestedC
				emit(ns)
			}

		case extFSTWParked:
			if !s.stwRequested {
				ns := s
				ns.fPC = extFRunningGo
				ns.cState = extCGo
				emit(ns)
			}

		case extFExitCloseGate:
			// Outermost rtExtClearTLS step 1: CAS tlsGate 1 -> 0 (spins if pinned).
			if mutant == extMutantBaselineLeaveTLSOnIdle {
				ns := s
				ns.fPC = extFExitStoreIdle
				emit(ns)
			} else if s.tlsGate == extGateActive || s.tlsGate == extGateClosed {
				ns := s
				ns.tlsGate = extGateClosed
				ns.fPC = extFExitClearPtr
				emit(ns)
			}

		case extFExitClearPtr:
			// Outermost rtExtClearTLS step 2: StorePtr(mp.tls, nil).
			ns := s
			ns.tlsPtr = false
			ns.fPC = extFExitStoreIdle
			emit(ns)

		case extFExitStoreIdle:
			// cgocallbackExit / cgocallbackUnwind outermost step 3: StoreSeq(cState, Idle).
			ns := s
			ns.cbDepth = 0
			ns.cState = extCIdle
			ns.fPC = extFIdleInC
			emit(ns)

		case extFIdleInC:
			// Option 1: OS thread exits -> Darwin _tlv_exit frees gTLS.
			nsExit := s
			nsExit.tlvAlive = false
			nsExit.fPC = extFTLVFreed
			emit(nsExit)
			// Option 2: persistent foreign thread re-enters Go (at most once).
			if !s.reentered && !s.stwRequested && (s.cState == extCIdle || s.cState == extCDetachedSTW) {
				nsRe := s
				nsRe.reentered = true
				nsRe.cState = extCGo
				nsRe.cbDepth = 1
				nsRe.preemptBit = false
				nsRe.fPC = extFEnterStoreTLS
				emit(nsRe)
			}

		case extFEnterStoreTLS:
			// rtExtPublishTLS step 1: StorePtr(mp.tls, &gTLS).
			ns := s
			ns.tlsPtr = true
			ns.fPC = extFEnterOpenGate
			emit(ns)

		case extFEnterOpenGate:
			// rtExtPublishTLS step 2: StoreSeq(tlsGate, 1).
			ns := s
			ns.tlsGate = extGateActive
			ns.fPC = extFEnterDekkerCheck
			emit(ns)

		case extFEnterDekkerCheck:
			// rtExtPublishTLS step 3: Dekker LoadSeq(gcSTWRequested).
			ns := s
			if s.stwRequested {
				ns.preemptBit = true
			}
			ns.fPC = extFRunningGo
			emit(ns)

		case extFTLVFreed:
			// _pthread_tsd_cleanup invokes rtExtThreadDestructor -> rtExitIdleM.
			if !s.stwRequested && (s.cState == extCIdle || s.cState == extCDetachedSTW) {
				ns := s
				ns.cState = extCGo
				ns.fPC = extFDtorSync
				emit(ns)
			}

		case extFDtorSync:
			// Destructor finishes cleanup (tlsGate already 0, tlsPtr already nil).
			if s.tlsGate != extGatePinned {
				ns := s
				ns.tlsGate = extGateClosed
				ns.tlsPtr = false
				ns.cState = extCIdle
				ns.fPC = extFDone
				emit(ns)
			}
		}

		// --- STW Collector transitions ---
		switch s.cPC {
		case extCCollIdle:
			ns := s
			if mutant == extMutantSetSTWBeforePublishSTW {
				ns.cPC = extCCollSetSTWPin
			} else {
				ns.cPC = extCCollPublishSTW
			}
			emit(ns)

		case extCCollPublishSTW:
			ns := s
			ns.stwRequested = true
			if mutant == extMutantSetSTWBeforePublishSTW {
				ns.cPC = extCCollWaitStopped
			} else {
				ns.cPC = extCCollSetSTWPin
			}
			emit(ns)

		case extCCollSetSTWPin:
			if mutant == extMutantSetSTWNoPinGate {
				// Buggy mutant: skips tlsGate pin and reads mp.tls directly.
				ns := s
				ns.cHeldTLS = s.tlsPtr
				if ns.cHeldTLS {
					ns.cPC = extCCollSetSTWWrite
				} else if mutant == extMutantSetSTWBeforePublishSTW {
					ns.cPC = extCCollPublishSTW
				} else {
					ns.cPC = extCCollWaitStopped
				}
				emit(ns)
			} else if s.tlsGate == extGateClosed {
				ns := s
				if mutant == extMutantSetSTWBeforePublishSTW {
					ns.cPC = extCCollPublishSTW
				} else {
					ns.cPC = extCCollWaitStopped
				}
				emit(ns)
			} else if s.tlsGate == extGateActive {
				ns := s
				ns.tlsGate = extGatePinned
				ns.cPC = extCCollSetSTWLoadPtr
				emit(ns)
			}

		case extCCollSetSTWLoadPtr:
			ns := s
			ns.cHeldTLS = s.tlsPtr
			ns.cPC = extCCollSetSTWWrite
			emit(ns)

		case extCCollSetSTWWrite:
			if s.cHeldTLS && !s.tlvAlive {
				recordViolation(fmt.Sprintf("UAF in rtPreemptSetSTW: dereferenced freed gTLS (state=%+v)", s))
			}
			ns := s
			if s.cHeldTLS {
				ns.preemptBit = true
				ns.cHeldTLS = false
			}
			if ns.tlsGate == extGatePinned {
				ns.tlsGate = extGateActive
			}
			if mutant == extMutantSetSTWBeforePublishSTW {
				ns.cPC = extCCollPublishSTW
			} else {
				ns.cPC = extCCollWaitStopped
			}
			emit(ns)

		case extCCollWaitStopped:
			if s.fPC == extFRunningGo && s.cState == extCGo && !s.preemptBit {
				recordViolation(fmt.Sprintf("missed STW preemption on active foreign callback (state=%+v)", s))
			}
			if s.cState == extCSTWParked || s.cState == extCDetachedSTW {
				ns := s
				ns.cPC = extCCollScanRoots
				emit(ns)
			} else if s.cState == extCIdle || s.cState == extCInC {
				ns := s
				ns.cState = extCDetachedSTW
				ns.cPC = extCCollScanRoots
				emit(ns)
			}

		case extCCollScanRoots:
			if s.tlsGate == extGatePinned {
				recordViolation(fmt.Sprintf("STW root scan observed pinned tlsGate (state=%+v)", s))
			}
			if s.tlsPtr && !s.tlvAlive {
				recordViolation(fmt.Sprintf("UAF in STW root scan: mp.tls non-nil after _tlv_exit freed gTLS (state=%+v)", s))
			}
			if s.cbDepth > 0 && !s.tlsPtr {
				recordViolation(fmt.Sprintf("lost active outer callback TLS roots during STW scan (state=%+v)", s))
			}
			ns := s
			if mutant == extMutantClearSTWAfterRelease {
				ns.cPC = extCCollReleaseSTW
			} else {
				ns.cPC = extCCollClearSTWLoad
			}
			emit(ns)

		case extCCollClearSTWLoad:
			ns := s
			ns.cHeldTLS = s.tlsPtr
			ns.cPC = extCCollClearSTWWrite
			emit(ns)

		case extCCollClearSTWWrite:
			if s.cHeldTLS && !s.tlvAlive {
				recordViolation(fmt.Sprintf("UAF in rtPreemptClearSTW: dereferenced freed gTLS (state=%+v)", s))
			}
			ns := s
			if s.cHeldTLS {
				ns.preemptBit = false
				ns.cHeldTLS = false
			}
			if mutant == extMutantClearSTWAfterRelease {
				ns.cPC = extCCollDone
			} else {
				ns.cPC = extCCollReleaseSTW
			}
			emit(ns)

		case extCCollReleaseSTW:
			ns := s
			ns.stwRequested = false
			if mutant == extMutantClearSTWAfterRelease {
				ns.cPC = extCCollClearSTWLoad
			} else {
				ns.cPC = extCCollDone
			}
			emit(ns)
		}

		adj[s] = nexts
	}

	if firstViolation != "" {
		return len(visited), firstViolation
	}

	rev := make(map[extTLSState][]extTLSState, len(visited))
	canReachGoal := make(map[extTLSState]bool, len(visited))
	var bq []extTLSState
	for st, outs := range adj {
		if st.cPC == extCCollDone && st.fPC == extFDone {
			canReachGoal[st] = true
			bq = append(bq, st)
		}
		for _, nxt := range outs {
			rev[nxt] = append(rev[nxt], st)
		}
	}
	for i := 0; i < len(bq); i++ {
		cur := bq[i]
		for _, prev := range rev[cur] {
			if !canReachGoal[prev] {
				canReachGoal[prev] = true
				bq = append(bq, prev)
			}
		}
	}
	for st := range visited {
		if !canReachGoal[st] {
			return len(visited), fmt.Sprintf("deadlock/livelock state cannot reach clean completion: %+v", st)
		}
	}
	return len(visited), ""
}

func TestFormalExtThreadTLSLifecycle(t *testing.T) {
	states, viol := checkExtTLSModel(t, extMutantNone)
	if viol != "" {
		t.Fatalf("clean model violated invariant: %s", viol)
	}
	t.Logf("Model C (ExtThreadTLSLifecycle, 2-word tlsPtr+tlsGate & nested Go->C->Go): %d reachable states, 0 violations, 100%% progress", states)

	mutants := []struct {
		name   string
		mutant extTLSMutant
	}{
		{"Mutant_BaselineDarwinTlvExitUAF", extMutantBaselineLeaveTLSOnIdle},
		{"Mutant_SetSTWWithoutPinGate", extMutantSetSTWNoPinGate},
		{"Mutant_ClearSTWAfterReleaseSTW", extMutantClearSTWAfterRelease},
		{"Mutant_SetSTWBeforePublishSTW", extMutantSetSTWBeforePublishSTW},
		{"Mutant_NestedExitClearsTLS", extMutantNestedExitClearsTLS},
	}
	for _, tc := range mutants {
		t.Run(tc.name, func(t *testing.T) {
			n, v := checkExtTLSModel(t, tc.mutant)
			if v == "" {
				t.Fatalf("mutant %s escaped detection (%d states)", tc.name, n)
			}
			t.Logf("mutant %s caught cleanly (%d states): %s", tc.name, n, v)
		})
	}
}
