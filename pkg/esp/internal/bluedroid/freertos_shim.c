//go:build llgo && baremetal && esp32s31

/* FreeRTOS API over the OSAL exports - the classic link's OS surface.
 *
 * Bluedroid and its osi layer call the FreeRTOS API directly (osi/thread.c
 * creates the BTC/BTU/HCI-host tasks, osi/fixed_queue.c carries every
 * inter-task message, btc_main.c synchronizes bring-up on a binary
 * semaphore, btc_spp.c arbitrates its TX slots on an event group). All of
 * it lands here, on the same OSAL primitives the closed-source controller
 * blob reaches through btdm_osal_llgo.c.
 *
 * Semantics notes:
 *   - ticks are milliseconds (the OSAL's time base; configTICK_RATE_HZ is
 *     1000 in the shim header), so TickType_t arguments pass through 1:1.
 *   - semaphores vs mutexes: FreeRTOS types both as SemaphoreHandle_t, but
 *     this build has distinct OSAL objects and distinct deletes for them.
 *     Every shim handle is a tagged box {kind, osal handle} so
 *     vSemaphoreDelete dispatches correctly.
 *   - xSemaphoreTakeRecursive/GiveRecursive go to the OSAL recursive mutex;
 *     the plain mutex variants go to the OSAL (non-recursive) mutex.
 *   - vTaskSuspend(NULL) is osi_thread_run's exit path: FreeRTOS tasks
 *     cannot return from their body, our goroutines can - the shim parks
 *     the calling goroutine forever, which is the same observable state.
 *   - scheduler-suspend (vTaskSuspendAll/xTaskResumeAll) only appears in
 *     OSI_THREAD_DEBUG dump code; no-ops keep that dead code linkable.
 */
#include <stdint.h>
#include <stddef.h>
#include <stdlib.h>
#include <string.h>
#include <stdarg.h>
#include <stdbool.h>
#include <time.h>

#include "FreeRTOS.h"
#include "task.h"
#include "queue.h"
#include "semphr.h"
#include "event_groups.h"
#include "esp_timer.h"

/* ---- OSAL exports (osal/exported.go + bt_exports.go, llgo //export) ---- */
extern int32_t llgo_osal_task_create(uintptr_t fn, uintptr_t name, uint32_t stack,
                                     uintptr_t param, uint32_t prio, uintptr_t handleOut);
extern void llgo_osal_task_delete(uintptr_t h);
extern uint32_t llgo_osal_task_get_current_task(void);
extern void llgo_osal_task_delay(uint32_t ms);
extern uintptr_t llgo_osal_queue_create(uint32_t len, uint32_t itemSize);
extern void llgo_osal_queue_delete(uintptr_t h);
extern int32_t llgo_osal_queue_send(uintptr_t h, uintptr_t item, uint32_t tickMs);
extern int32_t llgo_osal_queue_send_to_front(uintptr_t h, uintptr_t item, uint32_t tickMs);
extern int32_t llgo_osal_queue_recv(uintptr_t h, uintptr_t item, uint32_t tickMs);
extern uint32_t llgo_osal_queue_msg_waiting(uintptr_t h);
extern uintptr_t llgo_osal_semphr_create(uint32_t max, uint32_t init);
extern void llgo_osal_semphr_delete(uintptr_t h);
extern int32_t llgo_osal_semphr_take(uintptr_t h, uint32_t tickMs);
extern int32_t llgo_osal_semphr_give(uintptr_t h);
extern uintptr_t llgo_osal_mutex_create(void);
extern void llgo_osal_mutex_delete(uintptr_t h);
extern int32_t llgo_osal_mutex_lock(uintptr_t h, uint32_t tickMs);
extern int32_t llgo_osal_mutex_unlock(uintptr_t h);
extern uintptr_t llgo_osal_recursive_mutex_create(void);
extern uintptr_t llgo_osal_event_group_create(void);
extern void llgo_osal_event_group_delete(uintptr_t h);
extern uint32_t llgo_osal_event_group_set_bits(uintptr_t h, uint32_t bits);
extern uint32_t llgo_osal_event_group_clear_bits(uintptr_t h, uint32_t bits);
extern uint32_t llgo_osal_event_group_wait_bits(uintptr_t h, uintptr_t bits, int32_t clearOnExit,
                                                int32_t waitForAllBits, uint32_t tickMs);
extern uint32_t llgo_osal_esp_timer_ms(void);
extern int64_t llgo_osal_esp_timer_us(void);
extern uintptr_t llgo_osal_timer_alloc(uintptr_t owner);
extern void llgo_osal_timer_free(uintptr_t h);
extern void llgo_osal_timer_arm_us(uintptr_t h, uint32_t us, int32_t repeat);
extern void llgo_osal_timer_disarm(uintptr_t h);
extern void llgo_osal_timer_setfn(uintptr_t h, uintptr_t fn, uintptr_t arg);
extern int32_t llgo_osal_timer_is_active(uintptr_t h);

/* ---- tasks ---- */

/* v6.1.1 libbt.a supplemental surface: the v611 Bluedroid host reaches
 * FreeRTOS through the full queue API (not the reduced port the soft-float
 * blob era needed) plus IDF log/heap hooks. Queue ops map onto the OSAL
 * entries; mutexes ride the queue primitives; counting semaphores map onto
 * the OSAL semaphores. */
#define queueSEND_TO_FRONT 0
#define queueSEND_TO_BACK 1

/* ---- [S31-BT-BUSLOCK v2] cross-core dispatch ----
 * The BTDM blob reaches every OSAL primitive through these FreeRTOS-name
 * shims, from CPU0 fibers, CPU0 interrupts and the CPU1 controller. Go may
 * only run from CPU0 task context; every other context resolves here
 * against the C-side state (csem mirror, cmut mirror, isr rings) so the
 * two harts share one storage without entering the Go runtime. */
extern volatile uint32_t llgo_osal_isr_nest;
extern uint32_t llgo_osal_csem_give_r(uintptr_t h);
extern uint32_t llgo_osal_csem_take(uintptr_t h);
extern uint32_t llgo_osal_csem_count(uintptr_t h);
extern void llgo_osal_cmut_unlock(uintptr_t h, uint32_t owner);
extern uint32_t llgo_osal_cmut_lock(uintptr_t h, uint32_t owner);
extern int32_t llgo_osal_isr_ring_put(uint32_t handle, void *item, uint32_t item_size);
extern int32_t llgo_osal_isr_ring_get(uint32_t handle, void *out);
extern uint32_t llgo_osal_isr_ring_count(uint32_t handle);

