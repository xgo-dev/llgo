// Package osal is the WiFi OSAL (OS abstraction layer) for linking the
// ESP32-S31 closed-source WiFi libraries (libpp.a / libnet80211.a / libphy.a
// and friends from esp-wifi-raw/idfparts) onto the llgo cooperative fiber
// runtime, with no ESP-IDF and no FreeRTOS in the link.
//
// # Layout
//
//	osal.go        this file: the Go side of every blocking OSAL primitive
//	               (semaphores, recursive mutexes, queues, event groups,
//	               ets_timers, task registry) plus the goroutine-identity
//	               discipline the closed-source library relies on.
//	exported.go    //export functions the C function-pointer table points at.
//	bridge.go      //go:linkname externs for the C helpers (ISR framework,
//	               variadic log, indirect C calls, byte copies).
//	_wrap/*.c      the C side: the wifi_osi_funcs_t table itself, the
//	               RISC-V CLIC interrupt framework the library's MAC/BB ISRs
//	               need, and the esp_wifi public-API glue (compiled by
//	               LLGoFiles with the target's C compiler).
//
// # Why this shape
//
// The closed-source library never calls FreeRTOS directly; every OS primitive
// goes through the wifi_osi_funcs_t table (v0x9, idfparts MANIFEST pins the
// blob version) that esp_wifi_init passes in. Blocking entries (semaphore
// take, queue recv, mutex lock, task delay) must park the *calling
// goroutine*, so they are implemented in Go on top of the primitives the
// fiber runtime already supports (channels, select, sync.Mutex, runtime
// timers - verified by this session's probe1 harness). Pure-context entries
// (ISR handlers, interrupt masking, random, time) stay in C: the MAC/BB ISRs
// run as true hardware interrupts and must never touch the Go scheduler or
// allocate.
//
// # Handles
//
// Every OSAL object the library holds as a void* (tasks, semaphores, queues,
// mutexes, event groups) is handed out as a small integer index into a
// Go-owned registry, never as a Go pointer: the library stores handles in its
// own (C-heap and ROM-slot) memory, which the Go collector does not scan.
// Go objects stay alive through their registry entries; entries are kept for
// the life of the process (deleted objects become tombstones) - the WiFi
// stack creates a bounded number of OS objects, so the table stays tiny.
// Buffers that carry bytes through queues are copies of C memory into
// pointer-free Go []byte storage, so no scanned Go memory ever holds a C
// pointer.
//
// # Memory ownership
//
// _malloc/_free and the library's own direct malloc/free calls both resolve
// to the same newlib allocator (the llgo esp32s31(-flash) targets link
// newlib-esp32), so pointers may cross the boundary in either direction.
// The Go heap is used only for OSAL bookkeeping.
//
// # Goroutine identity (the one invariant to keep)
//
// The library keys several behaviors off _task_get_current_task (thread
// semaphores, "am I the pp task" checks). There is no goroutine ID on the
// fiber runtime, so osal maintains one package-level "current task" variable
// and keeps the invariant: whenever closed-source code is executing, curTask
// is the handle of the task that owns it.
//
//   - the pp-task trampoline sets curTask before its first library call;
//   - every osal WiFi-API wrapper sets curTask at entry and restores it on
//     exit, so user goroutines get a stable pseudo-task for the duration of
//     one call;
//   - every blocking exported entry saves curTask into its own
//     (fiber-preserved) frame before parking and restores it after resuming,
//     so a library frame that reads its identity after a blocking call still
//     sees the right value.
//
// This mirrors TinyGo espradio's task mapping (its radio.go maintains the
// same invariant around runtime.Gosched), adjusted for llgo's fiber runtime.
//
// # ISR wake-ups
//
// The MAC ISR posts queue items from true hardware interrupt context where
// calling the Go scheduler is forbidden. Receivers therefore park in bounded
// slices (queuePollSlice) and re-check the queue on every wake: the runtime's
// timer machinery drives the wake-ups, giving <=1 ms delivery latency for
// ISR-posted items without any scheduler access from interrupt context.
package osal

import (
	"runtime"
	"sync"
	"time"
	_ "unsafe"
)

// OSI_FUNCS_TIME_BLOCKING: the library's "wait forever" tick count
// (wifi_os_adapter.h). Ticks are milliseconds in this OSAL
// (_task_ms_to_tick is the identity map).
const timeBlocking = uint32(0xffffffff)

// cfatal reports an unrecoverable OSAL invariant violation and hangs with
// the message on the console (the emu/serial capture shows it). A hang, not
// a silent continue: every current caller is a "this would deadlock or
// corrupt state" condition.
// btTrace is the bring-up trace hook (plain println: it goes straight to
// the USB-serial console without touching the OSAL primitives).
func btTrace(a string, id uintptr) { println("bt-raw:", a, int(id)) }

// parkIdle idles the core for one interrupt interval. Every blocking OSAL
// primitive calls it before parking: the controller half of the stack is
// driven from idle context, so a wait that spins instead of idling starves
// the very events it is waiting for.
func parkIdle() { cIdle() }

func cfatal(msg string) {
	println("osal fatal: " + msg)
	for {
		runtime.Gosched()
	}
}

