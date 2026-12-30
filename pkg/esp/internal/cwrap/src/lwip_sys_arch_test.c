/* Host coverage harness for lwip/_wrap/sys_arch.c. The espradio OSAL
 * primitives are stubbed with scriptable results and a stepping clock so
 * every timeout and retry loop terminates deterministically. */
#include "../../../lwip/_wrap/sys_arch.c"
#include <stdio.h>

static uint64_t now_us;
static uint64_t now_step_us;

static void *next_sem, *next_mutex, *next_queue;
static int sem_creates, sem_deletes, sem_gives, sem_takes;
static int sem_take_fail;      /* fail the next N takes */
static uint32_t last_sem_tick;
static int mutex_creates, mutex_deletes, mutex_locks, mutex_unlocks;
static int mutex_lock_fail;
static int queue_creates, queue_deletes, queue_sends, queue_recvs;
static uint32_t last_queue_len, last_queue_item;
static int queue_send_fail, queue_recv_fail;
static void *recv_value;
static int yields;
static int task_create_calls;
static void *task_fn_seen, *task_arg_seen, *task_handle_seen;
static uint32_t task_stack_seen, task_prio_seen;
static int int_disables, int_restores;

uint64_t espradio_time_us_now(void) {
    uint64_t v = now_us;
    now_us += now_step_us;
    return v;
}
void espradio_task_yield_go(void) { yields++; }
int32_t espradio_task_ms_to_tick(uint32_t ms) { return (int32_t)ms; }
void *espradio_semphr_create(uint32_t max_count, uint32_t init_count) {
    (void)max_count; (void)init_count;
    sem_creates++;
    return next_sem;
}
void espradio_semphr_delete(void *s) { (void)s; sem_deletes++; }
int32_t espradio_semphr_take(void *s, uint32_t tick) {
    (void)s;
    sem_takes++;
    last_sem_tick = tick;
    if (sem_take_fail > 0) { sem_take_fail--; return 0; }
    return 1;
}
int32_t espradio_semphr_give(void *s) { (void)s; sem_gives++; return 1; }
void *espradio_recursive_mutex_create(void) { mutex_creates++; return next_mutex; }
void espradio_mutex_delete(void *m) { (void)m; mutex_deletes++; }
int32_t espradio_mutex_lock(void *m) {
    (void)m;
    mutex_locks++;
    if (mutex_lock_fail > 0) { mutex_lock_fail--; return 0; }
    return 1;
}
int32_t espradio_mutex_unlock(void *m) { (void)m; mutex_unlocks++; return 1; }
void *espradio_generic_queue_create(uint32_t len, uint32_t item) {
    queue_creates++;
    last_queue_len = len;
    last_queue_item = item;
    return next_queue;
}
void espradio_generic_queue_delete(void *q) { (void)q; queue_deletes++; }
int32_t espradio_queue_send(void *q, void *item, uint32_t tick) {
    (void)q; (void)item; (void)tick;
    queue_sends++;
    if (queue_send_fail > 0) { queue_send_fail--; return 0; }
    return 1;
}
int32_t espradio_queue_recv(void *q, void *item, uint32_t tick) {
    (void)q; (void)tick;
    queue_recvs++;
    if (queue_recv_fail) return 0;
    *(void **)item = recv_value;
    return 1;
}
int32_t espradio_task_create_pinned_to_core(void *fn, const char *name, uint32_t stack,
                                            void *param, uint32_t prio, void **handle,
                                            uint32_t core) {
    (void)name; (void)core;
    task_create_calls++;
    task_fn_seen = fn; task_arg_seen = param;
    task_stack_seen = stack; task_prio_seen = prio;
    *handle = task_handle_seen;
    return 0;
}
uint32_t espradio_wifi_int_disable(void *mux) { (void)mux; int_disables++; return 0x77u; }
void espradio_wifi_int_restore(void *mux, uint32_t prev) {
    (void)mux;
    int_restores++;
    if (prev != 0x77u) printf("FAIL bad prot value\n");
}

