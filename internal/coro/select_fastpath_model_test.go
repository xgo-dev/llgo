package coro_test

import "testing"

// TestFormalSelectPass1HintLinearizability exhaustively model-checks the
// lock-free Pass-1 readiness hints (chanCanSendHint / chanCanRecvHint) in
// runtime/select.go against concurrent closechan, chansend, and chanrecv under
// weak-memory (ARM64 Release-Acquire) visibility rules.
//
// Invariant: whenever a channel is continuously ready before and across a
// concurrent state transition (waiter-ready -> closed-ready on unbuffered
// closechan, or item-ready -> closed-ready on buffered close+drain) or became
// ready via an established happens-before edge (waiter published with Release
// before select probes with Acquire), a non-blocking select with default MUST
// NOT observe a false-negative hint and silently take default.
func TestFormalSelectPass1HintLinearizability(t *testing.T) {
	t.Run("UnbufferedWaiterToCloseTransition", func(t *testing.T) {
		// Closer holds ch.lock, sets closedFlag=1 (Release), then drains
		// waitq.head -> nil (Release). Prober executes chanCanSendHint /
		// chanCanRecvHint lock-free before deciding whether to take default.
		type closerPC uint8
		const (
			clInit closerPC = iota
			clWroteClosed
			clDrainedHead
			clDone
		)
		type probePC uint8
		const (
			prStart probePC = iota
			prReadFirst
			prDone
		)
		type state struct {
			cl            closerPC
			pr            probePC
			headMem       bool // true = waiter present in waitq.head
			closedMem     bool // true = closedFlag == 1 in coherent memory
			headVisible   bool // weak-memory visibility of head=false to prober
			closedVisible bool // weak-memory visibility of closed=true to prober
			firstSawReady bool
			hintResult    bool
			tookFalseDef  bool
		}

		explore := func(checkHeadFirst, headReleaseAcquire bool) (states int, missedReady bool) {
			init := state{
				cl:          clInit,
				pr:          prStart,
				headMem:     true,
				headVisible: true,
			}
			visited := map[state]bool{init: true}
			queue := []state{init}
			enq := func(s state) {
				if !visited[s] {
					visited[s] = true
					queue = append(queue, s)
				}
			}

			for len(queue) > 0 {
				cur := queue[0]
				queue = queue[1:]
				states++

				if cur.tookFalseDef {
					return states, true
				}

				// Closer transitions (under ch.lock): stores closedFlag=1
				// BEFORE draining waitq.head -> nil (Release).
				switch cur.cl {
				case clInit:
					next := cur
					next.closedMem = true
					next.cl = clWroteClosed
					enq(next)
				case clWroteClosed:
					next := cur
					next.headMem = false
					next.cl = clDrainedHead
					enq(next)
				case clDrainedHead:
					next := cur
					next.cl = clDone
					enq(next)
				}

				// Weak-memory visibility propagation to prober's core.
				if cur.closedMem && !cur.closedVisible {
					next := cur
					next.closedVisible = true
					enq(next)
				}
				if !cur.headMem && cur.headVisible {
					next := cur
					next.headVisible = false
					enq(next)
				}

				// Prober transitions.
				switch cur.pr {
				case prStart:
					next := cur
					if checkHeadFirst {
						next.firstSawReady = cur.headVisible
						if !cur.headVisible && headReleaseAcquire && cur.closedMem {
							// Acquire load observing waitq.head==nil synchronizes-
							// with closer's Release store of waitq.head=nil,
							// ordering closer's prior closedFlag=1 store before
							// prober's subsequent closedFlag load.
							next.closedVisible = true
						}
					} else {
						next.firstSawReady = cur.closedVisible
					}
					if next.firstSawReady {
						next.hintResult = true
						next.pr = prDone
					} else {
						next.pr = prReadFirst
					}
					enq(next)
				case prReadFirst:
					next := cur
					var secondReady bool
					if checkHeadFirst {
						secondReady = cur.closedVisible
					} else {
						secondReady = cur.headVisible
					}
					next.hintResult = secondReady
					next.pr = prDone
					if !next.hintResult {
						// Channel was ready in EVERY state (waiter before close,
						// closed after close); returning false is a linearizability bug!
						next.tookFalseDef = true
					}
					enq(next)
				}
			}
			return states, false
		}

		okStates, okMissed := explore(true, true)
		if okMissed {
			t.Fatalf("fixed head-first Release/Acquire hint missed readiness (%d states)", okStates)
		}
		mutOrderStates, mutOrderMissed := explore(false, true)
		if !mutOrderMissed {
			t.Fatalf("mutant reading closedFlag before waitq.head was NOT caught (%d states)", mutOrderStates)
		}
		mutRelStates, mutRelMissed := explore(true, false)
		if !mutRelMissed {
			t.Fatalf("mutant dropping Release/Acquire on waitq.head was NOT caught (%d states)", mutRelStates)
		}
		t.Logf("BFS unbuffered close transition: fixed=%d states (0 bugs), mutOrder=%d caught, mutNoHeadRelAcq=%d caught",
			okStates, mutOrderStates, mutRelStates)
	})

	t.Run("BufferedCloseThenDrainTransition", func(t *testing.T) {
		// Buffered channel (cap=1) starts with 1 item (qcount=1, closedFlag=0).
		// Without any external synchronization edge:
		//  - Closer runs closechan under ch.lock: stores closedFlag=1 (Release),
		//    unlocks ch.lock.
		//  - Drainer acquires ch.lock (observing closedFlag=1), receives the
		//    buffered item (qcount: 1 -> 0, Release), unlocks ch.lock.
		// Throughout this entire transition, ch is continuously ready for recv
		// (first because qcount==1, then because closedFlag==1 even once qcount==0).
		// Concurrent selector runs chanCanRecvHint before deciding default:
		//  - Fixed: loads qcount (Acquire) BEFORE closedFlag (Acquire). Observing
		//    qcount==0 synchronizes-with the drainer's Release store of qcount=0,
		//    which happened-after closechan's closedFlag=1, so the subsequent
		//    closedFlag load MUST observe 1.
		//  - Mutant 1 (checkClosedFirst): loading closedFlag before qcount allows
		//    seeing closedFlag==0 before close, then qcount==0 after drain.
		//  - Mutant 2 (relaxedQCount): without Release/Acquire on qcount,
		//    observing qcount==0 does NOT establish happens-before from closechan,
		//    so closedFlag can still appear 0 on weak memory (ARM64).
		type wrPC uint8
		const (
			wrStart wrPC = iota
			wrClosed
			wrDrained
		)
		type rdPC uint8
		const (
			rdStart rdPC = iota
			rdReadFirst
			rdDone
		)
		type state struct {
			wr           wrPC
			rd           rdPC
			qcount       uint8 // architectural qcount (starts 1 -> 0)
			closed       bool  // architectural closedFlag (starts false -> true)
			closedVis    bool  // whether closedFlag=1 is already visible to reader without acq sync
			firstUnready bool
			falseNeg     bool
		}

		explore := func(checkClosedFirst, useRelAcq bool) (states int, falseNeg bool) {
			init := state{wr: wrStart, rd: rdStart, qcount: 1}
			visited := map[state]bool{init: true}
			queue := []state{init}
			enq := func(s state) {
				if !visited[s] {
					visited[s] = true
					queue = append(queue, s)
				}
			}
			for len(queue) > 0 {
				cur := queue[0]
				queue = queue[1:]
				states++
				if cur.falseNeg {
					return states, true
				}
				switch cur.wr {
				case wrStart:
					next := cur
					next.closed = true
					next.wr = wrClosed
					enq(next)
				case wrClosed:
					next := cur
					next.qcount = 0
					next.wr = wrDrained
					enq(next)
				}
				// Weak-memory visibility propagation of closedFlag=1.
				if cur.closed && !cur.closedVis {
					next := cur
					next.closedVis = true
					enq(next)
				}
				switch cur.rd {
				case rdStart:
					if !checkClosedFirst {
						// Fixed order: read qcount first.
						if cur.qcount > 0 {
							next := cur
							next.rd = rdDone
							enq(next)
						} else {
							next := cur
							next.rd = rdReadFirst
							next.firstUnready = true
							if useRelAcq {
								// Acquire load of qcount==0 synchronizes-with
								// drainer's Release store (which happened-after
								// closechan's closedFlag=1).
								next.closedVis = true
							}
							enq(next)
						}
					} else {
						// Mutant order: read closedFlag first.
						if cur.closedVis {
							next := cur
							next.rd = rdDone
							enq(next)
						} else {
							next := cur
							next.rd = rdReadFirst
							next.firstUnready = true
							enq(next)
						}
					}
				case rdReadFirst:
					if !checkClosedFirst {
						// Second read: closedFlag.
						next := cur
						next.rd = rdDone
						if cur.firstUnready && !cur.closedVis {
							next.falseNeg = true
						}
						enq(next)
					} else {
						// Second read: qcount.
						next := cur
						next.rd = rdDone
						if cur.firstUnready && cur.qcount == 0 {
							next.falseNeg = true
						}
						enq(next)
					}
				}
			}
			return states, false
		}

		okStates, okBug := explore(false, true)
		if okBug {
			t.Fatalf("fixed buffered close->drain hint order had false negative (%d states)", okStates)
		}
		mutOrderStates, mutOrderBug := explore(true, true)
		if !mutOrderBug {
			t.Fatalf("mutant checking closedFlag before qcount was NOT caught (%d states)", mutOrderStates)
		}
		mutRelStates, mutRelBug := explore(false, false)
		if !mutRelBug {
			t.Fatalf("mutant dropping Release/Acquire on qcount was NOT caught (%d states)", mutRelStates)
		}
		t.Logf("BFS buffered close->drain transition: fixed=%d states (0 bugs), mutOrder=%d caught, mutNoRelAcq=%d caught",
			okStates, mutOrderStates, mutRelStates)
	})
}