#define SHIM_CPU1_OWNER 0xC01D0001u

static inline uint32_t shim_hart(void) {
#if defined(__riscv)
    uintptr_t m;
    __asm__ volatile("csrr %0, mhartid" : "=r"(m) :: "memory");
    return (uint32_t)m;
#else
    /* Host coverage builds run as a single "CPU0" hart. */
    return 0u;
#endif
}

/* true where Go code may not run: CPU1 always, CPU0 inside interrupts */
static inline int shim_no_go(void) {
    return shim_hart() == 1u || llgo_osal_isr_nest != 0u;
}

/* Queue-tagged primitives resolve straight to the C ring (the unified
 * storage both harts see); sem/mutex tags resolve to their C mirrors. */
static inline BaseType_t shim_send_dispatch(QueueHandle_t q, const void *item, uint8_t pos) {
    /* The CPU1/ISR C ring only has a back-insertion primitive
     * (llgo_osal_isr_ring_put); no CPU1/ISR caller relies on front ordering.
     * Non-ISR xQueueSendToFront keeps front semantics via the Go queue. */
    (void)pos;
    switch ((uintptr_t)q & 0xF0000000u) {
    case 0x20000000u:
        return llgo_osal_csem_give_r((uintptr_t)q) ? pdTRUE : pdFALSE;
    case 0x30000000u:
        llgo_osal_cmut_unlock((uintptr_t)q, SHIM_CPU1_OWNER);
        return pdTRUE;
    default:
        return llgo_osal_isr_ring_put((uint32_t)(uintptr_t)q, (void *)item, 0) ? pdTRUE : pdFALSE;
    }
}

/* A blob mutex take from CPU1 must block per the FreeRTOS contract: the
 * fixed_queue/osi_event critical sections that file every RX frame assume
 * the lock was held, and every osi_mutex_lock caller ignores the return,
 * so a failed trylock silently runs those sections unlocked against
 * concurrent CPU0 list updates. CPU0 holders never park inside a blob
 * mutex section (the cooperative scheduler cannot preempt a holder that
 * does not yield), so a bounded spin closes the wait. The bound only caps
 * a pathological wedge; retries keep the CPU1 interrupt state untouched
 * (the cell RMW inside cmut_lock masks its own IRQs only for the amoswap),
 * so controller ISRs keep running while the take waits. On timeout the
 * take reports failure, the same shape as the failed trylock it replaces. */
#define SHIM_CMUT_SPIN_MAX 200000u

static inline BaseType_t shim_cmut_take(QueueHandle_t q) {
    for (unsigned spin = 0; spin < SHIM_CMUT_SPIN_MAX; spin++) {
        if (llgo_osal_cmut_lock((uintptr_t)q, SHIM_CPU1_OWNER)) {
            return pdTRUE;
        }
        for (volatile unsigned d = 0; d < 64u; d++) {
        }
    }
    return pdFALSE;
}

static inline BaseType_t shim_take_dispatch(QueueHandle_t q) {
    switch ((uintptr_t)q & 0xF0000000u) {
    case 0x30000000u:
        return shim_cmut_take(q);
    default:
        return llgo_osal_csem_take((uintptr_t)q) ? pdTRUE : pdFALSE;
    }
}

QueueHandle_t xQueueGenericCreate(UBaseType_t len, UBaseType_t itemSize,
                                  uint8_t type) {
    (void)type;
    return xQueueCreate(len, itemSize);
}

BaseType_t xQueueGenericSend(QueueHandle_t q, const void *item,
                             TickType_t ticks, uint8_t pos) {
    /* the v6.1.1 headers compile xSemaphoreGive down to this function
     * (xQueueGenericSend(sem, NULL, 0, queueSEND_TO_BACK)); route by the
     * handle tag instead of assuming a queue. */
    extern int32_t llgo_osal_semphr_give(uintptr_t);
    extern int32_t llgo_osal_mutex_unlock(uintptr_t);
    if (shim_no_go()) {
        return shim_send_dispatch(q, item, pos);
    }
    switch ((uintptr_t)q & 0xF0000000u) {
    case 0x20000000u:
        return llgo_osal_semphr_give((uintptr_t)q) ? pdTRUE : pdFALSE;
    case 0x30000000u:
        return llgo_osal_mutex_unlock((uintptr_t)q) ? pdTRUE : pdFALSE;
    case 0x10000000u:
        break; /* genuine queue: fall through */
    default:
        return pdFALSE;
    }
    /* Producer storage follows the consuming hart: a CPU1 consumer only
     * sees the C ring, a CPU0 consumer only the full-depth Go storage
     * (the HCI command pool alone is 183 deep - the 16-slot ring would
     * strand its init fill). The consuming hart is pinned by the first
     * receive on the queue; before that pin, items go to the Go storage,
     * which is the safe default for the init-fill producers. */
    extern uint32_t llgo_osal_q_consumer(uint32_t handle);
    if (llgo_osal_q_consumer((uint32_t)(uintptr_t)q) == 2u) {
        return llgo_osal_isr_ring_put((uint32_t)(uintptr_t)q, (void *)item, 0) ? pdTRUE : pdFALSE;
    }
    if (pos == queueSEND_TO_FRONT) {
        return llgo_osal_queue_send_to_front((uintptr_t)q, (uintptr_t)item,
                                             (uint32_t)ticks) ? pdTRUE : pdFALSE;
    }
    return llgo_osal_queue_send((uintptr_t)q, (uintptr_t)item,
                                (uint32_t)ticks) ? pdTRUE : pdFALSE;
}

QueueHandle_t xQueueCreateCountingSemaphore(UBaseType_t max,
                                            UBaseType_t init) {
    return (QueueHandle_t)(uintptr_t)llgo_osal_semphr_create(max, init);
}

QueueHandle_t xQueueCreateMutex(uint8_t recursive) {
    void *h;
    (void)recursive;
    h = (void *)(uintptr_t)llgo_osal_mutex_create();
    return (QueueHandle_t)h;
}

