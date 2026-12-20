//go:build llgo && coro && !wasm && !baremetal

package runtime

import (
	"unsafe"

	c "github.com/xgo-dev/llgo/runtime/internal/clite"
	cliteos "github.com/xgo-dev/llgo/runtime/internal/clite/os"
	"github.com/xgo-dev/llgo/runtime/internal/stacktrace"
	"github.com/xgo-dev/llgo/runtime/internal/sync"
	"github.com/xgo-dev/llgo/runtime/internal/sync/atomic"
	"github.com/xgo-dev/llgo/runtime/internal/thread"
)

// A → B → park: TLS carries B's handle only until A takes it. The root
// belongs to G before this M can switch to another goroutine. A uintptr
// uses native TLS even before a LocalContext has been installed.
//
//llgointernal:tls
var coroHandoff uintptr

// One scanned runtimeContext owns a G, even while no M is attached.
// The leaf registers the wait. Only the worker publishes the root handle.
type runtimeContextPlatform struct {
	resume_               unsafe.Pointer
	local                 LocalContext
	next                  *g
	ready                 bool
	initializing          bool
	systemG               bool
	foreignThreadAttached bool
}

// Only the owner pushes. The owner and thieves claim entries via head,
// as in Go's runqget and runqgrab. A G stays rooted by its runtimeContext.
// Go disables runnext without sysmon, so ready and newproc both use FIFO.
type coroP struct {
	p
	next       *coroP
	schedtick  uint32
	head, tail uint32
	runq       [256]unsafe.Pointer
}

type coroM struct {
	m
	next             *coroM
	park             sync.Cond
	spinning, parked bool
}

var gmp struct {
	init                           uint32
	mu                             sync.Mutex
	owners                         sync.Cond
	limit, active, idle, returning int
	spinning                       int
	free                           *coroP
	allp                           []*coroP
	idleM                          *coroM
	head, tail                     *g
	queued                         int
	mainM                          *coroM
	mainReturned                   bool
}

// getg can run before package initialization, e.g. on the first foreign thread.
func initScheduler() {
	if atomic.Load(&gmp.init) == 2 {
		return
	}
	if _, won := atomic.CompareAndExchange(&gmp.init, uint32(0), uint32(1)); won {
		gmp.mu.Init(nil)
		gmp.owners.Init(nil)
		if env := cliteos.Getenv(c.AllocaCStr("GOMAXPROCS")); env != nil {
			gmp.limit = ParseGOMAXPROCS(c.GoString(env))
		}
		if gmp.limit == 0 {
			gmp.limit = CPUCount()
		}
		atomic.Store(&gmp.init, uint32(2))
		return
	}
	for atomic.Load(&gmp.init) != 2 {
		thread.Yield()
	}
}

//go:linkname coroMaxProcs github.com/xgo-dev/llgo/runtime/internal/runtime.coroMaxProcs
func coroMaxProcs(n int) int {
	initScheduler()
	gmp.mu.Lock()
	prev := gmp.limit
	if n > 0 {
		gmp.limit = n
		if n > prev {
			gmp.owners.Broadcast()
			wakep()
		}
	}
	gmp.mu.Unlock()
	return prev
}

// If getg fails to install the first G, PanicCoro would call getg again.
func failGInit(msg string) {
	throw(msg)
}

func initRuntimeContext(ctx *runtimeContext, parent *g, status uint32) *g {
	gp := initG(ctx, parent, status)
	if status == _Grunning {
		initScheduler()
		mp := &new(coroM).m
		mp.id = nextMid(mp)
		mp.curg, gp.m = gp, mp
		gmp.mu.Lock()
		waitForP(mp)
		gmp.mu.Unlock()
	}
	return gp
}

// The initial M and a returning native caller must own a P before
// continuing on their original stacks (runtime/proc.go:exitsyscall).
func waitForP(mp *m) {
	gmp.returning++
	for gmp.active >= gmp.limit {
		gmp.owners.WaitInactive(&gmp.mu)
	}
	gmp.returning--
	acquireP(mp)
}

func acquireP(mp *m) {
	pp := gmp.free
	if pp == nil {
		pp = new(coroP)
		pp.id = nextPid(&pp.p)
		gmp.allp = append(gmp.allp, pp)
	} else {
		gmp.free, pp.next = pp.next, nil
	}
	gmp.active++
	mp.p, pp.m = &pp.p, mp
	setpstatus(mp.p, _Prunning)
}