// ---------------------------------------------------------------------------
// task identity
// ---------------------------------------------------------------------------

// taskRecord is one registered task. user==true marks pseudo-tasks handed to
// goroutines calling the WiFi API: they never run a library task body, they
// just need a stable identity and thread semaphore for the duration of one
// API call.
type taskRecord struct {
	id        uintptr
	name      string
	user      bool
	started   chan struct{}
	threadSem uintptr // _wifi_thread_semphr_get, allocated on first use
	fn        uintptr
	arg       uintptr
	tcb       *taskTCB // the handle the blob sees (pxTopOfStack at +0)
}

var (
	taskMu sync.Mutex
	tasks  []*taskRecord
)

func allocTask(name string, user bool) *taskRecord {
	taskMu.Lock()
	defer taskMu.Unlock()
	t := &taskRecord{
		id:      uintptr(len(tasks) + 1),
		name:    name,
		user:    user,
		started: make(chan struct{}),
	}
	tasks = append(tasks, t)
	return t
}

func taskByHandle(h uintptr) *taskRecord {
	if h == 0 {
		return nil
	}
	taskMu.Lock()
	defer taskMu.Unlock()
	if int(h) > len(tasks) {
		return nil
	}
	return tasks[h-1]
}

func setCurTask(t uintptr) (prev uintptr) {
	return slotSet(t)
}

func curTaskValue() uintptr {
	return slotGet()
}

func currentTask() *taskRecord {
	h := curTaskValue()
	if h != 0 {
		if t := taskByHandle(h); t != nil {
			return t
		}
	}
	t := allocTask("user", true)
	slotSet(t.id)
	return t
}

// ---------------------------------------------------------------------------
// critical sections (yield suppression)
// ---------------------------------------------------------------------------

// critDepth counts wifi_int_disable regions entered on the current
// goroutine. The library uses these regions to protect shared state; inside
// one, blocking is forbidden (the goroutine that would wake us can never
// run). espradio found library bugs turning into scheduler deadlocks exactly
// here and made it an observable failure ("yieldSuppressed"); so do we.
var critDepth int

func critEnter() int {
	critDepth++
	return critDepth
}

func critExit() {
	critDepth--
}

// ---------------------------------------------------------------------------
// semaphores
// ---------------------------------------------------------------------------

type semaphore struct {
	ch chan struct{}
}

var (
	semMu   sync.Mutex
	sems    []*semaphore
	semDead = map[uintptr]bool{}
)

func allocSem(max, init uint32) uintptr {
	owner := curTaskValue()
	semMu.Lock()
	defer semMu.Unlock()
	if max == 0 {
		max = 1
	}
	s := &semaphore{ch: make(chan struct{}, max)}
	for i := uint32(0); i < init && i < max; i++ {
		s.ch <- struct{}{}
	}
	sems = append(sems, s)
	h := uintptr(len(sems))
	blkMu.Lock()
	semOwner[h] = owner
	blkMu.Unlock()
	return h
}

func semByHandle(h uintptr) *semaphore {
	semMu.Lock()
	defer semMu.Unlock()
	if h == 0 || int(h) > len(sems) || semDead[h] {
		return nil
	}
	return sems[h-1]
}

func freeSem(h uintptr) {
	semMu.Lock()
	defer semMu.Unlock()
	semDead[h] = true
}

// semTake blocks up to tickMs milliseconds. The curTask save/restore is the
// identity discipline from the package comment: another goroutine runs while
// we park and may overwrite the package variable, so the parked frame owns
// the restore.
func semTake(h uintptr, tickMs uint32) (ok bool) {
	cSpNote()
	if h > 3 {
		println("bt-raw: take h=", int(h), "tick=", int(tickMs))
		defer func() { println("bt-raw: take h=", int(h), "ret=", ok) }()
	}
	blkEnter("sem")
	defer blkLeave("sem")
	if tickMs == timeBlocking {
		blkMu.Lock()
		semParked[h]++
		blkMu.Unlock()
		defer func() {
			blkMu.Lock()
			semParked[h]--
			blkMu.Unlock()
		}()
	}
	s := semByHandle(h)
	if s == nil {
		return false
	}
	prev := curTaskValue()
	defer func() { slotSet(prev) }()
	if tickMs == timeBlocking {
		// Sliced so the core can idle between checks: the controller's
		// HCI replies are handed over from idle context, and a caller that
		// blocks here (a synchronous GAP call) is exactly the caller that
		// must idle. One timer is allocated for the whole wait and reset
		// per slice - the hot classic paths (osi work_sem cycles between
		// BTC/BTU/hciT) call this at message rate, and a fresh timer per
		// slice exhausts the GC heap before the demo finishes.
		timer := time.NewTimer(queuePollSlice)
		defer timer.Stop()
		for {
			parkIdle()
			timer.Reset(queuePollSlice)
			select {
			case <-s.ch:
				timer.Stop()
				// drain a stale fire: Reset does not clear an already-
				// fired value, and a leftover would shortcut the next
				// slice's select (harmless but burns a park cycle).
				select {
				case <-timer.C:
				default:
				}
				return true
			case <-timer.C:
			}
		}
	}
	if tickMs == 0 {
		select {
		case <-s.ch:
			return true
		default:
			return false
		}
	}
	parkIdle()
	timer := time.NewTimer(time.Duration(tickMs) * time.Millisecond)
	defer timer.Stop()
	select {
	case <-s.ch:
		return true
	case <-timer.C:
		return false
	}
}

