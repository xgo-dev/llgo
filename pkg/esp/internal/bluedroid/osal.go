//go:build llgo && baremetal && esp32s31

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
package bluedroid

import (
	"runtime"
	"sync/atomic"
	"time"
	"unsafe"

	_ "unsafe"

	"github.com/xgo-dev/llgo/pkg/esp/internal/radio/semantics/osal"
	"github.com/xgo-dev/llgo/pkg/esp/internal/vendortask"
)

// assocTimeoutAddr / authTimeoutAddr are the runtime addresses of the
// WiFi blob's connect-timeout timer callbacks (cnx_assoc_timeout /
// cnx_auth_timeout). The WiFi glue resolves them by symbol and installs
// them with SetConnTimeoutCallbacks; a BT-only link has no WiFi blob and
// leaves them zero (the stretch checks below then never match).
var assocTimeoutAddr, authTimeoutAddr uintptr

// SetConnTimeoutCallbacks installs the WiFi blob's connect-timeout timer
// callback addresses, which timerArm matches against to widen the 1000 ms
// AUTH/ASSOC dwell timers.
func SetConnTimeoutCallbacks(assoc, auth uintptr) {
	assocTimeoutAddr = assoc
	authTimeoutAddr = auth
}

// OSI_FUNCS_TIME_BLOCKING: the library's "wait forever" tick count
// (wifi_os_adapter.h). Ticks are milliseconds in this OSAL
// (_task_ms_to_tick is the identity map).
const timeBlocking = uint32(0xffffffff)

// cfatal reports an unrecoverable OSAL invariant violation and hangs with
// the message on the console (the emu/serial capture shows it). A hang, not
// a silent continue: every current caller is a "this would deadlock or
// corrupt state" condition.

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
	ready     atomic.Uint32
	threadSem uintptr // _wifi_thread_semphr_get, allocated on first use
	fn        uintptr
	arg       uintptr
	tcb       *taskTCB // the handle the blob sees (pxTopOfStack at +0)
	delays    uint32   // task_delay calls: a zero means the task body never
	recvs     uint32   // reached a sleep loop / recv loop at all
}

var (
	taskMu coopLock
	tasks  []*taskRecord
)