// TestFormalSelectCachedStateLifecycle exhaustively model-checks reuse of a
// goroutine's per-G cached selectWaitState + embedded inline sudogs across two
// back-to-back blocking selects (gen 1 -> gen 2) with concurrent winner G2 on
// ch0 and concurrent peer G3 racing dequeue/claim on losing channel ch1.
//
// Invariants:
//  1. Zero double-claim (at most 1 winner per generation).
//  2. Zero stale cross-generation claim (G3 from gen 1 cannot claim gen 2's st.won).
//  3. Zero pointer retention after selectCleanup releases cachedSelectInUse.
//  4. Clean reuse of inlineLeafInUse and cachedSelectInUse across generations.
func TestFormalSelectCachedStateLifecycle(t *testing.T) {
	type g1PC uint8
	const (
		g1ParkedGen1  g1PC = iota // parked in gen 1 with sg0 on ch0, sg1 on ch1
		g1Resumed                 // observed st.done == 1, cleared inlineLeafInUse
		g1CleanedLose             // acquired loser ch.lock & removed losing sudog
		g1Scrubbed                // scrubbed sg0/sg1 pointers
		g1ResetGen1               // reset st.won=0, st.done=0, cachedSelectInUse=false
		g1ParkedGen2              // re-parked in gen 2 reusing exact same cachedSelect + inlineSudogs
		g1Gen2Done                // gen 2 completed cleanly
	)
	type peerPC uint8
	const (
		peerStart   peerPC = iota // about to lock ch and dequeue sudog
		peerHolding               // holds ch.lock, popped sudog, about to check st.won / claimSudog
		peerClaimed               // won claimSudog (0->1), about to publish st.done=1
		peerDone
	)
	type state struct {
		g1            g1PC
		g2            peerPC // peer on ch0 (gen 1)
		g3            peerPC // peer on ch1 (gen 1)
		ch0LockedBy   uint8  // 0=free, 1=G1, 2=G2
		ch1LockedBy   uint8  // 0=free, 1=G1, 3=G3
		sg0InCh0      bool
		sg1InCh1      bool
		sgGen         uint8 // generation currently enqueued (1 or 2)
		g2PoppedGen   uint8
		g3PoppedGen   uint8
		winner        uint8 // 0=none, 2=G2(ch0), 3=G3(ch1)
		ptrsLive      bool  // non-nil pointers inside inlineSudogs
		inlineLeafUse bool
		cachedInUse   bool
		stWon         uint8
		stDone        uint8
		gen           uint8 // 1 or 2
		gen1Claims    uint8
		violation     uint8 // 1=doubleClaim, 2=staleGen2Claim, 3=ptrRetained, 4=leafLeak
	}

	explore := func(lockLoserOnCleanup, resetBeforeCleanup, scrubPtrs bool) (states int, violation uint8) {
		init := state{
			g1:            g1ParkedGen1,
			g2:            peerStart,
			g3:            peerStart,
			sg0InCh0:      true,
			sg1InCh1:      true,
			sgGen:         1,
			ptrsLive:      true,
			inlineLeafUse: true,
			cachedInUse:   true,
			gen:           1,
		}
		visited := map[state]bool{init: true}
		queue := []state{init}
		enq := func(s state) {
			if !visited[s] {
				visited[s] = true
				queue = append(queue, s)
			}
		}

		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			states++

			if cur.violation != 0 {
				return states, cur.violation
			}

			// G2 (peer on ch0 racing during gen 1).
			switch cur.g2 {
			case peerStart:
				if cur.ch0LockedBy == 0 {
					next := cur
					next.ch0LockedBy = 2
					if cur.sg0InCh0 && cur.sgGen == 1 {
						next.sg0InCh0 = false
						next.g2PoppedGen = 1
						next.g2 = peerHolding
					} else {
						next.ch0LockedBy = 0
						next.g2 = peerDone
					}
					enq(next)
				}
			case peerHolding:
				next := cur
				if cur.stWon == 0 {
					next.stWon = 1
					if cur.gen == 1 {
						next.winner = 2
						next.gen1Claims++
						if next.gen1Claims > 1 {
							next.violation = 1
						}
						next.g2 = peerClaimed
					} else if cur.g2PoppedGen == 1 {
						next.violation = 2
						next.ch0LockedBy = 0
						next.g2 = peerDone
					}
				} else {
					next.ch0LockedBy = 0
					next.g2 = peerDone
				}
				enq(next)
			case peerClaimed:
				next := cur
				next.stDone = 1
				next.ch0LockedBy = 0
				next.g2 = peerDone
				enq(next)
			}

			// G3 (peer on ch1 racing during gen 1).
			switch cur.g3 {
			case peerStart:
				if cur.ch1LockedBy == 0 {
					next := cur
					next.ch1LockedBy = 3
					if cur.sg1InCh1 && cur.sgGen == 1 {
						next.sg1InCh1 = false
						next.g3PoppedGen = 1
						next.g3 = peerHolding
					} else {
						next.ch1LockedBy = 0
						next.g3 = peerDone
					}
					enq(next)
				}
			case peerHolding:
				next := cur
				if cur.stWon == 0 {
					next.stWon = 1
					if cur.gen == 1 {
						next.winner = 3
						next.gen1Claims++
						if next.gen1Claims > 1 {
							next.violation = 1
						}
						next.g3 = peerClaimed
					} else if cur.g3PoppedGen == 1 {
						next.violation = 2
						next.ch1LockedBy = 0
						next.g3 = peerDone
					}
				} else {
					next.ch1LockedBy = 0
					next.g3 = peerDone
				}
				enq(next)
			case peerClaimed:
				next := cur
				next.stDone = 1
				next.ch1LockedBy = 0
				next.g3 = peerDone
				enq(next)
			}

			// G1 (owner of cachedSelect + inlineLeaf).
			switch cur.g1 {
			case g1ParkedGen1:
				if cur.stDone == 1 {
					next := cur
					next.inlineLeafUse = false
					if resetBeforeCleanup {
						next.stWon = 0
						next.stDone = 0
						next.cachedInUse = false
					}
					next.g1 = g1Resumed
					enq(next)
				}
			case g1Resumed:
				// Clean losing channel (ch1 if G2 won; ch0 if G3 won).
				if cur.winner == 2 {
					if lockLoserOnCleanup {
						if cur.ch1LockedBy == 0 {
							next := cur
							next.ch1LockedBy = 1
							next.sg1InCh1 = false
							next.g1 = g1CleanedLose
							enq(next)
						}
					} else {
						if !cur.sg1InCh1 {
							next := cur
							next.g1 = g1CleanedLose
							enq(next)
						} else if cur.ch1LockedBy == 0 {
							next := cur
							next.ch1LockedBy = 1
							next.sg1InCh1 = false
							next.g1 = g1CleanedLose
							enq(next)
						}
					}
				} else if cur.winner == 3 {
					if lockLoserOnCleanup {
						if cur.ch0LockedBy == 0 {
							next := cur
							next.ch0LockedBy = 1
							next.sg0InCh0 = false
							next.g1 = g1CleanedLose
							enq(next)
						}
					} else {
						if !cur.sg0InCh0 {
							next := cur
							next.g1 = g1CleanedLose
							enq(next)
						} else if cur.ch0LockedBy == 0 {
							next := cur
							next.ch0LockedBy = 1
							next.sg0InCh0 = false
							next.g1 = g1CleanedLose
							enq(next)
						}
					}
				}
			case g1CleanedLose:
				next := cur
				if next.ch0LockedBy == 1 {
					next.ch0LockedBy = 0
				}
				if next.ch1LockedBy == 1 {
					next.ch1LockedBy = 0
				}
				if scrubPtrs {
					next.ptrsLive = false
				}
				next.g1 = g1Scrubbed
				enq(next)
			case g1Scrubbed:
				next := cur
				next.stWon = 0
				next.stDone = 0
				next.cachedInUse = false
				if next.ptrsLive {
					next.violation = 3
				}
				if next.inlineLeafUse {
					next.violation = 4
				}
				next.g1 = g1ResetGen1
				enq(next)
			case g1ResetGen1:
				// Immediately start gen 2 blocking select reusing cachedSelect.
				next := cur
				next.gen = 2
				next.sgGen = 2
				next.cachedInUse = true
				next.inlineLeafUse = true
				next.ptrsLive = true
				next.sg0InCh0 = true
				next.sg1InCh1 = true
				next.g1 = g1ParkedGen2
				enq(next)
			case g1ParkedGen2:
				if cur.stWon == 0 {
					next := cur
					next.stWon = 1
					next.stDone = 1
					next.inlineLeafUse = false
					next.cachedInUse = false
					next.ptrsLive = false
					next.g1 = g1Gen2Done
					enq(next)
				}
			}
		}
		return states, 0
	}

	okStates, okViol := explore(true, false, true)
	if okViol != 0 {
		t.Fatalf("fixed cached selectWaitState lifecycle violated invariant %d (%d states)", okViol, okStates)
	}
	if okStates < 30 {
		t.Fatalf("unexpectedly small state space: %d", okStates)
	}

	mutSkipLockStates, mutSkipLockViol := explore(false, false, true)
	if mutSkipLockViol != 1 && mutSkipLockViol != 2 {
		t.Fatalf("mutant skipping loser ch.lock barrier got violation=%d, want 1 or 2 (double/stale claim) (%d states)",
			mutSkipLockViol, mutSkipLockStates)
	}

	mutEarlyResetStates, mutEarlyResetViol := explore(true, true, true)
	if mutEarlyResetViol == 0 {
		t.Fatalf("mutant resetting st.won before cleanup was NOT caught (%d states)", mutEarlyResetStates)
	}

	mutNoScrubStates, mutNoScrubViol := explore(true, false, false)
	if mutNoScrubViol != 3 {
		t.Fatalf("mutant omitting inline sudog scrub got violation=%d, want 3 (ptr retention) (%d states)",
			mutNoScrubViol, mutNoScrubStates)
	}

	t.Logf("BFS cached selectWaitState lifecycle PASSED: fixed=%d states (0 violations), mutSkipLock=%d (v=%d), mutEarlyReset=%d (v=%d), mutNoScrub=%d (v=%d)",
		okStates, mutSkipLockStates, mutSkipLockViol, mutEarlyResetStates, mutEarlyResetViol, mutNoScrubStates, mutNoScrubViol)
}