func semGive(h uintptr) bool {
	if h > 3 {
		println("bt-raw: give h=", int(h))
	}
	s := semByHandle(h)
	if s == nil {
		return false
	}
	select {
	case s.ch <- struct{}{}:
		return true
	default:
		// FreeRTOS xSemaphoreGive on a full counting semaphore fails.
		return false
	}
}

// ---------------------------------------------------------------------------
// recursive mutexes
// ---------------------------------------------------------------------------

type mutex struct {
	mu    sync.Mutex
	owner uintptr
	count int
}

var (
	mutexMu   sync.Mutex
	mutexes   []*mutex
	mutexDead = map[uintptr]bool{}
)

func allocMutex() uintptr {
	mutexMu.Lock()
	defer mutexMu.Unlock()
	mutexes = append(mutexes, &mutex{})
	return uintptr(len(mutexes))
}

func mutexByHandle(h uintptr) *mutex {
	mutexMu.Lock()
	defer mutexMu.Unlock()
	if h == 0 || int(h) > len(mutexes) || mutexDead[h] {
		return nil
	}
	return mutexes[h-1]
}

func freeMutex(h uintptr) {
	mutexMu.Lock()
	defer mutexMu.Unlock()
	mutexDead[h] = true
}

// mutexLock implements xSemaphoreTake on a (recursive) mutex. tickMs==0 is
// the non-blocking try-lock; every other value waits indefinitely, matching
// the library's actual usage (IDF adapters see portMAX_DELAY here).
func mutexLock(h uintptr, tickMs uint32) bool {
	blkEnter("mutex")
	defer blkLeave("mutex")
	m := mutexByHandle(h)
	if m == nil {
		return false
	}
	self := curTaskValue()
	if m.count > 0 && m.owner == self {
		// Recursive re-entry by the owner never blocks. Identity 0 (a
		// goroutine outside the task registry, e.g. Go main calling a GAP
		// API) recurses like any other: ble_hs_lock nests inside itself.
		m.count++
		return true
	}
	if critDepth > 0 {
		// Blocking inside a wifi_int_disable region would deadlock the
		// scheduler (the lock holder can never be scheduled). Turn the
		// "impossible" state into an observable failure, like espradio's
		// safeGosched does for its yieldSuppressed counter.
		cfatal("mutex_lock would block inside critical section")
	}
	if tickMs == 0 {
		if !m.mu.TryLock() {
			return false
		}
	} else {
		if !m.mu.TryLock() {
			m.mu.Lock()
		}
	}
	m.owner = self
	m.count = 1
	return true
}

func mutexUnlock(h uintptr) bool {
	m := mutexByHandle(h)
	if m == nil {
		return false
	}
	if m.owner != curTaskValue() || m.count == 0 {
		// Not the owner: FreeRTOS returns failure; never unlock someone
		// else's mutex (the library has a 250 ms-starvation class of bug
		// here per espradio, which we surface instead of papering over).
		return false
	}
	m.count--
	if m.count == 0 {
		m.owner = 0
		m.mu.Unlock()
	}
	return true
}

// ---------------------------------------------------------------------------
// queues
// ---------------------------------------------------------------------------

type queue struct {
	itemSize int
	cap      int
	items    [][]byte
	// wake is closed-and-replaced whenever an item arrives; timed receivers
	// wait on it so a recv can wake early.
	wake chan struct{}
	mu   sync.Mutex
}

var (
	queueMu   sync.Mutex
	queues    []*queue
	queueDead = map[uintptr]bool{}
)

func allocQueue(len_, itemSize uint32) uintptr {
	queueMu.Lock()
	defer queueMu.Unlock()
	if itemSize == 0 {
		itemSize = 4
	}
	cap_ := int(len_)
	if cap_ == 0 {
		cap_ = 1
	}
	q := &queue{
		itemSize: int(itemSize),
		cap:      cap_,
		items:    make([][]byte, 0, cap_),
		wake:     make(chan struct{}),
	}
	queues = append(queues, q)
	return uintptr(len(queues))
}

func queueByHandle(h uintptr) *queue {
	queueMu.Lock()
	defer queueMu.Unlock()
	if h == 0 || int(h) > len(queues) || queueDead[h] {
		return nil
	}
	return queues[h-1]
}

func freeQueue(h uintptr) {
	queueMu.Lock()
	defer queueMu.Unlock()
	queueDead[h] = true
}

// queueSend copies one item to the back (front=false) or front and wakes a
// receiver. Returns false when the queue is full and the timeout expires.
// llgo_osal_cur_task_id reports the current fiber's task id to C probes.
//
//export llgo_osal_cur_task_id
func llgoOsalCurTaskID() int32 {
	return int32(curTaskValue())
}

func queueSend(h uintptr, item uintptr, tickMs uint32, front bool) bool {
	blkEnter("qsend")
	defer blkLeave("qsend")
	q := queueByHandle(h)
	if q == nil || item == 0 {
		return false
	}
	ret := queueSendInner(h, item, tickMs, front)
	r := int32(0)
	if ret {
		r = 1
	}
	qRecord(h, item, r)
	return ret
}

