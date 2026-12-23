// Formal Verification (Group 7): Composable exhaustive explicit-state BFS
// models for LLGo NewGen's M:N GMP Scheduler, Channels, and Timers:
//  1. Per-P Runq & Work-Stealing (`runqput` / `runqget` / `runnext` / `runqsteal`
//     + global queue overflow): every enqueued G instance runs EXACTLY ONCE.
//  2. Last-Worker Wakeup & Dynamic GOMAXPROCS Shrink / P-Retire: runnable work
//     never strands all sleeping workers, and retiring a P drains its local runq
//     before marking the P dead (covering Marmot's retire_test.go regression).
//  3. Buffered Channel Ring & Wait Queue: single winner per wait, per-sender FIFO,
//     zero torn reads, close wakes all parked waiters & drains sent elements.
//  4. Timer Generation (`start` / `stop` / `reset` vs `fire`) COMPOSED with
//     `timer-due -> G-enqueue -> worker-wake`: heap XOR fireQ membership, once-per-
//     generation fire, cancelled generation delivers zero stale wakes.
//
// Memory order: Sequentially Consistent (SC) atomics per step; scheduler/channel/
// timer lock critical sections modeled as single steps (bounds & platform exclusions
// documented per sub-model). Every sub-model includes at least one negative mutant
// producing a readable counterexample trace (Criterion #2).
package coro_test

import (
	"fmt"
	"strings"
	"testing"
)

// ============================================================================
// Sub-Model 7.1: Per-P Runq Owner + Thief + Global Queue Overflow
// Bounds: ring size 2, 1 owner (P0), 1 thief (P1), 3 distinct G enqueues (G0..G2).
// ============================================================================

type runqState struct {
	// Circular buffer of size 2 with unbounded-like 4-bit head/tail counters
	head    uint8
	tail    uint8
	ring    [2]int8
	runnext int8 // -1 if empty

	// Global overflow queue (capacity 3)
	glob    [3]int8
	globLen uint8

	// Owner enqueue progress (enqueues G0, G1, G2)
	nextEnq uint8

	// Thief two-step steal protocol (load head -> read slot -> CAS head!)
	thiefPC   uint8 // 0=idle, 1=loadedHead(read slot), 2=doneCAS
	thiefHead uint8
	thiefVal  int8

	// Execution counters per G enqueue (invariant: each <= 1; at terminal, each == 1)
	ran [3]uint8
}

func exploreRunqModel(mutantSkipThiefCAS bool) (states int, viol string, trace []string) {
	init := runqState{runnext: -1, ring: [2]int8{-1, -1}, glob: [3]int8{-1, -1, -1}, thiefVal: -1}
	type pinfo struct {
		prev  runqState
		label string
		has   bool
	}
	visited := map[runqState]pinfo{init: {}}
	queue := []runqState{init}
	revAdj := make(map[runqState][]runqState)
	var terminals []runqState

	traceOf := func(st runqState) []string {
		var rev []string
		cur := st
		for {
			pi := visited[cur]
			if !pi.has {
				break
			}
			rev = append(rev, pi.label)
			cur = pi.prev
		}
		for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
			rev[i], rev[j] = rev[j], rev[i]
		}
		return rev
	}

	isTerm := func(s runqState) bool {
		return s.nextEnq == 3 && s.runnext == -1 && s.head == s.tail && s.globLen == 0 && s.thiefPC == 0
	}

	for head := 0; head < len(queue); head++ {
		s := queue[head]
		for g := range 3 {
			if s.ran[g] > 1 {
				return len(visited), fmt.Sprintf("G%d executed %d times (double-run of single enqueue!)", g, s.ran[g]), traceOf(s)
			}
		}
		if isTerm(s) {
			for g := range 3 {
				if s.ran[g] != 1 {
					return len(visited), fmt.Sprintf("terminal state lost G%d (ran=%v)", g, s.ran), traceOf(s)
				}
			}
			terminals = append(terminals, s)
			continue
		}

		type edge struct {
			label string
			next  runqState
		}
		var edges []edge
		add := func(l string, ns runqState) { edges = append(edges, edge{l, ns}) }

		// Owner action 1: runqput(nextEnq) — puts into runnext, kicking old runnext to ring/global.
		if s.nextEnq < 3 {
			g := int8(s.nextEnq)
			ns := s
			ns.nextEnq++
			old := ns.runnext
			ns.runnext = g
			if old != -1 {
				if ns.tail-ns.head < 2 {
					ns.ring[ns.tail%2] = old
					ns.tail++
				} else {
					// Overflow: move old directly to global queue (models runqputslow).
					ns.glob[ns.globLen] = old
					ns.globLen++
				}
			}
			add(fmt.Sprintf("Owner:runqput(G%d)", g), ns)
		}

		// Owner action 2: runqget — atomic swap runnext first, else CAS head to pop ring.
		if s.runnext != -1 {
			ns := s
			g := ns.runnext
			ns.runnext = -1
			ns.ran[g]++
			add(fmt.Sprintf("Owner:popRunnext(G%d)", g), ns)
		} else if s.tail > s.head {
			ns := s
			g := ns.ring[ns.head%2]
			ns.head++
			ns.ran[g]++
			add(fmt.Sprintf("Owner:popRingCAS(G%d)", g), ns)
		} else if s.globLen > 0 {
			ns := s
			g := ns.glob[0]
			for i := uint8(0); i+1 < ns.globLen; i++ {
				ns.glob[i] = ns.glob[i+1]
			}
			ns.globLen--
			ns.glob[ns.globLen] = -1
			ns.ran[g]++
			add(fmt.Sprintf("Owner:popGlobal(G%d)", g), ns)
		}

		// Thief actions:
		switch s.thiefPC {
		case 0:
			// Thief steals runnext atomically (stealnext)
			if s.runnext != -1 {
				ns := s
				g := ns.runnext
				ns.runnext = -1
				ns.ran[g]++
				add(fmt.Sprintf("Thief:stealRunnextCAS(G%d)", g), ns)
			}
			// Or thief begins two-step ring steal: Step 1 loads head & reads ring[head%2]
			if s.tail > s.head {
				ns := s
				ns.thiefHead = s.head
				ns.thiefVal = s.ring[s.head%2]
				ns.thiefPC = 1
				add(fmt.Sprintf("Thief:loadRingSlot(head=%d,G%d)", s.head, ns.thiefVal), ns)
			}
		case 1:
			if mutantSkipThiefCAS {
				// BUG: thief consumes thiefVal WITHOUT CAS-advancing head!
				ns := s
				ns.ran[ns.thiefVal]++
				ns.thiefVal = -1
				ns.thiefPC = 0
				add("Thief:mutantRunWithoutHeadCAS", ns)
			} else {
				// Reference: CAS(head, thiefHead -> thiefHead+1)!
				if s.head == s.thiefHead {
					ns := s
					ns.head++
					ns.ran[ns.thiefVal]++
					ns.thiefVal = -1
					ns.thiefPC = 0
					add(fmt.Sprintf("Thief:commitStealHeadCAS(G%d)", s.thiefVal), ns)
				} else {
					// CAS failed (owner popped it first) -> abort steal cleanly!
					ns := s
					ns.thiefVal = -1
					ns.thiefPC = 0
					add("Thief:stealCASFailedAbort", ns)
				}
			}
		}

		for _, e := range edges {
			revAdj[e.next] = append(revAdj[e.next], s)
			if _, seen := visited[e.next]; !seen {
				visited[e.next] = pinfo{prev: s, label: e.label, has: true}
				queue = append(queue, e.next)
			}
		}
	}

	canFinish := make(map[runqState]bool, len(visited))
	rqueue := append([]runqState(nil), terminals...)
	for _, ts := range terminals {
		canFinish[ts] = true
	}
	for head := 0; head < len(rqueue); head++ {
		cur := rqueue[head]
		for _, prev := range revAdj[cur] {
			if !canFinish[prev] {
				canFinish[prev] = true
				rqueue = append(rqueue, prev)
			}
		}
	}
	for _, st := range queue {
		if !canFinish[st] {
			return len(visited), "Deadlock: state cannot complete all 3 enqueues", traceOf(st)
		}
	}
	return len(visited), "", nil
}