BaseType_t xQueueSemaphoreTake(QueueHandle_t sem, TickType_t ticks) {
    /* xSemaphoreTake compiles to xQueueSemaphoreTake and may carry a
     * mutex or semaphore handle - dispatch on the tag */
    extern int32_t llgo_osal_semphr_take(uintptr_t, uint32_t);
    extern int32_t llgo_osal_mutex_lock(uintptr_t, uint32_t);
    if (shim_no_go()) {
        return shim_take_dispatch(sem);
    }
    switch ((uintptr_t)sem & 0xF0000000u) {
    case 0x20000000u:
        return llgo_osal_semphr_take((uintptr_t)sem, (uint32_t)ticks) ? pdTRUE : pdFALSE;
    case 0x30000000u:
        return llgo_osal_mutex_lock((uintptr_t)sem, (uint32_t)ticks) ? pdTRUE : pdFALSE;
    default:
        return llgo_osal_semphr_take((uintptr_t)sem, (uint32_t)ticks) ? pdTRUE : pdFALSE;
    }
}

BaseType_t xQueueTakeMutexRecursive(QueueHandle_t m, TickType_t ticks) {
    if (shim_no_go()) {
        return shim_cmut_take(m);
    }
    return llgo_osal_mutex_lock((uintptr_t)m, ticks);
}

BaseType_t xQueueGiveMutexRecursive(QueueHandle_t m) {
    if (shim_no_go()) {
        llgo_osal_cmut_unlock((uintptr_t)m, SHIM_CPU1_OWNER);
        return pdTRUE;
    }
    return llgo_osal_mutex_unlock((uintptr_t)m);
}

int xTaskGetSchedulerState(void) { return 1; /* taskSCHEDULER_RUNNING */ }

/* Real exported symbols (the v611 libbt.a objects call them by name).
 * The force-included esp_misc_shims.h carries same-name static inline
 * definitions, so the C names differ and the asm labels pin the exported
 * symbol names the archive needs. */
long long llgo_env_esp_timer_get_time(void) __asm__("esp_timer_get_time");
long long llgo_env_esp_timer_get_time(void) {
    extern long long llgo_osal_esp_timer_get_time(void);
    return llgo_osal_esp_timer_get_time();
}

int llgo_env_x_port_in_isr_context(void) __asm__("xPortInIsrContext");
int llgo_env_x_port_in_isr_context(void) {
    /* the blob branches task/ISR paths on this; reporting truth keeps the
     * controller on its non-blocking paths instead of Go-blocking ones */
    return shim_no_go();
}

/* IDF heap internals: the v611 host drives its internal pools through the
 * tlsf API. Route them onto the SRAM arena (the same pool every other
 * blob allocation already rides), keeping pool handles as opaque tags. */
/* multi_heap_* shims: the v6.1.1 host's own tlsf layer routes through
 * heap_caps (wrapped onto the OSAL arena); these wrappers keep the
 * remaining direct multi-heap callers on the same pool. */
static unsigned s_tlsf_pool_tag = 0xA11CEu;
unsigned multi_heap_free_size(void *heap) { (void)heap; return 96 * 1024u; }
void multi_heap_get_info(void *heap, void *info) { (void)heap; (void)info; }


/* newlib ctype table the v611 esp_libc expects; the BT paths only do
 * ASCII case folds, for which a zero table suffices for bring-up. */
const unsigned char _ctype_b[384] = {0};

/* v611 osal obj's heap + ISR queue surface. The ISR queue ops ride the
 * same OSAL entries (single-writer plain-store queues are ISR-safe per
 * the OSAL contract); vPortYieldFromISR is a no-op on the llgo runtime
 * (the fiber scheduler polls). */
void *multi_heap_malloc(void *heap, unsigned size) {
    (void)heap;
    extern void *llgo_osal_blob_malloc(size_t bytes);
    return llgo_osal_blob_malloc(size);
}
void multi_heap_free(void *heap, void *p) {
    (void)heap;
    extern void llgo_osal_blob_free(void *p);
    if (p) {
        llgo_osal_blob_free(p);
    }
}
void *multi_heap_aligned_alloc_impl_offs(void *heap, unsigned size,
                                         unsigned alignment, unsigned offset) {
    (void)heap;
    (void)alignment;
    (void)offset;
    extern void *llgo_osal_blob_malloc(size_t bytes);
    return llgo_osal_blob_malloc(size);
}
unsigned esp_heap_adjust_alignment_to_hw(unsigned size, unsigned alignment,
                                         unsigned offset) {
    (void)alignment;
    (void)offset;
    return size;
}

BaseType_t xQueueGenericReset(QueueHandle_t q, BaseType_t new_queue) {
    (void)q;
    (void)new_queue;
    return 1; /* pdTRUE */
}

BaseType_t xQueueReceiveFromISR(QueueHandle_t q, void *out,
                                BaseType_t *woken) {
    BaseType_t r = llgo_osal_isr_ring_get((uint32_t)(uintptr_t)q, out) ? pdTRUE : pdFALSE;
    if (woken) {
        *woken = 0;
    }
    return r;
}

BaseType_t xQueueGenericSendFromISR(QueueHandle_t q, const void *item,
                                    BaseType_t *woken, uint8_t pos) {
    BaseType_t r = shim_send_dispatch(q, item, pos);
    if (woken) {
        *woken = 0;
    }
    return r;
}

BaseType_t xQueueSendToBackFromISR(QueueHandle_t q, const void *item,
                                   BaseType_t *woken) {
    return xQueueGenericSendFromISR(q, item, woken, queueSEND_TO_BACK);
}

BaseType_t xQueueSendToFrontFromISR(QueueHandle_t q, const void *item,
                                    BaseType_t *woken) {
    return xQueueGenericSendFromISR(q, item, woken, queueSEND_TO_FRONT);
}

/* Semaphore ISR forms: the v611 btdm_osal_freertos.o releases and takes
 * the host's semaphores from timer/timeout contexts (wr_btdm_osal_sem_release
 * compiles to xSemaphoreGiveFromISR). FreeRTOS spells them as the queue
 * ISR pair over a semaphore handle; the shim routes the handle straight to
 * the OSAL semaphore entry (non-blocking: an ISR give always lands, a take
 * succeeds only while the count is up). woken stays a no-op - the fiber
 * scheduler polls, no task wakes here. */
