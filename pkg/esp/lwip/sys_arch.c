//go:build llgo && baremetal && (esp32c3flash || esp32s31 || esp32s3)

/* sys_arch.c - lwIP OS-mode adapter for the ESP32-C3 bare-metal espradio OSAL.
 *
 * Maps lwIP's sys_sem / sys_mutex / sys_mbox / sys_thread / sys_arch_protect
 * onto the existing espradio_* Go/C OSAL primitives running on llgo's fiber
 * scheduler (no FreeRTOS).
 */
#include <stdint.h>
#include <stddef.h>

#include "lwip/opt.h"
#include "lwip/sys.h"
#include "lwip/err.h"

/* espradio OSAL primitives (radio/osal.go & radio/_wrap/osi.c) */
extern uint64_t espradio_time_us_now(void);
extern void espradio_task_yield_go(void);
extern int32_t espradio_task_ms_to_tick(uint32_t ms);
extern void *espradio_semphr_create(uint32_t max_count, uint32_t init_count);
extern void espradio_semphr_delete(void *semphr);
extern int32_t espradio_semphr_take(void *semphr, uint32_t block_time_tick);
extern int32_t espradio_semphr_give(void *semphr);
extern void *espradio_recursive_mutex_create(void);
extern void espradio_mutex_delete(void *mutex);
extern int32_t espradio_mutex_lock(void *mutex);
extern int32_t espradio_mutex_unlock(void *mutex);
extern void *espradio_generic_queue_create(uint32_t queue_len, uint32_t item_size);
extern void espradio_generic_queue_delete(void *queue);
extern int32_t espradio_queue_send(void *queue, void *item, uint32_t block_time_tick);
extern int32_t espradio_queue_recv(void *queue, void *item, uint32_t block_time_tick);
extern int32_t espradio_task_create_pinned_to_core(void *task_func, const char *name,
                                                   uint32_t stack_depth, void *param,
                                                   uint32_t prio, void **task_handle,
                                                   uint32_t core_id);
extern uint32_t espradio_wifi_int_disable(void *mux);
extern void espradio_wifi_int_restore(void *mux, uint32_t prev);

#define ESPRADIO_TIME_BLOCKING 0xffffffffu

/* Used by cc.h (LWIP_RAND) and net_glue.c (llgo_net_now_ms). */
__attribute__((weak)) int64_t
llgo_osal_esp_timer_get_time(void)
{
  return (int64_t)espradio_time_us_now();
}

void
sys_init(void)
{
}

/* ---- time ---- */

u32_t
sys_now(void)
{
  return (u32_t)(espradio_time_us_now() / 1000ULL);
}

u32_t
sys_jiffies(void)
{
  return sys_now();
}

/* ---- semaphores ---- */

err_t
sys_sem_new(sys_sem_t *sem, u8_t count)
{
  void *p = espradio_semphr_create(0xffffu, (uint32_t)count);
  *sem = (sys_sem_t)(uintptr_t)p;
  return (*sem != SYS_SEM_NULL) ? ERR_OK : ERR_MEM;
}

void
sys_sem_free(sys_sem_t *sem)
{
  if (sys_sem_valid(sem)) {
    espradio_semphr_delete((void *)(uintptr_t)*sem);
    sys_sem_set_invalid(sem);
  }
}

void
sys_sem_signal(sys_sem_t *sem)
{
  if (sys_sem_valid(sem)) {
    espradio_semphr_give((void *)(uintptr_t)*sem);
  }
}

u32_t
sys_arch_sem_wait(sys_sem_t *sem, u32_t timeout)
{
  u32_t start;
  void *p;
  if (!sys_sem_valid(sem)) {
    return SYS_ARCH_TIMEOUT;
  }
  p = (void *)(uintptr_t)*sem;
  start = sys_now();
  if (timeout == 0) {
    if (!espradio_semphr_take(p, ESPRADIO_TIME_BLOCKING)) {
      return SYS_ARCH_TIMEOUT;
    }
    return sys_now() - start;
  }
  /* Slice into <=1000ms chunks so ms * 16000 never overflows uint32_t. */
  for (;;) {
    u32_t elapsed = sys_now() - start;
    u32_t rem;
    u32_t slice;
    if (elapsed >= timeout) {
      return SYS_ARCH_TIMEOUT;
    }
    rem = timeout - elapsed;
    slice = (rem > 1000u) ? 1000u : rem;
    if (espradio_semphr_take(p, (u32_t)espradio_task_ms_to_tick(slice))) {
      return sys_now() - start;
    }
  }
}

/* ---- mutexes ---- */

