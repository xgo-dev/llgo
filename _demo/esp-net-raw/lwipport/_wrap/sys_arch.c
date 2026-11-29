/* sys_arch.c - the lwIP OS-adapter for the llgo fiber runtime, no FreeRTOS.
 *
 * Every primitive maps onto an existing wifi-OSAL export (the same Go
 * exports the closed-source blob's wifi_osi_funcs_t table binds), so this
 * file is pure C and the OSAL stays untouched:
 *
 *   lwIP                    OSAL mechanism (llgo fiber runtime)
 *   ----------------------  ------------------------------------------
 *   sys_sem_*               counting semaphore (chan struct{} buffer)
 *   sys_mutex_*             recursive mutex (sync.Mutex + owner/count)
 *   sys_mbox_*              OSAL queue of 4-byte pointer slots
 *   sys_thread_new          OSAL task = goroutine + C trampoline
 *                           (llgo_osal_run_task); sync-start, the
 *                           creator blocks until identity is installed
 *   sys_now / sys_jiffies   cycle-CSR microseconds / 1000
 *   sys_arch_protect        mintthresh interrupt mask + Go-side
 *                           yield-suppression counter (the wifi OSAL's
 *                           critical section; a blocking call inside the
 *                           region fails loudly instead of deadlocking)
 *
 * Timeout conventions (lwIP 2.2 sys.h): a 0 timeout means "wait forever",
 * SYS_ARCH_TIMEOUT (0xffffffff) is the return value for "timed out"; the
 * OSAL spells "forever" as OSAL_TIME_BLOCKING (0xffffffff). The two forms
 * are translated here - lwIP never passes 0xffffffff as a real deadline.
 *
 * The RX path never posts from a true interrupt context: the pp task is a
 * goroutine (the wifi OSAL's task->goroutine bridge), and probe G0 asserts
 * is-from-interrupt == 0 inside the RX callback before the netif goes up
 * (see netif_wifi.c). That is what makes a simple int-mask critical
 * section a sound sys_arch_protect: no ISR ever enters lwIP code.
 */
#include <stdint.h>
#include <stdio.h>

#include "lwip/opt.h"
#include "lwip/sys.h"
#include "lwip/err.h"

/* OSAL exports (osal/exported.go) - C ABI, uint32 handles. */
extern uint32_t llgo_osal_semphr_create(uint32_t max, uint32_t init);
extern void llgo_osal_semphr_delete(uint32_t h);
extern int32_t llgo_osal_semphr_take(uint32_t h, uint32_t tick_ms);
extern int32_t llgo_osal_semphr_give(uint32_t h);
extern uint32_t llgo_osal_mutex_create(void);
extern void llgo_osal_mutex_delete(uint32_t h);
extern int32_t llgo_osal_mutex_lock(uint32_t h, uint32_t tick_ms);
extern int32_t llgo_osal_mutex_unlock(uint32_t h);
extern uint32_t llgo_osal_queue_create(uint32_t len, uint32_t item_size);
extern void llgo_osal_queue_delete(uint32_t h);
extern int32_t llgo_osal_queue_send(uint32_t h, uint32_t item, uint32_t tick_ms);
extern int32_t llgo_osal_queue_recv(uint32_t h, uint32_t item, uint32_t tick_ms);
extern int32_t llgo_osal_queue_recv_taskonly(uint32_t h, uint32_t item, uint32_t tick_ms);
extern int32_t llgo_osal_task_create_retiring(uint32_t fn, uint32_t name, uint32_t stack,
                                     uint32_t param, uint32_t prio,
                                     uint32_t handle_out);
extern int64_t llgo_osal_esp_timer_get_time(void);
extern uint32_t llgo_osal_wifi_int_disable(void *mux);
extern void llgo_osal_wifi_int_restore(void *mux, uint32_t prev);

/* The OSAL's "wait forever" tick count (OSAL_TIME_BLOCKING). */
/* ---- bring-up counters (removed once the OOM hunt settles) ---- */
static volatile uint32_t s_fetch_n, s_sem_n, s_post_n, s_prot_n;

int32_t
llgo_lwip_sysstats(void)
{
  printf("net-raw: sys fetch=%d sem=%d post=%d prot=%d\n",
         (int)s_fetch_n, (int)s_sem_n, (int)s_post_n, (int)s_prot_n);
  return (int32_t)(s_fetch_n + s_sem_n + s_post_n + s_prot_n);
}

#define OSAL_TIME_BLOCKING 0xffffffffu

void
sys_init(void)
{
}

/* ---- time ---- */

u32_t
sys_now(void)
{
  return (u32_t)(llgo_osal_esp_timer_get_time() / 1000);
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
  /* lwIP semaphores are signaling primitives whose give side may run
   * ahead of the wait side (select events, op-done handshakes), so the
   * capacity is the OSAL's counting maximum, not 1. chan struct{} buffers
   * store no elements, so the capacity costs no memory. */
  *sem = llgo_osal_semphr_create(0xffffu, count);
  return (*sem != 0) ? ERR_OK : ERR_MEM;
}

void
sys_sem_free(sys_sem_t *sem)
{
  if (sys_sem_valid(sem)) {
    llgo_osal_semphr_delete(*sem);
    sys_sem_set_invalid(sem);
  }
}

