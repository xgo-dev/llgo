//go:build llgo && baremetal && (esp32c3flash || esp32s3)

package radio

import (
	"runtime"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"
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

func ticksToMicroseconds(ticks uint32) uint64 {
	return uint64(ticks) * 1_000_000 / ticksPerSecond
}

func startSchedTicker() {
	schedStarted = true
	go func() {
		for {
			waitSchedKick()
			schedOnce()
			runtime.Gosched()
		}
	}()
}

// waitSchedKick waits up to schedTickerMs (2 ms) or wakes when a throttled
// yield sets the kick flag. No Go channel ops are ever touched from ISR
// context. The wait sleeps in short chunks instead of spinning with
// Gosched: sleeping parks this goroutine so the baremetal scheduler can
// reach its WFI idle wait between pumps, while the chunk bound keeps the
// kick response under ~0.5 ms.
func waitSchedKick() {
	const kickPollUs = 500
	deadline := timeUsNow() + schedTickerMs*1000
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

	for cISRRingTail() != cISRRingHead() {
		idx := cISRRingTail()
		q := cISRRingEntryQueue(idx)
		item := cISRRingEntryItem(idx)
		cQueueSend(q, item, 0)
		cISRRingAdvanceTail()
	}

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

func pumpSched() {
	if !schedOnce() {
		runtime.Gosched()
	}
}

//export espradio_pump_sched_once
func espradio_pump_sched_once() {
	pumpSched()
}

// espradio_bt_sched_start starts the cooperative scheduler pump for a BLE-only
// firmware.  The S3 BT controller has no hardware interrupt dispatch, so its
// ISR handlers run from the same slot pump (espradio_call_wifi_isr) that the
// scheduler ticker drives; without WiFi the ticker would never start.
//
//export espradio_bt_sched_start
func espradio_bt_sched_start() {
	if !schedStarted {
		startSchedTicker()
	}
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
	var ready atomic.Uint32
	go func() {
		if taskHandle != nil {
			*taskHandle = cCurrentTask()
		}
		ready.Store(1)
		cRunTask(taskFunc, param)
	}()
	for ready.Load() == 0 {
		runtime.Gosched()
	}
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
	runtime.Gosched()
	return true
}

//export espradio_task_yield_go
func espradio_task_yield_go() {
	kickSchedThrottled()
	runtime.Gosched()
}

//export espradio_task_delay
func espradio_task_delay(ticks uint32) {
	const ticksPerMs = ticksPerSecond / 1000
	ms := (ticks + ticksPerMs - 1) / ticksPerMs
	time.Sleep(time.Duration(ms) * time.Millisecond)
}

//export espradio_task_ms_to_tick
func espradio_task_ms_to_tick(ms uint32) int32 {
	return int32(ms * (ticksPerSecond / 1000))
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

type recursiveMutex struct {
	state sync.Mutex
	owner unsafe.Pointer
	count uint32
}

var (
	mutexes    [24]recursiveMutex
	mutexInUse [24]atomic.Uint32
)

//export espradio_recursive_mutex_create
func espradio_recursive_mutex_create() unsafe.Pointer {
	for i := range mutexes {
		if mutexInUse[i].CompareAndSwap(0, 1) {
			return unsafe.Pointer(&mutexes[i])
		}
	}
	panic("espradio: too many mutexes")
}

//export espradio_mutex_delete
func espradio_mutex_delete(cmut unsafe.Pointer) {
	mut := (*recursiveMutex)(cmut)
	mut.state.Lock()
	mut.owner = nil
	mut.count = 0
	mut.state.Unlock()
	for i := range mutexes {
		if mut == &mutexes[i] {
			mutexInUse[i].Store(0)
			return
		}
	}
}

//export espradio_mutex_lock
func espradio_mutex_lock(cmut unsafe.Pointer) int32 {
	mut := (*recursiveMutex)(cmut)
	me := cCurrentTask()
	startUs := timeUsNow()
	for {
		mut.state.Lock()
		if mut.count == 0 || mut.owner == me {
			mut.owner = me
			mut.count++
			mut.state.Unlock()
			return 1
		}
		mut.state.Unlock()
		if !safeGosched() {
			return 0
		}
		if timeUsNow()-startUs >= mutexLockTimeoutUs {
			return 0
		}
	}
}

//export espradio_mutex_unlock
func espradio_mutex_unlock(cmut unsafe.Pointer) int32 {
	mut := (*recursiveMutex)(cmut)
	me := cCurrentTask()
	mut.state.Lock()
	if mut.count > 0 && mut.owner == me {
		mut.count--
		if mut.count == 0 {
			mut.owner = nil
		}
		mut.state.Unlock()
		return 1
	}
	mut.state.Unlock()
	return 0
}

// ─── Event groups ────────────────────────────────────────────────────────────

type eventGroup struct {
	mu   sync.Mutex
	bits uint32
}

var (
	eventGroups     [8]eventGroup
	eventGroupInUse [8]atomic.Uint32
)

//export espradio_event_group_create
func espradio_event_group_create() unsafe.Pointer {
	for i := range eventGroups {
		if eventGroupInUse[i].CompareAndSwap(0, 1) {
			eventGroups[i].bits = 0
			return unsafe.Pointer(&eventGroups[i])
		}
	}
	panic("espradio: too many event groups")
}

//export espradio_event_group_delete
func espradio_event_group_delete(ptr unsafe.Pointer) {
	eg := (*eventGroup)(ptr)
	eg.mu.Lock()
	eg.bits = 0
	eg.mu.Unlock()
	for i := range eventGroups {
		if eg == &eventGroups[i] {
			eventGroupInUse[i].Store(0)
			return
		}
	}
}

//export espradio_event_group_set_bits
func espradio_event_group_set_bits(ptr unsafe.Pointer, bits uint32) uint32 {
	eg := (*eventGroup)(ptr)
	eg.mu.Lock()
	eg.bits |= bits
	cur := eg.bits
	eg.mu.Unlock()
	return cur
}

//export espradio_event_group_clear_bits
func espradio_event_group_clear_bits(ptr unsafe.Pointer, bits uint32) uint32 {
	eg := (*eventGroup)(ptr)
	eg.mu.Lock()
	eg.bits &^= bits
	cur := eg.bits
	eg.mu.Unlock()
	return cur
}

//export espradio_event_group_wait_bits
func espradio_event_group_wait_bits(ptr unsafe.Pointer, bitsToWaitFor uint32, clearOnExit int32, waitForAllBits int32, blockTimeTick uint32) uint32 {
	eg := (*eventGroup)(ptr)
	forever := blockTimeTick == osiTimeBlocking
	startUs := timeUsNow()
	var timeoutUs uint64
	if !forever {
		timeoutUs = ticksToMicroseconds(blockTimeTick)
	}
	for {
		eg.mu.Lock()
		snapshot := eg.bits
		var ok bool
		if waitForAllBits != 0 {
			ok = snapshot&bitsToWaitFor == bitsToWaitFor
		} else {
			ok = snapshot&bitsToWaitFor != 0
		}
		if ok {
			if clearOnExit != 0 {
				eg.bits &^= bitsToWaitFor
			}
			eg.mu.Unlock()
			return snapshot
		}
		eg.mu.Unlock()
		if blockTimeTick == 0 || (!forever && timeUsNow()-startUs >= timeoutUs) {
			return snapshot
		}
		if !safeGosched() {
			return snapshot
		}
	}
}

// ─── Semaphores ──────────────────────────────────────────────────────────────

type semaphore struct {
	count    atomic.Uint32
	maxCount uint32
}

type threadSemSlot struct {
	task unsafe.Pointer
	sem  semaphore
	used bool
}

var (
	semaphores      [64]semaphore
	semaphoreInUse  [64]atomic.Uint32
	threadSemMu     sync.Mutex
	threadSemSlots  [16]threadSemSlot
	wifiThreadSemFB semaphore
)

func semTryTake(sem *semaphore) bool {
	for {
		cur := sem.count.Load()
		if cur == 0 {
			return false
		}
		if sem.count.CompareAndSwap(cur, cur-1) {
			return true
		}
	}
}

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
			semaphores[i].maxCount = maxCount
			semaphores[i].count.Store(initCount)
			return unsafe.Pointer(&semaphores[i])
		}
	}
	return nil
}

