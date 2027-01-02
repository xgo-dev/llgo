//go:build llgo && baremetal && (esp32c3flash || esp32s3)

package radio

import (
	"runtime"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/xgo-dev/llgo/pkg/esp/internal/radio/semantics/osal"
	"github.com/xgo-dev/llgo/pkg/esp/internal/vendortask"
	"github.com/xgo-dev/llgo/pkg/esp/pm"
)

const (
	wifiCPUInterrupt      = 1
	ticksPerSecond        = 16_000_000
	osiTimeBlocking       = 0xFFFFFFFF
	schedTickerMs         = 2
	drainCap              = 4
	timerFirePerRound     = 8
	defaultKickThrottleUs = 1000
	mutexLockTimeoutUs    = 250_000
)

// Vendor C calls these Go exports synchronously, so they must not publish a
// stackless suspFrame; the runtime helpers advance the scheduler instead.
//
//go:linkname rtCgoCallbackStep runtime.rtCgoCallbackStep
func rtCgoCallbackStep() bool

//go:linkname rtCgoCallbackSleep runtime.rtCgoCallbackSleep
func rtCgoCallbackSleep(ns int64)

//go:linkname rtMarkVendorProxy runtime.rtMarkVendorProxy
func rtMarkVendorProxy()

var (
	schedStarted    bool
	wifiInitDone    atomic.Uint32
	btSchedEnabled  atomic.Uint32
	schedInProgress atomic.Uint32
	schedPasses     atomic.Uint32

	lastKickUs uint64

	wifiIntsOff   uint32
	wifiIntsSaved uint32
)

func timeUsNow() uint64 {
	return uint64(time.Now().UnixMicro())
}

type c3OSALHooks struct{}

func (c3OSALHooks) NowUs() uint64 { return timeUsNow() }
func (c3OSALHooks) Yield() bool   { return safeGosched() }
func (c3OSALHooks) CurrentTask() osal.TaskID {
	return osal.TaskID(uintptr(unsafe.Pointer(cCurrentTask())))
}

func ticksToMicroseconds(ticks uint32) uint64 {
	return uint64(ticks) * 1_000_000 / ticksPerSecond
}

func startSchedTicker() {
	schedStarted = true
	go func() {
		// The radio pump is part of the vendor wait progress: nested C->Go
		// callback steps must be able to run it (drain ISR/event/timer work)
		// without running ordinary handler goroutines on the outer stack.
		rtMarkVendorProxy()
		for {
			waitSchedKick()
			schedOnce()
			runtime.Gosched()
		}
	}()
}

// targetStartScheduler starts the C3/S3 cooperative scheduler once. The
// shared scheduler contract calls this from targetPreInit and the BLE-only
// pump startup; S31's implementation is a no-op because Bluedroid's timer
// service drives its OSAL work.
func targetStartScheduler() {
	if !schedStarted {
		startSchedTicker()
	}
}

// targetDrainISR moves C3/S3 ISR-ring entries into the C queue. The caller
// (schedOnce) already holds the scheduler interrupt mask; ISRs only post into
// the C ring and never enter Go.
func targetDrainISR() {
	for cISRRingTail() != cISRRingHead() {
		idx := cISRRingTail()
		q := cISRRingEntryQueue(idx)
		item := cISRRingEntryItem(idx)
		cQueueSend(q, item, 0)
		cISRRingAdvanceTail()
	}
}

func targetPumpSched() {
	if !schedOnce() {
		runtime.Gosched()
	}
}

// waitSchedKick waits up to schedTickerMs (2 ms) or wakes when a throttled
// yield sets the kick flag. No Go channel ops are ever touched from ISR
// context. The wait sleeps in short chunks instead of spinning with
// Gosched: sleeping parks this goroutine so the baremetal scheduler can
// reach its WFI idle wait between pumps, while the chunk bound keeps the
// kick response under ~0.5 ms.
//
// While automatic light sleep is enabled the pump uses a longer bound: a
// pending 0.5 ms timer keeps the scheduler's earliest deadline below the
// runtime's 2 ms light-sleep threshold, so the idle park would never sleep.
// The 4 ms slice lets the idle park enter light sleep and still bounds the
// kick/ISR response.
func waitSchedKick() {
	kickPollUs := uint64(500)
	tickerUs := uint64(schedTickerMs * 1000)
	if pm.GetStats().LightSleep {
		kickPollUs = 4000
		tickerUs = 10000
	}
	deadline := timeUsNow() + tickerUs
	for {
		if cTakeKick() != 0 {
			return
		}
		now := timeUsNow()
		if now >= deadline {
			return
		}
		rem := deadline - now
		if rem > kickPollUs {
			rem = kickPollUs
		}
		time.Sleep(time.Duration(rem) * time.Microsecond)
	}
}

