/* Host coverage harness for bluedroid/_wrap/freertos_shim.c.
 *
 * The FreeRTOS shim is pure dispatch over the OSAL exports. Every OSAL
 * export is stubbed here with a recordable, scriptable fake, and the CPU1 /
 * ISR contexts are selected by toggling llgo_osal_isr_nest or the hart id
 * (the shim's host build reports hart 0). */
#include <string.h>
#include <stdlib.h>
#include <stdio.h>
#include <stdarg.h>
#include "esp_misc_shims.h"
#include "esp_compiler.h"

#include "../../bluedroid/_wrap/freertos_shim.c"

/* ---- OSAL stubs ---- */
volatile uint32_t llgo_osal_isr_nest;

static int crit_enters, crit_exits;
static int sem_creates, sem_deletes, sem_takes, sem_gives;
static int sem_take_rc = 1, sem_give_rc = 1;
static uint32_t last_sem_ticks;
static uintptr_t next_sem = 0x20000001;
static int mutex_creates, mutex_deletes, mutex_locks, mutex_unlocks;
static int mutex_lock_rc = 1, mutex_unlock_rc = 1;
static uintptr_t next_mutex = 0x30000001;
static int rmutex_creates;
static uintptr_t next_rmutex = 0x30000002;
static int queue_creates, queue_deletes, queue_sends, queue_recvs, queue_front_sends;
static uintptr_t next_queue = 0x10000001;
static int queue_send_rc = 1, queue_recv_rc = 1;
static uint32_t queue_len_seen, queue_item_seen;
static uintptr_t last_queue_handle;
static uintptr_t last_send_item;
static uint32_t last_send_ticks;
static int task_creates, task_deletes, task_delays;
static uintptr_t last_task_fn, last_task_name, last_task_arg, last_task_handle;
static uint32_t last_task_stack, last_task_prio;
static int task_create_rc = 1;
static uint32_t current_task = 0x5555;
static int event_creates, event_deletes, event_set, event_clear, event_wait;
static uintptr_t next_event = 0x7777;
static int csem_gives, csem_takes, csem_counts;
static int csem_give_rc = 1, csem_take_rc = 1;
static uint32_t csem_count_rc = 4;
static int cmut_locks, cmut_unlocks;
static int cmut_lock_rc = 1;
static uint32_t cmut_lock_fail_left;
static uintptr_t last_cmut_owner;
static int isr_ring_puts, isr_ring_gets, isr_ring_counts;
static int isr_ring_put_rc = 1, isr_ring_get_rc = 1;
static uint32_t isr_ring_count_rc = 3;
static uintptr_t last_ring_handle;
static int q_consumer_rc;
static int timer_allocs, timer_frees, timer_arms, timer_disarms, timer_setfns, timer_actives;
static uintptr_t next_timer = 0x8888;
static uintptr_t last_timer_fn, last_timer_arg;
static uint32_t last_timer_us;
static int32_t last_timer_repeat;
static int timer_active_rc = 1;
static int timer_arm_remote_calls, timer_arm_remote_rc = 1;
static uint32_t last_remote_us;
static int32_t last_remote_repeat;
static int blob_mallocs, blob_frees, blob_callocs;
static int blob_sram_mallocs, blob_sram_callocs;
static int blob_malloc_fail;
static int esp_timer_ms_rc = 1234;
static int64_t esp_timer_us_rc = 1234567;
static int ets_printf_calls;
static int ets_delay_calls;
static unsigned ets_delay_last;
static int log_vprintf_set_calls;
static int log_level_set_calls;
static int (*log_vprintf_fn)(const char *, char *);

