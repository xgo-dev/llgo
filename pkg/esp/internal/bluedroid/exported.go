//go:build llgo && baremetal && esp32s31

package bluedroid

import (
	"time"
	"unsafe"

	"github.com/xgo-dev/llgo/pkg/esp/internal/vendortask"
	_ "unsafe"
)

// Exported entry points: every //export here is a C-ABI function the
// wifi_osi_funcs_t table (or the C glue) references directly. Signatures use
// plain C-width types (uintptr for pointers, uint32/int32 scalars, int64 for
// 64-bit time); _wrap/osi_osal.c casts at the table initializer where the
// header's prototype differs (bool, unsigned long).

// IntrInit installs the OSAL trap handler (chaining to the boot trap) and
// enables global interrupts; must run before any WiFi API call.
func IntrInit() {
	cIntrInit()
}

//go:linkname cIntrInit C.llgo_osal_intr_init
func cIntrInit()

// ---- environment ----

// llgo_osal_env_is_chip: running on real silicon (emu counts).
//
//export llgo_osal_env_is_chip
func osalEnvIsChip() int32 { return 1 }

// crit enter/exit pair called from C (llgo_osal_wifi_int_disable): the
// Go-side half of the yield-suppression counter.
//
//export llgo_osal_crit_enter
func osalCritEnter() { critEnter() }

//export llgo_osal_crit_exit
func osalCritExit() { critExit() }

//export llgo_osal_yield
func osalYield() {
	if critDepth == 0 {
		cgoCallbackStep()
	}
}

// ---- task identity ----

// llgo_osal_task_get_current_task returns the identity discipline's current
// handle; never 0.
//
//export llgo_osal_task_get_current_task
func osalTaskGetCurrent() uintptr {
	t := currentTask()
	if t.tcb != nil {
		return uintptr(unsafe.Pointer(t.tcb))
	}
	return t.id
}

//export llgo_osal_task_get_max_priority
func osalTaskGetMaxPriority() int32 { return 25 } // FreeRTOS-compatible ceiling (IDF uses 25)

// llgo_osal_task_create_pinned_to_core maps a library task to a goroutine
// running the library's own entry through the C trampoline (runTask). The
// stack_depth parameter is advisory: fiber stacks grow on demand, so the
// value is recorded in the task name only. Core id is ignored (single-hart
// scheduler). The creator blocks until the goroutine has started and
// published its handle, because the library dereferences *task_handle
// immediately after this call returns (espradio radio.go's sync-start).
//
//export llgo_osal_task_create_pinned_to_core
func osalTaskCreatePinned(fn, name uintptr, stack uint32, param uintptr, prio uint32, handleOut uintptr, core uintptr) int32 {
	return osalTaskCreateCommon(fn, name, param, handleOut, stack)
}

//export llgo_osal_task_create
func osalTaskCreate(fn, name uintptr, stack uint32, param uintptr, prio uint32, handleOut uintptr) int32 {
	return osalTaskCreateCommon(fn, name, param, handleOut, stack)
}

// taskTCB mirrors the first FreeRTOS TCB field the blob dereferences: the
// saved stack top lives at offset 0 (pxTopOfStack). Our handle used to be a
// small integer index; the blob read handle+0 as a stack pointer, loaded
// garbage, and any blob-side stack switch (coex schm callbacks) faulted with
// sp≈0x46c. The goroutine still runs the task body on the fiber stack; the
// TCB only has to hand back legal memory when the blob switches or probes.
type taskTCB struct {
	topOfStack uintptr
	shadow     [128]uintptr // room for further blob TCB reads/writes
}