func queueSendInner(h uintptr, item uintptr, tickMs uint32, front bool) bool {
	q := queueByHandle(h)
	prev := curTaskValue()
	defer func() { slotSet(prev) }()
	buf := queueBufGet(q.itemSize)
	queueCopy(uintptr(unsafe0(buf)), item, uintptr(q.itemSize))
	deadline := time.Now().Add(time.Duration(tickMs) * time.Millisecond)
	for {
		q.mu.Lock()
		full := len(q.items) >= q.cap
		if !full {
			if front {
				q.items = append([][]byte{buf}, q.items...)
			} else {
				q.items = append(q.items, buf)
			}
			qsAppends++
			close(q.wake)
			q.wake = make(chan struct{})
			q.mu.Unlock()
			return true
		}
		wake := q.wake
		q.mu.Unlock()

		if tickMs == 0 {
			return false
		}
		if tickMs != timeBlocking && !time.Now().Before(deadline) {
			return false
		}
		parkIdle()
		var wait <-chan time.Time
		var timer *time.Timer
		if tickMs != timeBlocking {
			d := time.Until(deadline)
			if d <= 0 {
				return false
			}
			timer = time.NewTimer(d)
			wait = timer.C
		}
		select {
		case <-wake:
		case <-wait:
		}
		if timer != nil {
			timer.Stop()
		}
	}
}

// queuePollSlice bounds one park while waiting for ISR-posted items (see
// the package comment).
const queuePollSlice = time.Millisecond

// Queue item buffer free-list: bluedroid posts a message per stack event and
// the baremetal GC is non-moving - an alloc-per-send churns the heap into
// fragmented free runs until no contiguous run fits the next allocation. The
// buffers recycle per queue shape instead (itemSize is a small bounded set:
// 4/8/16/... bytes per bluedroid's work queues).
// queueBufPools is rebuilt by Boot (see boot.go: the dead-global-init pass
// prunes writers only reachable through C //export trampolines).
var (
	queueBufMu    sync.Mutex
	queueBufPools map[int]*sync.Pool
	queueBufAlloc int64
)

func queueBufGet(itemSize int) []byte {
	queueBufMu.Lock()
	p := queueBufPools[itemSize]
	if p == nil {
		p = &sync.Pool{}
		queueBufPools[itemSize] = p
	}
	queueBufMu.Unlock()
	if b, ok := p.Get().([]byte); ok && cap(b) >= itemSize {
		return b[:itemSize]
	}
	queueBufAlloc++
	return make([]byte, itemSize)
}

func queueBufPut(b []byte) {
	if cap(b) == 0 {
		return
	}
	queueBufMu.Lock()
	p := queueBufPools[len(b)]
	if p == nil {
		p = &sync.Pool{}
		queueBufPools[len(b)] = p
	}
	queueBufMu.Unlock()
	p.Put(b[:len(b)])
}

// timerPollSlice bounds one park of the timer service goroutine.
const timerPollSlice = time.Millisecond

func queueRecv(h uintptr, item uintptr, tickMs uint32) bool {
	blkEnter("qrecv")
	defer blkLeave("qrecv")
	qrCount++
	q := queueByHandle(h)
	if q == nil || item == 0 {
		return false
	}
	prev := curTaskValue()
	defer func() { slotSet(prev) }()
	deadline := time.Now().Add(time.Duration(tickMs) * time.Millisecond)
	var qtimer *time.Timer
	defer func() {
		if qtimer != nil {
			qtimer.Stop()
		}
	}()
	for {
		// ISR-staged items first: the MAC ISR posts into the C staging ring
		// (it must not touch Go state), so the bounded park below re-checks
		// it on every wake.
		if isrRingGet(h, item) != 0 {
			qrOK++
			qrSig = firstWord(item)
			qrLastQ = h
			return true
		}
		q.mu.Lock()
		if len(q.items) > 0 {
			buf := q.items[0]
			q.items = q.items[1:]
			// Broadcast a free slot: close wakes every blocked sender, each
			// re-checks capacity on its own next pass, so none are lost when
			// multiple senders queue up.
			close(q.wake)
			q.wake = make(chan struct{})
			q.mu.Unlock()
			queueCopy(item, uintptr(unsafe0(buf)), uintptr(q.itemSize))
			queueBufPut(buf)
			qrOK++
			qrSig = firstWord(item)
			qrLastQ = h
			return true
		}
		wake := q.wake
		q.mu.Unlock()

		if tickMs == 0 {
			return false
		}
		if tickMs != timeBlocking && !time.Now().Before(deadline) {
			return false
		}
		d := queuePollSlice
		if tickMs != timeBlocking {
			if r := time.Until(deadline); r < d {
				d = r
			}
		}
		parkIdle()
		if qtimer == nil {
			// one timer per wait (multiple goroutines poll queues
			// concurrently, so the timer cannot be shared); reset per slice
			// - the classic stack polls at message rate and a fresh timer
			// per slice would churn the GC heap away
			qtimer = time.NewTimer(d)
		} else {
			if !qtimer.Stop() {
				select {
				case <-qtimer.C:
				default:
				}
			}
			qtimer.Reset(d)
		}
		select {
		case <-wake:
		case <-qtimer.C:
		}
	}
}