int32_t llgo_osal_task_create(uintptr_t fn, uintptr_t name, uint32_t stack,
                              uintptr_t param, uint32_t prio, uintptr_t handleOut) {
    task_creates++;
    last_task_fn = fn; last_task_name = name; last_task_stack = stack;
    last_task_arg = param; last_task_prio = prio; last_task_handle = handleOut;
    return task_create_rc;
}
void llgo_osal_task_delete(uintptr_t h) { (void)h; task_deletes++; }
uint32_t llgo_osal_task_get_current_task(void) { return current_task; }
void llgo_osal_task_delay(uint32_t ms) { (void)ms; task_delays++; }
uintptr_t llgo_osal_queue_create(uint32_t len, uint32_t itemSize) {
    queue_creates++;
    queue_len_seen = len; queue_item_seen = itemSize;
    return next_queue;
}
void llgo_osal_queue_delete(uintptr_t h) { last_queue_handle = h; queue_deletes++; }
int32_t llgo_osal_queue_send(uintptr_t h, uintptr_t item, uint32_t tickMs) {
    queue_sends++; last_queue_handle = h; last_send_item = item; last_send_ticks = tickMs;
    return queue_send_rc;
}
int32_t llgo_osal_queue_send_to_front(uintptr_t h, uintptr_t item, uint32_t tickMs) {
    queue_front_sends++; last_queue_handle = h; last_send_item = item; last_send_ticks = tickMs;
    return queue_send_rc;
}
int32_t llgo_osal_queue_recv(uintptr_t h, uintptr_t item, uint32_t tickMs) {
    queue_recvs++; last_queue_handle = h; last_send_ticks = tickMs;
    if (item) *(void **)item = (void *)0xABCD;
    return queue_recv_rc;
}
uint32_t llgo_osal_queue_msg_waiting(uintptr_t h) { (void)h; return 5; }
uintptr_t llgo_osal_semphr_create(uint32_t max, uint32_t init) {
    (void)max; (void)init; sem_creates++; return next_sem;
}
void llgo_osal_semphr_delete(uintptr_t h) { (void)h; sem_deletes++; }
int32_t llgo_osal_semphr_take(uintptr_t h, uint32_t tickMs) {
    (void)h; sem_takes++; last_sem_ticks = tickMs; return sem_take_rc;
}
int32_t llgo_osal_semphr_give(uintptr_t h) { (void)h; sem_gives++; return sem_give_rc; }
uintptr_t llgo_osal_mutex_create(void) { mutex_creates++; return next_mutex; }
void llgo_osal_mutex_delete(uintptr_t h) { (void)h; mutex_deletes++; }
int32_t llgo_osal_mutex_lock(uintptr_t h, uint32_t tickMs) {
    (void)h; mutex_locks++; last_sem_ticks = tickMs; return mutex_lock_rc;
}
int32_t llgo_osal_mutex_unlock(uintptr_t h) { (void)h; mutex_unlocks++; return mutex_unlock_rc; }
uintptr_t llgo_osal_recursive_mutex_create(void) { rmutex_creates++; return next_rmutex; }
uintptr_t llgo_osal_event_group_create(void) { event_creates++; return next_event; }
void llgo_osal_event_group_delete(uintptr_t h) { (void)h; event_deletes++; }
uint32_t llgo_osal_event_group_set_bits(uintptr_t h, uint32_t bits) {
    (void)h; event_set++; return bits | 1;
}
uint32_t llgo_osal_event_group_clear_bits(uintptr_t h, uint32_t bits) {
    (void)h; event_clear++; return bits & ~1;
}
uint32_t llgo_osal_event_group_wait_bits(uintptr_t h, uintptr_t bits, int32_t clearOnExit,
                                         int32_t waitForAll, uint32_t ticks) {
    (void)h; (void)bits; (void)clearOnExit; (void)waitForAll;
    event_wait++; last_sem_ticks = ticks; return 0x99;
}
uint32_t llgo_osal_esp_timer_ms(void) { return (uint32_t)esp_timer_ms_rc; }
int64_t llgo_osal_esp_timer_us(void) { return esp_timer_us_rc; }
long long llgo_osal_esp_timer_get_time(void) { return esp_timer_us_rc; }
uintptr_t llgo_osal_timer_alloc(uintptr_t owner) { (void)owner; timer_allocs++; return next_timer; }
void llgo_osal_timer_free(uintptr_t h) { (void)h; timer_frees++; }
void llgo_osal_timer_arm_us(uintptr_t h, uint32_t us, int32_t repeat) {
    (void)h; timer_arms++; last_timer_us = us; last_timer_repeat = repeat;
}
void llgo_osal_timer_disarm(uintptr_t h) { (void)h; timer_disarms++; }
void llgo_osal_timer_setfn(uintptr_t h, uintptr_t fn, uintptr_t arg) {
    (void)h; timer_setfns++; last_timer_fn = fn; last_timer_arg = arg;
}
int32_t llgo_osal_timer_is_active(uintptr_t h) { (void)h; timer_actives++; return timer_active_rc; }
uint32_t llgo_osal_timer_arm_remote(uintptr_t h, uint32_t us, int32_t repeat) {
    (void)h; timer_arm_remote_calls++; last_remote_us = us; last_remote_repeat = repeat;
    return timer_arm_remote_rc;
}
uint32_t llgo_osal_csem_give_r(uintptr_t h) { (void)h; csem_gives++; return csem_give_rc; }
uint32_t llgo_osal_csem_take(uintptr_t h) { (void)h; csem_takes++; return csem_take_rc; }
uint32_t llgo_osal_csem_count(uintptr_t h) { (void)h; csem_counts++; return csem_count_rc; }
void llgo_osal_cmut_unlock(uintptr_t h, uint32_t owner) {
    (void)h; cmut_unlocks++; last_cmut_owner = owner;
}
uint32_t llgo_osal_cmut_lock(uintptr_t h, uint32_t owner) {
    (void)h; cmut_locks++; last_cmut_owner = owner;
    if (cmut_lock_fail_left > 0) { cmut_lock_fail_left--; return 0; }
    return cmut_lock_rc;
}
int32_t llgo_osal_isr_ring_put(uint32_t handle, void *item, uint32_t item_size) {
    (void)item; (void)item_size; isr_ring_puts++; last_ring_handle = handle;
    return isr_ring_put_rc;
}
int32_t llgo_osal_isr_ring_get(uint32_t handle, void *out) {
    (void)out; isr_ring_gets++; last_ring_handle = handle;
    return isr_ring_get_rc;
}
uint32_t llgo_osal_isr_ring_count(uint32_t handle) {
    (void)handle; isr_ring_counts++; return isr_ring_count_rc;
}
uint32_t llgo_osal_q_consumer(uint32_t handle) { (void)handle; return (uint32_t)q_consumer_rc; }
void llgo_osal_crit_enter(void) { crit_enters++; }
void llgo_osal_crit_exit(void) { crit_exits++; }
void *llgo_osal_blob_malloc(size_t size) {
    blob_mallocs++;
    if (blob_malloc_fail) return NULL;
    return malloc(size);
}
void llgo_osal_blob_free(void *p) { blob_frees++; free(p); }
void *llgo_osal_blob_calloc(size_t n, size_t s) { blob_callocs++; return calloc(n, s); }
void *llgo_osal_blob_malloc_sram(size_t size) {
    blob_sram_mallocs++;
    if (blob_malloc_fail) return NULL;
    return malloc(size);
}
void *llgo_osal_blob_calloc_sram(size_t n, size_t s) { blob_sram_callocs++; return calloc(n, s); }
void esp_log_set_vprintf(int (*func)(const char *, char *)) {
    log_vprintf_set_calls++; log_vprintf_fn = func;
}
void esp_log_set_default_level(int level) { (void)level; log_level_set_calls++; }
int ets_printf(const char *fmt, ...) { (void)fmt; ets_printf_calls++; return 0; }
void ets_delay_us(unsigned us) { ets_delay_calls++; ets_delay_last = us; }