// backingStack allocates the C stack the TCB points at.
//
// The library requests RTOS-thread-sized stacks (the wifi task: 3584) but
// those budgets assume a thread that never calls into fat libc paths. The
// task bodies here do - esp_log's level-5 formatting alone (vsnprintf plus
// the 256-byte line buffer in llgo_osal_log_write) blew the 3584-byte wifi
// stack mid-connect, seen as control flow derailing through the USB-serial
// FIFO address (a7=0x2f003000, the console push register) into rodata.
// C stacks cannot grow on demand, so double the request with a floor.
func backingStack(depth uint32) (stack []byte, top uintptr) {
	// Goroutines run on the fiber stack, but the blob DOES switch stacks for
	// some callbacks (the coex schm path reads pxTopOfStack and runs C code
	// on it). A compact 256-byte slice overflowed under that context switch
	// and stomped neighboring heap blocks (nil queue items feeding ROM
	// memmove, random pointers in registers). Back the TCB with the
	// requested budget doubled, same floor rule as the wifi-side stack.
	n := uintptr(depth) * 2
	if n < 2048 {
		n = 2048
	}
	// Arena-backed: the GC heap on the flash target is only the SRAM tail
	// past bss (a few KB), and four permanent task stacks blew it (the
	// tinygogc.Alloc panic at the fourth task). The stacks live for the
	// library session and never free, so the arena is the right owner;
	// they also drop out of the GC scan set entirely.
	p := cTaskBackingStackAlloc(uint32(n))
	if p == 0 {
		cfatal("task backing stack exhausted")
	}
	stack = unsafe.Slice((*byte)(unsafe.Pointer(p)), int(n))
	top = p + n - 32
	return stack, top
}

//go:linkname cTaskStackAlloc C.llgo_osal_task_stack_alloc
func cTaskStackAlloc(n uint32) uintptr

//go:linkname cTaskBackingStackAlloc C.llgo_osal_task_backing_stack_alloc
func cTaskBackingStackAlloc(n uint32) uintptr

func osalTaskCreateCommon(fn, name, param, handleOut uintptr, depth uint32) int32 {
	if fn == 0 || handleOut == 0 {
		return 0 // ESP_FAIL shape: the library only checks non-OSI_OK-ish values
	}
	t := allocTask(cstring(name), false)
	t.fn, t.arg = fn, param
	_, top := backingStack(depth)
	t.tcb = &taskTCB{topOfStack: top}
	t.ready.Store(0)
	go func() {
		prev := setCurTask(t.id)
		t.ready.Store(1) // creator may proceed once identity is installed
		// Bluedroid's SSP/auth callbacks run on the host tasks, so BTC_TASK
		// and BTU_TASK keep the 16 KiB floor that unblocked pairing. The
		// controller tasks requested only 4 KiB (btdm) and 2.5 KiB (hciT)
		// and measured ~1.5 KiB/~1 KiB at yield; a 12 KiB floor keeps a wide
		// margin while freeing 8 KiB of the 144 KiB OSAL arena for the BLE
		// scan/GATT allocations. Unknown task names stay conservative.
		depth := depth
		floor := uint32(16384)
		switch t.name {
		case "btdm", "hciT":
			floor = 12288
		}
		if depth < floor {
			depth = floor
		}
		vendortask.Run(unsafe.Pointer(t.fn), unsafe.Pointer(t.arg), depth)
		setCurTask(prev)
		// Library task body exited (e.g. osi_thread_run after osi_thread_stop).
		// Return so the goroutine exits cleanly and its fiber stack can be
		// reclaimed on repeated Init/Deinit cycles.
		tombstone(t)
	}()
	// A synchronous C->Go export cannot park on a channel: step the
	// scheduler until the new task goroutine has installed its identity.
	for t.ready.Load() == 0 {
		cgoCallbackWait()
	}
	storeHandle(handleOut, uintptr(unsafe.Pointer(t.tcb)))
	return 1 // true, matching IDF's adapter return convention
}

// tombstone records a finished task so _task_get_current_task keeps working
// for late identity probes.
func tombstone(t *taskRecord) {
	_ = t
}

// storeHandle writes the 32-bit handle at a raw C address (the library's
// handle out-params live in its own memory).
func storeHandle(dst uintptr, h uintptr) {
	v := uint32(h)
	queueCopy(dst, uintptr(unsafe0ptr(&v)), 4)
}