#define CHECK(cond) do { if (!(cond)) { printf("FAIL %s:%d: %s\n", __FILE__, __LINE__, #cond); return 1; } } while (0)

static void noop_thread(void *arg) { (void)arg; }

int main(void) {
    /* ---- init/time ---- */
    sys_init();
    now_us = 1234567;
    CHECK(sys_now() == 1234);
    CHECK(sys_jiffies() == 1234);
    now_us = 5000;
    CHECK(llgo_osal_esp_timer_get_time() == 5000);

    /* ---- semaphores ---- */
    sys_sem_t sem = (sys_sem_t)0;
    next_sem = NULL;
    CHECK(sys_sem_new(&sem, 0) == ERR_MEM);
    next_sem = (void *)0x100;
    CHECK(sys_sem_new(&sem, 1) == ERR_OK);
    CHECK((void *)(uintptr_t)sem == (void *)0x100);
    sys_sem_free(&sem);
    CHECK(sem_deletes == 1);
    sys_sem_free(&sem); /* already invalid */
    CHECK(sem_deletes == 1);
    sem = (sys_sem_t)(uintptr_t)0x100;
    sys_sem_signal(&sem);
    CHECK(sem_gives == 1);
    sys_sem_set_invalid(&sem);
    sys_sem_signal(&sem);
    CHECK(sem_gives == 1);

    /* arch_sem_wait: invalid, timeout==0 success/failure, timeout expiry,
     * and a chunked wait that eventually succeeds. */
    sem = 0;
    CHECK(sys_arch_sem_wait(&sem, 0) == SYS_ARCH_TIMEOUT);
    sem = (sys_sem_t)(uintptr_t)0x100;
    now_us = 0;
    now_step_us = 0;
    sem_take_fail = 0;
    CHECK(sys_arch_sem_wait(&sem, 0) == 0);
    sem_take_fail = 1;
    CHECK(sys_arch_sem_wait(&sem, 0) == SYS_ARCH_TIMEOUT);
    sem_take_fail = 0;

    /* timeout already elapsed on the first check. */
    now_us = 0;
    CHECK(sys_arch_sem_wait(&sem, 0) == 0);
    now_us = 0;
    now_step_us = 0;
    /* timeout==1: first loop elapsed 0 < 1, take fails, next sys_now still 0
     * would loop forever; advance the clock on each tick via now_step_us. */
    now_step_us = 2000; /* 2ms per sys_now call */
    sem_take_fail = 100;
    CHECK(sys_arch_sem_wait(&sem, 5) == SYS_ARCH_TIMEOUT);
    /* Chunked: timeout 2500ms, take fails twice then succeeds. */
    now_us = 0;
    now_step_us = 0;
    sem_take_fail = 0;
    /* Force the first take to fail; the second succeeds without advancing
     * the clock so elapsed stays 0. */
    sem_take_fail = 1;
    CHECK(sys_arch_sem_wait(&sem, 2500) == 0);
    CHECK(sem_takes > 0);
    sem_take_fail = 0;

    /* ---- mutexes ---- */
    sys_mutex_t mu = 0;
    next_mutex = NULL;
    CHECK(sys_mutex_new(&mu) == ERR_MEM);
    next_mutex = (void *)0x200;
    CHECK(sys_mutex_new(&mu) == ERR_OK);
    sys_mutex_free(&mu);
    CHECK(mutex_deletes == 1 && mu == 0);
    sys_mutex_free(&mu);
    CHECK(mutex_deletes == 1);
    sys_mutex_lock(&mu); /* zero mutex: no-op */
    CHECK(mutex_locks == 0);
    sys_mutex_unlock(&mu);
    CHECK(mutex_unlocks == 0);
    mu = (sys_mutex_t)(uintptr_t)0x200;
    mutex_lock_fail = 2;
    yields = 0;
    sys_mutex_lock(&mu);
    CHECK(mutex_locks == 3 && yields == 2);
    sys_mutex_unlock(&mu);
    CHECK(mutex_unlocks == 1);

    /* ---- mailboxes ---- */
    sys_mbox_t mb = 0;
    next_queue = NULL;
    CHECK(sys_mbox_new(&mb, 4) == ERR_MEM);
    CHECK(queue_creates == 1 && last_queue_len == 4 && last_queue_item == sizeof(void *));
    next_queue = (void *)0x300;
    CHECK(sys_mbox_new(&mb, 0) == ERR_OK);
    CHECK(queue_creates == 2 && last_queue_len == 1);
    sys_mbox_free(&mb);
    CHECK(queue_deletes == 1);
    sys_mbox_free(&mb);
    CHECK(queue_deletes == 1);

    mb = (sys_mbox_t)(uintptr_t)0x300;
    /* post retries until send succeeds. */
    queue_send_fail = 2;
    yields = 0;
    sys_mbox_post(&mb, (void *)0xabc);
    CHECK(queue_sends == 3 && yields == 2);
    queue_send_fail = 0;
    /* post on invalid mbox is a no-op. */
    sys_mbox_set_invalid(&mb);
    int sends_before = queue_sends;
    sys_mbox_post(&mb, (void *)0xabc);
    CHECK(queue_sends == sends_before);

    CHECK(sys_mbox_trypost(&mb, NULL) == ERR_MEM);
    mb = (sys_mbox_t)(uintptr_t)0x300;
    queue_send_fail = 1;
    CHECK(sys_mbox_trypost(&mb, NULL) == ERR_MEM);
    queue_send_fail = 0;
    CHECK(sys_mbox_trypost(&mb, NULL) == ERR_OK);
    CHECK(sys_mbox_trypost_fromisr(&mb, NULL) == ERR_OK);

    /* fetch / tryfetch */
    sys_mbox_set_invalid(&mb);
    void *msg = NULL;
    CHECK(sys_arch_mbox_fetch(&mb, &msg, 0) == SYS_ARCH_TIMEOUT);
    CHECK(sys_arch_mbox_tryfetch(&mb, &msg) == SYS_ARCH_TIMEOUT);
    mb = (sys_mbox_t)(uintptr_t)0x300;
    recv_value = (void *)0xbeef;
    queue_recv_fail = 0;
    now_us = 0;
    now_step_us = 0;
    CHECK(sys_arch_mbox_fetch(&mb, &msg, 0) == 0);
    CHECK(msg == (void *)0xbeef);
    msg = NULL;
    CHECK(sys_arch_mbox_fetch(&mb, NULL, 0) == 0);
    CHECK(msg == NULL);
    CHECK(sys_arch_mbox_tryfetch(&mb, &msg) == 0);
    CHECK(msg == (void *)0xbeef);
    msg = NULL;
    CHECK(sys_arch_mbox_tryfetch(&mb, NULL) == 0);
    queue_recv_fail = 1;
    CHECK(sys_arch_mbox_tryfetch(&mb, &msg) == SYS_ARCH_TIMEOUT);

    /* fetch timeout: clock advances 20ms per sys_now call, so elapsed
     * reaches the timeout after a few recv attempts. */
    queue_recv_fail = 1;
    now_us = 0;
    now_step_us = 20000;
    CHECK(sys_arch_mbox_fetch(&mb, &msg, 30) == SYS_ARCH_TIMEOUT);
    now_step_us = 0;

    /* ---- threads ---- */
    task_handle_seen = (void *)0x400;
    CHECK((void *)(uintptr_t)sys_thread_new("t", noop_thread, (void *)0x55, 1024, 3) == (void *)0x400);
    CHECK(task_create_calls == 1 && task_fn_seen == (void *)noop_thread &&
          task_arg_seen == (void *)0x55 && task_stack_seen == 1024 && task_prio_seen == 3);

    /* ---- critical sections ---- */
    CHECK(sys_arch_protect() == 0x77u);
    sys_arch_unprotect(0x77u);
    CHECK(int_disables == 1 && int_restores == 1);

    printf("lwip_sys_arch_test ok\n");
    return 0;
}