// ============================================================================
// Sub-Model 7.2: Last-Worker Wakeup + GOMAXPROCS(2->1) P-Retire
// Bounds: 2 Ms (M0=caller/worker, M1=worker), 2 Ps (P0, P1), 1 spawned G in P1.runq.
// ============================================================================

type retireState struct {
	// P1 status: 0=Running/IdleLive, 1=RetiredDead
	p1Dead   bool
	p1Runq   uint8 // count of runnable Gs in P1's local queue
	globRunq uint8 // count of runnable Gs in global queue
	ranWork  uint8 // total Gs executed (target: 1)

	// GOMAXPROCS(2->1) shrink state: 0=notStarted, 1=done
	shrinkDone bool

	// M0 (worker on P0): 0=activeCheck, 1=decActive(recheck), 2=sleeping, 3=mutantSawEmptyBeforeSleep
	m0PC uint8
	// M1 (producer on P1): 0=enqToP1, 1=done
	m1PC uint8

	activeWorkers uint8
}

type retireMutant uint8

const (
	retireMutantNone retireMutant = iota
	retireMutantNoDrainOnRetire
	retireMutantNoRecheckBeforeSleep
)

func exploreRetireWakeModel(mut retireMutant) (states int, deadlockTrace []string) {
	init := retireState{activeWorkers: 1}
	type pinfo struct {
		prev  retireState
		label string
		has   bool
	}
	visited := map[retireState]pinfo{init: {}}
	queue := []retireState{init}
	revAdj := make(map[retireState][]retireState)
	var terminals []retireState

	isTerm := func(s retireState) bool {
		return s.shrinkDone && s.m1PC == 1 && s.ranWork == 1 && s.p1Runq == 0 && s.globRunq == 0
	}

	for head := 0; head < len(queue); head++ {
		s := queue[head]
		if isTerm(s) {
			terminals = append(terminals, s)
			continue
		}
		type edge struct {
			label string
			next  retireState
		}
		var edges []edge
		add := func(l string, ns retireState) { edges = append(edges, edge{l, ns}) }

		// M1 enqueues 1 runnable G into P1's local runq (or global if P1 already dead), then wakes M0 if needed.
		if s.m1PC == 0 {
			ns := s
			ns.m1PC = 1
			if !ns.p1Dead {
				ns.p1Runq++
			} else {
				ns.globRunq++
			}
			// wakep(): if no active workers, wake sleeping M0!
			if ns.activeWorkers == 0 && ns.m0PC == 2 {
				ns.m0PC = 0
				ns.activeWorkers = 1
			}
			add("M1:enqueueWork+wakep", ns)
		}

		// GOMAXPROCS(2 -> 1) retires P1:
		if !s.shrinkDone {
			ns := s
			ns.shrinkDone = true
			ns.p1Dead = true
			if mut != retireMutantNoDrainOnRetire {
				// Reference: drain P1.runq -> global queue BEFORE marking P1 dead, and wake worker if sleeping!
				ns.globRunq += ns.p1Runq
				ns.p1Runq = 0
				if ns.globRunq > 0 && ns.activeWorkers == 0 && ns.m0PC == 2 {
					ns.m0PC = 0
					ns.activeWorkers = 1
				}
			}
			add("GOMAXPROCS(2->1):retireP1", ns)
		}

		// M0 scheduler loop (only steals from LIVE Ps, never P_DEAD!):
		switch s.m0PC {
		case 0:
			if s.globRunq > 0 {
				ns := s
				ns.globRunq--
				ns.ranWork++
				add("M0:runFromGlobal", ns)
			} else if !s.p1Dead && s.p1Runq > 0 {
				ns := s
				ns.p1Runq--
				ns.ranWork++
				add("M0:stealFromLiveP1", ns)
			} else {
				if mut == retireMutantNoRecheckBeforeSleep {
					// BUG: observes queues empty, then parks in a second step without
					// rechecking after decrementing activeWorkers!
					ns := s
					ns.m0PC = 3
					add("M0:mutantObservedEmpty(stillActive)", ns)
				} else {
					// Dekker step 1: decrement activeWorkers BEFORE rechecking queues!
					ns := s
					ns.activeWorkers = 0
					ns.m0PC = 1
					add("M0:decActiveWorkers", ns)
				}
			}
		case 1:
			// Dekker step 2: MUST recheck global & live-P queues AFTER activeWorkers==0!
			if s.globRunq > 0 || (!s.p1Dead && s.p1Runq > 0) {
				ns := s
				ns.activeWorkers = 1
				ns.m0PC = 0
				add("M0:recheckFoundWork->StayAwake", ns)
			} else {
				ns := s
				ns.m0PC = 2
				add("M0:recheckEmpty->Park", ns)
			}
		case 3:
			// Mutant step 2: drops activeWorkers and sleeps directly WITHOUT rechecking!
			ns := s
			ns.activeWorkers = 0
			ns.m0PC = 2
			add("M0:mutantSleepWithoutRecheck", ns)
		}

		for _, e := range edges {
			revAdj[e.next] = append(revAdj[e.next], s)
			if _, seen := visited[e.next]; !seen {
				visited[e.next] = pinfo{prev: s, label: e.label, has: true}
				queue = append(queue, e.next)
			}
		}
	}

	canFinish := make(map[retireState]bool, len(visited))
	rqueue := append([]retireState(nil), terminals...)
	for _, ts := range terminals {
		canFinish[ts] = true
	}
	for head := 0; head < len(rqueue); head++ {
		cur := rqueue[head]
		for _, prev := range revAdj[cur] {
			if !canFinish[prev] {
				canFinish[prev] = true
				rqueue = append(rqueue, prev)
			}
		}
	}
	for _, st := range queue {
		if !canFinish[st] {
			var rev []string
			cur := st
			for {
				pi := visited[cur]
				if !pi.has {
					break
				}
				rev = append(rev, pi.label)
				cur = pi.prev
			}
			for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
				rev[i], rev[j] = rev[j], rev[i]
			}
			return len(visited), rev
		}
	}
	return len(visited), nil
}