func kickSchedThrottled() {
	if cInHWISR() {
		cSetKick()
		return
	}
	now := timeUsNow()
	if now-lastKickUs < defaultKickThrottleUs {
		return
	}
	lastKickUs = now
	cSetKick()
}

func schedOnce() bool {
	if !schedInProgress.CompareAndSwap(0, 1) {
		return false
	}

	cSnapshotIntEnable()
	cIntsOff(1 << wifiCPUInterrupt)
	cRestoreRomPtrs()

	if wifiInitDone.Load() != 0 || btSchedEnabled.Load() != 0 {
		cCallWiFiISR()
	}
	drainISR()

	for range drainCap {
		if cEventLoopRunOnce() == 0 {
			break
		}
	}
	for range drainCap {
		if cTimerPollDue(timerFirePerRound) == 0 {
			break
		}
	}
	for range drainCap {
		if cESPTimerPollDue(timerFirePerRound) == 0 {
			break
		}
	}

	cRestoreRomPtrs()
	cWiFiUnmask()

	schedPasses.Add(1)
	schedInProgress.Store(0)
	return true
}

// stepScheduler advances the scheduler without running arbitrary Go code on
// a vendor C stack. On a vendor stack it yields through the stackful context;
// otherwise it takes one synchronous C->Go callback step.
func stepScheduler() {
	if vendortask.Active() {
		vendortask.Yield()
		return
	}
	rtCgoCallbackStep()
}

//export espradio_pump_sched_once
func espradio_pump_sched_once() {
	if cInHWISR() {
		cSetKick()
		return
	}
	if !schedOnce() {
		stepScheduler()
	}
}

// espradio_bt_sched_start starts the cooperative scheduler pump for a BLE-only
// firmware.  The S3 BT controller has no hardware interrupt dispatch, so its
// ISR handlers run from the same slot pump (espradio_call_wifi_isr) that the
// scheduler ticker drives; without WiFi the ticker would never start.
//
//export espradio_bt_sched_start
func espradio_bt_sched_start() {
	startScheduler()
	btSchedEnabled.Store(1)
}

//export espradio_panic
func espradio_panic(msg *byte) {
	if msg != nil {
		cPuts(msg)
	}
	panic("espradio fatal")
}

//export espradio_log_timestamp
func espradio_log_timestamp() uint32 {
	return uint32(time.Now().UnixMilli())
}

//export espradio_time_us_now
func espradio_time_us_now() uint64 {
	return timeUsNow()
}

//export espradio_task_create_pinned_to_core
func espradio_task_create_pinned_to_core(taskFunc unsafe.Pointer, name *byte, stackDepth uint32, param unsafe.Pointer, prio uint32, taskHandle *unsafe.Pointer, coreID uint32) int32 {
	if cInHWISR() {
		return 0
	}
	var ready atomic.Uint32
	start := make(chan struct{})
	go func() {
		if taskHandle != nil {
			*taskHandle = cCurrentTask()
		}
		ready.Store(1)
		// Park at the ready boundary so task_create returns its handle before
		// the vendor C task starts running on its own stack.
		<-start
		if vendortask.Supported() {
			vendortask.Run(taskFunc, param, stackDepth)
		} else {
			cRunTask(taskFunc, param)
		}
	}()
	for ready.Load() == 0 {
		stepScheduler()
	}
	close(start)
	return 1
}

//export espradio_task_delete
func espradio_task_delete(taskHandle unsafe.Pointer) {
	releaseThreadSem(taskHandle)
}

//export espradio_task_get_current_task
func espradio_task_get_current_task() unsafe.Pointer {
	return cCurrentTask()
}

func safeGosched() bool {
	if wifiIntsOff > 0 || cInHWISR() {
		return false
	}
	if vendortask.Active() {
		return vendortask.Yield()
	}
	rtCgoCallbackStep()
	return true
}