//export espradio_semphr_take
func espradio_semphr_take(semphr unsafe.Pointer, blockTimeTick uint32) int32 {
	sem := (*semaphore)(semphr)
	if blockTimeTick == 0 {
		if semTryTake(sem) {
			return 1
		}
		safeGosched()
		return 0
	}

	forever := blockTimeTick == osiTimeBlocking
	startUs := timeUsNow()
	var timeoutUs uint64
	if !forever {
		timeoutUs = ticksToMicroseconds(blockTimeTick)
	}
	for {
		if semTryTake(sem) {
			return 1
		}
		if !forever && timeUsNow()-startUs >= timeoutUs {
			return 0
		}
		if !safeGosched() {
			return 0
		}
	}
}

//export espradio_semphr_give
func espradio_semphr_give(semphr unsafe.Pointer) int32 {
	if semphr == nil {
		return 0
	}
	sem := (*semaphore)(semphr)
	limit := sem.maxCount
	for {
		cur := sem.count.Load()
		if limit > 0 && cur >= limit {
			return 0
		}
		if sem.count.CompareAndSwap(cur, cur+1) {
			return 1
		}
	}
}

//export espradio_semphr_delete
func espradio_semphr_delete(semphr unsafe.Pointer) {
	sem := (*semaphore)(semphr)
	sem.count.Store(0)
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
			threadSemSlots[i].sem.count.Store(0)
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
			threadSemSlots[i].sem.count.Store(0)
			return
		}
	}
}