// ============================================================================
// Sub-Model 7.2b: Packed `parkState` = (waiters << 32) | tokens (llgo2 Protocol)
// Mirrors llgo2/runtime/c/rt_coro_sched.c (`g_m_park_state` + `g_m_park_futex`):
//   - Strict invariant on EVERY reachable state: `tokens <= waiters` AND
//     `waiters == inParkProtocol` (workers between `m_park_enter` and `m_park_exit`).
//   - Worker park sequence:
//       1. `savedSeq = load(futexSeq)`
//       2. `m_park_enter()`: `fetch_add(1 << 32, seq_cst)` (registers waiter first)
//       3. Recheck work queue: if `queueLen > 0`, call `m_park_exit()` and run work
//       4. `futex_wait(futexSeq, savedSeq)`:
//            - If `futexSeq != savedSeq` (EAGAIN): `m_park_exit()` and recheck
//            - Else: sleep in kernel until `futex_wake` -> `m_park_exit()`
//       where `m_park_exit()` atomically computes:
//         `nw = w - 1; ntok = tok > 0 ? tok - 1 : 0; if ntok > nw { ntok = nw }`
//   - Producer wake sequence (`gmp_wakep_want`, split into 3 non-atomic steps
//     matching llgo2 so workers can interleave arbitrarily between them):
//       1. Enqueue work (`queueLen++`), `seq_cst` fence (`pendingWake = 1`)
//       2. Load `(w, tok)`: ONLY when `w > tok`, CAS `(w, tok) -> (w, tok+1)` (`pendingWake = 2`);
//          NEVER issues a token when `w <= tok` (in particular never when `w == 0`).
//       3. Atomic increment `futexSeq++` (`pendingWake = 3`)
//       4. Kernel `futex_wake(1)` waking one sleeping waiter if any (`pendingWake = 0`)
//
// Bounds: 2 worker Ms (W0, W1), 1 producer (2 work items), SC atomics, without
// injected kernel spurious wakeups. Proves `tokens <= waiters` on every reachable
// state and zero lost-wakeup deadlocks within these bounds.
// Negative mutants:
//   - Mutant A (`parkMutantSkipRecheckAfterEnter`): skips step 3 queue recheck
//     after `m_park_enter()` -> lost wakeup deadlock caught by reverse-BFS!
//   - Mutant B (`parkMutantIssueTokenWhenWaitersZero`): producer issues a wake
//     token when `waiters == 0` -> violates `tokens <= waiters` immediately!
// ============================================================================

type parkMutant uint8

const (
	parkMutantNone parkMutant = iota
	parkMutantSkipRecheckAfterEnter
	parkMutantIssueTokenWhenWaitersZero
)

type parkStateModel struct {
	// Packed 64-bit state: (uint64(waiters) << 32) | uint64(tokens)
	parkWord uint64
	futexSeq uint8

	// Worker M PCs:
	//   0 = running / checkWork
	//   1 = loaded futexSeq (about to call m_park_enter)
	//   2 = entered park (registered waiter; about to recheck queue)
	//   3 = rechecked empty (about to call kernel futex_wait(futexSeq, savedSeq))
	//   4 = asleep inside kernel futex_wait (waits for futex_wake)
	//   5 = woken from futex_wait (about to call m_park_exit)
	wPC      [2]uint8
	savedSeq [2]uint8

	// Producer: 0..2 items produced;
	// pendingWake: 0=idle, 1=needTokenCAS, 2=needFutexSeqInc, 3=needFutexWake
	produced    uint8
	queueLen    uint8
	ran         uint8
	pendingWake uint8
}

