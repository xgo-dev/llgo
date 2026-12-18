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
void vQueueDelete(QueueHandle_t q) { llgo_osal_queue_delete((uintptr_t)q); }
BaseType_t xQueueSend(QueueHandle_t q, const void *item, TickType_t ticks) {
    return llgo_osal_queue_send((uintptr_t)q, (uintptr_t)item, (uint32_t)ticks);
}
BaseType_t xQueueSendToFront(QueueHandle_t q, const void *item, TickType_t ticks) {
    return llgo_osal_queue_send_to_front((uintptr_t)q, (uintptr_t)item, (uint32_t)ticks);
}
BaseType_t xQueueSendToBack(QueueHandle_t q, const void *item, TickType_t ticks) {
    return llgo_osal_queue_send((uintptr_t)q, (uintptr_t)item, (uint32_t)ticks);
}
BaseType_t xQueueReceive(QueueHandle_t q, void *out, TickType_t ticks) {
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

void *pvPortMalloc(size_t size) { return malloc(size); }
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

int esp_timer_start_once(esp_timer_handle_t h, uint64_t timeout_us) {
    llgo_osal_timer_disarm((uintptr_t)h);
    llgo_osal_timer_arm_us((uintptr_t)h, (uint32_t)timeout_us, 0);
    return 0;
}

int esp_timer_start_periodic(esp_timer_handle_t h, uint64_t period_us) {
    llgo_osal_timer_disarm((uintptr_t)h);
    llgo_osal_timer_arm_us((uintptr_t)h, (uint32_t)period_us, 1);
    return 0;
}

int esp_timer_stop(esp_timer_handle_t h) {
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