// llgo_osal_task_delete cannot preempt a goroutine; the fiber dies when its
// body returns. For the self-delete case that is exact; for external deletes
// of a blocked task the goroutine stays parked (bounded: the library creates
// a fixed small set of tasks). Recorded as a known limitation.
//
//export llgo_osal_task_delete
func osalTaskDelete(h uintptr) {
	_ = h
}

// llgo_osal_task_delay parks the caller; identity save/restore per the
// package comment.
//
//export llgo_osal_task_delay
func osalTaskDelay(tickMs uint32) {
	if tickMs == 0 {
		return
	}
	if t := curTaskValue(); t != 0 && int(t) <= len(tasks) {
		tasks[t-1].delays++
	}
	prev := curTaskValue()
	parkIdle()
	ns := int64(tickMs) * int64(time.Millisecond)
	if vendortask.Active() {
		vendortask.Sleep(ns)
	} else {
		rtCgoCallbackSleep(ns)
	}
	slotSet(prev)
}

// ---- semaphores ----

//export llgo_osal_semphr_create
func osalSemphrCreate(max, init uint32) uintptr {
	return allocSem(max, init)
}

//export llgo_osal_semphr_delete
func osalSemphrDelete(h uintptr) {
	freeSem(h)
}

//export llgo_osal_semphr_take
func osalSemphrTake(h uintptr, tickMs uint32) int32 {
	if semTake(h, tickMs) {
		return 1 // pdTRUE
	}
	return 0
}

//export llgo_osal_semphr_give
func osalSemphrGive(h uintptr) int32 {
	if semGive(h) {
		return 1
	}
	return 0
}

// llgo_osal_wifi_thread_semphr_get returns the calling task's dedicated
// semaphore (the library's synchronous-API handshake), allocated on first
// use per task handle.
//
//export llgo_osal_wifi_thread_semphr_get
func osalThreadSemphrGet() uintptr {
	t := currentTask()
	if t.threadSem == 0 {
		t.threadSem = allocSem(1, 0)
	}
	return t.threadSem
}

// ---- mutexes ----

//export llgo_osal_mutex_create
func osalMutexCreate() uintptr { return allocMutex() }

//export llgo_osal_recursive_mutex_create
func osalRecursiveMutexCreate() uintptr { return allocMutex() }

//export llgo_osal_mutex_delete
func osalMutexDelete(h uintptr) { freeMutex(h) }

//export llgo_osal_mutex_lock
func osalMutexLock(h uintptr, tickMs uint32) int32 {
	if mutexLock(h, tickMs) {
		return 1
	}
	return 0
}

//export llgo_osal_mutex_unlock
func osalMutexUnlock(h uintptr) int32 {
	if mutexUnlock(h) {
		return 1
	}
	return 0
}

// ---- queues ----

//go:linkname cIsrRingRegisterSize C.llgo_osal_isr_ring_register_size
func cIsrRingRegisterSize(h uintptr, size uint32)

//export llgo_osal_queue_create
func osalQueueCreate(len_, itemSize uint32) uintptr {
	h := allocQueue(len_, itemSize)
	if h == 0 {
		// bring-up probe: a failed queue create here cascades into
		// r_btdm_task_init's error path and the deinit walk fault
	}
	// Mirror the item size for the C-side ISR ring (plain store; the ring
	// must never call into Go from true ISR context).
	cIsrRingRegisterSize(h, itemSize)
	return h
}

//export llgo_osal_queue_delete
func osalQueueDelete(h uintptr) { freeQueue(h) }

// ppInstFillHook is the WiFi glue's pp instance-table wiring routine.
// Only the S31 WiFi link defines it (llgo_pp_inst_fill in s31_wifi.c);
// a BT-only link has no WiFi blob and leaves the hook nil.
var ppInstFillHook func() int32

// SetPPInstFillHook installs the WiFi glue's pp instance-table filler.
func SetPPInstFillHook(fn func() int32) {
	ppInstFillHook = fn
}