func releaseP(mp *m) {
	pp := (*coroP)(unsafe.Pointer(mp.p))
	// P1 has work but a returning M needs its slot. That M may acquire
	// P2 instead, so publish P1's work before putting P1 on the free list.
	if gmp.active+gmp.returning > gmp.limit {
		for gp := runqget(pp); gp != nil; gp = runqget(pp) {
			globrunqput(gp)
		}
	}
	setpstatus(mp.p, _Pidle)
	mp.p, pp.m = nil, nil
	pp.next, gmp.free = gmp.free, pp
	gmp.active--
	if gmp.returning != 0 {
		gmp.owners.Broadcast()
	}
}

// A native waiter gives its P to another M. With one P,
// main waiting in C must make the sender runnable on an idle or new M.
func handoffP(mp *m) {
	pp := (*coroP)(unsafe.Pointer(mp.p))
	releaseP(mp)
	// A synchronous reader can be the last M with a P. Its socket still
	// needs a poller even when no other G is runnable.
	if atomic.Load(&pp.head) != atomic.Load(&pp.tail) || gmp.queued != 0 || netpollNeeded() {
		startM(false)
	}
}

func releaseForeignP(gp *g) {
	gmp.mu.Lock()
	handoffP(gp.m)
	gmp.mu.Unlock()
}

// The global queue and P ownership are protected by gmp.mu.
func globrunqput(gp *g) {
	if gmp.tail == nil {
		gmp.head = gp
	} else {
		gmp.tail.context.platform.next = gp
	}
	gmp.tail = gp
	gmp.queued++
}

func globrunqget() *g {
	gp := gmp.head
	gmp.head = gp.context.platform.next
	gp.context.platform.next = nil
	gmp.queued--
	if gmp.head == nil {
		gmp.tail = nil
	}
	return gp
}

// Only the owner writes tail. A successful head CAS transfers ownership
// to one consumer, whether the owner itself or a stealing P.
func runqget(pp *coroP) *g {
	for {
		h := atomic.Load(&pp.head)
		if h == atomic.Load(&pp.tail) {
			return nil
		}
		gp := (*g)(atomic.Load(&pp.runq[h%uint32(len(pp.runq))]))
		if _, ok := atomic.CompareAndExchange(&pp.head, h, h+1); ok {
			return gp
		}
	}
}

func runqput(pp *coroP, gp *g) {
	for {
		h, t := atomic.Load(&pp.head), atomic.Load(&pp.tail)
		if t-h < uint32(len(pp.runq)) {
			atomic.Store(&pp.runq[t%uint32(len(pp.runq))], unsafe.Pointer(gp))
			atomic.Store(&pp.tail, t+1)
			return
		}
		if runqputslow(pp, gp, h) {
			return
		}
	}
}

// As in Go's runqputslow, spill half the old queue plus the new G.
// The global lock is held by the publisher.
func runqputslow(pp *coroP, gp *g, h uint32) bool {
	var batch [len(pp.runq) / 2]*g
	for i := range batch {
		batch[i] = (*g)(atomic.Load(&pp.runq[(h+uint32(i))%uint32(len(pp.runq))]))
	}
	if _, ok := atomic.CompareAndExchange(&pp.head, h, h+uint32(len(batch))); !ok {
		return false
	}
	for _, old := range batch {
		globrunqput(old)
	}
	globrunqput(gp)
	return true
}

// runqsteal takes ceil(n/2) from a victim, runs one, and publishes the
// others on the thief's empty queue. Only the victim's owner can race us.
func runqsteal(pp, victim *coroP) *g {
	t := atomic.Load(&pp.tail)
	for {
		h := atomic.Load(&victim.head)
		n := atomic.Load(&victim.tail) - h
		if n == 0 {
			return nil
		}
		n -= n / 2
		for i := uint32(0); i < n; i++ {
			gp := atomic.Load(&victim.runq[(h+i)%uint32(len(victim.runq))])
			atomic.Store(&pp.runq[(t+i)%uint32(len(pp.runq))], gp)
		}
		if _, ok := atomic.CompareAndExchange(&victim.head, h, h+n); ok {
			t += n - 1
			gp := (*g)(atomic.Load(&pp.runq[t%uint32(len(pp.runq))]))
			atomic.Store(&pp.tail, t)
			return gp
		}
	}
}