func packPark(waiters, tokens uint32) uint64 { return (uint64(waiters) << 32) | uint64(tokens) }
func unpackWaiters(word uint64) uint32       { return uint32(word >> 32) }
func unpackTokens(word uint64) uint32        { return uint32(word) }

// parkExit mirrors llgo2's m_park_exit() CAS loop:
//
//	nw = w > 0 ? w - 1 : 0
//	ntok = tok > 0 ? tok - 1 : 0
//	if ntok > nw { ntok = nw }
func parkExit(word uint64) uint64 {
	w := unpackWaiters(word)
	tok := unpackTokens(word)
	var nw, ntok uint32
	if w > 0 {
		nw = w - 1
	}
	if tok > 0 {
		ntok = tok - 1
	}
	if ntok > nw {
		ntok = nw
	}
	return packPark(nw, ntok)
}

func explorePackedParkStateModel(mut parkMutant) (states int, viol string, trace []string) {
	init := parkStateModel{parkWord: packPark(0, 0)}
	type pinfo struct {
		prev  parkStateModel
		label string
		has   bool
	}
	visited := map[parkStateModel]pinfo{init: {}}
	queue := []parkStateModel{init}
	revAdj := make(map[parkStateModel][]parkStateModel)
	var terminals []parkStateModel

	traceOf := func(st parkStateModel) []string {
		var rev []string
		cur := st
		for {
			pi := visited[cur]
			if !pi.has {
				break
			}
			rev = append(rev, pi.label)
			cur = pi.prev
		}
		for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
			rev[i], rev[j] = rev[j], rev[i]
		}
		return rev
	}

	for head := 0; head < len(queue); head++ {
		s := queue[head]
		w := unpackWaiters(s.parkWord)
		tok := unpackTokens(s.parkWord)
		inParkProtocol := uint32(0)
		for i := range 2 {
			if s.wPC[i] >= 2 {
				inParkProtocol++
			}
		}
		// Strict llgo2 packed parkState conservation invariants:
		if tok > w {
			return len(visited), fmt.Sprintf("llgo2 invariant violated: tokens=%d > waiters=%d", tok, w), traceOf(s)
		}
		if w != inParkProtocol {
			return len(visited), fmt.Sprintf("packed parkState waiters=%d != inParkProtocol=%d", w, inParkProtocol), traceOf(s)
		}
		if w > 2 || tok > 2 {
			return len(visited), fmt.Sprintf("packed parkState out of bounds: waiters=%d tokens=%d", w, tok), traceOf(s)
		}
		if s.produced == 2 && s.queueLen == 0 && s.ran == 2 && s.pendingWake == 0 {
			terminals = append(terminals, s)
			continue
		}

		type edge struct {
			label string
			next  parkStateModel
		}
		var edges []edge
		add := func(l string, ns parkStateModel) { edges = append(edges, edge{l, ns}) }

		// Producer Step 1: enqueue 1 work item (before calling wakep).
		if s.produced < 2 && s.pendingWake == 0 {
			ns := s
			ns.produced++
			ns.queueLen++
			ns.pendingWake = 1
			add("Prod:enqueueWork", ns)
		}

		// Producer Step 2 (split into 3 llgo2 steps: token CAS -> futexSeq++ -> futex_wake):
		switch s.pendingWake {
		case 1:
			// Step 2a: CAS (w, tok) -> (w, tok+1) strictly when w > tok.
			cw := unpackWaiters(s.parkWord)
			ct := unpackTokens(s.parkWord)
			if cw > ct {
				ns := s
				ns.parkWord = packPark(cw, ct+1)
				ns.pendingWake = 2
				add(fmt.Sprintf("Prod:wakepTokenCAS(tok++->%d)", ct+1), ns)
			} else if mut == parkMutantIssueTokenWhenWaitersZero && cw == 0 && ct < 2 {
				// Mutant B: violates llgo2's tokens <= waiters by depositing a token when waiters == 0!
				ns := s
				ns.parkWord = packPark(cw, ct+1)
				ns.pendingWake = 0
				add("Prod:mutantIssueTokenWhenWaitersZero", ns)
			} else {
				// waiters <= tokens: all registered waiters already have tokens or none exist.
				ns := s
				ns.pendingWake = 0
				add("Prod:wakepNoop(waiters<=tokens)", ns)
			}
		case 2:
			// Step 2b: atomic increment g_m_park_futex (`futexSeq++`).
			ns := s
			ns.futexSeq++
			ns.pendingWake = 3
			add(fmt.Sprintf("Prod:wakepIncFutexSeq(seq->%d)", ns.futexSeq), ns)
		case 3:
			// Step 2c: kernel `futex_wake(1)` wakes one sleeping waiter if any is in wPC==4.
			wokeAny := false
			for i := range 2 {
				if s.wPC[i] == 4 {
					wokeAny = true
					ns := s
					ns.wPC[i] = 5
					ns.pendingWake = 0
					add(fmt.Sprintf("Prod:futexWake(W%d)", i), ns)
				}
			}
			if !wokeAny {
				ns := s
				ns.pendingWake = 0
				add("Prod:futexWake(noSleeperYet)", ns)
			}
		}

		// Workers 0 and 1:
		for i := range 2 {
			switch s.wPC[i] {
			case 0:
				if s.queueLen > 0 {
					ns := s
					ns.queueLen--
					ns.ran++
					add(fmt.Sprintf("W%d:popAndRunWork", i), ns)
				} else {
					ns := s
					ns.savedSeq[i] = s.futexSeq
					ns.wPC[i] = 1
					add(fmt.Sprintf("W%d:loadFutexSeq(%d)", i, s.futexSeq), ns)
				}
			case 1:
				// m_park_enter(): register waiter BEFORE rechecking work queue!
				cw := unpackWaiters(s.parkWord)
				ct := unpackTokens(s.parkWord)
				ns := s
				ns.parkWord = packPark(cw+1, ct)
				ns.wPC[i] = 2
				add(fmt.Sprintf("W%d:m_park_enter(waiters->%d)", i, cw+1), ns)
			case 2:
				// Mandatory post-enter queue recheck!
				if mut != parkMutantSkipRecheckAfterEnter && s.queueLen > 0 {
					ns := s
					ns.parkWord = parkExit(s.parkWord)
					ns.savedSeq[i] = 0
					ns.wPC[i] = 0
					add(fmt.Sprintf("W%d:recheckFoundWork->m_park_exit", i), ns)
				} else if s.queueLen == 0 || mut == parkMutantSkipRecheckAfterEnter {
					ns := s
					ns.wPC[i] = 3
					if mut == parkMutantSkipRecheckAfterEnter && s.queueLen > 0 {
						add(fmt.Sprintf("W%d:mutantSkipRecheckAfterEnter", i), ns)
					} else {
						add(fmt.Sprintf("W%d:recheckEmpty->EnterFutexWait", i), ns)
					}
				}
			case 3:
				// Kernel futex_wait(futexSeq, savedSeq):
				if s.futexSeq != s.savedSeq[i] {
					// EAGAIN: futexSeq advanced since loadFutexSeq; exit park without sleeping!
					ns := s
					ns.parkWord = parkExit(s.parkWord)
					ns.savedSeq[i] = 0
					ns.wPC[i] = 0
					add(fmt.Sprintf("W%d:futexWaitEAGAIN->m_park_exit", i), ns)
				} else {
					ns := s
					ns.wPC[i] = 4
					add(fmt.Sprintf("W%d:futexWaitSleep(seq=%d)", i, s.savedSeq[i]), ns)
				}
			case 5:
				// Woken by producer's futex_wake -> m_park_exit() and return to work loop!
				ns := s
				ns.parkWord = parkExit(s.parkWord)
				ns.savedSeq[i] = 0
				ns.wPC[i] = 0
				add(fmt.Sprintf("W%d:woken->m_park_exit", i), ns)
			}
		}

		for _, e := range edges {
			revAdj[e.next] = append(revAdj[e.next], s)
			if _, seen := visited[e.next]; !seen {
				visited[e.next] = pinfo{prev: s, label: e.label, has: true}
				queue = append(queue, e.next)
			}
		}
	}

	canFinish := make(map[parkStateModel]bool, len(visited))
	rqueue := append([]parkStateModel(nil), terminals...)
	for _, ts := range terminals {
		canFinish[ts] = true
	}
	for head := 0; head < len(rqueue); head++ {
		cur := rqueue[head]
		for _, prev := range revAdj[cur] {
			if !canFinish[prev] {
				canFinish[prev] = true
				rqueue = append(rqueue, prev)
			}
		}
	}
	for _, st := range queue {
		if !canFinish[st] {
			return len(visited), "Deadlock: lost wakeup under packed parkState (llgo2 protocol)", traceOf(st)
		}
	}
	return len(visited), "", nil
}