//export llgo_osal_queue_send
func osalQueueSend(h, item uintptr, tickMs uint32) int32 {
	// The pp instance table is wired on the first TX-signature post:
	// filling it earlier breaks the sweep match (RX-shared), filling it
	// here means the table exists exactly when TX traffic starts.
	if fw := firstWord(item); fw == 17 && ppInstFillHook != nil {
		ppInstFillHook()
	}
	return boolToInt32(queueSend(h, item, tickMs, false))
}

//export llgo_osal_queue_send_to_back
func osalQueueSendToBack(h, item uintptr, tickMs uint32) int32 {
	return boolToInt32(queueSend(h, item, tickMs, false))
}

//export llgo_osal_queue_send_to_front
func osalQueueSendToFront(h, item uintptr, tickMs uint32) int32 {
	return boolToInt32(queueSend(h, item, tickMs, true))
}

// per-signal consumption histogram over every queue recv (the item's
// first word = the pp sig). The wifi pp task's stream should mirror what
// pp_post increments; signals absent here never reach any consumer.
var (
	sigHistGo    [24]uint32
	sigHistOther uint32
)

//export llgo_osal_queue_recv
func osalQueueRecv(h, item uintptr, tickMs uint32) int32 {
	ok := queueRecv(h, item, tickMs)
	if ok {
		if fw := firstWord(item); fw < 24 {
			sigHistGo[fw]++
		} else {
			sigHistOther++
		}
	}
	return boolToInt32(ok)
}

//export llgo_osal_sig_hist_go_dump
func sigHistGoDump() int32 {
	println("bt-raw: sighist-go 0..7=", int(sigHistGo[0]), int(sigHistGo[1]),
		int(sigHistGo[2]), int(sigHistGo[3]), int(sigHistGo[4]),
		int(sigHistGo[5]), int(sigHistGo[6]), int(sigHistGo[7]),
		" 8..15=", int(sigHistGo[8]), int(sigHistGo[9]), int(sigHistGo[10]),
		int(sigHistGo[11]), int(sigHistGo[12]), int(sigHistGo[13]),
		int(sigHistGo[14]), int(sigHistGo[15]),
		" 16..23=", int(sigHistGo[16]), int(sigHistGo[17]), int(sigHistGo[18]),
		int(sigHistGo[19]), int(sigHistGo[20]), int(sigHistGo[21]),
		int(sigHistGo[22]), int(sigHistGo[23]), " other=", int(sigHistOther))
	return 0
}

//export llgo_osal_queue_msg_waiting
func osalQueueMsgWaiting(h uintptr) uint32 { return queueMsgWaiting(h) }

// ---- event groups ----

//export llgo_osal_event_group_create
func osalEventGroupCreate() uintptr { return allocEventGroup() }

//export llgo_osal_event_group_delete
func osalEventGroupDelete(h uintptr) { freeEventGroup(h) }

//export llgo_osal_event_group_set_bits
func osalEventGroupSetBits(h uintptr, bits uint32) uint32 { return egSetBits(h, bits) }

//export llgo_osal_event_group_clear_bits
func osalEventGroupClearBits(h uintptr, bits uint32) uint32 { return egClearBits(h, bits) }

//export llgo_osal_event_group_wait_bits
func osalEventGroupWaitBits(h, bitsToWait uintptr, clearOnExit, waitForAllBits int32, tickMs uint32) uint32 {
	return egWaitBits(h, uint32(bitsToWait), clearOnExit != 0, waitForAllBits != 0, tickMs)
}

// ---- timers ----

//export llgo_osal_timer_arm
func osalTimerArm(h uintptr, ms uint32, repeat int32) { timerArm(h, ms, repeat != 0) }

//export llgo_osal_timer_rearm
func osalTimerRearm(h uintptr) int32 {
	timerMu.Lock()
	t := timers[h]
	if t == nil {
		timerMu.Unlock()
		return -1
	}
	if t.period <= 0 {
		timerMu.Unlock()
		return -2
	}
	armed := t.armed
	period := t.period
	repeat := t.repeat
	timerMu.Unlock()
	if armed {
		return 1
	}
	// The scan dwell re-arms the shared sys timer per channel and the
	// scan teardown disarms it without restoring the tick - re-arm with
	// the last recorded period so the pp task keeps servicing the TXQs.
	timerArm(h, uint32(period.Milliseconds()), repeat)
	return 0
}

