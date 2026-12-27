package overlay_test

import (
	"fmt"
	"testing"
)

type winIOCPModelMutant uint8

const (
	winIOCPMutantNone winIOCPModelMutant = iota
	// Mutant1 models the pre-fix dual-state bug where winPollTrackComplete
	// woke netpollWaitCanceled BEFORE rtPollCollectOne ran, allowing Op 1 to
	// recycle pollDesc into Op 2 before Op 1's delayed rtPollCollectOne wrote
	// pollReadyPtr() into Op 2's slot -> WSA_IO_INCOMPLETE.
	winIOCPMutantDualTrackBeforeCollect
	// Mutant2 models the pre-fix netpoll.go rtPollTryPark operand order where
	// rtAtomicCasPtr(gpp, readyPtr, nil) executed BEFORE e != pollErrClosing,
	// consuming readyPtr on pollErrClosing and deadlocking netpollWaitCanceled.
	winIOCPMutantClosingConsumesReady
)

func runWindowsIOCPCancelModel(mutant winIOCPModelMutant) (states, terminal int, violation string) {
	const (
		slotNil   uint8 = 0
		slotWait  uint8 = 1
		slotG     uint8 = 2
		slotReady uint8 = 3

		ioNone     uint8 = 0
		ioInFlight uint8 = 1
		ioDequeued uint8 = 2 // dequeued from IOCP; pending rtPollCollectOne
		ioTracked  uint8 = 3 // mutant-only: winPollTrackComplete ran before rtPollCollectOne
		ioDone     uint8 = 4 // rtPollCollectOne completed

		gOp1Submit     uint8 = 0
		gOp1TryParkPub uint8 = 1
		gOp1TryParkChk uint8 = 2
		gOp1Parked     uint8 = 3
		gOp1Resumed    uint8 = 4
		gOp1WaitCancel uint8 = 5
		gOp1Recycle    uint8 = 6
		gOp2Submit     uint8 = 7
		gOp2TryParkPub uint8 = 8
		gOp2Parked     uint8 = 9
		gOp2Done       uint8 = 10
	)

	type state struct {
		slot    uint8
		io1     uint8
		io2     uint8
		g       uint8
		expired bool
		closing bool
		gWoken  bool
		track1  bool
	}

	unblockSlot := func(s state, ioready bool) state {
		if s.slot == slotReady || (s.slot == slotNil && !ioready) {
			return s
		}
		old := s.slot
		if ioready {
			s.slot = slotReady
		} else {
			s.slot = slotNil
		}
		if old == slotG {
			s.gWoken = true
		}
		return s
	}

	init := state{}
	seen := map[state]bool{init: true}
	queue := []state{init}

	for head := 0; head < len(queue); head++ {
		s := queue[head]
		var nexts []state

		if s.g <= gOp1WaitCancel {
			if !s.expired {
				ns := s
				ns.expired = true
				ns = unblockSlot(ns, false)
				nexts = append(nexts, ns)
			}
			if !s.closing {
				ns := s
				ns.closing = true
				ns = unblockSlot(ns, false)
				nexts = append(nexts, ns)
			}
		}

		// Op 1 IOCP delivery & poller processing.
		switch s.io1 {
		case ioInFlight:
			ns := s
			ns.io1 = ioDequeued
			nexts = append(nexts, ns)
		case ioDequeued:
			if mutant == winIOCPMutantDualTrackBeforeCollect {
				ns := s
				ns.io1 = ioTracked
				ns.track1 = true
				nexts = append(nexts, ns)
			} else {
				ns := s
				ns.io1 = ioDone
				ns = unblockSlot(ns, true)
				nexts = append(nexts, ns)
			}
		case ioTracked:
			ns := s
			ns.io1 = ioDone
			ns = unblockSlot(ns, true)
			nexts = append(nexts, ns)
		}

		// Op 2 IOCP delivery & poller processing.
		switch s.io2 {
		case ioInFlight:
			ns := s
			ns.io2 = ioDequeued
			nexts = append(nexts, ns)
		case ioDequeued:
			ns := s
			ns.io2 = ioDone
			ns = unblockSlot(ns, true)
			nexts = append(nexts, ns)
		}

		switch s.g {
		case gOp1Submit:
			ns := s
			ns.slot = slotNil
			ns.track1 = false
			ns.io1 = ioInFlight
			ns.g = gOp1TryParkPub
			nexts = append(nexts, ns)

		case gOp1TryParkPub:
			ns := s
			if ns.closing || ns.expired {
				ns.g = gOp1WaitCancel
				nexts = append(nexts, ns)
			} else if ns.slot == slotReady {
				if ns.io1 != ioDone {
					return len(seen), terminal, fmt.Sprintf("WSA_IO_INCOMPLETE on Op 1 fast path: %+v", ns)
				}
				ns.slot = slotNil
				ns.g = gOp1Recycle
				nexts = append(nexts, ns)
			} else if ns.slot == slotNil {
				ns.slot = slotWait
				ns.g = gOp1TryParkChk
				nexts = append(nexts, ns)
			}

		case gOp1TryParkChk:
			ns := s
			if ns.closing || ns.expired {
				if ns.slot == slotWait {
					ns.slot = slotNil
					ns.g = gOp1WaitCancel
				} else if ns.slot == slotReady {
					if mutant == winIOCPMutantClosingConsumesReady && ns.closing {
						// Buggy left-to-right &&: consumes readyPtr before checking e != pollErrClosing.
						ns.slot = slotNil
						ns.g = gOp1WaitCancel
					} else if !ns.closing {
						if ns.io1 != ioDone {
							return len(seen), terminal, fmt.Sprintf("WSA_IO_INCOMPLETE on Op 1 deadline race: %+v", ns)
						}
						ns.slot = slotNil
						ns.g = gOp1Recycle
					} else {
						ns.g = gOp1WaitCancel
					}
				} else {
					ns.g = gOp1WaitCancel
				}
				nexts = append(nexts, ns)
			} else if ns.slot == slotWait {
				ns.slot = slotG
				ns.gWoken = false
				ns.g = gOp1Parked
				nexts = append(nexts, ns)
			} else if ns.slot == slotReady {
				if ns.io1 != ioDone {
					return len(seen), terminal, fmt.Sprintf("WSA_IO_INCOMPLETE on Op 1 CAS fail: %+v", ns)
				}
				ns.slot = slotNil
				ns.g = gOp1Recycle
				nexts = append(nexts, ns)
			} else {
				ns.g = gOp1TryParkPub
				nexts = append(nexts, ns)
			}

		case gOp1Parked:
			if s.gWoken {
				ns := s
				ns.gWoken = false
				ns.g = gOp1Resumed
				nexts = append(nexts, ns)
			}

		case gOp1Resumed:
			ns := s
			if ns.slot == slotReady {
				if ns.io1 != ioDone {
					return len(seen), terminal, fmt.Sprintf("WSA_IO_INCOMPLETE on Op 1 resume: %+v", ns)
				}
				ns.slot = slotNil
				ns.g = gOp1Recycle
				nexts = append(nexts, ns)
			} else {
				if ns.slot == slotG {
					ns.slot = slotNil
				}
				if ns.closing || ns.expired {
					ns.g = gOp1WaitCancel
				} else {
					ns.g = gOp1TryParkPub
				}
				nexts = append(nexts, ns)
			}

		case gOp1WaitCancel:
			if mutant == winIOCPMutantDualTrackBeforeCollect {
				if s.track1 {
					ns := s
					ns.track1 = false
					ns.g = gOp1Recycle
					nexts = append(nexts, ns)
				}
			} else if s.slot == slotReady {
				if s.io1 != ioDone {
					return len(seen), terminal, fmt.Sprintf("PREMATURE CANCEL EXIT before io1 rtPollCollectOne: %+v", s)
				}
				ns := s
				ns.slot = slotNil
				ns.g = gOp1Recycle
				nexts = append(nexts, ns)
			}

		case gOp1Recycle:
			if mutant == winIOCPMutantNone && s.io1 != ioDone {
				return len(seen), terminal, fmt.Sprintf("PREMATURE POLLDESC REUSE while io1=%d: %+v", s.io1, s)
			}
			ns := s
			ns.expired = false
			ns.closing = false
			ns.slot = slotNil
			ns.g = gOp2Submit
			nexts = append(nexts, ns)

		case gOp2Submit:
			ns := s
			ns.slot = slotNil
			ns.io2 = ioInFlight
			ns.g = gOp2TryParkPub
			nexts = append(nexts, ns)

		case gOp2TryParkPub:
			ns := s
			if ns.slot == slotReady {
				if ns.io2 != ioDone {
					return len(seen), terminal, fmt.Sprintf("WSA_IO_INCOMPLETE on Op 2 recycled pollDesc: %+v", ns)
				}
				ns.slot = slotNil
				ns.g = gOp2Done
				nexts = append(nexts, ns)
			} else if ns.slot == slotNil {
				ns.slot = slotG
				ns.gWoken = false
				ns.g = gOp2Parked
				nexts = append(nexts, ns)
			}

		case gOp2Parked:
			if s.gWoken {
				ns := s
				ns.gWoken = false
				if ns.slot != slotReady || ns.io2 != ioDone {
					return len(seen), terminal, fmt.Sprintf("WSA_IO_INCOMPLETE on Op 2 parked wake: %+v", ns)
				}
				ns.slot = slotNil
				ns.g = gOp2Done
				nexts = append(nexts, ns)
			}
		}

		if len(nexts) == 0 {
			terminal++
			if s.g != gOp2Done || s.io1 != ioDone || s.io2 != ioDone || s.slot != slotNil {
				return len(seen), terminal, fmt.Sprintf("DEADLOCK or leaked state at terminal node: %+v", s)
			}
		}
		for _, ns := range nexts {
			if !seen[ns] {
				seen[ns] = true
				queue = append(queue, ns)
			}
		}
	}
	return len(seen), terminal, ""
}