err_t
sys_mutex_new(sys_mutex_t *mutex)
{
  void *p = espradio_recursive_mutex_create();
  *mutex = (sys_mutex_t)(uintptr_t)p;
  return (*mutex != 0) ? ERR_OK : ERR_MEM;
}

void
sys_mutex_free(sys_mutex_t *mutex)
{
  if (*mutex != 0) {
    espradio_mutex_delete((void *)(uintptr_t)*mutex);
    *mutex = 0;
  }
}

void
sys_mutex_lock(sys_mutex_t *mutex)
{
  if (*mutex != 0) {
    void *p = (void *)(uintptr_t)*mutex;
    while (!espradio_mutex_lock(p)) {
      espradio_task_yield_go();
    }
  }
}

void
sys_mutex_unlock(sys_mutex_t *mutex)
{
  if (*mutex != 0) {
    espradio_mutex_unlock((void *)(uintptr_t)*mutex);
  }
}

/* ---- mailboxes (4-byte pointer slots) ---- */

err_t
sys_mbox_new(sys_mbox_t *mbox, int size)
{
  void *q;
  if (size <= 0) {
    size = 1;
  }
  q = espradio_generic_queue_create((uint32_t)size, (uint32_t)sizeof(void *));
  *mbox = (sys_mbox_t)(uintptr_t)q;
  return (*mbox != SYS_MBOX_NULL) ? ERR_OK : ERR_MEM;
}

void
sys_mbox_free(sys_mbox_t *mbox)
{
  if (sys_mbox_valid(mbox)) {
    espradio_generic_queue_delete((void *)(uintptr_t)*mbox);
    sys_mbox_set_invalid(mbox);
  }
}

void
sys_mbox_post(sys_mbox_t *mbox, void *msg)
{
  while (sys_mbox_valid(mbox)) {
    if (espradio_queue_send((void *)(uintptr_t)*mbox, &msg, 0)) {
      return;
    }
    espradio_task_yield_go();
  }
}

err_t
sys_mbox_trypost(sys_mbox_t *mbox, void *msg)
{
  if (!sys_mbox_valid(mbox)) {
    return ERR_MEM;
  }
  return espradio_queue_send((void *)(uintptr_t)*mbox, &msg, 0) ? ERR_OK : ERR_MEM;
}

err_t
sys_mbox_trypost_fromisr(sys_mbox_t *mbox, void *msg)
{
  return sys_mbox_trypost(mbox, msg);
}

u32_t
sys_arch_mbox_fetch(sys_mbox_t *mbox, void **msg, u32_t timeout)
{
  void *out = NULL;
  void *q;
  u32_t start;
  if (!sys_mbox_valid(mbox)) {
    return SYS_ARCH_TIMEOUT;
  }
  q = (void *)(uintptr_t)*mbox;
  start = sys_now();
  for (;;) {
    u32_t wait_ms = 10u;
    if (timeout != 0) {
      u32_t elapsed = sys_now() - start;
      if (elapsed >= timeout) {
        return SYS_ARCH_TIMEOUT;
      }
      u32_t rem = timeout - elapsed;
      if (rem < wait_ms) {
        wait_ms = rem;
      }
    }
    if (espradio_queue_recv(q, &out, wait_ms)) {
      if (msg != NULL) {
        *msg = out;
      }
      return sys_now() - start;
    }
  }
}

u32_t
sys_arch_mbox_tryfetch(sys_mbox_t *mbox, void **msg)
{
  void *out = NULL;
  if (!sys_mbox_valid(mbox)) {
    return SYS_ARCH_TIMEOUT;
  }
  if (!espradio_queue_recv((void *)(uintptr_t)*mbox, &out, 0)) {
    return SYS_ARCH_TIMEOUT;
  }
  if (msg != NULL) {
    *msg = out;
  }
  return 0;
}

/* ---- threads ---- */

sys_thread_t
sys_thread_new(const char *name, lwip_thread_fn thread, void *arg,
               int stacksize, int prio)
{
  void *handle = NULL;
  (void)espradio_task_create_pinned_to_core((void *)thread, name,
                                            (uint32_t)stacksize, arg,
                                            (uint32_t)prio, &handle, 0);
  return (sys_thread_t)(uintptr_t)handle;
}

/* ---- critical sections ---- */

sys_prot_t
sys_arch_protect(void)
{
  return (sys_prot_t)espradio_wifi_int_disable(NULL);
}

void
sys_arch_unprotect(sys_prot_t pval)
{
  espradio_wifi_int_restore(NULL, (uint32_t)pval);
}