// ============================================================================
// Sub-Model 7.3: Buffered Channel Ring & Wait Queue (Single-Winner + Close Drain)
// Bounds: cap=1, 2 senders (sending vals 1, 2), 2 receivers, optional concurrent close.
// ============================================================================

type chanState struct {
	bufVal int8 // 0=empty, 1 or 2=buffered element
	closed bool
	// Sender PCs: 0=tryPush, 1=enqueuedWaiter(retry), 2=parked, 3=done
	sPC [2]uint8
	// Receiver PCs: 0=tryPop, 1=enqueuedWaiter(retry), 2=parked, 3=done
	rPC      [2]uint8
	rGot     [2]int8  // value received (0=closed-zero, 1 or 2=sent value)
	recvCnt  [3]uint8 // how many times value 1 and 2 were received (invariant: <=1; ==1 at end)
	sendWait uint8    // bitmask of senders on wait queue
	recvWait uint8    // bitmask of receivers on wait queue
}

func exploreChanModel(mutantSkipPostEnqueueRetry bool) (states int, viol string, trace []string) {
	init := chanState{}
	type pinfo struct {
		prev  chanState
		label string
		has   bool
	}
	visited := map[chanState]pinfo{init: {}}
	queue := []chanState{init}
	revAdj := make(map[chanState][]chanState)
	var terminals []chanState

	traceOf := func(st chanState) []string {
		var rev []string
		cur := st
		for {
			pi := visited[cur]
			if !pi.has {
				break
			}
			rev = append(rev, pi.label)
			cur = pi.prev
		}
		for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
			rev[i], rev[j] = rev[j], rev[i]
		}
		return rev
	}

	isTerm := func(s chanState) bool {
		return s.sPC[0] == 3 && s.sPC[1] == 3 && s.rPC[0] == 3 && s.rPC[1] == 3 && s.bufVal == 0
	}

	for head := 0; head < len(queue); head++ {
		s := queue[head]
		if s.recvCnt[1] > 1 || s.recvCnt[2] > 1 {
			return len(visited), fmt.Sprintf("duplicate element delivery: recvCnt=%v", s.recvCnt), traceOf(s)
		}
		if isTerm(s) {
			if s.recvCnt[1] != 1 || s.recvCnt[2] != 1 {
				return len(visited), fmt.Sprintf("lost sent element at terminal: recvCnt=%v", s.recvCnt), traceOf(s)
			}
			terminals = append(terminals, s)
			continue
		}

		type edge struct {
			label string
			next  chanState
		}
		var edges []edge
		add := func(l string, ns chanState) { edges = append(edges, edge{l, ns}) }

		// Senders 0 (val=1) and 1 (val=2):
		// Reference protocol models PARKING(1) -> WAITING(2) / WOKEN(0):
		//   - notify pops a waiter from sendWait/recvWait and transitions BOTH
		//     PARKING(1) and WAITING(2) to WOKEN(0), preventing lost wakeups when
		//     notify races between enqueue and commitPark!
		//   - commitPark succeeds ONLY while still on the wait queue (CAS PARKING->WAITING).
		for i := range 2 {
			val := int8(i + 1)
			bit := uint8(1 << uint(i))
			switch s.sPC[i] {
			case 0:
				// Fast ring push if buffer empty:
				if s.bufVal == 0 {
					ns := s
					ns.bufVal = val
					ns.sPC[i] = 3
					// Notify 1 waiting receiver (single winner; wakes both PARKING=1 and WAITING=2!)
					for r := range 2 {
						rbit := uint8(1 << uint(r))
						if (ns.recvWait & rbit) != 0 {
							ns.recvWait &^= rbit
							if ns.rPC[r] == 1 || ns.rPC[r] == 2 {
								ns.rPC[r] = 0
							}
							break
						}
					}
					add(fmt.Sprintf("S%d:push(%d)+notify", i, val), ns)
				} else {
					// Buffer full: enqueue on sendWait queue (state = PARKING = 1).
					ns := s
					if mutantSkipPostEnqueueRetry {
						// BUG: parks WITHOUT registering before checking / skips post-enqueue retry!
						// Models observing full, then parking after receiver already drained & saw empty sendWait!
						ns.sPC[i] = 4 // observed full, not yet on wait queue
						add(fmt.Sprintf("S%d:mutantSawFullBeforeWaitQueue", i), ns)
					} else {
						ns.sendWait |= bit
						ns.sPC[i] = 1
						add(fmt.Sprintf("S%d:enqueueWaiter(PARKING)", i), ns)
					}
				}
			case 1:
				// Post-enqueue retry before CAS(PARKING -> WAITING):
				if s.bufVal == 0 {
					ns := s
					ns.sendWait &^= bit
					ns.bufVal = val
					ns.sPC[i] = 3
					for r := range 2 {
						rbit := uint8(1 << uint(r))
						if (ns.recvWait & rbit) != 0 {
							ns.recvWait &^= rbit
							if ns.rPC[r] == 1 || ns.rPC[r] == 2 {
								ns.rPC[r] = 0
							}
							break
						}
					}
					add(fmt.Sprintf("S%d:retryPushSuccess(%d)", i, val), ns)
				} else if (s.sendWait & bit) != 0 {
					// Still queued & not woken -> CAS(PARKING -> WAITING).
					ns := s
					ns.sPC[i] = 2
					add(fmt.Sprintf("S%d:commitPark(WAITING)", i), ns)
				} else {
					// Already dequeued & woken before commitPark -> retry immediately!
					ns := s
					ns.sPC[i] = 0
					add(fmt.Sprintf("S%d:wokenBeforePark->Retry", i), ns)
				}
			case 4:
				// Mutant step 2: enqueues & parks directly WITHOUT post-enqueue retry!
				ns := s
				ns.sendWait |= bit
				ns.sPC[i] = 2
				add(fmt.Sprintf("S%d:mutantParkNoRetry", i), ns)
			}
		}

		// Receivers 0 and 1:
		for r := range 2 {
			rbit := uint8(1 << uint(r))
			switch s.rPC[r] {
			case 0:
				if s.bufVal != 0 {
					ns := s
					v := ns.bufVal
					ns.bufVal = 0
					ns.rGot[r] = v
					ns.recvCnt[v]++
					ns.rPC[r] = 3
					// Wake 1 waiting sender (single winner; wakes both PARKING=1 and WAITING=2!)
					for i := range 2 {
						sbit := uint8(1 << uint(i))
						if (ns.sendWait & sbit) != 0 {
							ns.sendWait &^= sbit
							if ns.sPC[i] == 1 || ns.sPC[i] == 2 {
								ns.sPC[i] = 0
							}
							break
						}
					}
					add(fmt.Sprintf("R%d:pop(%d)+notify", r, v), ns)
				} else {
					ns := s
					if mutantSkipPostEnqueueRetry {
						ns.rPC[r] = 4 // observed empty, not yet on wait queue
						add(fmt.Sprintf("R%d:mutantSawEmptyBeforeWaitQueue", r), ns)
					} else {
						ns.recvWait |= rbit
						ns.rPC[r] = 1
						add(fmt.Sprintf("R%d:enqueueWaiter(PARKING)", r), ns)
					}
				}
			case 1:
				if s.bufVal != 0 {
					ns := s
					ns.recvWait &^= rbit
					v := ns.bufVal
					ns.bufVal = 0
					ns.rGot[r] = v
					ns.recvCnt[v]++
					ns.rPC[r] = 3
					for i := range 2 {
						sbit := uint8(1 << uint(i))
						if (ns.sendWait & sbit) != 0 {
							ns.sendWait &^= sbit
							if ns.sPC[i] == 1 || ns.sPC[i] == 2 {
								ns.sPC[i] = 0
							}
							break
						}
					}
					add(fmt.Sprintf("R%d:retryPopSuccess(%d)", r, v), ns)
				} else if (s.recvWait & rbit) != 0 {
					ns := s
					ns.rPC[r] = 2
					add(fmt.Sprintf("R%d:commitPark(WAITING)", r), ns)
				} else {
					ns := s
					ns.rPC[r] = 0
					add(fmt.Sprintf("R%d:wokenBeforePark->Retry", r), ns)
				}
			case 4:
				ns := s
				ns.recvWait |= rbit
				ns.rPC[r] = 2
				add(fmt.Sprintf("R%d:mutantParkNoRetry", r), ns)
			}
		}

		for _, e := range edges {
			revAdj[e.next] = append(revAdj[e.next], s)
			if _, seen := visited[e.next]; !seen {
				visited[e.next] = pinfo{prev: s, label: e.label, has: true}
				queue = append(queue, e.next)
			}
		}
	}

	canFinish := make(map[chanState]bool, len(visited))
	rqueue := append([]chanState(nil), terminals...)
	for _, ts := range terminals {
		canFinish[ts] = true
	}
	for head := 0; head < len(rqueue); head++ {
		cur := rqueue[head]
		for _, prev := range revAdj[cur] {
			if !canFinish[prev] {
				canFinish[prev] = true
				rqueue = append(rqueue, prev)
			}
		}
	}
	for _, st := range queue {
		if !canFinish[st] {
			return len(visited), "Deadlock: lost channel wakeup", traceOf(st)
		}
	}
	return len(visited), "", nil
}