func newprocBackend(fn goroutineFunc, arg unsafe.Pointer, stackSize uintptr, parent *g) {
	gp := newproc1(fn, arg, parent)
	gmp.mu.Lock()
	runqput((*coroP)(unsafe.Pointer(parent.m.p)), gp)
	wakep()
	gmp.mu.Unlock()
}

// A P is assigned before signalling its M. An idle M can only leave its
// wait with that P, so another producer cannot wake the same M twice.
func startM(spinning bool) {
	if gmp.active+gmp.returning >= gmp.limit {
		return
	}
	mp := gmp.idleM
	if mp != nil {
		gmp.idleM, mp.next = mp.next, nil
		mp.parked = false
		gmp.idle--
		mp.spinning = spinning
		acquireP(&mp.m)
		mp.park.Signal()
		return
	}
	mp = (*coroM)(AllocRoot(unsafe.Sizeof(coroM{})))
	*mp = coroM{}
	mp.id = nextMid(&mp.m)
	mp.park.Init(nil)
	mp.spinning = spinning
	acquireP(&mp.m)
	if newosproc(&mp.m, goroutineStackSize) != 0 {
		throw("runtime: failed to create new OS thread")
	}
}

// Go's wakep allows a single searching M to take responsibility for
// newly published work. A successful search passes that responsibility on.
func wakep() {
	if gmp.spinning == 0 && gmp.active+gmp.returning < gmp.limit {
		gmp.spinning++
		startM(true)
	}
}

// With the global lock held, a complete scan observes all publications
// before stopm. Concurrent local pops can only reduce the visible work.
func findRunnable(pp *coroP) *g {
	// A busy run queue can keep this P out of netpollWait indefinitely.
	// Check the timer before taking the next runnable G, as in Go's findRunnable.
	checkTimers()
	if pp.schedtick%61 == 0 && gmp.queued != 0 {
		return globrunqget()
	}
	if gp := runqget(pp); gp != nil {
		return gp
	}
	if gmp.queued != 0 {
		n := gmp.queued/gmp.limit + 1
		if n > gmp.queued {
			n = gmp.queued
		}
		if n > len(pp.runq)/2 {
			n = len(pp.runq) / 2
		}
		gp := globrunqget()
		for i := 1; i < n; i++ {
			runqput(pp, globrunqget())
		}
		return gp
	}
	if gp := netpollRunnable(); gp != nil {
		return gp
	}
	for i := 1; i < len(gmp.allp); i++ {
		other := gmp.allp[(int(pp.id)+i)%len(gmp.allp)]
		if gp := runqsteal(pp, other); gp != nil {
			return gp
		}
	}
	return nil
}

func mstart(arg unsafe.Pointer) unsafe.Pointer {
	mp := (*coroM)(arg)
	registerWasiGCThread()
	schedule(mp)
	unregisterWasiGCThread()
	releaseTracebackThread()
	mp.park.Destroy()
	FreeRoot(arg)
	return nil
}

// runtime.main has the same no-argument entry ABI as the generated
// native startup. Package init and main run on the initial logical G.
//
//go:linkname runtimeMain runtime.main
func runtimeMain() {
	gp := getg()
	mp := (*coroM)(unsafe.Pointer(gp.m))
	mp.park.Init(nil)
	gmp.mu.Lock()
	gmp.mainM = mp
	gmp.mu.Unlock()
	setg(gp)
	local := (*LocalContext)(unsafe.Pointer(currentLocalContext))
	if local != nil {
		gp.context.platform.local = *local
	}
	gp.startfn = mainStart
	gp.context.platform.initializing = true
	if !runCoroG(gp) {
		schedule(mp)
		if gmp.mainReturned {
			mp.curg, gp.m = gp, &mp.m
			casgstatus(gp, _Grunnable, _Grunning)
		}
	}
	setg(gp)
	currentLocalContext = uintptr(unsafe.Pointer(local))
	if local != nil {
		*local = gp.context.platform.local
	}
}

//go:linkname mainInit main.init
func mainInit()

//go:linkname mainMain main.main
func mainMain()

// The runtime's init lock is separate from user LockOSThread calls.
// init → park stays on M0. main → park may resume on any available M.
//
//go:noinline
func mainStart(unsafe.Pointer) unsafe.Pointer {
	mainInit()
	getg().context.platform.initializing = false
	mainMain()
	return nil
}