BaseType_t xSemaphoreGiveFromISR(SemaphoreHandle_t sem, BaseType_t *woken) {
    extern int32_t llgo_osal_semphr_give(uintptr_t);
    BaseType_t r = llgo_osal_semphr_give((uintptr_t)sem) ? pdTRUE : pdFALSE;
    if (woken) {
        *woken = 0;
    }
    return r;
}

BaseType_t xSemaphoreTakeFromISR(SemaphoreHandle_t sem, BaseType_t *woken) {
    extern int32_t llgo_osal_semphr_take(uintptr_t, uint32_t);
    BaseType_t r = llgo_osal_semphr_take((uintptr_t)sem, 0) ? pdTRUE : pdFALSE;
    if (woken) {
        *woken = 0;
    }
    return r;
}

BaseType_t xQueueReset(QueueHandle_t q) {
    /* nothing to drain: consumers own their buffers */
    return pdPASS;
}

void vPortYieldFromISR(void) {
}

UBaseType_t uxQueueMessagesWaitingFromISR(QueueHandle_t q) {
    if (shim_no_go()) {
        return (UBaseType_t)llgo_osal_isr_ring_count((uint32_t)(uintptr_t)q);
    }
    return uxQueueMessagesWaiting(q);
}

/* The blob's hw-critical pairs arrive here from both harts: CPU0 task
 * context keeps the Go-side crit discipline, every other context masks its
 * local interrupts (a spinlock against the other hart would need an IRQ
 * -safe shared cell; the controller state the pair guards is hart-local). */
void xPortEnterCriticalTimeout(void *mux, unsigned timeout) {
    (void)mux;
    (void)timeout;
    if (shim_no_go()) {
#if defined(__riscv)
        uint32_t old;
        __asm__ volatile("csrrci %0, mstatus, 8" : "=r"(old) :: "memory");
#else
        /* Host coverage builds have no interrupt-enable CSR to mask. */
#endif
        return;
    }
    llgo_osal_crit_enter();
}
void vPortExitCriticalMultiCore(void *mux) {
    (void)mux;
    if (shim_no_go()) {
#if defined(__riscv)
        __asm__ volatile("csrsi mstatus, 8" ::: "memory");
#endif
        return;
    }
    llgo_osal_crit_exit();
}

/* esp_ipc_call_blocking: the misc-shims header carries a static inline
 * (never emitted); libbt.a objects need the real global symbol. */
int llgo_env_ipc_call_blocking(unsigned cpu, void *fn, void *arg)
    __asm__("esp_ipc_call_blocking");
int llgo_env_ipc_call_blocking(unsigned cpu, void *fn, void *arg) {
    /* the v6.1.1 BT osal routes its interrupt allocation through the IPC
     * call; on this single-hart cooperative runtime there is no remote
     * core to bounce through - run the worker here. The worker publishes
     * its result through the arg struct (or returns it). */
    (void)cpu;
    if (fn == 0) {
        return 0;
    }
    return ((int (*)(void *))fn)(arg);
}

void _esp_error_check_failed(esp_err_t rc, const char *file, int line,
                             const char *function, const char *expression) {
    extern int ets_printf(const char *, ...);
    ets_printf("[ESP_ERR_CHECK] %s:%d %s rc=0x%x\n", file, line, expression,
               (unsigned)rc);
    for (;;) {
    }
}

/* esp_rom_cvt: the ROM number-to-string helper the BT log path calls
 * (digits table is caller-provided, e.g. "0123456789ABCDEF"). */
int esp_rom_cvt(unsigned long long val, long radix, int pad,
                const char *digits, char *buf) {
    char tmp[72];
    int n = 0;
    if (radix < 2 || radix > 16 || digits == 0) {
        return 0;
    }
    do {
        tmp[n++] = digits[val % (unsigned long long)radix];
        val /= (unsigned long long)radix;
    } while (val && n < (int)sizeof(tmp));
    while (n < pad && n < (int)sizeof(tmp)) {
        tmp[n++] = digits[0];
    }
    for (int i = 0; i < n; i++) {
        buf[i] = tmp[n - 1 - i];
    }
    buf[n] = '\0';
    return n;
}

int esp_ptr_byte_accessible(const void *p) {
    uintptr_t a = (uintptr_t)p;
    return (a >= 0x2F000000u && a < 0x2F080000u) ||
           (a >= 0x40000000u && a < 0x40400000u);
}

int esp_system_get_time(void) __asm__("esp_system_get_time");
int esp_system_get_time(void) {
    extern long long llgo_osal_esp_timer_get_time(void);
    return (int)(llgo_osal_esp_timer_get_time() / 1000);
}

/* POSIX clocks for the blob's media pacing: btc_a2dp_source's SBC frame
 * accounting reads clock_gettime(CLOCK_MONOTONIC) every 30 ms tick, and the
 * baremetal newlib default returns zeros - the encoder then computes zero
 * frames per tick and stops pulling PCM after its first buffer. Back both
 * clocks with the OSAL esp-timer read (the boot-calibrated SYSTIMER source
 * the whole runtime time base uses). */
int clock_gettime(clockid_t clk_id, struct timespec *tp) {
    extern long long llgo_osal_esp_timer_get_time(void);
    (void)clk_id;
    if (tp == NULL) {
        return -1;
    }
    long long us = llgo_osal_esp_timer_get_time();
    tp->tv_sec = (time_t)(us / 1000000);
    tp->tv_nsec = (long)((us % 1000000) * 1000);
    return 0;
}

/* Weak: the WiFi blob set's libidf_log/libidf_libc reference gettimeofday
 * too, and the newlib archive member that satisfies them carries a strong
 * definition. A strong def here turns every S31 link that pulls both
 * archives into a duplicate-symbol error. The BT-only link keeps this
 * definition: nothing references the symbol there, newlib's member is
 * never pulled, and this one survives --gc-sections for any future
 * caller. */
#if defined(__riscv) || defined(__XTENSA__)
__attribute__((weak))
#endif
int gettimeofday(struct timeval *tv, void *tz) {
    extern long long llgo_osal_esp_timer_get_time(void);
    (void)tz;
    if (tv == NULL) {
        return -1;
    }
    long long us = llgo_osal_esp_timer_get_time();
    tv->tv_sec = (long)(us / 1000000);
    tv->tv_usec = (long)(us % 1000000);
    return 0;
}