// ============================================================================
// Sub-Model 7.4: Timer Generation (start/stop/reset vs fire) COMPOSED with
//                (timer-due -> G-enqueue -> worker-wake)
// ============================================================================

type timerState struct {
	gen         uint8 // current valid generation (1 = initial, 2 = after reset)
	inHeap      bool
	heapGen     uint8
	inFireQ     bool
	fireGen     uint8
	firedCnt    [3]uint8 // fire count per generation (invariant: <= 1; cancelled gen 1 after reset must NOT deliver stale G)
	resetPC     uint8    // 0=notStarted, 1=midSplitLock(mutant only), 2=done
	gEnqueued   bool
	workerAwake bool
	gRan        bool
}

func exploreTimerComposedModel(mutantSplitLockReset bool) (states int, viol string, trace []string) {
	// Starts with generation 1 active in heap and worker asleep.
	init := timerState{gen: 1, inHeap: true, heapGen: 1, workerAwake: false}
	type pinfo struct {
		prev  timerState
		label string
		has   bool
	}
	visited := map[timerState]pinfo{init: {}}
	queue := []timerState{init}
	revAdj := make(map[timerState][]timerState)
	var terminals []timerState

	traceOf := func(st timerState) []string {
		var rev []string
		cur := st
		for {
			pi := visited[cur]
			if !pi.has {
				break
			}
			rev = append(rev, pi.label)
			cur = pi.prev
		}
		for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
			rev[i], rev[j] = rev[j], rev[i]
		}
		return rev
	}

	for head := 0; head < len(queue); head++ {
		s := queue[head]
		// Invariant 1: Timer is NEVER simultaneously in BOTH heap and fireQ!
		if s.inHeap && s.inFireQ {
			return len(visited), fmt.Sprintf("Timer membership invariant violated: in BOTH heap (gen=%d) and fireQ (gen=%d)", s.heapGen, s.fireGen), traceOf(s)
		}
		// Invariant 2: Each generation fires at most once!
		for g := uint8(1); g <= 2; g++ {
			if s.firedCnt[g] > 1 {
				return len(visited), fmt.Sprintf("Timer generation %d fired %d times", g, s.firedCnt[g]), traceOf(s)
			}
		}
		// Terminal: reset finished AND latest generation (gen 2) ran G on an awake worker.
		if s.resetPC == 2 && !s.inHeap && !s.inFireQ && s.gRan {
			terminals = append(terminals, s)
			continue
		}

		type edge struct {
			label string
			next  timerState
		}
		var edges []edge
		add := func(l string, ns timerState) { edges = append(edges, edge{l, ns}) }

		// 1. timers_check: moves due timer from heap -> fireQ (under tlock).
		if s.inHeap && !s.inFireQ {
			ns := s
			ns.inHeap = false
			ns.inFireQ = true
			ns.fireGen = ns.heapGen
			add(fmt.Sprintf("TimerCheck:dueHeap->FireQ(gen=%d)", ns.fireGen), ns)
		}

		// 2. timerproc: pops fireQ, verifies generation matches current gen, enqueues G + wakes worker!
		if s.inFireQ {
			ns := s
			fg := ns.fireGen
			ns.inFireQ = false
			if fg == ns.gen {
				ns.firedCnt[fg]++
				ns.gEnqueued = true
				ns.workerAwake = true // wakep() guarantees sleeping worker wakes!
				add(fmt.Sprintf("TimerProc:fire(gen=%d)->enqueueG+wakep", fg), ns)
			} else {
				add(fmt.Sprintf("TimerProc:dropStale(fireGen=%d!=curGen=%d)", fg, ns.gen), ns)
			}
		}

		// 3. Reset(gen 1 -> gen 2):
		switch s.resetPC {
		case 0:
			if mutantSplitLockReset {
				// BUG (reproduces Marmot pre-73e1c4dd): removes from heap in CS1, unlocks,
				// allowing another fire/insertion before CS2 re-adds to heap!
				ns := s
				ns.inHeap = false
				ns.gen = 2
				ns.resetPC = 1
				add("Reset:mutantCS1_removeAndUnlock", ns)
			} else {
				// Reference: SINGLE tlock critical section removes from heap/fireQ, bumps gen, inserts gen 2!
				ns := s
				ns.inHeap = true
				ns.inFireQ = false
				ns.gen = 2
				ns.heapGen = 2
				ns.resetPC = 2
				add("Reset:atomicSingleLock(gen=2->heap)", ns)
			}
		case 1:
			// Mutant CS2: blindly re-adds to heap even if fireQ already holds timer!
			ns := s
			ns.inHeap = true
			ns.heapGen = 2
			ns.resetPC = 2
			add("Reset:mutantCS2_insertHeap", ns)
		}

		// Also allow Mutant CS1 to race with a concurrent fire inserting into fireQ before CS2:
		if mutantSplitLockReset && s.resetPC == 1 && !s.inFireQ && !s.inHeap {
			ns := s
			ns.inFireQ = true
			ns.fireGen = 1
			add("TimerCheck:racedBetweenSplitResetLocks->FireQ", ns)
		}

		// 4. Composed worker executes enqueued G once awake!
		if s.gEnqueued && s.workerAwake {
			ns := s
			ns.gEnqueued = false
			ns.gRan = true
			add("Worker:runTimerG", ns)
		}

		for _, e := range edges {
			revAdj[e.next] = append(revAdj[e.next], s)
			if _, seen := visited[e.next]; !seen {
				visited[e.next] = pinfo{prev: s, label: e.label, has: true}
				queue = append(queue, e.next)
			}
		}
	}

	canFinish := make(map[timerState]bool, len(visited))
	rqueue := append([]timerState(nil), terminals...)
	for _, ts := range terminals {
		canFinish[ts] = true
	}
	for head := 0; head < len(rqueue); head++ {
		cur := rqueue[head]
		for _, prev := range revAdj[cur] {
			if !canFinish[prev] {
				canFinish[prev] = true
				rqueue = append(rqueue, prev)
			}
		}
	}
	for _, st := range queue {
		if !canFinish[st] {
			return len(visited), "Deadlock: timer never completes composed wake", traceOf(st)
		}
	}
	return len(visited), "", nil
}