// TestFormalWindowsIOCPCancelAndReuseModel exhaustively verifies the Windows
// IOCP single-token pollDesc.rg protocol (and validates two negative mutants
// modeling the pre-fix WSA_IO_INCOMPLETE and closing-deadlock bugs).
func TestFormalWindowsIOCPCancelAndReuseModel(t *testing.T) {
	states, terminal, violation := runWindowsIOCPCancelModel(winIOCPMutantNone)
	if violation != "" {
		t.Fatalf("protocol violation: %s", violation)
	}
	if states < 50 || terminal == 0 {
		t.Fatalf("unexpectedly small IOCP cancel model: states=%d terminal=%d", states, terminal)
	}
	t.Logf("Windows IOCP cancel+reuse BFS model PASSED: %d states, %d terminal states, 0 WSA_IO_INCOMPLETE, 0 deadlocks", states, terminal)

	for _, tc := range []struct {
		name   string
		mutant winIOCPModelMutant
	}{
		{"Mutant1_DualTrackCompleteBeforeCollect", winIOCPMutantDualTrackBeforeCollect},
		{"Mutant2_ClosingConsumesReadyPtr", winIOCPMutantClosingConsumesReady},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mStates, _, mViolation := runWindowsIOCPCancelModel(tc.mutant)
			if mViolation == "" {
				t.Fatalf("mutant %s unexpectedly passed after %d states", tc.name, mStates)
			}
			t.Logf("mutant %s rejected cleanly (%d states): %s", tc.name, mStates, mViolation)
		})
	}
}