/* The v611 blob set has no version-hash export; the stale-blob probe in
 * bluedroid_shared.c reads a stable marker instead. */
const uint32_t llgo_bluedroid_cfg_hash = 0x61311000u;

BaseType_t xTaskCreate(TaskFunction_t fn, const char *name, uint32_t stack,
                       void *arg, UBaseType_t prio, TaskHandle_t *handle) {
    return llgo_osal_task_create((uintptr_t)fn, (uintptr_t)name, stack, (uintptr_t)arg,
                                 (uint32_t)prio, (uintptr_t)handle);
}

BaseType_t xTaskCreatePinnedToCore(TaskFunction_t fn, const char *name, uint32_t stack,
                                   void *arg, UBaseType_t prio, TaskHandle_t *handle,
                                   BaseType_t core) {
    (void)core; /* single hart */
    return xTaskCreate(fn, name, stack, arg, prio, handle);
}

void vTaskDelete(TaskHandle_t h) { llgo_osal_task_delete((uintptr_t)h); }
void vTaskDelay(uint32_t ms) { llgo_osal_task_delay(ms); }
TickType_t xTaskGetTickCount(void) { return llgo_osal_esp_timer_ms(); }
TickType_t xTaskGetTickCountFromISR(void) { return llgo_osal_esp_timer_ms(); }
TaskHandle_t xTaskGetCurrentTaskHandle(void) {
    return (void *)(uintptr_t)llgo_osal_task_get_current_task();
}

/* osi_thread_run's exit path: FreeRTOS self-suspends the task right before
 * returning from osi_thread_run(), after giving stop_sem. On llgo's
 * cooperative single-core scheduler a bare `wfi` loop would wedge the entire
 * scheduler and starve osi_thread_stop(). Returning here lets osi_thread_run()
 * return cleanly so the backing goroutine exits and its fiber stack is
 * reclaimed by GC. */
void vTaskSuspend(TaskHandle_t h) {
    (void)h;
}

void vTaskSuspendAll(void) {}
BaseType_t xTaskResumeAll(void) { return pdTRUE; }
void vTaskPrioritySet(TaskHandle_t h, UBaseType_t prio) { (void)h; (void)prio; }
UBaseType_t uxTaskPriorityGet(TaskHandle_t h) { (void)h; return 1; }
void xTaskNotifyGive(TaskHandle_t h) { (void)h; }
void vTaskNotifyGiveFromISR(TaskHandle_t h, BaseType_t *woken) { (void)h; (void)woken; }
const char *pcTaskGetName(TaskHandle_t h) { (void)h; return "task"; }

/* ble_log_spi_out.c only (SPI log path, config-off in this build): the TLS
 * slot storage does not exist here; the setter is a no-op. */
void vTaskSetThreadLocalStoragePointerAndDelCallback(TaskHandle_t h, int idx, void *v,
                                                     void (*del)(int, void *)) {
    (void)h; (void)idx; (void)v; (void)del;
}

/* ---- queues ---- */

QueueHandle_t xQueueCreate(UBaseType_t len, UBaseType_t itemSize) {
    return (void *)llgo_osal_queue_create((uint32_t)len, (uint32_t)itemSize);
}
void vQueueDelete(QueueHandle_t q) {
    /* xQueueCreateMutex and xQueueCreateCountingSemaphore hand out raw
     * tagged handles (no frt_sem wrapper), and callers delete them through
     * vQueueDelete - route by the handle kind like the send/take paths. */
    switch ((uintptr_t)q & 0xF0000000u) {
    case 0x20000000u: llgo_osal_semphr_delete((uintptr_t)q); return;
    case 0x30000000u: llgo_osal_mutex_delete((uintptr_t)q); return;
    default: llgo_osal_queue_delete((uintptr_t)q); return;
    }
}
BaseType_t xQueueSend(QueueHandle_t q, const void *item, TickType_t ticks) {
    return xQueueGenericSend(q, item, ticks, queueSEND_TO_BACK);
}
BaseType_t xQueueSendToFront(QueueHandle_t q, const void *item, TickType_t ticks) {
    return xQueueGenericSend(q, item, ticks, queueSEND_TO_FRONT);
}
BaseType_t xQueueSendToBack(QueueHandle_t q, const void *item, TickType_t ticks) {
    return xQueueGenericSend(q, item, ticks, queueSEND_TO_BACK);
}
BaseType_t xQueueReceive(QueueHandle_t q, void *out, TickType_t ticks) {
    /* CPU1 consumers (the controller's event/command pumps) receive
     * straight from the C ring - Go queue_recv from that hart corrupts the
     * runtime (heap pops and mutexes are CPU0-only). */
    if (shim_no_go()) {
        return llgo_osal_isr_ring_get((uint32_t)(uintptr_t)q, out) ? pdTRUE : pdFALSE;
    }
    return llgo_osal_queue_recv((uintptr_t)q, (uintptr_t)out, (uint32_t)ticks);
}
BaseType_t xQueuePeek(QueueHandle_t q, void *out, TickType_t ticks) {
    /* no OSAL peek: emulate as receive-then-put-to-front (the only caller is
     * debug code; keep the shape honest). */
    if (!llgo_osal_queue_recv((uintptr_t)q, (uintptr_t)out, (uint32_t)ticks)) return pdFALSE;
    llgo_osal_queue_send_to_front((uintptr_t)q, (uintptr_t)out, 0);
    return pdTRUE;
}
UBaseType_t uxQueueMessagesWaiting(QueueHandle_t q) {
    return (UBaseType_t)llgo_osal_queue_msg_waiting((uintptr_t)q);
}
BaseType_t xQueueIsQueueEmptyFromISR(QueueHandle_t q) {
    if (shim_no_go()) {
        return llgo_osal_isr_ring_count((uint32_t)(uintptr_t)q) == 0;
    }
    return llgo_osal_queue_msg_waiting((uintptr_t)q) == 0;
}

/* ---- semaphores / mutexes (tagged handles) ---- */

enum { FRT_KIND_SEM = 1, FRT_KIND_MUTEX = 2, FRT_KIND_RMUTEX = 3 };

typedef struct {
    uint8_t kind;
    uintptr_t h;
} frt_sem_t;