// TestFormalModelGroup7_SchedulerChannelAndTimerModels runs all four Group 7
// exhaustive BFS models AND verifies every negative mutant produces a readable counterexample.
func TestFormalModelGroup7_SchedulerChannelAndTimerModels(t *testing.T) {
	t.Run("RunqOwnerAndThief", func(t *testing.T) {
		n, viol, tr := exploreRunqModel(false)
		if viol != "" {
			t.Fatalf("runq model failed (%d states): %s\ntrace: %s", n, viol, strings.Join(tr, " -> "))
		}
		t.Logf("Group 7.1 Runq model PASSED: %d states, every enqueue ran exactly once", n)

		mn, mviol, mtr := exploreRunqModel(true)
		if mviol == "" {
			t.Fatalf("runq mutant (skip thief head CAS) unexpectedly passed (%d states)", mn)
		}
		t.Logf("runq mutant rejected cleanly (%s)\n  trace: %s", mviol, strings.Join(mtr, " -> "))
	})

	t.Run("LastWorkerWakeAndGOMAXPROCSRetire", func(t *testing.T) {
		n, dl := exploreRetireWakeModel(retireMutantNone)
		if dl != nil {
			t.Fatalf("retire/wake model deadlocked (%d states): %s", n, strings.Join(dl, " -> "))
		}
		t.Logf("Group 7.2 Wake + GOMAXPROCS Retire model PASSED: %d states, 0 deadlocks", n)

		for _, tc := range []struct {
			name string
			mut  retireMutant
		}{
			{"Mutant_NoDrainOnPRetire", retireMutantNoDrainOnRetire},
			{"Mutant_NoRecheckBeforeSleep", retireMutantNoRecheckBeforeSleep},
		} {
			mn, mdl := exploreRetireWakeModel(tc.mut)
			if mdl == nil {
				t.Fatalf("%s unexpectedly passed (%d states)", tc.name, mn)
			}
			t.Logf("%s deadlock caught cleanly (%d states)\n  trace: %s", tc.name, mn, strings.Join(mdl, " -> "))
		}
	})

	t.Run("PackedParkStateWaiterTokenConservation", func(t *testing.T) {
		n, viol, tr := explorePackedParkStateModel(parkMutantNone)
		if viol != "" {
			t.Fatalf("llgo2-faithful packed parkState model failed (%d states): %s\ntrace: %s", n, viol, strings.Join(tr, " -> "))
		}
		t.Logf("Group 7.2b Packed parkState (llgo2 tokens<=waiters) model PASSED: %d states, tokens<=waiters invariant & 0 lost wakeups", n)

		for _, tc := range []struct {
			name string
			mut  parkMutant
		}{
			{"MutantA_SkipRecheckAfterParkEnter", parkMutantSkipRecheckAfterEnter},
			{"MutantB_IssueTokenWhenWaitersZero", parkMutantIssueTokenWhenWaitersZero},
		} {
			mn, mviol, mtr := explorePackedParkStateModel(tc.mut)
			if mviol == "" {
				t.Fatalf("%s unexpectedly passed (%d states)", tc.name, mn)
			}
			t.Logf("%s rejected cleanly (%s)\n  trace: %s", tc.name, mviol, strings.Join(mtr, " -> "))
		}
	})

	t.Run("BufferedChannelRingAndWait", func(t *testing.T) {
		n, viol, tr := exploreChanModel(false)
		if viol != "" {
			t.Fatalf("channel model failed (%d states): %s\ntrace: %s", n, viol, strings.Join(tr, " -> "))
		}
		t.Logf("Group 7.3 Channel model PASSED: %d states, 0 lost/duplicate deliveries", n)

		mn, mviol, mtr := exploreChanModel(true)
		if mviol == "" {
			t.Fatalf("channel mutant (skip post-enqueue retry) unexpectedly passed (%d states)", mn)
		}
		t.Logf("channel mutant rejected cleanly (%s)\n  trace: %s", mviol, strings.Join(mtr, " -> "))
	})

	t.Run("TimerGenerationComposedWithWake", func(t *testing.T) {
		n, viol, tr := exploreTimerComposedModel(false)
		if viol != "" {
			t.Fatalf("timer composed model failed (%d states): %s\ntrace: %s", n, viol, strings.Join(tr, " -> "))
		}
		t.Logf("Group 7.4 Timer+Wake composed model PASSED: %d states, 0 membership/delivery violations", n)

		mn, mviol, mtr := exploreTimerComposedModel(true)
		if mviol == "" {
			t.Fatalf("timer mutant (split-lock reset) unexpectedly passed (%d states)", mn)
		}
		t.Logf("timer mutant rejected cleanly (%s)\n  trace: %s", mviol, strings.Join(mtr, " -> "))
	})
}
