package gc_test

import (
	"fmt"
	"testing"
)

// Exhaustive BFS model of the foreign C thread (mp.id < 0) TLS lifecycle across
// C->Go callback entry/exit, Darwin _tlv_exit deallocation, OS thread-exit
// destructor synchronization, and STW GC (rtPreemptSetSTW, root scanning,
// rtPreemptClearSTW).
//
// Proves the 3-state lock-free mp.tls pointer protocol (nil / &gTLS / &gTLS|1)
// paired with Dekker ordering (gcSTWRequested=1 -> rtPreemptSetSTW vs
// mp.tls=&gTLS -> Fence -> Load(gcSTWRequested)) and pre-release
// rtPreemptClearSTW eliminates:
//   1. STW root-scan use-after-free when _tlv_exit frees gTLS before
//      rtExtThreadDestructor runs.
//   2. rtPreemptSetSTW / rtPreemptClearSTW use-after-free on exiting foreign Ms.
//   3. Missed STW preemption on newly re-entering foreign C callbacks.
//   4. Livelock/deadlock between STW collector and foreign callback exit/dtor.

const (
	extCIdle uint8 = iota
	extCGo
	extCSTWParked
	extCDetachedSTW
)

const (
	extTLSNil uint8 = iota
	extTLSValid
	extTLSPinned
)

const (
	extFIdleInC uint8 = iota
	extFEnterAfterExitIdle
	extFEnterAfterPublish
	extFRunningGo
	extFSTWParked
	extFExitClearTLS
	extFExitStoreIdle
	extFTLVFreed
	extFDtorSync
	extFDone
)

const (
	extCCollIdle uint8 = iota
	extCCollPublishSTW
	extCCollSetSTWPin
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
	extMutantSetSTWNoPinBit
	extMutantClearSTWAfterRelease
	extMutantSetSTWBeforePublishSTW
)

type extTLSState struct {
	fPC        uint8
	cState     uint8
	tlsSlot    uint8 // extTLSNil / extTLSValid / extTLSPinned
	tlvAlive   bool
	preemptBit bool
	reentered  bool

	cPC          uint8
	stwRequested bool
	cHeldTLS     bool // collector holds raw pointer read from mp.tls
}