static SemaphoreHandle_t frt_sem_new(uint8_t kind, uintptr_t h) {
    frt_sem_t *s = (frt_sem_t *)malloc(sizeof(*s));
    if (!s) return NULL;
    s->kind = kind;
    s->h = h;
    return (SemaphoreHandle_t)s;
}

SemaphoreHandle_t xSemaphoreCreateBinary(void) {
    return frt_sem_new(FRT_KIND_SEM, llgo_osal_semphr_create(1, 0));
}
SemaphoreHandle_t xSemaphoreCreateBinaryStatic(StaticSemaphore_t *store) {
    (void)store;
    return xSemaphoreCreateBinary();
}
SemaphoreHandle_t xSemaphoreCreateCounting(UBaseType_t max, UBaseType_t init) {
    return frt_sem_new(FRT_KIND_SEM, llgo_osal_semphr_create((uint32_t)max, (uint32_t)init));
}
SemaphoreHandle_t xSemaphoreCreateMutex(void) {
    return frt_sem_new(FRT_KIND_MUTEX, llgo_osal_mutex_create());
}
SemaphoreHandle_t xSemaphoreCreateMutexStatic(StaticSemaphore_t *store) {
    (void)store;
    return xSemaphoreCreateMutex();
}
SemaphoreHandle_t xSemaphoreCreateRecursiveMutex(void) {
    return frt_sem_new(FRT_KIND_RMUTEX, llgo_osal_recursive_mutex_create());
}
SemaphoreHandle_t xSemaphoreCreateRecursiveMutexStatic(void *store) {
    (void)store;
    return xSemaphoreCreateRecursiveMutex();
}

void vSemaphoreDelete(SemaphoreHandle_t sh) {
    frt_sem_t *s = (frt_sem_t *)sh;
    if (!s) return;
    switch (s->kind) {
    case FRT_KIND_SEM:    llgo_osal_semphr_delete(s->h); break;
    case FRT_KIND_MUTEX:  llgo_osal_mutex_delete(s->h); break;
    case FRT_KIND_RMUTEX: llgo_osal_mutex_delete(s->h); break;
    }
    free(s);
}

/* FreeRTOS xSemaphoreTake/Give are generic: they work on both counting and
 * binary semaphores AND on (recursive) mutexes. Dispatch on the tag. */
BaseType_t xSemaphoreTake(SemaphoreHandle_t sh, TickType_t ticks) {
    frt_sem_t *s = (frt_sem_t *)sh;
    if (!s) return pdFALSE;
    if (s->kind == FRT_KIND_SEM) {
        return llgo_osal_semphr_take(s->h, (uint32_t)ticks);
    }
    return llgo_osal_mutex_lock(s->h, (uint32_t)ticks);
}
BaseType_t xSemaphoreGive(SemaphoreHandle_t sh) {
    frt_sem_t *s = (frt_sem_t *)sh;
    if (!s) return pdFALSE;
    if (s->kind == FRT_KIND_SEM) {
        return llgo_osal_semphr_give(s->h);
    }
    return llgo_osal_mutex_unlock(s->h);
}
BaseType_t xSemaphoreTakeRecursive(SemaphoreHandle_t sh, TickType_t ticks) {
    frt_sem_t *s = (frt_sem_t *)sh;
    if (!s || s->kind != FRT_KIND_RMUTEX) return pdFALSE;
    return llgo_osal_mutex_lock(s->h, (uint32_t)ticks);
}
BaseType_t xSemaphoreGiveRecursive(SemaphoreHandle_t sh) {
    frt_sem_t *s = (frt_sem_t *)sh;
    if (!s || s->kind != FRT_KIND_RMUTEX) return pdFALSE;
    return llgo_osal_mutex_unlock(s->h);
}

/* ---- event groups ---- */

EventGroupHandle_t xEventGroupCreate(void) { return (void *)llgo_osal_event_group_create(); }
void vEventGroupDelete(EventGroupHandle_t g) { llgo_osal_event_group_delete((uintptr_t)g); }
EventBits_t xEventGroupSetBits(EventGroupHandle_t g, EventBits_t bits) {
    return llgo_osal_event_group_set_bits((uintptr_t)g, bits);
}
EventBits_t xEventGroupClearBits(EventGroupHandle_t g, EventBits_t bits) {
    return llgo_osal_event_group_clear_bits((uintptr_t)g, bits);
}
EventBits_t xEventGroupWaitBits(EventGroupHandle_t g, EventBits_t bits, BaseType_t clearOnExit,
                                BaseType_t waitForAllBits, TickType_t ticks) {
    TickType_t t = ticks;
    if (t == portMAX_DELAY) t = portMAX_DELAY; /* the OSAL forever sentinel */
    else if (t != 0 && t < 1) t = 1;
    return llgo_osal_event_group_wait_bits((uintptr_t)g, (uintptr_t)bits,
                                           (int32_t)clearOnExit, (int32_t)waitForAllBits,
                                           (uint32_t)t);
}

/* ---- heap (allocator.c's direct pvPort* callers) ---- */

/* FreeRTOS heap4 bookkeeping minimal probe (v611 host osal path):
 * the v6.1.1 osal layer queries heap internals directly, so track the
 * peak allocation and minimum remaining size here for the bring-up log. */
size_t llgo_heap4_largest_req = 0;
size_t llgo_heap4_min_remaining = (size_t)-1;
size_t llgo_heap4_largest_get(void) { return llgo_heap4_largest_req; }
size_t llgo_heap4_min_remaining_get(void) { return llgo_heap4_min_remaining; }


/* The v6.1.1 blobs log via esp_log -> vprintf -> the runtime's stdout,
 * which on this baremetal target is a semihosting EBREAK (no bench
 * debugger = instant lockup). Route the IDF log component to the ROM
 * UART bridge instead. Safe now: the whole link is single-float, so the
 * float-vfprintf libc object that pulled the ABI clash before resolves
 * consistently. */
#include <stdarg.h>
#include <stdio.h>