void
sys_sem_signal(sys_sem_t *sem)
{
  if (sys_sem_valid(sem)) {
    llgo_osal_semphr_give(*sem);
  }
}

u32_t
sys_arch_sem_wait(sys_sem_t *sem, u32_t timeout)
{
  u32_t start;
  s_sem_n++;
  if (!sys_sem_valid(sem)) {
    return SYS_ARCH_TIMEOUT;
  }
  start = sys_now();
  if (!llgo_osal_semphr_take(*sem,
                             timeout == 0 ? OSAL_TIME_BLOCKING : timeout)) {
    return SYS_ARCH_TIMEOUT;
  }
  return sys_now() - start;
}

/* ---- mutexes ---- */

err_t
sys_mutex_new(sys_mutex_t *mutex)
{
  *mutex = llgo_osal_mutex_create();
  return (*mutex != 0) ? ERR_OK : ERR_MEM;
}

void
sys_mutex_free(sys_mutex_t *mutex)
{
  if (*mutex != 0) {
    llgo_osal_mutex_delete(*mutex);
    *mutex = 0;
  }
}

void
sys_mutex_lock(sys_mutex_t *mutex)
{
  if (*mutex != 0) {
    llgo_osal_mutex_lock(*mutex, OSAL_TIME_BLOCKING);
  }
}

void
sys_mutex_unlock(sys_mutex_t *mutex)
{
  if (*mutex != 0) {
    llgo_osal_mutex_unlock(*mutex);
  }
}

/* ---- mailboxes (4-byte pointer slots - every lwIP mbox message is a
 * pointer, and the OSAL queue copies that many bytes per item) ---- */

err_t
sys_mbox_new(sys_mbox_t *mbox, int size)
{
  if (size <= 0) {
    size = 1;
  }
  *mbox = llgo_osal_queue_create((uint32_t)size, 4);
  return (*mbox != 0) ? ERR_OK : ERR_MEM;
}

void
sys_mbox_free(sys_mbox_t *mbox)
{
  if (sys_mbox_valid(mbox)) {
    /* lwIP frees an mbox only when its owner drained it (api_msg.c and
     * sockets.c assert emptiness first); the OSAL tombstones the handle. */
    llgo_osal_queue_delete(*mbox);
    sys_mbox_set_invalid(mbox);
  }
}

void
sys_mbox_post(sys_mbox_t *mbox, void *msg)
{
  while (sys_mbox_valid(mbox)) {
    if (llgo_osal_queue_send(*mbox, (uint32_t)&msg, OSAL_TIME_BLOCKING)) {
      return;
    }
  }
}

err_t
sys_mbox_trypost(sys_mbox_t *mbox, void *msg)
{
  s_post_n++;
  if (!sys_mbox_valid(mbox)) {
    return ERR_MEM;
  }
  return llgo_osal_queue_send(*mbox, (uint32_t)&msg, 0) ? ERR_OK : ERR_MEM;
}

err_t
sys_mbox_trypost_fromisr(sys_mbox_t *mbox, void *msg)
{
  /* No lwIP code ever runs in interrupt context on this port (the RX
   * callback arrives on the pp-task goroutine, proven by probe G0); this
   * entry exists only for the header contract. */
  return sys_mbox_trypost(mbox, msg);
}

u32_t
sys_arch_mbox_fetch(sys_mbox_t *mbox, void **msg, u32_t timeout)
{
  void *out = 0;
  u32_t start;
  s_fetch_n++;
  if (!sys_mbox_valid(mbox)) {
    return SYS_ARCH_TIMEOUT;
  }
  start = sys_now();
  if (!llgo_osal_queue_recv_taskonly(*mbox, (uint32_t)&out,
                                     timeout == 0 ? OSAL_TIME_BLOCKING : timeout)) {
    return SYS_ARCH_TIMEOUT;
  }
  if (msg != NULL) {
    *msg = out;
  }
  return sys_now() - start;
}

u32_t
sys_arch_mbox_tryfetch(sys_mbox_t *mbox, void **msg)
{
  void *out = 0;
  if (!sys_mbox_valid(mbox)) {
    return SYS_ARCH_TIMEOUT;
  }
  if (!llgo_osal_queue_recv(*mbox, (uint32_t)&out, 0)) {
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
  uint32_t handle = 0;
  /* The OSAL task is a goroutine running the C entry through
   * llgo_osal_run_task; stacksize is advisory (fiber stacks grow on
   * demand, the C backing stack doubles the request). The creator blocks
   * until the goroutine installed its identity - lwIP's tcpip thread
   * starts fully synchronized. */
  (void)llgo_osal_task_create_retiring((uint32_t)(uintptr_t)thread,
                              (uint32_t)(uintptr_t)name,
                              (uint32_t)stacksize, (uint32_t)(uintptr_t)arg,
                              (uint32_t)prio, (uint32_t)(uintptr_t)&handle);
  return handle;
}

/* ---- critical sections ---- */

sys_prot_t
sys_arch_protect(void)
{
  s_prot_n++;
  return (sys_prot_t)llgo_osal_wifi_int_disable(0);
}

void
sys_arch_unprotect(sys_prot_t pval)
{
  llgo_osal_wifi_int_restore(0, (uint32_t)pval);
}