func queueMsgWaiting(h uintptr) uint32 {
	q := queueByHandle(h)
	if q == nil {
		return 0
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	return uint32(len(q.items))
}

// ---------------------------------------------------------------------------
// event groups
// ---------------------------------------------------------------------------

type eventGroup struct {
	mu   sync.Mutex
	bits uint32
	wake chan struct{}
}

var (
	egMu   sync.Mutex
	egs    []*eventGroup
	egDead = map[uintptr]bool{}
)

func allocEventGroup() uintptr {
	egMu.Lock()
	defer egMu.Unlock()
	egs = append(egs, &eventGroup{wake: make(chan struct{})})
	return uintptr(len(egs))
}

func egByHandle(h uintptr) *eventGroup {
	egMu.Lock()
	defer egMu.Unlock()
	if h == 0 || int(h) > len(egs) || egDead[h] {
		return nil
	}
	return egs[h-1]
}

func freeEventGroup(h uintptr) {
	egMu.Lock()
	defer egMu.Unlock()
	egDead[h] = true
}

func egSetBits(h uintptr, bits uint32) uint32 {
	eg := egByHandle(h)
	if eg == nil {
		return 0
	}
	eg.mu.Lock()
	eg.bits |= bits
	close(eg.wake)
	eg.wake = make(chan struct{})
	eg.mu.Unlock()
	return eg.bits
}

func egClearBits(h uintptr, bits uint32) uint32 {
	eg := egByHandle(h)
	if eg == nil {
		return 0
	}
	eg.mu.Lock()
	eg.bits &^= bits
	eg.mu.Unlock()
	return eg.bits
}

func egWaitBits(h uintptr, bitsToWait uint32, clear bool, all bool, tickMs uint32) uint32 {
	eg := egByHandle(h)
	if eg == nil {
		return 0
	}
	prev := curTaskValue()
	defer func() { slotSet(prev) }()
	deadline := time.Now().Add(time.Duration(tickMs) * time.Millisecond)
	// one timer per wait (BTC task and Go main both arbitrate SPP TX slots
	// through event groups; the timer cannot be shared), reset per park so a
	// long wait does not churn timers
	egTimer := time.NewTimer(time.Second)
	defer egTimer.Stop()
	for {
		eg.mu.Lock()
		satisfied := eg.bits&bitsToWait != 0
		if all {
			satisfied = eg.bits&bitsToWait == bitsToWait
		}
		if satisfied {
			got := eg.bits & bitsToWait
			if clear {
				eg.bits &^= bitsToWait
			}
			eg.mu.Unlock()
			return got
		}
		wake := eg.wake
		eg.mu.Unlock()

		if tickMs == 0 {
			return 0
		}
		if tickMs != timeBlocking && !time.Now().Before(deadline) {
			return 0
		}
		parkIdle()
		if !egTimer.Stop() {
			select {
			case <-egTimer.C:
			default:
			}
		}
		var wait <-chan time.Time
		if tickMs != timeBlocking {
			d := time.Until(deadline)
			if d <= 0 {
				return 0
			}
			egTimer.Reset(d)
			wait = egTimer.C
		}
		select {
		case <-wake:
		case <-wait:
		}
	}
}

// ---------------------------------------------------------------------------
// ets timers (the library's software timers, not FreeRTOS sw timers)
// ---------------------------------------------------------------------------

// timerState mirrors one ets_timer: the library owns the handle value (the
// address of a struct embedded in its own objects) and reaches this record
// through it. Records are created lazily on first touch and dropped on
// timer_done.
type timerState struct {
	dead     bool
	fn       uintptr
	arg      uintptr
	armed    bool
	deadline time.Time
	period   time.Duration
	repeat   bool
}

// Blocking-primitive accounting: which OSI calls go in but never come out.
var (
	blkMu  sync.Mutex
	blkIn  = map[string]int{}
	blkOut = map[string]int{}
)

func blkEnter(name string) {
	blkMu.Lock()
	blkIn[name]++
	blkMu.Unlock()
}

func blkLeave(name string) {
	blkMu.Lock()
	blkOut[name]++
	blkMu.Unlock()
}

// BlkStats prints in/out counts for every blocking primitive.
// semParked counts in-flight timeBlocking takes per semaphore handle;
// semOwner records the task identity that created each semaphore.
var (
	semParked = map[uintptr]int{}
	semOwner  = map[uintptr]uintptr{}
)

//
//go:linkname cAllocCount C.llgo_osal_alloc_count
//go:linkname cSchmDump C.llgo_osal_schm_trace_dump
func cSchmDump()

//go:linkname cSchmRec C.llgo_osal_schm_rec_pub
func cSchmRec(tag uint8, a0, a1 uint32, ret int32)

//
//go:linkname cWdevRingNote C.llgo_osal_wdev_ring_note
func cWdevRingNote()

//
//go:linkname cWdevRingDump C.llgo_osal_wdev_ring_dump
func cWdevRingDump()

//
//go:linkname cCoexTblDump C.llgo_osal_coextbl_dump
func cCoexTblDump()

//
//go:linkname cMinternN C.llgo_osal_minternal_n
var cMinternN uint32

// Allocation ring (last 64 C-heap allocations through the osi shims):
// (return address, size, result) triples for overlap forensics.
//
//go:linkname cAllocRingN C.llgo_osal_alloc_ring_n
var cAllocRingN uint32

//go:linkname cAllocRing C.llgo_osal_alloc_ring
var cAllocRing [64][3]uint32

//
//go:linkname cMinternFail C.llgo_osal_minternal_fail
var cMinternFail uint32

//
//go:linkname cMinternLast C.llgo_osal_minternal_last
var cMinternLast uint32

//
//go:linkname cCritIn C.llgo_osal_crit_in
//go:linkname cMtvecPin C.llgo_osal_mtvec_pin_pub
func cMtvecPin()

//
//go:linkname cSpNote C.llgo_osal_sp_note
func cSpNote()

//
//go:linkname cSpMin C.llgo_osal_sp_min
var cSpMin uint32

//
//go:linkname cIsrPc C.llgo_osal_isr_pc
var cIsrPc [8]uint32

//
//go:linkname cIsrPcN C.llgo_osal_isr_pc_n
var cIsrPcN uint32

var cCritIn uint32

//
//go:linkname cCritOut C.llgo_osal_crit_out
var cCritOut uint32

//
//go:linkname cTrapCount C.llgo_osal_trap_count
var cTrapCount uint32

//
//go:linkname cTrapLast C.llgo_osal_trap_last_cause
var cTrapLast uint32

//
//go:linkname cTrapRing C.llgo_osal_trap_ring
var cTrapRing [8]uint32

//
//go:linkname cTrapRingN C.llgo_osal_trap_ring_idx
var cTrapRingN uint32

var cAllocCount uint32

//
//go:linkname cAllocFail C.llgo_osal_alloc_fail
var cAllocFail uint32

//
//go:linkname cAllocMax C.llgo_osal_alloc_max
var cAllocMax uint32

//
//go:linkname cAllocBytes C.llgo_osal_alloc_bytes
var cAllocBytes uint32

func BlkStats() {
	cMtvecPin()
	hexp := func(v uint32) string {
		const d = "0123456789abcdef"
		s := make([]byte, 8)
		for i := 7; i >= 0; i-- {
			s[i] = d[v&0xf]
			v >>= 4
		}
		return string(s)
	}
	println("bt-raw: arms ms=", armMsCount, "us=", armUsCount, "last_n=", timerArmN)
	for i := uint32(0); i < 8 && i < timerArmN; i++ {
		e := timerArmRing[(timerArmN-1-i)%8]
		println("bt-raw:  arm[-", i, "] h=", int(e.h), "ms=", e.ms, "rep=", e.rep,
			"fn=", int(e.fn))
	}
	println("bt-raw: sp_min=", int(cSpMin), "isr_n=", int(cIsrPcN))
	println("bt-raw: traps total=", int(cTrapCount), " last_cause=0x", hexp(cTrapLast),
		" ring_n=", int(cTrapRingN))
	for i := uint32(0); i < 8 && i < cTrapRingN; i++ {
		println("bt-raw:  trap[", cTrapRingN-i, "]=0x", hexp(cTrapRing[(cTrapRingN-1-i)&7]))
	}
	for i := 0; i < 8; i++ {
		println("bt-raw:  isr_pc[", i, "]=", int(cIsrPc[i]))
	}
	println("bt-raw: malloc_internal n=", int(cMinternN), "fail=", int(cMinternFail),
		"last=", int(cMinternLast))
	n := int(cAllocRingN)
	if n > 64 {
		n = 64
	}
	start := int(cAllocRingN) - n
	for i := 0; i < n; i++ {
		e := cAllocRing[(start+i)%64]
		println("bt-raw:  alloc[", start+i, "] ra=0x", hexp(e[0]),
			" size=", int(e[1]), " ret=0x", hexp(e[2]))
	}
	println("bt-raw: alloc n=", int(cAllocCount), "fail=", int(cAllocFail),
		"bytes=", int(cAllocBytes), "max=", int(cAllocMax))
	cWdevRingNote()
	cWdevRingDump()
	cCoexTblDump()
	cSchmDump()
	blkMu.Lock()
	defer blkMu.Unlock()
	println("bt-raw: sem parked handles:")
	for h, n := range semParked {
		if n > 0 {
			println("bt-raw:  parked h=", int(h), "n=", n,
				"owner_identity=", int(semOwner[h]), "cur=", int(curTaskValue()))
		}
	}
	println("bt-raw: mutexes:")
	mutexMu.Lock()
	for i, m := range mutexes {
		if !mutexDead[uintptr(i+1)] {
			println("bt-raw:  mutex h=", i+1, "owner=", int(m.owner),
				"count=", int(m.count), "cur=", int(curTaskValue()))
		}
	}
	mutexMu.Unlock()
	println("bt-raw: tasks:")
	for _, tk := range tasks {
		println("bt-raw:  task h=", int(tk.id), "name=", tk.name)
	}
	println("bt-raw: qsends:")
	qmu.Lock()
	for i, e := range qRing {
		if e.sig != 0 || e.qh != 0 {
			println("bt-raw:  qsend[", i, "] q=", int(e.qh), "sig=", int(e.sig),
				"ret=", e.ret)
		}
	}
	println("bt-raw: qsend n=", int(qN), "fail=", int(qFail))
	qmu.Unlock()
	queueMu.Lock()
	for i, qq := range queues {
		if !queueDead[uintptr(i+1)] {
			println("bt-raw: queue h=", i+1, "backlog=", len(qq.items), "cap=", qq.cap)
		}
	}
	queueMu.Unlock()
	println("bt-raw: qrecv calls=", int(qrCount), "ok=", int(qrOK),
		"lastq=", int(qrLastQ), "lastsig=0x", hexp(uint32(qrSig)),
		"appends=", int(qsAppends))
	for k, v := range blkIn {
		println("bt-raw: blk", k, "in=", v, "out=", blkOut[k])
	}
}

// queue_send observation ring: (queue handle, first word of item, ret).
var (
	qmu   sync.Mutex
	qRing [64]struct {
		qh  uintptr
		sig uintptr
		ret int32
	}
	qN    uint32
	qFail uint32
)

var peekBuf [4]byte

func qRecord(qh, item uintptr, ret int32) {
	qmu.Lock()
	defer qmu.Unlock()
	sig := uintptr(0)
	if item != 0 {
		queueCopy(uintptr(unsafe0(peekBuf[:])), item, 4)
		sig = uintptr(uint32(peekBuf[0]) | uint32(peekBuf[1])<<8 |
			uint32(peekBuf[2])<<16 | uint32(peekBuf[3])<<24)
	}
	i := int(qN % 64)
	qRing[i].qh = qh
	qRing[i].sig = sig
	qRing[i].ret = ret
	qN++
	if ret == 0 {
		qFail++
	}
}

// queue_recv observation: totals plus the last completed receive's queue
// handle and item first word (the pp event code). The cooperative scheduler
// makes plain variables race-free here; the counters show whether the pp
// task consumes events at all.
var (
	qrCount uint32
	qrOK    uint32
	qrSig   uintptr
	qrLastQ uintptr
	// queueRecv phase probe: what the last in-flight call is doing, and how
	// many park/wake cycles it has completed. Plain variables: the reader
	// only needs an approximate snapshot at gate-fail time.
	qrPhase   uint32 // 1=isr ring, 2=mu held, 3=parking, 4=parked, 0=idle/done
	qrPolls   uint32
	qrParks   uint32
	qsAppends uint32
)

func firstWord(item uintptr) uintptr {
	queueCopy(uintptr(unsafe0(peekBuf[:])), item, 4)
	return uintptr(uint32(peekBuf[0]) | uint32(peekBuf[1])<<8 |
		uint32(peekBuf[2])<<16 | uint32(peekBuf[3])<<24)
}

// Timer latency accounting (read by TimerStats).
var (
	timerMaxLate   time.Duration
	timerFireCount int
	timerLastDump  time.Time
)

// TimerStats prints the timer callback count and worst-case lateness.
func TimerStats() {
	println("bt-raw: timer fires=", timerFireCount, "max_late_us=", int64(timerMaxLate/time.Microsecond))
}

var (
	timerMu  sync.Mutex
	timers   = map[uintptr]*timerState{}
	timerSrv = make(chan struct{}, 1)
	timerRun bool
)

func timerRecord(h uintptr) *timerState {
	timerMu.Lock()
	defer timerMu.Unlock()
	t := timers[h]
	if t == nil {
		t = &timerState{}
		timers[h] = t
	}
	return t
}

func timerDrop(h uintptr) {
	timerMu.Lock()
	if timerTrace {
		println("bt-raw: timer drop h=", int(h), "armed=", tArmed(timers[h]))
	}
	delete(timers, h)
	timerMu.Unlock()
}

func tArmed(t *timerState) int {
	if t == nil {
		return -1
	}
	if t.armed {
		return 1
	}
	return 0
}

// timerKick pokes the timer service goroutine (coalesced send) and starts
// it on first use.
func timerKick() {
	timerMu.Lock()
	run := !timerRun
	timerRun = true
	timerMu.Unlock()
	if run {
		go timerService()
	}
	select {
	case timerSrv <- struct{}{}:
	default:
	}
}

// timerService serially fires expired ets_timer callbacks in its own task
// context. Callbacks may arm/disarm/setfn timers (that is the ets_timer
// contract), which the single service goroutine serializes by construction.
func timerService() {
	for {
		now := time.Now()
		var next time.Time
		haveNext := false
		var fire []timerState
		timerMu.Lock()
		for _, t := range timers {
			if !t.dead && t.armed && !t.deadline.After(now) {
				fire = append(fire, *t)
				if t.repeat && t.period > 0 {
					t.deadline = now.Add(t.period)
				} else {
					t.armed = false
				}
			}
			if !t.dead && t.armed && (!haveNext || t.deadline.Before(next)) {
				next = t.deadline
				haveNext = true
			}
		}
		timerMu.Unlock()
		if now.Sub(timerLastDump) > 1*time.Second {
			timerLastDump = now
			BlkStats()
			println("bt-raw: periodic fires=", timerFireCount,
				"max_late_us=", int64(timerMaxLate/time.Microsecond))
			// Stalled-arm alarm: an armed timer whose deadline is >50 ms past
			// means the state machine that armed it is waiting for a callback
			// this service never delivered - the connect scan's ms=0 arm
			// showed exactly that shape.
			timerMu.Lock()
			nArmed := 0
			for h, t := range timers {
				if !t.dead && t.armed {
					nArmed++
					if now.Sub(t.deadline) > 50*time.Millisecond {
						println("bt-raw: STALLED arm h=", int(h),
							"late_ms=", int64(now.Sub(t.deadline)/time.Millisecond),
							"fn=", int(t.fn), "arg=", int(t.arg))
					} else {
						println("bt-raw: armed h=", int(h), "in_ms=",
							int64(t.deadline.Sub(now)/time.Millisecond),
							"rep=", t.repeat, "fn=", int(t.fn), "arg=", int(t.arg))
					}
				}
			}
			println("bt-raw: timers map n=", len(timers), "armed=", nArmed)
			timerMu.Unlock()
		}
		for i := range fire {
			// Latency accounting (unattended): how late the callback runs
			// relative to its deadline.
			late := now.Sub(fire[i].deadline)
			if late > timerMaxLate {
				timerMaxLate = late
			}
			timerFireCount++
			callVoidPtr(fire[i].fn, fire[i].arg)
		}

		// Park at most timerPollSlice so a deadline is always consumed even
		// if a kick is lost or arrives between the scan above and this park
		// (the same bounded-park discipline queueRecv uses for ISR posts).
		// A missed wake-up would otherwise park the service goroutine past
		// its own deadline forever - observed as blob timers armed 26 times
		// with zero callbacks fired.
		d := timerPollSlice
		if haveNext {
			if r := time.Until(next); r < d {
				d = r
			}
		}
		if d < time.Millisecond {
			d = time.Millisecond
		}
		parkIdle()
		// one timer for the life of the service goroutine, reset per park:
		// this loop runs every millisecond and a fresh timer per pass
		// churns the GC heap away
		if srvTimer == nil {
			srvTimer = time.NewTimer(d)
		} else {
			if !srvTimer.Stop() {
				select {
				case <-srvTimer.C:
				default:
				}
			}
			srvTimer.Reset(d)
		}
		select {
		case <-timerSrv:
		case <-srvTimer.C:
		}
	}
}

// srvTimer is the timer service goroutine's private park timer (single
// goroutine owns it; reset per park instead of reallocated).
var srvTimer *time.Timer

var armMsCount, armUsCount uint32

// timerArmRing keeps the last 8 arm calls so a stall (state machine armed a
// dwell timer that never fired, or never armed at all) shows up in BlkStats.
var timerArmRing [8]struct {
	h   uintptr
	ms  uint32
	rep uint32
	fn  uintptr
}
var timerArmN uint32

// timerTrace enables per-call disarm logging (set by the demo's gate-4
// window; off during scan so the console stays readable).
var timerTrace bool

func TimerTraceSet(on bool) { timerTrace = on }

func timerArm(h uintptr, ms uint32, repeat bool) {
	armMsCount++
	i := timerArmN % 8
	t := timerRecord(h)
	timerMu.Lock()
	fn := t.fn
	timerMu.Unlock()
	rep := int32(0)
	if repeat {
		rep = 1
	}
	cSchmRec(7, uint32(fn), ms, rep)
	timerArmRing[i].h, timerArmRing[i].ms, timerArmRing[i].fn = h, ms, fn
	if repeat {
		timerArmRing[i].rep = 1
	} else {
		timerArmRing[i].rep = 0
	}
	timerArmN++
	timerMu.Lock()
	t.dead = false
	t.armed = true
	t.deadline = time.Now().Add(time.Duration(ms) * time.Millisecond)
	t.period = time.Duration(ms) * time.Millisecond
	t.repeat = repeat
	timerMu.Unlock()
	timerKick()
}

func timerArmUs(h uintptr, us uint32, repeat bool) {
	armUsCount++
	t := timerRecord(h)
	timerMu.Lock()
	t.dead = false
	t.armed = true
	t.deadline = time.Now().Add(time.Duration(us) * time.Microsecond)
	t.period = time.Duration(us) * time.Microsecond
	t.repeat = repeat
	timerMu.Unlock()
	timerKick()
}

func timerDisarm(h uintptr) {
	t := timerRecord(h)
	timerMu.Lock()
	armed := int32(0)
	if t.armed {
		armed = 1
	}
	t.armed = false
	timerMu.Unlock()
	cSchmRec(9, uint32(h), uint32(armed), 0)
	if timerTrace && armed == 1 {
		println("bt-raw: disarm h=", int(h))
	}
}

func timerSetFn(h uintptr, fn, arg uintptr) {
	println("bt-raw: setfn h=", int(h), "fn=", int(fn), "arg=", int(arg))
	t := timerRecord(h)
	timerMu.Lock()
	t.fn, t.arg = fn, arg
	timerMu.Unlock()
}