//export espradio_task_yield_go
func espradio_task_yield_go() {
	if cInHWISR() {
		cSetKick()
		return
	}
	kickSchedThrottled()
	if vendortask.Active() {
		vendortask.Yield()
		return
	}
	rtCgoCallbackStep()
}

//export espradio_task_delay
func espradio_task_delay(ticks uint32) {
	if cInHWISR() {
		return
	}
	const ticksPerMs = ticksPerSecond / 1000
	ms := (uint64(ticks) + ticksPerMs - 1) / ticksPerMs
	d := int64(ms) * int64(time.Millisecond)
	if vendortask.Sleep(d) {
		return
	}
	rtCgoCallbackSleep(d)
}

//export espradio_task_ms_to_tick
func espradio_task_ms_to_tick(ms uint32) int32 {
	v := uint64(ms) * uint64(ticksPerSecond/1000)
	if v > 0x7fffffff {
		v = 0x7fffffff
	}
	return int32(v)
}

//export espradio_wifi_int_disable
func espradio_wifi_int_disable(mux unsafe.Pointer) uint32 {
	s := cIntDisable()
	if wifiIntsOff == 0 {
		wifiIntsSaved = s
	}
	wifiIntsOff++
	return s
}

//export espradio_wifi_int_restore
func espradio_wifi_int_restore(mux unsafe.Pointer, tmp uint32) {
	if wifiIntsOff == 0 {
		return
	}
	wifiIntsOff--
	if wifiIntsOff == 0 {
		cIntRestore(wifiIntsSaved)
	}
}

// ─── Spin lock / Mutex ───────────────────────────────────────────────────────

var fakeSpinLock uint8

//export espradio_spin_lock_create
func espradio_spin_lock_create() unsafe.Pointer {
	return unsafe.Pointer(&fakeSpinLock)
}

//export espradio_spin_lock_delete
func espradio_spin_lock_delete(lock unsafe.Pointer) {}

var (
	mutexes    [24]osal.Mutex
	mutexInUse [24]atomic.Uint32
)

//export espradio_recursive_mutex_create
func espradio_recursive_mutex_create() unsafe.Pointer {
	for i := range mutexes {
		if mutexInUse[i].CompareAndSwap(0, 1) {
			mutexes[i].Init()
			return unsafe.Pointer(&mutexes[i])
		}
	}
	panic("espradio: too many mutexes")
}

//export espradio_mutex_delete
func espradio_mutex_delete(cmut unsafe.Pointer) {
	if cmut == nil {
		return
	}
	mut := (*osal.Mutex)(cmut)
	mut.Delete()
	for i := range mutexes {
		if mut == &mutexes[i] {
			mutexInUse[i].Store(0)
			return
		}
	}
}

//export espradio_mutex_lock
func espradio_mutex_lock(cmut unsafe.Pointer) int32 {
	if cmut == nil {
		return 0
	}
	mut := (*osal.Mutex)(cmut)
	if mut.Lock(c3OSALHooks{}, mutexLockTimeoutUs) {
		return 1
	}
	return 0
}

//export espradio_mutex_unlock
func espradio_mutex_unlock(cmut unsafe.Pointer) int32 {
	if cmut == nil {
		return 0
	}
	mut := (*osal.Mutex)(cmut)
	if mut.Unlock(c3OSALHooks{}) {
		return 1
	}
	return 0
}

// ─── Event groups ────────────────────────────────────────────────────────────

var (
	eventGroups     [8]osal.EventGroup
	eventGroupInUse [8]atomic.Uint32
)

//export espradio_event_group_create
func espradio_event_group_create() unsafe.Pointer {
	for i := range eventGroups {
		if eventGroupInUse[i].CompareAndSwap(0, 1) {
			eventGroups[i].Init()
			return unsafe.Pointer(&eventGroups[i])
		}
	}
	panic("espradio: too many event groups")
}

//export espradio_event_group_delete
func espradio_event_group_delete(ptr unsafe.Pointer) {
	if ptr == nil {
		return
	}
	eg := (*osal.EventGroup)(ptr)
	eg.Delete()
	for i := range eventGroups {
		if eg == &eventGroups[i] {
			eventGroupInUse[i].Store(0)
			return
		}
	}
}

//export espradio_event_group_set_bits
func espradio_event_group_set_bits(ptr unsafe.Pointer, bits uint32) uint32 {
	return (*osal.EventGroup)(ptr).SetBits(bits)
}