#define CHECK(cond) do { if (!(cond)) { printf("FAIL %s:%d: %s\n", __FILE__, __LINE__, #cond); return 1; } } while (0)

static int cb_called;
static int cb_fn(void *arg) { cb_called++; return arg ? 42 : 0; }
static int zero_fn(void *arg) { (void)arg; return 0; }

static int call_log_out(const char *fmt, ...) {
    va_list ap;
    va_start(ap, fmt);
    int r = llgo_idf_log_out(fmt, (char *)&ap);
    va_end(ap);
    return r;
}

int main(void) {
    /* constructor ran before main and registered the log route */
    CHECK(log_vprintf_set_calls == 1 && log_level_set_calls == 1 && log_vprintf_fn != NULL);

    /* ---- queue dispatch (CPU0, no ISR) ---- */
    CHECK(shim_hart() == 0 && !shim_no_go());
    llgo_osal_isr_nest = 1;
    CHECK(shim_no_go());
    llgo_osal_isr_nest = 0;

    CHECK(xQueueGenericCreate(4, 8, 0) == (QueueHandle_t)next_queue);
    CHECK(queue_len_seen == 4 && queue_item_seen == 8);
    CHECK((QueueHandle_t)xQueueCreateCountingSemaphore(5, 2) == (QueueHandle_t)next_sem);
    CHECK((QueueHandle_t)xQueueCreateMutex(0) == (QueueHandle_t)next_mutex);

    /* Generic send: sem tag, mutex tag, queue tag front/back, unknown tag. */
    sem_gives = 0;
    CHECK(xQueueGenericSend((QueueHandle_t)0x20000005, (void *)1, 0, 0) == pdTRUE);
    CHECK(sem_gives == 1);
    mutex_unlocks = 0;
    CHECK(xQueueGenericSend((QueueHandle_t)0x30000005, (void *)1, 0, 0) == pdTRUE);
    CHECK(mutex_unlocks == 1);
    queue_sends = queue_front_sends = 0;
    q_consumer_rc = 1;
    CHECK(xQueueGenericSend((QueueHandle_t)0x10000005, (void *)2, 3, queueSEND_TO_FRONT) == pdTRUE);
    CHECK(queue_front_sends == 1 && last_send_item == 2 && last_send_ticks == 3);
    CHECK(xQueueGenericSend((QueueHandle_t)0x10000005, (void *)3, 4, 1) == pdTRUE);
    CHECK(queue_sends == 1 && last_send_ticks == 4);
    q_consumer_rc = 2;
    isr_ring_puts = 0;
    CHECK(xQueueGenericSend((QueueHandle_t)0x10000005, (void *)4, 0, 0) == pdTRUE);
    CHECK(isr_ring_puts == 1);
    q_consumer_rc = 0;
    CHECK(xQueueGenericSend((QueueHandle_t)0x00000005, (void *)4, 0, 0) == pdFALSE);
    /* q_consumer default (0) goes to xQueueSendToBack. */
    queue_sends = 0;
    CHECK(xQueueGenericSend((QueueHandle_t)0x10000005, (void *)5, 1, 1) == pdTRUE);
    CHECK(queue_sends == 1);

    /* ISR-context send dispatch: sem, mutex, ring. */
    llgo_osal_isr_nest = 1;
    csem_gives = 0;
    CHECK(xQueueGenericSend((QueueHandle_t)0x20000005, (void *)1, 0, 0) == pdTRUE);
    CHECK(csem_gives == 1);
    cmut_unlocks = 0;
    CHECK(xQueueGenericSend((QueueHandle_t)0x30000005, (void *)1, 0, 0) == pdTRUE);
    CHECK(cmut_unlocks == 1 && last_cmut_owner == SHIM_CPU1_OWNER);
    isr_ring_puts = 0;
    CHECK(xQueueGenericSend((QueueHandle_t)0x10000005, (void *)1, 0, 0) == pdTRUE);
    CHECK(isr_ring_puts == 1);
    /* ISR send failure propagates pdFALSE. */
    csem_give_rc = 0;
    CHECK(xQueueGenericSend((QueueHandle_t)0x20000005, (void *)1, 0, 0) == pdFALSE);
    csem_give_rc = 1;
    /* ISR take: mutex tag spins until cmut_lock succeeds; sem tag uses csem. */
    cmut_locks = 0;
    cmut_lock_fail_left = 2;
    CHECK(xQueueSemaphoreTake((QueueHandle_t)0x30000005, 0) == pdTRUE);
    CHECK(cmut_locks == 3);
    csem_takes = 0;
    CHECK(xQueueSemaphoreTake((QueueHandle_t)0x20000005, 0) == pdTRUE);
    CHECK(csem_takes == 1);
    csem_take_rc = 0;
    CHECK(xQueueSemaphoreTake((QueueHandle_t)0x20000005, 0) == pdFALSE);
    csem_take_rc = 1;
    CHECK(xQueueTakeMutexRecursive((QueueHandle_t)0x30000005, 0) == pdTRUE);
    cmut_unlocks = 0;
    CHECK(xQueueGiveMutexRecursive((QueueHandle_t)0x30000005) == pdTRUE);
    CHECK(cmut_unlocks == 1);
    llgo_osal_isr_nest = 0;

    /* CPU0 take/give dispatch. */
    sem_takes = 0;
    sem_take_rc = 1;
    CHECK(xQueueSemaphoreTake((QueueHandle_t)0x20000005, 9) == pdTRUE);
    CHECK(sem_takes == 1 && last_sem_ticks == 9);
    mutex_locks = 0;
    mutex_lock_rc = 0;
    CHECK(xQueueSemaphoreTake((QueueHandle_t)0x30000005, 7) == pdFALSE);
    CHECK(mutex_locks == 1);
    mutex_lock_rc = 1;
    CHECK(xQueueSemaphoreTake((QueueHandle_t)0x00000005, 7) == pdTRUE);
    CHECK(sem_takes == 2);
    mutex_locks = 0;
    CHECK(xQueueTakeMutexRecursive((QueueHandle_t)0x30000005, 1) == pdTRUE);
    CHECK(mutex_locks == 1);
    mutex_unlocks = 0;
    mutex_unlock_rc = 0;
    CHECK(xQueueGiveMutexRecursive((QueueHandle_t)0x30000005) == pdFALSE);
    CHECK(mutex_unlocks == 1);
    mutex_unlock_rc = 1;
    CHECK(xTaskGetSchedulerState() == 1);

    /* ---- env exports / heap shims ---- */
    esp_timer_us_rc = 2500000;
    CHECK(llgo_env_esp_timer_get_time() == 2500000);
    CHECK(esp_system_get_time() == 2500);
    CHECK(llgo_env_x_port_in_isr_context() == 0);
    llgo_osal_isr_nest = 1;
    CHECK(llgo_env_x_port_in_isr_context() == 1);
    llgo_osal_isr_nest = 0;

    CHECK(multi_heap_free_size((void *)1) == 96 * 1024);
    multi_heap_get_info((void *)1, (void *)2);
    blob_malloc_fail = 0;
    void *bm = multi_heap_malloc(NULL, 16);
    CHECK(bm != NULL && blob_mallocs == 1);
    multi_heap_free(NULL, bm);
    CHECK(blob_frees == 1);
    multi_heap_free(NULL, NULL);
    CHECK(blob_frees == 1);
    blob_malloc_fail = 1;
    CHECK(multi_heap_malloc(NULL, 16) == NULL);
    CHECK(multi_heap_aligned_alloc_impl_offs(NULL, 32, 16, 4) == NULL);
    blob_malloc_fail = 0;
    CHECK(multi_heap_aligned_alloc_impl_offs(NULL, 32, 16, 4) != NULL);
    CHECK(esp_heap_adjust_alignment_to_hw(100, 4, 0) == 100);

    /* ---- ISR queue helpers ---- */
    CHECK(xQueueGenericReset(NULL, 0) == 1);
    isr_ring_gets = 0;
    isr_ring_get_rc = 1;
    BaseType_t woken = 1;
    CHECK(xQueueReceiveFromISR((QueueHandle_t)0x10000001, &bm, &woken) == pdTRUE);
    CHECK(woken == 0 && isr_ring_gets == 1);
    isr_ring_get_rc = 0;
    CHECK(xQueueReceiveFromISR((QueueHandle_t)0x10000001, &bm, NULL) == pdFALSE);
    isr_ring_puts = 0;
    isr_ring_put_rc = 1;
    woken = 1;
    CHECK(xQueueGenericSendFromISR((QueueHandle_t)0x10000001, &bm, &woken, 0) == pdTRUE);
    CHECK(woken == 0 && isr_ring_puts == 1);
    woken = 1;
    CHECK(xQueueSendToBackFromISR((QueueHandle_t)0x10000001, &bm, &woken) == pdTRUE);
    woken = 1;
    CHECK(xQueueSendToFrontFromISR((QueueHandle_t)0x10000001, &bm, &woken) == pdTRUE);
    CHECK(woken == 0);

    sem_gives = 0;
    woken = 1;
    sem_give_rc = 1;
    CHECK(xSemaphoreGiveFromISR((SemaphoreHandle_t)0x20000001, &woken) == pdTRUE);
    CHECK(sem_gives == 1 && woken == 0);
    sem_give_rc = 0;
    CHECK(xSemaphoreGiveFromISR((SemaphoreHandle_t)0x20000001, NULL) == pdFALSE);
    sem_give_rc = 1;
    sem_takes = 0;
    sem_take_rc = 1;
    woken = 1;
    CHECK(xSemaphoreTakeFromISR((SemaphoreHandle_t)0x20000001, &woken) == pdTRUE);
    CHECK(sem_takes == 1 && woken == 0 && last_sem_ticks == 0);
    sem_take_rc = 0;
    CHECK(xSemaphoreTakeFromISR((SemaphoreHandle_t)0x20000001, NULL) == pdFALSE);
    sem_take_rc = 1;
    CHECK(xQueueReset(NULL) == pdPASS);
    vPortYieldFromISR();

    isr_ring_counts = 0;
    isr_ring_count_rc = 3;
    llgo_osal_isr_nest = 1;
    CHECK(uxQueueMessagesWaitingFromISR((QueueHandle_t)0x10000001) == 3);
    CHECK(isr_ring_counts == 1);
    llgo_osal_isr_nest = 0;
    CHECK(uxQueueMessagesWaitingFromISR((QueueHandle_t)0x10000001) == 5);

    /* ---- critical sections ---- */
    crit_enters = crit_exits = 0;
    xPortEnterCriticalTimeout(NULL, 0);
    CHECK(crit_enters == 1);
    vPortExitCriticalMultiCore(NULL);
    CHECK(crit_exits == 1);
    llgo_osal_isr_nest = 1;
    xPortEnterCriticalTimeout(NULL, 0);
    vPortExitCriticalMultiCore(NULL);
    llgo_osal_isr_nest = 0;
    CHECK(crit_enters == 1 && crit_exits == 1);

    /* ---- IPC ---- */
    CHECK(llgo_env_ipc_call_blocking(0, NULL, NULL) == 0);
    cb_called = 0;
    CHECK(llgo_env_ipc_call_blocking(1, (void *)cb_fn, (void *)1) == 42);
    CHECK(cb_called == 1);
    CHECK(llgo_env_ipc_call_blocking(1, (void *)zero_fn, NULL) == 0);

    /* ---- esp_rom_cvt / pointer accessibility ---- */
    char numbuf[80];
    CHECK(esp_rom_cvt(0, 10, 0, "0123456789", numbuf) == 1 && strcmp(numbuf, "0") == 0);
    CHECK(esp_rom_cvt(255, 16, 0, "0123456789ABCDEF", numbuf) == 2 && strcmp(numbuf, "FF") == 0);
    CHECK(esp_rom_cvt(5, 10, 4, "0123456789", numbuf) == 4 && strcmp(numbuf, "0005") == 0);
    CHECK(esp_rom_cvt(10, 2, 0, "01", numbuf) == 4 && strcmp(numbuf, "1010") == 0);
    CHECK(esp_rom_cvt(1, 1, 0, "0123456789", numbuf) == 0);
    CHECK(esp_rom_cvt(1, 17, 0, "0123456789", numbuf) == 0);
    CHECK(esp_rom_cvt(1, 10, 0, NULL, numbuf) == 0);
    CHECK(esp_rom_cvt(18446744073709551615ULL, 16, 0, "0123456789abcdef", numbuf) == 16);
    CHECK(strcmp(numbuf, "ffffffffffffffff") == 0);

    CHECK(esp_ptr_byte_accessible((void *)0x2F000000u) == 1);
    CHECK(esp_ptr_byte_accessible((void *)0x2F07FFFFu) == 1);
    CHECK(esp_ptr_byte_accessible((void *)0x2F080000u) == 0);
    CHECK(esp_ptr_byte_accessible((void *)0x40000000u) == 1);
    CHECK(esp_ptr_byte_accessible((void *)0x403FFFFFu) == 1);
    CHECK(esp_ptr_byte_accessible((void *)0x40400000u) == 0);
    CHECK(esp_ptr_byte_accessible((void *)0x0) == 0);

    /* ---- clocks ---- */
    esp_timer_us_rc = 1500000;
    struct timespec ts;
    CHECK(clock_gettime(0, NULL) == -1);
    CHECK(clock_gettime(0, &ts) == 0 && ts.tv_sec == 1 && ts.tv_nsec == 500000000);
    struct timeval tv;
    CHECK(gettimeofday(NULL, NULL) == -1);
    CHECK(gettimeofday(&tv, NULL) == 0 && tv.tv_sec == 1 && tv.tv_usec == 500000);

    /* ---- tasks ---- */
    task_creates = 0;
    task_create_rc = 1;
    CHECK(xTaskCreate((TaskFunction_t)cb_fn, "n", 1024, (void *)7, 3, (TaskHandle_t *)0x99) == 1);
    CHECK(task_creates == 1 && last_task_fn == (uintptr_t)cb_fn && last_task_stack == 1024 &&
          last_task_prio == 3 && last_task_handle == 0x99);
    CHECK(xTaskCreatePinnedToCore((TaskFunction_t)cb_fn, "n", 2048, NULL, 4, NULL, 1) == 1);
    CHECK(last_task_stack == 2048 && last_task_prio == 4);
    vTaskDelete((TaskHandle_t)0x1);
    CHECK(task_deletes == 1);
    vTaskDelay(5);
    CHECK(task_delays == 1);
    esp_timer_ms_rc = 777;
    CHECK(xTaskGetTickCount() == 777);
    CHECK(xTaskGetTickCountFromISR() == 777);
    current_task = 0x4242;
    CHECK((uintptr_t)xTaskGetCurrentTaskHandle() == 0x4242);
    vTaskSuspend((TaskHandle_t)0x1);
    vTaskSuspendAll();
    CHECK(xTaskResumeAll() == pdTRUE);
    vTaskPrioritySet((TaskHandle_t)0x1, 5);
    CHECK(uxTaskPriorityGet((TaskHandle_t)0x1) == 1);
    xTaskNotifyGive((TaskHandle_t)0x1);
    BaseType_t w2 = 1;
    vTaskNotifyGiveFromISR((TaskHandle_t)0x1, &w2);
    CHECK(strcmp(pcTaskGetName(NULL), "task") == 0);
    vTaskSetThreadLocalStoragePointerAndDelCallback(NULL, 0, NULL, NULL);

    /* ---- queues ---- */
    queue_creates = 0;
    QueueHandle_t q = xQueueCreate(8, 4);
    CHECK((uintptr_t)q == next_queue && queue_len_seen == 8 && queue_item_seen == 4);
    sem_deletes = mutex_deletes = queue_deletes = 0;
    vQueueDelete((QueueHandle_t)0x20000001);
    vQueueDelete((QueueHandle_t)0x30000001);
    vQueueDelete((QueueHandle_t)0x10000001);
    CHECK(sem_deletes == 1 && mutex_deletes == 1 && queue_deletes == 1);

    queue_sends = queue_front_sends = 0;
    queue_send_rc = 1;
    CHECK(xQueueSend(q, (void *)1, 2) == 1);
    CHECK(xQueueSendToFront(q, (void *)2, 3) == 1);
    CHECK(xQueueSendToBack(q, (void *)3, 4) == 1);
    CHECK(queue_sends == 2 && queue_front_sends == 1);
    queue_recvs = 0;
    queue_recv_rc = 1;
    void *got = NULL;
    CHECK(xQueueReceive(q, &got, 5) == 1 && got == (void *)0xABCD);
    CHECK(queue_recvs == 1);
    queue_recv_rc = 0;
    CHECK(xQueueReceive(q, &got, 0) == 0);
    llgo_osal_isr_nest = 1;
    isr_ring_gets = 0;
    isr_ring_get_rc = 1;
    CHECK(xQueueReceive(q, &got, 0) == 1 && isr_ring_gets == 1);
    isr_ring_get_rc = 0;
    CHECK(xQueueReceive(q, &got, 0) == 0);
    llgo_osal_isr_nest = 0;

    queue_recvs = 0;
    queue_send_rc = 1;
    queue_recv_rc = 1;
    CHECK(xQueuePeek(q, &got, 0) == 1 && got == (void *)0xABCD);
    CHECK(queue_recvs == 1);
    queue_recv_rc = 0;
    CHECK(xQueuePeek(q, &got, 0) == 0);
    CHECK(uxQueueMessagesWaiting(q) == 5);
    llgo_osal_isr_nest = 1;
    isr_ring_count_rc = 0;
    CHECK(xQueueIsQueueEmptyFromISR(q) == 1);
    isr_ring_count_rc = 2;
    CHECK(xQueueIsQueueEmptyFromISR(q) == 0);
    llgo_osal_isr_nest = 0;
    CHECK(xQueueIsQueueEmptyFromISR(q) == 0);

    /* ---- semaphores / mutexes ---- */
    sem_creates = 0;
    next_sem = 0x20000011;
    SemaphoreHandle_t s1 = xSemaphoreCreateBinary();
    CHECK(s1 != NULL && sem_creates == 1);
    StaticSemaphore_t store;
    CHECK(xSemaphoreCreateBinaryStatic(&store) != NULL && sem_creates == 2);
    CHECK(xSemaphoreCreateCounting(3, 1) != NULL && sem_creates == 3);
    mutex_creates = 0;
    next_mutex = 0x30000011;
    SemaphoreHandle_t m1 = xSemaphoreCreateMutex();
    CHECK(m1 != NULL && mutex_creates == 1);
    CHECK(xSemaphoreCreateMutexStatic(&store) != NULL && mutex_creates == 2);
    rmutex_creates = 0;
    next_rmutex = 0x30000012;
    SemaphoreHandle_t rm1 = xSemaphoreCreateRecursiveMutex();
    CHECK(rm1 != NULL && rmutex_creates == 1);
    CHECK(xSemaphoreCreateRecursiveMutexStatic(&store) != NULL && rmutex_creates == 2);

    SemaphoreHandle_t sdel = xSemaphoreCreateBinary();
    SemaphoreHandle_t mdel = xSemaphoreCreateMutex();
    SemaphoreHandle_t rdel = xSemaphoreCreateRecursiveMutex();
    sem_deletes = mutex_deletes = 0;
    vSemaphoreDelete(NULL);
    vSemaphoreDelete(sdel);
    vSemaphoreDelete(mdel);
    vSemaphoreDelete(rdel);
    CHECK(sem_deletes == 1 && mutex_deletes == 2);

    sem_takes = 0;
    sem_take_rc = 1;
    CHECK(xSemaphoreTake(s1, 11) == 1 && sem_takes == 1);
    sem_gives = 0;
    CHECK(xSemaphoreGive(s1) == 1 && sem_gives == 1);
    mutex_locks = 0;
    CHECK(xSemaphoreTake(m1, 12) == 1 && mutex_locks == 1);
    mutex_unlocks = 0;
    CHECK(xSemaphoreGive(m1) == 1 && mutex_unlocks == 1);
    CHECK(xSemaphoreTake(NULL, 0) == 0);
    CHECK(xSemaphoreGive(NULL) == 0);
    mutex_locks = 0;
    CHECK(xSemaphoreTakeRecursive(rm1, 13) == 1 && mutex_locks == 1);
    mutex_unlocks = 0;
    CHECK(xSemaphoreGiveRecursive(rm1) == 1 && mutex_unlocks == 1);
    CHECK(xSemaphoreTakeRecursive(NULL, 0) == 0);
    CHECK(xSemaphoreTakeRecursive(s1, 0) == 0);
    CHECK(xSemaphoreGiveRecursive(NULL) == 0);
    CHECK(xSemaphoreGiveRecursive(s1) == 0);

    /* ---- event groups ---- */
    CHECK((uintptr_t)xEventGroupCreate() == next_event);
    vEventGroupDelete((EventGroupHandle_t)next_event);
    CHECK(event_deletes == 1);
    CHECK(xEventGroupSetBits((EventGroupHandle_t)next_event, 2) == 3);
    CHECK(xEventGroupClearBits((EventGroupHandle_t)next_event, 3) == 2);
    CHECK(xEventGroupWaitBits((EventGroupHandle_t)next_event, 1, 0, 0, 0) == 0x99);
    CHECK(xEventGroupWaitBits((EventGroupHandle_t)next_event, 1, 0, 0, portMAX_DELAY) == 0x99);
    CHECK(xEventGroupWaitBits((EventGroupHandle_t)next_event, 1, 0, 0, 0) == 0x99);

    /* ---- heap ---- */
    llgo_heap4_largest_req = 0;
    void *pm = pvPortMalloc(100);
    CHECK(pm != NULL && llgo_heap4_largest_req == 100 && llgo_heap4_largest_get() == 100);
    void *pm2 = pvPortMalloc(50);
    CHECK(pm2 != NULL && llgo_heap4_largest_get() == 100);
    void *pz = pvPortZalloc(16);
    CHECK(pz != NULL);
    vPortFree(pm); vPortFree(pm2); vPortFree(pz);
    CHECK(xPortGetFreeHeapSize() == 0);
    CHECK(llgo_heap4_min_remaining_get() == (size_t)-1);

    /* ---- esp_timer ---- */
    CHECK(esp_timer_create(NULL, NULL) == -1);
    esp_timer_create_args_t targs = { .callback = (esp_timer_cb_t)cb_fn, .arg = (void *)0x33 };
    esp_timer_handle_t th = NULL;
    CHECK(esp_timer_create(&targs, &th) == 0 && (uintptr_t)th == next_timer);
    CHECK(timer_allocs == 1 && timer_setfns == 1 && last_timer_fn == (uintptr_t)cb_fn && last_timer_arg == 0x33);
    timer_arms = timer_disarms = 0;
    CHECK(esp_timer_start_once(th, 1000) == 0);
    CHECK(timer_disarms == 1 && timer_arms == 1 && last_timer_us == 1000 && last_timer_repeat == 0);
    CHECK(esp_timer_start_periodic(th, 2000) == 0);
    CHECK(timer_arms == 2 && last_timer_us == 2000 && last_timer_repeat == 1);
    CHECK(esp_timer_stop(th) == 0 && timer_disarms == 3);
    CHECK(esp_timer_delete(th) == 0 && timer_frees == 1 && timer_disarms == 4);
    timer_active_rc = 1;
    CHECK(esp_timer_is_active(th) == 1);
    timer_active_rc = 0;
    CHECK(esp_timer_is_active(th) == 0);
    llgo_osal_isr_nest = 1;
    timer_arm_remote_calls = 0;
    timer_arm_remote_rc = 1;
    CHECK(esp_timer_start_once(th, 10) == 0 && timer_arm_remote_calls == 1 && last_remote_us == 10);
    CHECK(esp_timer_start_periodic(th, 20) == 0 && last_remote_us == 20 && last_remote_repeat == 1);
    CHECK(esp_timer_stop(th) == 0 && last_remote_repeat == -1);
    timer_arm_remote_rc = 0;
    CHECK(esp_timer_start_once(th, 10) == -1);
    CHECK(esp_timer_start_periodic(th, 20) == -1);
    CHECK(esp_timer_stop(th) == -1);
    llgo_osal_isr_nest = 0;

    /* ---- ring buffer ---- */
    RingbufHandle_t rb = xRingbufferCreate(8, 1);
    CHECK(rb != NULL);
    CHECK(xRingbufferSend(NULL, "a", 1, 0) == pdFALSE);
    CHECK(xRingbufferSend(rb, NULL, 1, 0) == pdFALSE);
    CHECK(xRingbufferSend(rb, NULL, 0, 0) == pdTRUE);
    CHECK(xRingbufferSend(rb, "abcdef", 6, 0) == pdTRUE);
    CHECK(xRingbufferSend(rb, "123", 3, 0) == pdFALSE); /* overflow */
    size_t isz = 0;
    void *it = xRingbufferReceiveUpTo(NULL, &isz, 0, 4);
    CHECK(it == NULL);
    it = xRingbufferReceiveUpTo(rb, &isz, 0, 4);
    CHECK(it != NULL && isz == 4 && memcmp(it, "abcd", 4) == 0);
    vRingbufferReturnItem(rb, it);
    it = xRingbufferReceiveUpTo(rb, NULL, 0, 8);
    CHECK(it != NULL && memcmp(it, "ef", 2) == 0);
    vRingbufferReturnItem(rb, it);
    CHECK(xRingbufferReceiveUpTo(rb, &isz, 0, 4) == NULL);
    vRingbufferReturnItem(NULL, NULL);
    vRingbufferReturnItem(rb, NULL);

    /* Wraparound: head at 6, send 6 bytes splits across the end. */
    CHECK(xRingbufferSend(rb, "abcdef", 6, 0) == pdTRUE);
    it = xRingbufferReceiveUpTo(rb, &isz, 0, 4);
    CHECK(it != NULL && isz == 2 && memcmp(it, "ab", 2) == 0);
    vRingbufferReturnItem(rb, it);
    it = xRingbufferReceiveUpTo(rb, &isz, 0, 8);
    CHECK(it != NULL && isz == 4 && memcmp(it, "cdef", 4) == 0);
    vRingbufferReturnItem(rb, it);
    /* Now head is 12 and tail is 12; send 5 bytes that wrap again. */
    CHECK(xRingbufferSend(rb, "VWXYZ", 5, 0) == pdTRUE);
    it = xRingbufferReceiveUpTo(rb, &isz, 0, 8);
    CHECK(it != NULL && isz == 4 && memcmp(it, "VWXY", 4) == 0);
    vRingbufferReturnItem(rb, it);
    it = xRingbufferReceiveUpTo(rb, &isz, 0, 8);
    CHECK(it != NULL && isz == 1 && memcmp(it, "Z", 1) == 0);
    vRingbufferReturnItem(rb, it);

    UBaseType_t fsz, rsz, wsz, asz, wtsz;
    vRingbufferGetInfo(NULL, &fsz, &rsz, &wsz, &asz, &wtsz);
    CHECK(xRingbufferSend(rb, "abc", 3, 0) == pdTRUE);
    vRingbufferGetInfo(rb, &fsz, &rsz, &wsz, &asz, &wtsz);
    CHECK(fsz == 5 && rsz == 3 && wsz == 5 && asz == 0 && wtsz == 3);
    vRingbufferGetInfo(rb, NULL, NULL, NULL, NULL, NULL);
    vRingbufferDelete(NULL);
    vRingbufferDelete(rb);

    /* ---- heap_caps wrappers and misc stubs ---- */
    blob_mallocs = blob_callocs = blob_frees = 0;
    void *hc = __wrap_heap_caps_malloc(16, 0);
    CHECK(hc != NULL && blob_mallocs == 1);
    __wrap_heap_caps_free(hc);
    CHECK(blob_frees == 1);
    void *hcc = __wrap_heap_caps_calloc(2, 8, 0);
    CHECK(hcc != NULL && blob_callocs == 1);
    __wrap_heap_caps_free(hcc);
    CHECK(blob_frees == 2);

    /* MALLOC_CAP_INTERNAL (1<<7) and MALLOC_CAP_DMA (1<<8) route to the
     * SRAM-only blob allocators; caps without either bit keep the general
     * PSRAM-first path. */
    blob_mallocs = blob_callocs = blob_sram_mallocs = blob_sram_callocs = 0;
    void *hci = __wrap_heap_caps_malloc(24, 1u << 7);
    CHECK(hci != NULL && blob_sram_mallocs == 1 && blob_mallocs == 0);
    __wrap_heap_caps_free(hci);
    void *hcd = __wrap_heap_caps_malloc(24, 1u << 8);
    CHECK(hcd != NULL && blob_sram_mallocs == 2 && blob_mallocs == 0);
    __wrap_heap_caps_free(hcd);
    void *hco = __wrap_heap_caps_malloc(24, 1u << 3);
    CHECK(hco != NULL && blob_mallocs == 1 && blob_sram_mallocs == 2);
    __wrap_heap_caps_free(hco);
    void *hcs = __wrap_heap_caps_calloc(3, 8, (1u << 7) | (1u << 8));
    CHECK(hcs != NULL && blob_sram_callocs == 1 && blob_callocs == 0);
    __wrap_heap_caps_free(hcs);
    void *hcp = __wrap_heap_caps_calloc(3, 8, 0);
    CHECK(hcp != NULL && blob_callocs == 1 && blob_sram_callocs == 1);
    __wrap_heap_caps_free(hcp);
    api_adv_hci_enableScanReqRxdVsEvent(true);
    api_conn_hci_enableChanMapUpdCompVsEvent(true);
    api_scan_hci_enableAdvDiscardVsEvent(true);
    api_sched_txn_bredrIsEnabled(true);

    /* ---- assert wrapper: table slots, refire throttle, overflow ---- */
    ets_printf_calls = 0;
    __wrap_wr_btdm_assert("a.c", 1, 1, 2, 3);
    __wrap_wr_btdm_assert("a.c", 1, 1, 2, 3);
    __wrap_wr_btdm_assert("a.c", 1, 1, 2, 3);
    __wrap_wr_btdm_assert("a.c", 1, 1, 2, 3);
    __wrap_wr_btdm_assert("a.c", 1, 1, 2, 3); /* 5th: throttled */
    CHECK(ets_printf_calls == 4);
    for (int i = 0; i < 8; i++) {
        char name[8] = "f.c";
        name[0] = (char)('a' + i);
        __wrap_wr_btdm_assert(name, i, 0, 0, 0);
    }
    /* Table full: ninth distinct site folds into slot 7. */
    __wrap_wr_btdm_assert("z.c", 99, 0, 0, 0);
    CHECK(ets_printf_calls > 4);
    for (int i = 0; i < 65536; i++) __wrap_wr_btdm_assert("a.c", 1, 0, 0, 0);

    /* ---- IDF log route ---- */
    ets_printf_calls = 0;
    ets_delay_calls = 0;
    CHECK(call_log_out("hello") == 5);
    CHECK(ets_printf_calls == 1 && ets_delay_calls == 1 && ets_delay_last == 3000);
    char longfmt[400];
    memset(longfmt, 'x', sizeof longfmt - 1);
    longfmt[sizeof longfmt - 1] = 0;
    { int lr = call_log_out("%s", longfmt); if (lr != 255) printf("long log r=%d\n", lr); CHECK(lr == 255); }

    CHECK(llgo_bluedroid_cfg_hash == 0x61311000u);
    printf("freertos_shim_test ok\n");
    return 0;
}