extern void esp_log_set_vprintf(int (*func)(const char *, char *));
extern void esp_log_set_default_level(int level);
static int llgo_idf_log_out(const char *fmt, char *ap) {
    char buf[256];
    extern int ets_printf(const char *, ...);
    extern void ets_delay_us(unsigned);
#if defined(__riscv) || defined(__XTENSA__)
    int n = vsnprintf(buf, sizeof(buf), fmt, (va_list)ap);
#else
    /* Host builds pass a pointer to the va_list object (see the harness):
     * the device ABI's va_list is a plain char pointer, the host's is not. */
    int n = vsnprintf(buf, sizeof(buf), fmt, *(va_list *)ap);
#endif
    (void)0;
    if (n > 0) {
        if (n >= (int)sizeof buf) n = (int)sizeof buf - 1;
        buf[n] = 0;
        ets_printf("%s", buf);
        ets_delay_us(3000);
    }
    return n;
}
__attribute__((constructor)) static void llgo_idf_log_route(void) {
    esp_log_set_vprintf(llgo_idf_log_out);
    esp_log_set_default_level(3 /* ESP_LOG_INFO */);
}

/* The v6.1.1 OSAL allocates every controller pool through heap_caps
 * (MALLOC_CAP_INTERNAL|8BIT|DMA). Its heap list is empty on our runtime -
 * heap_caps_init never runs - so every pool allocation fails before any
 * multi-heap code is reached. Register the SRAM window tail that follows
 * the app bss (0x2f050380..0x2f06fc00) as the heap. */
/* heap_caps walks a SOC-region registry that our baremetal runtime does
 * not have (add_region fails with ESP_ERR_NOT_FOUND without the soc
 * reserved-region table), so wrap the allocator entry points straight
 * onto the OSAL arena. */
/* heap_caps.h (freertos shim): MALLOC_CAP_INTERNAL = 1<<7, MALLOC_CAP_DMA = 1<<8.
 * A controller pool allocated with either cap is a DMA / internal-SRAM
 * object; the PSRAM arena must not serve it. */
#define LLGO_MALLOC_CAP_SRAM ((1u << 7) | (1u << 8))
void *__wrap_heap_caps_malloc(unsigned long size, unsigned int caps) {
    extern void *llgo_osal_blob_malloc(size_t);
    extern void *llgo_osal_blob_malloc_sram(size_t);
    if (caps & LLGO_MALLOC_CAP_SRAM) {
        return llgo_osal_blob_malloc_sram((size_t)size);
    }
    return llgo_osal_blob_malloc((size_t)size);
}
void __wrap_heap_caps_free(void *p) {
    extern void llgo_osal_blob_free(void *);
    llgo_osal_blob_free(p);
}
void *__wrap_heap_caps_calloc(unsigned long n, unsigned long size, unsigned int caps) {
    extern void *llgo_osal_blob_calloc(size_t, size_t);
    extern void *llgo_osal_blob_calloc_sram(size_t, size_t);
    if (caps & LLGO_MALLOC_CAP_SRAM) {
        return llgo_osal_blob_calloc_sram((size_t)n, (size_t)size);
    }
    return llgo_osal_blob_calloc((size_t)n, (size_t)size);
}


/* The master-tree host ble.c calls the VS-event/scheduler api_* layer,
 * which the v6.1.1 controller blobs predate (the r_* generation instead).
 * Bring-up stubs: the VS events are diagnostics-only enables; the bredr
 * scheduler notification is re-issued by the controller itself on bredr
 * enable in the v6.1.1 flow. */
void api_adv_hci_enableScanReqRxdVsEvent(bool en) { (void)en; }
void api_conn_hci_enableChanMapUpdCompVsEvent(bool en) { (void)en; }
void api_scan_hci_enableAdvDiscardVsEvent(bool en) { (void)en; }
void api_sched_txn_bredrIsEnabled(bool en) { (void)en; }


/* Diagnostic override of the controller's assert handler (archive member
 * btdm_log.c.obj stays unpulled when only wr_btdm_assert is needed). Print
 * the caller return address so the assert site can be attributed, and
 * RETURN instead of aborting so a full assert sequence can be captured in
 * one boot.
 *
 * The controller re-fires the same assert on every pass of its wait loop
 * when a hardware status bit never comes up (btdm_sched.c:1928 alone fires
 * tens of thousands of times a second), so each site logs its first few
 * hits and then every 65536th - the count stays visible without drowning
 * the console. */
extern int ets_printf(const char *, ...);
struct va_site { const char *file; int line; unsigned n; };
static struct va_site s_va_sites[8];
void __wrap_wr_btdm_assert(const char *file, int line, int p0, int p1,
                           unsigned char type) {
  int i, slot = 8;
  for (i = 0; i < 8; i++) {
    if (s_va_sites[i].file == file && s_va_sites[i].line == line) { slot = i; break; }
    if (!s_va_sites[i].file && slot == 8) slot = i;
  }
  if (slot == 8) slot = 7; /* table full: fold the overflow into the last slot */
  if (s_va_sites[slot].file != file || s_va_sites[slot].line != line) {
    s_va_sites[slot].file = file;
    s_va_sites[slot].line = line;
    s_va_sites[slot].n = 0;
  }
  s_va_sites[slot].n++;
  if (s_va_sites[slot].n <= 4 || (s_va_sites[slot].n & 65535u) == 0) {
    ets_printf("[VA] %s,%d p:0x%x,0x%x t:%u ra:%p n:%u\n", file, line, p0, p1, type,
               __builtin_return_address(0), s_va_sites[slot].n);
  }
}

void *pvPortMalloc(size_t size) {
  if (size > llgo_heap4_largest_req) llgo_heap4_largest_req = size;
  return malloc(size);
}
void *pvPortZalloc(size_t size) { return calloc(1, size); }
void vPortFree(void *p) { free(p); }
size_t xPortGetFreeHeapSize(void) { return 0; /* no fixed heap; newlib sbrk owns SRAM */ }

/* ---- esp_timer over the OSAL timer registry ----
 * esp_timer_get_time itself comes from esp_misc_shims.h (force-included):
 * it already maps onto llgo_osal_esp_timer_us, and defining it here too
 * would collide with that static inline in every TU. */

int esp_timer_create(const esp_timer_create_args_t *args, esp_timer_handle_t *out) {
    if (!args || !out) return -1;
    uintptr_t h = llgo_osal_timer_alloc(0);
    if (!h) return -1;
    llgo_osal_timer_setfn(h, (uintptr_t)args->callback, (uintptr_t)args->arg);
    *out = (esp_timer_handle_t)h;
    return 0;
}