//export espradio_event_group_clear_bits
func espradio_event_group_clear_bits(ptr unsafe.Pointer, bits uint32) uint32 {
	return (*osal.EventGroup)(ptr).ClearBits(bits)
}

//export espradio_event_group_wait_bits
func espradio_event_group_wait_bits(ptr unsafe.Pointer, bitsToWaitFor uint32, clearOnExit int32, waitForAllBits int32, blockTimeTick uint32) uint32 {
	eg := (*osal.EventGroup)(ptr)
	forever := blockTimeTick == osiTimeBlocking
	var timeoutUs uint64
	if !forever {
		timeoutUs = ticksToMicroseconds(blockTimeTick)
	}
	return eg.Wait(c3OSALHooks{}, bitsToWaitFor, clearOnExit != 0, waitForAllBits != 0, timeoutUs, forever, blockTimeTick != 0)
}

// ─── Semaphores ──────────────────────────────────────────────────────────────

type threadSemSlot struct {
	task unsafe.Pointer
	sem  osal.Semaphore
	used bool
}

var (
	semaphores      [64]osal.Semaphore
	semaphoreInUse  [64]atomic.Uint32
	threadSemMu     sync.Mutex
	threadSemSlots  [16]threadSemSlot
	wifiThreadSemFB osal.Semaphore
)

//export espradio_semphr_create
func espradio_semphr_create(maxCount, initCount uint32) unsafe.Pointer {
	if maxCount == 0 {
		maxCount = 1
	}
	if initCount > maxCount {
		initCount = maxCount
	}
	for i := range semaphores {
		if semaphoreInUse[i].CompareAndSwap(0, 1) {
			semaphores[i].Init(maxCount, initCount)
			return unsafe.Pointer(&semaphores[i])
		}
	}
	return nil
}

//export espradio_semphr_take
func espradio_semphr_take(semphr unsafe.Pointer, blockTimeTick uint32) int32 {
	if semphr == nil {
		return 0
	}
	sem := (*osal.Semaphore)(semphr)
	forever := blockTimeTick == osiTimeBlocking
	var timeoutUs uint64
	if !forever {
		timeoutUs = ticksToMicroseconds(blockTimeTick)
	}
	if sem.Take(c3OSALHooks{}, timeoutUs, forever, blockTimeTick != 0) {
		return 1
	}
	return 0
}

//export espradio_semphr_give
func espradio_semphr_give(semphr unsafe.Pointer) int32 {
	if semphr == nil {
		return 0
	}
	if (*osal.Semaphore)(semphr).Give() {
		return 1
	}
	return 0
}

//export espradio_semphr_delete
func espradio_semphr_delete(semphr unsafe.Pointer) {
	if semphr == nil {
		return
	}
	sem := (*osal.Semaphore)(semphr)
	sem.Delete()
	for i := range semaphores {
		if sem == &semaphores[i] {
			semaphoreInUse[i].Store(0)
			return
		}
	}
}

//export espradio_wifi_thread_semphr_get
func espradio_wifi_thread_semphr_get() unsafe.Pointer {
	task := cCurrentTask()
	if task == nil {
		return unsafe.Pointer(&wifiThreadSemFB)
	}
	threadSemMu.Lock()
	defer threadSemMu.Unlock()
	for i := range threadSemSlots {
		if threadSemSlots[i].used && threadSemSlots[i].task == task {
			return unsafe.Pointer(&threadSemSlots[i].sem)
		}
	}
	for i := range threadSemSlots {
		if !threadSemSlots[i].used {
			threadSemSlots[i].used = true
			threadSemSlots[i].task = task
			threadSemSlots[i].sem.InitUnbounded(0)
			return unsafe.Pointer(&threadSemSlots[i].sem)
		}
	}
	return unsafe.Pointer(&wifiThreadSemFB)
}

func releaseThreadSem(task unsafe.Pointer) {
	if task == nil {
		return
	}
	threadSemMu.Lock()
	defer threadSemMu.Unlock()
	for i := range threadSemSlots {
		if threadSemSlots[i].used && threadSemSlots[i].task == task {
			threadSemSlots[i].used = false
			threadSemSlots[i].task = nil
			threadSemSlots[i].sem.InitUnbounded(0)
			return
		}
	}
}