func checkExtTLSModel(t *testing.T, mutant extTLSMutant) (states int, violation string) {
	t.Helper()

	init := extTLSState{
		fPC:      extFRunningGo,
		cState:   extCGo,
		tlsSlot:  extTLSValid,
		tlvAlive: true,
		cPC:      extCCollIdle,
	}
	// Also explore starting from an already-idle foreign thread re-entering Go
	// and/or exiting immediately via _tlv_exit.
	init2 := extTLSState{
		fPC:      extFIdleInC,
		cState:   extCIdle,
		tlsSlot:  extTLSNil,
		tlvAlive: true,
		cPC:      extCCollIdle,
	}
	if mutant == extMutantBaselineLeaveTLSOnIdle {
		init2.tlsSlot = extTLSValid
	}

	starts := []extTLSState{init, init2}
	visited := make(map[extTLSState]bool, 4096)
	queue := make([]extTLSState, 0, 4096)
	adj := make(map[extTLSState][]extTLSState, 4096)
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
			// Option 2: normal callback return to C (only if not forced to stay
			// in a tight loop; tight-loop missed-preempt is checked below).
			ns := s
			ns.fPC = extFExitClearTLS
			emit(ns)

		case extFSTWParked:
			if !s.stwRequested {
				ns := s
				ns.fPC = extFRunningGo
				ns.cState = extCGo
				emit(ns)
			}

		case extFExitClearTLS:
			if mutant == extMutantBaselineLeaveTLSOnIdle {
				ns := s
				ns.fPC = extFExitStoreIdle
				emit(ns)
			} else if s.tlsSlot == extTLSValid {
				ns := s
				ns.tlsSlot = extTLSNil
				ns.fPC = extFExitStoreIdle
				emit(ns)
			} else if s.tlsSlot == extTLSNil {
				ns := s
				ns.fPC = extFExitStoreIdle
				emit(ns)
			}
			// If extTLSPinned, foreign thread spins until collector unpins.

		case extFExitStoreIdle:
			ns := s
			ns.cState = extCIdle
			ns.fPC = extFIdleInC
			emit(ns)

		case extFIdleInC:
			// Option 1: thread exits OS pthread -> Darwin _tlv_exit frees gTLS.
			nsExit := s
			nsExit.tlvAlive = false
			nsExit.fPC = extFTLVFreed
			emit(nsExit)
			// Option 2: persistent foreign thread re-enters Go (at most once).
			if !s.reentered && !s.stwRequested && (s.cState == extCIdle || s.cState == extCDetachedSTW) {
				nsRe := s
				nsRe.reentered = true
				nsRe.cState = extCGo
				nsRe.preemptBit = false
				nsRe.fPC = extFEnterAfterExitIdle
				emit(nsRe)
			}

		case extFEnterAfterExitIdle:
			ns := s
			ns.tlsSlot = extTLSValid
			ns.fPC = extFEnterAfterPublish
			emit(ns)

		case extFEnterAfterPublish:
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
			// Destructor finishes cleanup, detaches mp.tls (already nil), returns to Idle.
			ns := s
			ns.tlsSlot = extTLSNil
			ns.cState = extCIdle
			ns.fPC = extFDone
			emit(ns)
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
			if s.tlsSlot == extTLSNil {
				ns := s
				if mutant == extMutantSetSTWBeforePublishSTW {
					ns.cPC = extCCollPublishSTW
				} else {
					ns.cPC = extCCollWaitStopped
				}
				emit(ns)
			} else if s.tlsSlot == extTLSValid {
				ns := s
				ns.cHeldTLS = true
				if mutant != extMutantSetSTWNoPinBit {
					ns.tlsSlot = extTLSPinned
				}
				ns.cPC = extCCollSetSTWWrite
				emit(ns)
			}

		case extCCollSetSTWWrite:
			if s.cHeldTLS && !s.tlvAlive {
				recordViolation(fmt.Sprintf("UAF in rtPreemptSetSTW: dereferenced freed gTLS (state=%+v)", s))
			}
			ns := s
			ns.preemptBit = true
			ns.cHeldTLS = false
			if ns.tlsSlot == extTLSPinned {
				ns.tlsSlot = extTLSValid
			}
			if mutant == extMutantSetSTWBeforePublishSTW {
				ns.cPC = extCCollPublishSTW
			} else {
				ns.cPC = extCCollWaitStopped
			}
			emit(ns)

		case extCCollWaitStopped:
			// Safety check for tight-loop preemption: if F is actively running Go
			// after STW was published and rtPreemptSetSTW finished, F MUST have
			// preemptBit set so loop-backedge preemption can park it!
			if s.fPC == extFRunningGo && s.cState == extCGo && !s.preemptBit {
				recordViolation(fmt.Sprintf("missed STW preemption on active foreign callback (state=%+v)", s))
			}
			if s.cState == extCSTWParked || s.cState == extCDetachedSTW {
				ns := s
				ns.cPC = extCCollScanRoots
				emit(ns)
			} else if s.cState == extCIdle {
				ns := s
				ns.cState = extCDetachedSTW
				ns.cPC = extCCollScanRoots
				emit(ns)
			}

		case extCCollScanRoots:
			if s.tlsSlot == extTLSPinned {
				recordViolation(fmt.Sprintf("STW root scan observed pinned mp.tls bit (state=%+v)", s))
			}
			if s.tlsSlot != extTLSNil && !s.tlvAlive {
				recordViolation(fmt.Sprintf("UAF in STW root scan: mp.tls non-nil after _tlv_exit freed gTLS (state=%+v)", s))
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
			ns.cHeldTLS = s.tlsSlot != extTLSNil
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

	// Backward reachability: every reachable state must be able to reach goal
	// (collector done AND foreign thread exited cleanly).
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
	t.Logf("Model ExtThreadTLSLifecycle: %d reachable states, 0 violations, 100%% progress", states)

	mutants := []struct {
		name   string
		mutant extTLSMutant
	}{
		{"Mutant_BaselineDarwinTlvExitUAF", extMutantBaselineLeaveTLSOnIdle},
		{"Mutant_SetSTWWithoutPinBit", extMutantSetSTWNoPinBit},
		{"Mutant_ClearSTWAfterReleaseSTW", extMutantClearSTWAfterRelease},
		{"Mutant_SetSTWBeforePublishSTW", extMutantSetSTWBeforePublishSTW},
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