func schedule(mp *coroM) {
	gmp.mu.Lock()
	for {
		if mp == gmp.mainM && gmp.mainReturned {
			if mp.p == nil {
				waitForP(&mp.m)
			}
			gmp.mu.Unlock()
			return
		}
		var gp *g
		// Four Ps, one returning M: only one worker must give up its P.
		if mp.p != nil && gmp.active+gmp.returning <= gmp.limit {
			gp = findRunnable((*coroP)(unsafe.Pointer(mp.p)))
		}
		if mp.spinning {
			mp.spinning = false
			gmp.spinning--
			if gp != nil {
				wakep()
			}
		}
		if gp == nil {
			if mp.p != nil {
				releaseP(&mp.m)
			}
			if netpollWait(mp) {
				continue
			}
			mp.parked = true
			mp.next, gmp.idleM = gmp.idleM, mp
			gmp.idle++
			for mp.p == nil && !(mp == gmp.mainM && gmp.mainReturned) {
				mp.park.WaitInactive(&gmp.mu)
			}
			mp.parked = false
			continue
		}
		(*coroP)(unsafe.Pointer(mp.p)).schedtick++
		gp.m, mp.curg = &mp.m, gp
		casgstatus(gp, _Grunnable, _Grunning)
		gmp.mu.Unlock()
		if runCoroG(gp) {
			return
		}
		gmp.mu.Lock()
	}
}

// The compiler lowers this internal worker operation to the frame's fastcc
// resume/destroy calls. It returns 0 on completion, 1 on park, 2 on panic.
//
//go:linkname coroStep C.llgo_coro_step
func coroStep(h unsafe.Pointer, wake bool) uint8

//go:noinline
func runCoroG(gp *g) bool {
	setg(gp)
	mp := gp.m
	state := &gp.context.platform
	// G1 parks → G2 runs → G1 resumes, possibly on another M. The startup
	// wrapper inherits the same stable context on every entry into G1.
	currentLocalContext = uintptr(unsafe.Pointer(&state.local))
	h := state.resume_
	wake := h != nil
	if !wake {
		fn := gp.startfn
		gp.startfn = nil
		coroHandoff = 0
		fn(gp.startarg)
		h = unsafe.Pointer(coroHandoff)
		coroHandoff = 0
	}
	for h != nil {
		switch coroStep(h, wake) {
		case 0:
			h = nil
		case 1:
			state.resume_ = h
			if state.initializing || gp.lockedOSThread != 0 || mp.touchedLocal {
				coroBlockOn()
				wake = true
				continue
			}
			// B → A → worker: keep A's frame before a racing ready can run G.
			currentLocalContext = 0
			stacktrace.Attach(nil)
			setg(nil)
			gmp.mu.Lock()
			mp.curg, gp.m = nil, nil
			if state.ready {
				state.ready = false
				casgstatus(gp, _Grunning, _Grunnable)
				runqput((*coroP)(unsafe.Pointer(mp.p)), gp)
			} else {
				casgstatus(gp, _Grunning, _Gwaiting)
			}
			gmp.mu.Unlock()
			return false
		case 2:
			Rethrow(gp.defer_)
		}
	}
	if gp.isMain {
		if mp == &gmp.mainM.m {
			return true
		}
		// main resumed on M1. Return its completed G to the process entry
		// on M0 for coverage/stdio cleanup, without running main twice.
		currentLocalContext = 0
		stacktrace.Attach(nil)
		setg(nil)
		gmp.mu.Lock()
		mp.curg, gp.m = nil, nil
		casgstatus(gp, _Grunning, _Grunnable)
		gmp.mainReturned = true
		m0 := gmp.mainM
		if m0.parked {
			link := &gmp.idleM
			for *link != m0 {
				link = &(*link).next
			}
			*link, m0.next = m0.next, nil
			gmp.idle--
			releaseP(mp)
			acquireP(&m0.m)
		}
		// A retired M0 also waits for main, outside the idle M list.
		m0.park.Signal()
		netpollWakeM(m0)
		gmp.mu.Unlock()
		return false
	}

	retire := gp.lockedOSThread != 0 || mp.touchedLocal
	leaveCurrentLocalContext()
	finishG(gp)
	if retire {
		clearMediumAllocCache(mp)
		gmp.mu.Lock()
		handoffP(mp)
		// main parks → M0 runs a locked G → that G exits. M0 cannot run
		// another G or return to the process entry until main has finished.
		if (*coroM)(unsafe.Pointer(mp)) == gmp.mainM {
			for !gmp.mainReturned {
				gmp.mainM.park.WaitInactive(&gmp.mu)
			}
			waitForP(mp)
		}
		gmp.mu.Unlock()
	}
	return retire
}