func allocTask(name string, user bool) *taskRecord {
	taskMu.Lock()
	defer taskMu.Unlock()
	t := &taskRecord{
		id:   uintptr(len(tasks) + 1),
		name: name,
		user: user,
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
	_ [0]byte // counter lives in the C-side table
}

var (
	semMu   coopLock
	sems    []*semaphore
	semDead = make(map[uintptr]bool, 64)
	// semFree lists the indices of deleted semaphores available for reuse.
	// Handles must be recycled: lwIP creates and deletes a semaphore on
	// every tcpip_api_call/netifapi call, and the C-side counter mirror is
	// a fixed 256-slot table indexed by handle, so an ever-growing handle
	// index wraps and aliases a live semaphore (observed as the SoftAP
	// coex semaphore losing its count when station association started).
	semFree []uintptr
)

func allocSem(max, init uint32) uintptr {
	owner := curTaskValue()
	semMu.Lock()
	var idx uintptr
	if n := len(semFree); n > 0 {
		idx = semFree[n-1]
		semFree = semFree[:n-1]
		delete(semDead, idx)
	} else {
		sems = append(sems, &semaphore{})
		idx = uintptr(len(sems))
	}
	if max == 0 {
		max = 1
	}
	cSemInit(idx, max, init)
	h := idx | handleTagS
	semMu.Unlock()
	blkMu.Lock()
	semOwner[h] = owner
	delete(semParked, h)
	blkMu.Unlock()
	return h
}

//go:linkname cSemInit C.llgo_osal_csem_init
func cSemInit(h uintptr, max uint32, init uint32)

//go:linkname cSemGive C.llgo_osal_csem_give
func cSemGive(h uintptr) uint32

//go:linkname cSemTake C.llgo_osal_csem_take
func cSemTake(h uintptr) uint32

//go:linkname cSemCount C.llgo_osal_csem_count
func cSemCount(h uintptr) uint32

// Cross-core mutex mirror: the CPU1 controller takes the same cells from
// the shim dispatch, so the Go side uses them as its lock state too.
//
//go:linkname cMutInit C.llgo_osal_cmut_init
func cMutInit(h uintptr)

//go:linkname cMutLock C.llgo_osal_cmut_lock
func cMutLock(h uintptr, owner uint32) uint32

//go:linkname cMutUnlock C.llgo_osal_cmut_unlock
func cMutUnlock(h uintptr, owner uint32)

// C ring helpers for the unified queue storage.
//
//go:linkname cRingPut C.llgo_osal_isr_ring_put
func cRingPut(h uintptr, item unsafe.Pointer, size uint32) int32

//go:linkname cRingCount C.llgo_osal_isr_ring_count
func cRingCount(h uintptr) uint32

//go:linkname cQConsumer C.llgo_osal_q_consumer
func cQConsumer(h uintptr) uint32

//go:linkname cRingSizeHint C.llgo_osal_isr_ring_size_hint
func cRingSizeHint(h uintptr) uint32

// CPU1-staged timer arm requests, drained by the timer service goroutine.
//
//go:linkname cTimerArmPop C.llgo_osal_timer_arm_pop
func cTimerArmPop(out *armReq) uint32

type armReq struct {
	h      uintptr
	us     uint32
	repeat int32
}

func semByHandle(h uintptr) *semaphore {
	semMu.Lock()
	defer semMu.Unlock()
	if h&handleTagMask != handleTagS {
		return nil
	}
	h = h & handleIdx
	if h == 0 || int(h) > len(sems) || semDead[h] {
		return nil
	}
	return sems[h-1]
}

func freeSem(h uintptr) {
	if h&handleTagMask != handleTagS {
		return
	}
	idx := h & handleIdx
	semMu.Lock()
	defer semMu.Unlock()
	if idx == 0 || int(idx) > len(sems) || semDead[idx] {
		return
	}
	semDead[idx] = true
	semFree = append(semFree, idx)
}

// semTake blocks up to tickMs milliseconds. The curTask save/restore is the
// identity discipline from the package comment: another goroutine runs while
// we park and may overwrite the package variable, so the parked frame owns
// the restore.
var semProbeCount [64]int

// BlockDiag turns on slow-block diagnostics: a task parked in an OSAL
// primitive for over a second prints a [stuck] line with the primitive,
// handle and task identity, so a cooperative-scheduler wedge names the
// primitive instead of just going silent.
var blockDiag bool

func SetBlockDiag(on bool) { blockDiag = on }

var stuckTicks [4]uint32

func stuckNote(slot int, what string, h, self uintptr) {
	if !blockDiag {
		return
	}
	stuckTicks[slot]++
	if stuckTicks[slot]%1000 == 0 {
		println("[stuck]", what, "h=", int(h), "self=", int(self), "ms=", int(stuckTicks[slot]))
	}
}

func semTake(h uintptr, tickMs uint32) (ok bool) {
	if h > 0 && h < 64 && semProbeCount[h] < 3 {
		semProbeCount[h]++
	}
	cSpNote()
	if semByHandle(h) == nil {
		return false
	}
	// Zero-allocation fast path when semaphore is already available.
	if cSemTake(h) != 0 {
		return true
	}
	if tickMs == 0 {
		return false
	}
	prev := curTaskValue()
	if tickMs == timeBlocking {
		// Sleep-poll, not channels or Go timers: the runtime's timer
		// goroutine lives outside every scheduling bubble. The fiber
		// sleep is WFI-based and legal from any goroutine.
		for {
			parkIdle()
			if cSemTake(h) != 0 {
				slotSet(prev)
				return true
			}
			stuckNote(0, "sem", h, prev)
			cgoCallbackWait()
		}
	}
	// Bounded wait, same zero-allocation discipline as the blocking path:
	// this runs on a blob-task fiber, and a NewTimer/After channel would
	// allocate inside the GC's critical window (the concurrent allocation
	// that tore heap metadata - nil queue items, Alloc panics, random
	// pointers in registers).
	hooks := s31OSALHooks{}
	budget := osal.StartWait(hooks, uint64(tickMs)*1000, false)
	for {
		if cSemTake(h) != 0 {
			slotSet(prev)
			return true
		}
		if budget.Expired(hooks) {
			slotSet(prev)
			return false
		}
		parkIdle()
		cgoCallbackWait()
	}
}

func semGive(h uintptr) bool {
	if h > 0 && h < 64 && semProbeCount[h] < 6 {
		semProbeCount[h]++
	}
	if semByHandle(h) == nil {
		return false
	}
	return cSemGive(h) != 0xffffffff
}

// ---------------------------------------------------------------------------
// recursive mutexes
// ---------------------------------------------------------------------------

type mutex struct {
	mu    coopLock
	owner uintptr
	count int
}

var (
	mutexMu   coopLock
	mutexes   []*mutex
	mutexDead = make(map[uintptr]bool, 64)
)

var mutexFree []uintptr

func allocMutex() uintptr {
	mutexMu.Lock()
	var idx uintptr
	if n := len(mutexFree); n > 0 {
		idx = mutexFree[n-1]
		mutexFree = mutexFree[:n-1]
		delete(mutexDead, idx)
		m := mutexes[idx-1]
		m.owner = 0
		m.count = 0
	} else {
		mutexes = append(mutexes, &mutex{})
		idx = uintptr(len(mutexes))
	}
	h := idx | handleTagM
	cMutInit(h)
	mutexMu.Unlock()
	return h
}

func mutexByHandle(h uintptr) *mutex {
	mutexMu.Lock()
	defer mutexMu.Unlock()
	if h&handleTagMask != handleTagM {
		return nil
	}
	h = h & handleIdx
	if h == 0 || int(h) > len(mutexes) || mutexDead[h] {
		return nil
	}
	return mutexes[h-1]
}

func freeMutex(h uintptr) {
	if h&handleTagMask != handleTagM {
		return
	}
	idx := h & handleIdx
	mutexMu.Lock()
	defer mutexMu.Unlock()
	if idx == 0 || int(idx) > len(mutexes) || mutexDead[idx] {
		return
	}
	mutexDead[idx] = true
	mutexFree = append(mutexFree, idx)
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
	self := gid()
	if self == 0 {
		self = curTaskValue()
	}
	if critDepth > 0 {
		cfatal("mutex_lock would block inside critical section")
	}
	if cMutLock(h, uint32(self)) != 0 {
		return true
	}
	if tickMs == 0 {
		return false
	}
	// Bounded sleep-poll on the shared mirror (see semTake): the CPU1
	// controller holds these cells across hart boundaries, so the wait is
	// poll-based, never a Go channel.
	hooks := s31OSALHooks{}
	var budget osal.WaitBudget
	if tickMs != timeBlocking {
		budget = osal.StartWait(hooks, uint64(tickMs)*1000, false)
	}
	for {
		parkIdle()
		if cMutLock(h, uint32(self)) != 0 {
			return true
		}
		if tickMs != timeBlocking && budget.Expired(hooks) {
			return false
		}
		owner := uintptr(0)
		mutexMu.Lock()
		if m := mutexByHandle(h); m != nil {
			owner = m.owner
		}
		mutexMu.Unlock()
		stuckNote(1, "mutex owner="+hexU(owner), h, self)
		cgoCallbackWait()
	}
}

func mutexUnlock(h uintptr) bool {
	m := mutexByHandle(h)
	if m == nil {
		return false
	}
	self := gid()
	if self == 0 {
		self = curTaskValue()
	}
	cMutUnlock(h, uint32(self))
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
	mu   coopLock
}

var (
	queueMu   coopLock
	queues    []*queue
	queueDead = make(map[uintptr]bool, 64)
)

/* Handle-space tags: the v6.1.1 host FreeRTOS API layers queue and
 * semaphore handles through the SAME macros (xSemaphoreGive is compiled
 * down to xQueueGenericSend, xSemaphoreCreateCounting to
 * xQueueCreateCountingSemaphore), so blob-supplied handles must carry an
 * explicit type tag or a semaphore give would be indistinguishable from a
 * queue send with a colliding index. The blob treats handles as opaque,
 * so the encoding is free for us to choose. */
const (
	handleTagQ = 0x10000000
	handleTagS = 0x20000000
	handleTagM = 0x30000000
	handleIdx  = 0x0FFFFFFF
	// handleTagMask extracts the handle-kind nibble. A tag test must
	// compare the whole nibble (h&handleTagMask == handleTagX): the mutex
	// tag 0x3 shares bits with the queue (0x1) and semaphore (0x2) tags,
	// so a bit test lets a foreign handle kind through (vQueueDelete on a
	// xQueueCreateMutex handle marked a queue dead).
	handleTagMask = 0xF0000000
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
	println("osal: qcreate h=", len(queues), "itemSize=", int(itemSize),
		"q=", int(uintptr(unsafe.Pointer(q))))
	return uintptr(len(queues)) | handleTagQ
}

func queueByHandle(h uintptr) *queue {
	queueMu.Lock()
	defer queueMu.Unlock()
	if h&handleTagMask != handleTagQ {
		return nil
	}
	h = h & handleIdx
	if h == 0 || int(h) > len(queues) || queueDead[h] {
		return nil
	}
	return queues[h-1]
}

func freeQueue(h uintptr) {
	if h&handleTagMask != handleTagQ {
		return
	}
	idx := h & handleIdx
	queueMu.Lock()
	defer queueMu.Unlock()
	queueDead[idx] = true
}

// queueSend copies one item to the back (front=false) or front and wakes a
// receiver. Returns false when the queue is full and the timeout expires.
// llgo_osal_cur_task_id reports the current fiber's task id to C probes.
//
//export llgo_osal_cur_task_id
func llgoOsalCurTaskID() int32 {
	return int32(curTaskValue())
}

var qsNullDrops uint32

func queueSend(h uintptr, item uintptr, tickMs uint32, front bool) bool {
	blkEnter("qsend")
	defer blkLeave("qsend")
	q := queueByHandle(h)
	if q == nil || item == 0 {
		return false
	}
	// Work-item NULL-fn filter: the blob's osi_thread_run dispatches the
	// first word of an 8-byte queue item as a function pointer. A zero
	// first word is an unregistered callback - dropping it here keeps the
	// radio task alive instead of trapping on a NULL jump in the dispatch
	// loop (B4-FAULT-REPORT round 12).
	if q.itemSize == 8 && *(*uint32)(unsafe.Pointer(item)) == 0 {
		qsNullDrops++
		return true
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
	if q == nil {
	}
	prev := curTaskValue()
	defer func() { slotSet(prev) }()
	// Ring-backed queues (every bluedroid queue: the eager C ring matches
	// the full queue depth) use the ring as the SINGLE storage both harts
	// consume. The former consumer-hart split - Go slice vs C ring by pin
	// state - strands items when the first receive pins the other hart
	// mid-fill: a CPU1 consumer reads the ring only, so the fill already
	// sitting in the slice becomes invisible to it (observed as an
	// HCI-command pool that ran empty at boot). Front-sends keep the slice:
	// the ring is FIFO-only, and every front-posted queue is CPU0-consumed.
	if cRingSizeHint(h) != 0 && !front {
		if cRingPut(h, unsafe.Pointer(item), 0) != 0 {
			qsAppends++
			return true
		}
		return false
	}
	buf := queueBufGet(q.itemSize)
	queueCopy(uintptr(unsafe0(buf)), item, uintptr(q.itemSize))
	hooks := s31OSALHooks{}
	budget := osal.StartWait(hooks, uint64(tickMs)*1000, tickMs == timeBlocking)
	for {
		q.mu.Lock()
		if len(q.items) < q.cap {
			if len(buf) != q.itemSize {
				println("osal: qsend BAD buf h=", int(h), "itemSize=", q.itemSize,
					"len=", len(buf), "cap=", cap(buf))
			}
			if front {
				q.items = append([][]byte{buf}, q.items...)
			} else {
				q.items = append(q.items, buf)
			}
			qsAppends++
			q.mu.Unlock()
			return true
		}
		q.mu.Unlock()
		if tickMs == 0 {
			return false
		}
		if budget.Expired(hooks) {
			return false
		}
		parkIdle()
		cgoCallbackWait()
	}
}

// queuePollSlice bounds one park while waiting for ISR-posted items (see
// the package comment).
const queuePollSlice = time.Millisecond

//go:linkname rtCgoCallbackStep runtime.rtCgoCallbackStep
func rtCgoCallbackStep() bool

//go:linkname rtCgoCallbackSleep runtime.rtCgoCallbackSleep
func rtCgoCallbackSleep(ns int64)

// cgoCallbackStep advances another runnable goroutine without publishing a
// stackless suspend frame. Blob callbacks enter Go synchronously through C
// frames that the stackless scheduler cannot resume, so the wait loops must
// step the scheduler rather than park on a Go timer.
func cgoCallbackStep() {
	if vendortask.Active() {
		vendortask.Yield()
		return
	}
	rtCgoCallbackStep()
}

func cgoCallbackWait() {
	if vendortask.Active() {
		vendortask.Sleep(int64(queuePollSlice))
		return
	}
	rtCgoCallbackStep()
}

// Queue item buffer free-list: bluedroid posts a message per stack event and
// the baremetal GC is non-moving - an alloc-per-send churns the heap into
// fragmented free runs until no contiguous run fits the next allocation. The
// buffers recycle per queue shape instead (itemSize is a small bounded set:
// 4/8/16/... bytes per bluedroid's work queues).
//
// Static free list instead of sync.Pool: pooled buffers kept coming back
// with zeroed slice headers (qrNilDrops), which silently drops blob events
// and leaves the blob's event loop reading stale queue slots. Every live
// buffer stays reachable from a global at all times here.
const queueBufSlots = 32

// One flat free list stored as parallel pointer/capacity arrays (slice
// headers do not survive the global-variable lowering): any queued buffer
// serves any request with a small enough itemSize.
var (
	queueBufMu    coopLock
	queueBufPtrs  [queueBufSlots]*byte
	queueBufCaps  [queueBufSlots]int
	queueBufLen   int
	queueBufAlloc int64
)

func queueBufGet(itemSize int) []byte {
	/* defensive: a corrupt/negative itemSize must not reach unsafe.Slice
	 * (panics kill the blob's task goroutines and hang bluedroid_init) */
	if itemSize <= 0 || itemSize > 256 {
		return make([]byte, 64)
	}
	queueBufMu.Lock()
	for i := 0; i < queueBufLen; i++ {
		if queueBufCaps[i] >= itemSize && queueBufPtrs[i] != nil {
			b := unsafe.Slice(queueBufPtrs[i], itemSize)
			queueBufLen--
			queueBufPtrs[i] = queueBufPtrs[queueBufLen]
			queueBufCaps[i] = queueBufCaps[queueBufLen]
			queueBufPtrs[queueBufLen] = nil
			queueBufMu.Unlock()
			return b
		}
	}
	queueBufMu.Unlock()
	queueBufAlloc++
	return make([]byte, itemSize)
}

func queueBufPut(b []byte) {
	if cap(b) == 0 {
		return
	}
	queueBufMu.Lock()
	if queueBufLen < queueBufSlots {
		queueBufPtrs[queueBufLen] = &b[0]
		queueBufCaps[queueBufLen] = cap(b)
		queueBufLen++
	}
	queueBufMu.Unlock()
}

// timerPollSlice bounds one park of the timer service goroutine.
const timerPollSlice = time.Millisecond

func queueRecv(h uintptr, item uintptr, tickMs uint32) bool {
	blkEnter("qrecv")
	defer blkLeave("qrecv")
	qrCount++
	if t := curTaskValue(); t != 0 && int(t) <= len(tasks) {
		tasks[t-1].recvs++
	}
	q := queueByHandle(h)
	if q == nil || item == 0 {
		return false
	}
	prev := curTaskValue()
	defer func() { slotSet(prev) }()
	hooks := s31OSALHooks{}
	budget := osal.StartWait(hooks, uint64(tickMs)*1000, tickMs == timeBlocking)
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
			q.mu.Unlock()
			// A nil or short buffer would send cMemmove (ROM memmove) to a
			// NULL source with the caller's stack as destination - the
			// 0x2f80d3fa load-fault family. Name the queue and drop instead.
			if len(buf) < q.itemSize {
				// Dropped: cMemmove to a NULL/short source would fault with
				// the caller's stack as destination. Counted, surfaced via
				// QueueStats.
				qrNilDrops++
				return false
			}
			queueCopy(item, uintptr(unsafe0(buf)), uintptr(q.itemSize))
			queueBufPut(buf)
			qrOK++
			qrSig = firstWord(item)
			qrLastQ = h
			return true
		}
		q.mu.Unlock()

		if tickMs == 0 {
			return false
		}
		if budget.Expired(hooks) {
			return false
		}
		// Zero-allocation sleep-poll (blob-task fiber - see semTake). The
		// wake channel stays for senders to close; receivers just poll.
		stuckNote(2, "qrecv", h, prev)
		cgoCallbackWait()
	}
}