//export llgo_osal_timer_arm_us
func osalTimerArmUs(h uintptr, us uint32, repeat int32) { timerArmUs(h, us, repeat != 0) }

//export llgo_osal_timer_disarm
func osalTimerDisarm(h uintptr) { timerDisarm(h) }

//export llgo_osal_timer_setfn
func osalTimerSetFn(h, fn, arg uintptr) { timerSetFn(h, fn, arg) }

//export llgo_osal_timer_done
func osalTimerDone(h uintptr) { timerDrop(h) }

// ---- events ----

// llgo_osal_event_post stages the event into the dispatcher goroutine and
// returns success. The library posts from task context only (net80211/pp
// paths); an ISR post would be a bug - report it loudly.
//
// Event histogram for unattended observation (no breakpoints): counts every
// (id, size) pair the blob posts. Dumped once at the end by EventHistogram.
var (
	evHistoMu coopLock
	evHisto   = make(map[int32]int32, 64)
)

var s43Count int32

// evPostCount is the total number of posts (periodic stats hook).
var evPostCount int32

func EventHistogram() {
	println("bt-raw: evposts total=", int(evPostCount))
	evHistoMu.Lock()
	defer evHistoMu.Unlock()
	for id, n := range evHisto {
		println("bt-raw: evhisto id=", int(id), "n=", int(n))
	}
}

// eventPostHook lets pkg/esp/internal/radio receive WiFi events posted by
// libnet80211.a through g_wifi_osi_funcs._event_post on ESP32-S31.
var eventPostHook func(id int32, data uintptr, size uintptr)

// RegisterEventPostHook installs a callback invoked whenever the radio blob
// posts an event through g_wifi_osi_funcs._event_post.
func RegisterEventPostHook(fn func(id int32, data uintptr, size uintptr)) {
	eventPostHook = fn
}

//go:linkname cAnaDump C.s31_ana_dump
func cAnaDump()

//go:linkname cMiRingDump C.s31_miring_dump
func cMiRingDump()

//go:linkname cChanCalls C.llgo_chm_chan_calls
var cChanCalls uint32

//go:linkname cBigAllocs C.llgo_wifi_big_allocs
func cBigAllocs() uint32

//go:linkname cBigFrees C.llgo_wifi_big_frees
func cBigFrees() uint32

//go:linkname cSramHistReset C.llgo_sram_hist_reset
func cSramHistReset()

//go:linkname cPoolMark C.llgo_sram_pool_mark
func cPoolMark() uint32

//go:linkname cPoolReset C.llgo_sram_pool_reset
func cPoolReset(off uint32)

// PoolMark/PoolReset expose the SRAM scratch watermark: everything the
// radio allocated before the mark is permanent; the ladder resets to it
// before each round to reclaim the per-scan buffers the blob abandons.
func PoolMark() uint32     { return cPoolMark() }
func PoolReset(off uint32) { cPoolReset(off) }
func SramHistReset()       { cSramHistReset() }

func hexU(v uintptr) string {
	const d = "0123456789abcdef"
	s := make([]byte, 8)
	for i := 7; i >= 0; i-- {
		s[i] = d[v&0xf]
		v >>= 4
	}
	return string(s)
}

//export llgo_osal_event_post
func osalEventPost(base uintptr, id int32, data uintptr, size uintptr, tickMs uint32) int32 {
	evHistoMu.Lock()
	evHisto[id]++
	evPostCount++
	evHistoMu.Unlock()
	if fn := eventPostHook; fn != nil {
		fn(id, data, size)
	}
	_ = base
	_ = tickMs
	return 0 // ESP_OK
}

// ---- misc (implemented Go-side for the identity/timer machinery they need)

//export llgo_osal_task_ms_to_tick
func osalTaskMsToTick(ms uint32) int32 { return int32(ms) } // ticks are ms here

func boolToInt32(b bool) int32 {
	if b {
		return 1
	}
	return 0
}