func finishG(gp *g) {
	releaseStartArg(gp)
	casgstatus(gp, _Grunning, _Gdead)
	if !gp.context.platform.systemG {
		releaseGAndCheckDeadlock()
	}
	gp.m.curg = nil
	gp.m = nil
	setg(nil)
	freeRuntimeContext(gp.context)
}

func mexit(mp *m) {
	gp := mp.curg
	if currentGUsesLifecycle() {
		setg(nil)
		return
	}
	gmp.mu.Lock()
	handoffP(mp)
	gmp.mu.Unlock()
	clearMediumAllocCache(mp)
	finishG(gp)
	FreeRoot(unsafe.Pointer(mp))
	unregisterWasiGCThread()
}

// Ready before the root returns records one pending wake. After publication
// gp.m distinguishes a synchronous owner from a movable parked G.
//
//llgo:nocoro
func goready(gp *g) {
	gmp.mu.Lock()
	readyLocked(gp)
	gmp.mu.Unlock()
}

// An I/O completion and a channel send both publish one wake. The poller
// already owns gmp.mu when it takes the G out of its read or write slot.
func readyLocked(gp *g) {
	if readgstatus(gp) == _Grunning {
		gp.context.platform.ready = true
	} else {
		casgstatus(gp, _Gwaiting, _Grunnable)
		if gp.m != nil {
			gmp.returning++
			gmp.owners.Broadcast()
		} else {
			cur := (*g)(unsafe.Pointer(currentG))
			if cur != nil && cur.m.p != nil {
				runqput((*coroP)(unsafe.Pointer(cur.m.p)), gp)
			} else {
				globrunqput(gp)
			}
			wakep()
		}
	}
}

// A synchronous caller retains its own M and stack while another M runs its P.
//
//llgo:nocoro
//go:noinline
func coroBlockOn() {
	gp := getg()
	gmp.mu.Lock()
	if gp.context.platform.ready {
		gp.context.platform.ready = false
	} else {
		casgstatus(gp, _Grunning, _Gwaiting)
		handoffP(gp.m)
		for readgstatus(gp) != _Grunnable || gmp.active >= gmp.limit {
			gmp.owners.WaitInactive(&gmp.mu)
		}
		gmp.returning--
		acquireP(gp.m)
		casgstatus(gp, _Grunnable, _Grunning)
	}
	gmp.mu.Unlock()
}

// A native wait retains M's stack. With one P, WaitGroup.Wait must
// let another M run the G that calls Done.
//
//llgo:nocoro
func enterNativeWait() {
	gp := getg()
	gmp.mu.Lock()
	casgstatus(gp, _Grunning, _Gwaiting)
	handoffP(gp.m)
	gmp.mu.Unlock()
}

//llgo:nocoro
func exitNativeWait() {
	gp := getg()
	gmp.mu.Lock()
	waitForP(gp.m)
	casgstatus(gp, _Gwaiting, _Grunning)
	gmp.mu.Unlock()
}

func goschedBackend() {
	enterNativeWait()
	thread.Yield()
	exitNativeWait()
}

//llgo:coro Gosched
func goschedCoro() {
	gp := getg()
	goready(gp)
	parkG(gp)
}

func MPoolIdleForTesting() int {
	gmp.mu.Lock()
	n := gmp.idle
	gmp.mu.Unlock()
	return n
}

func SchedulerMultiplexesGoroutinesForTesting() bool { return true }

func GMPForTesting() (goid, parentGoid uint64, mid int64, pid int32, gstatus, pstatus uint32, linked bool) {
	gp := getg()
	mp := gp.m
	pp := mp.p
	return gp.goid, gp.parentGoid, mp.id, pp.id, readgstatus(gp), readpstatus(pp),
		mp.curg == gp && pp.m == mp && &gp.context.g == gp
}