func queueMsgWaiting(h uintptr) uint32 {
	// The C ring is the live storage for blob traffic; the Go-side items
	// slice only holds pre-migration leftovers, so report both.
	n := uint32(cRingCount(h))
	q := queueByHandle(h)
	if q == nil {
		return n
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	return n + uint32(len(q.items))
}

// ---------------------------------------------------------------------------
// event groups
// ---------------------------------------------------------------------------

var (
	egMu   coopLock
	egs    []*osal.EventGroup
	egDead = make(map[uintptr]bool, 64)
)

type s31OSALHooks struct{}

func (s31OSALHooks) NowUs() uint64 { return uint64(time.Now().UnixMicro()) }
func (s31OSALHooks) Yield() bool {
	// Match the old egWaitBits park: a bounded sleep lets the timer/other
	// fibers run without touching channels or Go timer objects.
	cgoCallbackWait()
	return true
}
func (s31OSALHooks) CurrentTask() osal.TaskID { return osal.TaskID(curTaskValue()) }

func allocEventGroup() uintptr {
	egMu.Lock()
	defer egMu.Unlock()
	egs = append(egs, &osal.EventGroup{})
	return uintptr(len(egs))
}

func egByHandle(h uintptr) *osal.EventGroup {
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
	return eg.SetBits(bits)
}

func egClearBits(h uintptr, bits uint32) uint32 {
	eg := egByHandle(h)
	if eg == nil {
		return 0
	}
	return eg.ClearBits(bits)
}

func egWaitBits(h uintptr, bitsToWait uint32, clear bool, all bool, tickMs uint32) uint32 {
	eg := egByHandle(h)
	if eg == nil {
		return 0
	}
	prev := curTaskValue()
	defer func() { slotSet(prev) }()
	forever := tickMs == timeBlocking
	var timeoutUs uint64
	if !forever {
		timeoutUs = uint64(tickMs) * 1000
	}
	got := eg.Wait(s31OSALHooks{}, bitsToWait, clear, all, timeoutUs, forever, tickMs != 0)
	// S31 historically returns the waited-bit subset (not the full mask) and
	// zero on timeout, unlike the C3 helper's full-snapshot return.
	if all {
		if got&bitsToWait == bitsToWait {
			return got & bitsToWait
		}
		return 0
	}
	if got&bitsToWait != 0 {
		return got & bitsToWait
	}
	return 0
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
	alloc    bool
	fn       uintptr
	arg      uintptr
	armed    bool
	deadline time.Time
	period   time.Duration
	repeat   bool
}

// The timer table lives in .bss (SRAM). PSRAM-resident timer state went
// stale during BT scan windows: timerArmUs's writes were invisible to the
// service goroutine's scans, so blob soft timers never fired and the
// controller's page scan (which depends on them) stayed dead. Slot 0 is
// reserved; handles are slot indexes.
var (
	timerTable    [64]timerState
	timerFree     [63]uintptr
	timerFreeN    int
	timerFreeInit bool
	timerTLock    coopLock
)

// Blocking-primitive accounting: which OSI calls go in but never come out.
var (
	blkMu  coopLock
	blkIn  = make(map[string]int, 32)
	blkOut = make(map[string]int, 32)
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
//go:linkname cSigHistGoDump C.llgo_osal_sig_hist_go_dump
func cSigHistGoDump() int32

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
	qmu   coopLock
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
	// Buffers popped from a queue whose length cannot satisfy the copy -
	// dropped (with a log line) instead of sending cMemmove to a NULL source.
	qrNilDrops uint32
	qrSig      uintptr
	qrLastQ    uintptr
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

// TaskStats prints one line per library task with its delay/recv call
// counts. A task whose body is running its poll loop shows both counters
// climbing; a task parked on a primitive it never wakes from shows zeros.
// SigHistDump prints the per-signal queue-recv histogram (see exported.go).
func SigHistDump() { cSigHistGoDump() }

func TaskStats() {
	taskMu.Lock()
	defer taskMu.Unlock()
	for _, t := range tasks {
		println("bt-raw: task id=", int(t.id), "name=", t.name,
			"delays=", int(t.delays), "recvs=", int(t.recvs))
	}
}

// TimerStats prints the timer callback count and worst-case lateness.
func TimerStats() {
	timerMu.Lock()
	armed := 0
	for _, t := range timers {
		if !t.dead && t.armed {
			armed++
		}
	}
	timerMu.Unlock()
	println("bt-raw: timer fires=", timerFireCount, "max_late_us=", int64(timerMaxLate/time.Microsecond),
		"loops=", int(tsvcLoops), "armed=", armed)
}

var (
	timerMu     coopLock
	timers      = map[uintptr]*timerState{}
	timerKicked atomic.Uint32
	timerRun    bool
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
		go func() {
			vendortask.Run(unsafe.Pointer(cTimerTaskFn), nil, 8192)
		}()
	}
	timerKicked.Store(1)
}

// cTimerTaskFn is the C trampoline that loops timerServiceIter on the
// stackful timer vendor task. The C blob timer callbacks must not run on a
// stackless Go goroutine: their OSAL waits can otherwise publish a suspend
// frame through a C frame the Go scheduler cannot resume.
//
//go:linkname cTimerTaskFn C.llgo_timer_task_fn
var cTimerTaskFn uintptr

// timerFireBuf and timerArmReq are scratch storage for the single timer
// service loop. Keeping them in globals avoids a per-iteration Go heap
// allocation: with the GC deferred during the radio session, an escaped
// arming record every millisecond exhausted the small S31 heap.
var timerFireBuf [64]timerState
var timerArmReq armReq

// timerService serially fires expired ets_timer callbacks in its own task
// context. Callbacks may arm/disarm/setfn timers (that is the ets_timer
// contract), which the single service goroutine serializes by construction.
//
//export llgo_timer_service_iter
func timerServiceIter() {
	tsvcLoops++
	now := time.Now()
	var next time.Time
	haveNext := false
	fire := timerFireBuf[:0]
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
	_ = timerLastDump
	for i := range fire {
		// Guard: a timer armed before its fn was registered (or a
		// handle the library never bound) fires with fn=0 - a wild
		// jump into unmapped memory. Drop and count instead.
		if fire[i].fn == 0 {
			timerNilFnCount++
			continue
		}
		// Latency accounting (unattended): how late the callback runs
		// relative to its deadline.
		late := now.Sub(fire[i].deadline)
		if late > timerMaxLate {
			timerMaxLate = late
		}
		timerFireCount++
		callVoidPtr(fire[i].fn, fire[i].arg)
	}

	// Drain CPU1-staged arm/stop requests (remote callout ring): the
	// controller arms its own callouts from hart 1 and must not enter
	// the Go timer registry from there.
	for {
		if cTimerArmPop(&timerArmReq) == 0 {
			break
		}
		req := timerArmReq
		if req.repeat < 0 {
			timerDisarm(req.h)
			continue
		}
		timerArmUs(req.h, req.us, req.repeat == 1)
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
	stuckNote(3, "timersvc", 0, 0)
	parkIdle()
	// Sleep-poll only. The runtime time.NewTimer/Stop/Reset machinery
	// races the runtime's own timer list across scheduling bubbles and
	// corrupts it (downstream: bogus timer wakes, "Stop called on
	// uninitialized Timer", garbage goroutines pushed into the run
	// queue). time.Sleep is tick-driven on baremetal and touches none
	// of that; the poll slice bounds timer latency instead of a
	// deadline-armed park.
	timerKicked.Store(0)
	if vendortask.Active() {
		vendortask.Sleep(int64(d))
	} else {
		time.Sleep(d)
	}
}

var armMsCount, armUsCount uint32

// tsvcLoops counts timerService scan passes; read via JTAG to tell a dead
// service goroutine (0) from one that runs but never fires (advancing).
var tsvcLoops uint32

var timerNilFnCount uint32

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

// authTimerStretch widens the blob's 1000 ms AUTH-state timer (cnx_auth_timeout)
// to 10 s. The auth response lands ~2.1 s after the auth frame - the very
// moment the unstretched timer expires - so the widened window separates a
// timing race from a real RX drop. Off by default.
var authTimerStretch bool

func AuthTimerStretchSet(on bool) { authTimerStretch = on }

func timerArm(h uintptr, ms uint32, repeat bool) {
	armMsCount++
	i := timerArmN % 8
	t := timerRecord(h)
	timerMu.Lock()
	fn := t.fn
	timerMu.Unlock()
	// full arm trace: the state-3 RX stop has no config write, so check
	// whether the blob arms any short timer/callback right after the
	// auth->assoc transition.
	if timerTrace {
		println("[tarm] ms=", int(ms), "fn=", int(fn), "rep=", repeat)
	}
	if ms == 1000 {
		if timerTrace {
			println("[tarm1000] h=", int(h), "fn=", int(fn))
		}
		if fn == assocTimeoutAddr {
			if timerTrace {
				println("[tarm1000] assoc timeout: stretch 1000->10000")
			}
			ms = 10000
		}
		if fn == authTimeoutAddr && authTimerStretch {
			if timerTrace {
				println("[tarm1000] auth timeout: stretch 1000->10000")
			}
			ms = 10000
		}
	}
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
	t := timerRecord(h)
	timerMu.Lock()
	t.fn, t.arg = fn, arg
	timerMu.Unlock()
}