extern uint32_t llgo_osal_timer_arm_remote(uintptr_t h, uint32_t us, int32_t repeat);

int esp_timer_start_once(esp_timer_handle_t h, uint64_t timeout_us) {
    if (shim_no_go()) {
        return llgo_osal_timer_arm_remote((uintptr_t)h, (uint32_t)timeout_us, 0) ? 0 : -1;
    }
    llgo_osal_timer_disarm((uintptr_t)h);
    llgo_osal_timer_arm_us((uintptr_t)h, (uint32_t)timeout_us, 0);
    return 0;
}

int esp_timer_start_periodic(esp_timer_handle_t h, uint64_t period_us) {
    if (shim_no_go()) {
        return llgo_osal_timer_arm_remote((uintptr_t)h, (uint32_t)period_us, 1) ? 0 : -1;
    }
    llgo_osal_timer_disarm((uintptr_t)h);
    llgo_osal_timer_arm_us((uintptr_t)h, (uint32_t)period_us, 1);
    return 0;
}

int esp_timer_stop(esp_timer_handle_t h) {
    if (shim_no_go()) {
        return llgo_osal_timer_arm_remote((uintptr_t)h, 0, -1) ? 0 : -1;
    }
    llgo_osal_timer_disarm((uintptr_t)h);
    return 0;
}

int esp_timer_delete(esp_timer_handle_t h) {
    llgo_osal_timer_disarm((uintptr_t)h);
    llgo_osal_timer_free((uintptr_t)h);
    return 0;
}

int esp_timer_is_active(esp_timer_handle_t h) {
    return llgo_osal_timer_is_active((uintptr_t)h);
}

/* ---- FreeRTOS byte ring buffer (btc_spp.c's TX path) ----
 *
 * Every compiled call site is non-blocking (timeout 0): xRingbufferSend
 * enqueues up to the free space, xRingbufferReceiveUpTo checks out up to
 * `up_to` bytes, and the item comes back through vRingbufferReturnItem.
 * One OSAL critical section guards the head/tail updates; producers and
 * consumers run on goroutines, never in ISR context on this path.
 */

#define RINGBUF_TYPE_BYTEBUF 1

struct ringbuf_def_t {
    uint8_t *buf;
    uint32_t size;   /* capacity */
    uint32_t head;   /* producer cursor (bytes queued) */
    uint32_t tail;   /* consumer cursor (bytes checked out AND released) */
    uint32_t held;   /* bytes checked out but not yet returned */
};

typedef struct ringbuf_def_t RingbufferHandle_t;

RingbufHandle_t xRingbufferCreate(size_t size, int type) {
    (void)type; /* only BYTEBUF compiles in */
    RingbufHandle_t rb = (RingbufHandle_t)malloc(sizeof(*rb));
    if (!rb) return NULL;
    rb->buf = (uint8_t *)malloc(size);
    if (!rb->buf) {
        free(rb);
        return NULL;
    }
    rb->size = (uint32_t)size;
    rb->head = rb->tail = rb->held = 0;
    return rb;
}

void vRingbufferDelete(RingbufHandle_t rb) {
    if (!rb) return;
    free(rb->buf);
    free(rb);
}

BaseType_t xRingbufferSend(RingbufHandle_t rb, const void *data, size_t len, TickType_t ticks) {
    (void)ticks; /* compiled sites pass 0 */
    if (!rb || (!data && len)) return pdFALSE;
    llgo_osal_crit_enter();
    uint32_t used = rb->head - rb->tail; /* modulo arithmetic; held <= used */
    if (used + len > rb->size) {
        llgo_osal_crit_exit();
        return pdFALSE;
    }
    uint32_t pos = rb->head % rb->size;
    uint32_t first = rb->size - pos;
    if (first > len) first = (uint32_t)len;
    memcpy(rb->buf + pos, data, first);
    if (len > first) {
        memcpy(rb->buf, (const uint8_t *)data + first, len - first);
    }
    rb->head += (uint32_t)len;
    llgo_osal_crit_exit();
    return pdTRUE;
}

void *xRingbufferReceiveUpTo(RingbufHandle_t rb, size_t *item_size, TickType_t ticks,
                            size_t up_to) {
    (void)ticks; /* compiled sites pass 0 */
    if (!rb) return NULL;
    llgo_osal_crit_enter();
    uint32_t avail = rb->head - rb->tail - rb->held;
    if (avail == 0) {
        llgo_osal_crit_exit();
        return NULL;
    }
    if (up_to > avail) up_to = avail;
    /* contiguous span from the checkout cursor */
    uint32_t pos = (rb->tail + rb->held) % rb->size;
    uint32_t contig = rb->size - pos;
    if (contig > up_to) contig = (uint32_t)up_to;
    rb->held += contig;
    llgo_osal_crit_exit();
    if (item_size) *item_size = contig;
    return rb->buf + pos;
}

void vRingbufferReturnItem(RingbufHandle_t rb, void *item) {
    if (!rb || !item) return;
    llgo_osal_crit_enter();
    /* the returned item is always the oldest checkout (receive/return is
     * FIFO in btc_spp.c), and receiveUpTo never crosses the wrap, so the
     * checkout's length is the forward distance to the next checkout
     * cursor. */
    uint32_t item_pos = (uint32_t)((uintptr_t)item - (uintptr_t)rb->buf);
    uint32_t next_pos = (rb->tail + rb->held) % rb->size;
    uint32_t len = (next_pos > item_pos) ? next_pos - item_pos
                                         : rb->size - item_pos;
    rb->tail += len;
    rb->held -= len;
    llgo_osal_crit_exit();
}

void vRingbufferGetInfo(RingbufHandle_t rb, UBaseType_t *free_size, UBaseType_t *read_size,
                        UBaseType_t *write_size, UBaseType_t *acquire_size,
                        UBaseType_t *waiting_size) {
    if (!rb) return;
    llgo_osal_crit_enter();
    uint32_t queued = rb->head - rb->tail - rb->held;
    if (waiting_size) *waiting_size = queued;
    if (acquire_size) *acquire_size = rb->held;
    if (write_size) *write_size = rb->size - (rb->head - rb->tail);
    if (read_size) *read_size = queued;
    if (free_size) *free_size = rb->size - (rb->head - rb->tail);
    llgo_osal_crit_exit();
}
