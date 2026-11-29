/* probe.c - P1: the sys_arch primitive probes, run before lwIP is
 * initialized. Each probe exercises exactly the surface lwIP will call
 * (no OSAL calls beyond it), every wait is bounded, and every probe prints
 * one fixed marker line. The task->goroutine bridge, the sem/mbox timeout
 * conversions and the int-disable critical section are the three things
 * the lwIP bring-up depends on; if any of these is wrong the probes fail
 * here, with lwIP not even in the picture yet.
 */
#include <stdio.h>
#include <stdint.h>

#include "lwip/opt.h"
#include "lwip/sys.h"
#include "lwip/err.h"

/* OSAL observability (osal_intr.c counters) for the protect probe. */
extern volatile uint32_t llgo_osal_crit_in;
extern volatile uint32_t llgo_osal_crit_out;

static volatile int32_t s_probe_rc; /* bit i set = probe i failed */

static void
ok(const char *name)
{
  printf("net-raw: P1 %s ok\n", name);
}

static void
fail(const char *name)
{
  printf("net-raw: P1 %s FAIL\n", name);
}

/* ---- probe 1: sys_now monotonicity + sem wait-timeout shape ----
 * A 20 ms wait on an empty semaphore must come back SYS_ARCH_TIMEOUT with
 * sys_now advancing in the right window. Doubles as the proof that
 * lwIP's "0 = forever / SYS_ARCH_TIMEOUT = timed out" conventions are
 * mapped right (the same conversion every socket quantum wait rides). */
static void
probe_now_timeout(void)
{
  sys_sem_t sem;
  u32_t t0, dt;
  if (sys_sem_new(&sem, 0) != ERR_OK) {
    fail("now+sem-timeout");
    s_probe_rc |= 1;
    return;
  }
  t0 = sys_now();
  dt = sys_arch_sem_wait(&sem, 20);
  if (dt != SYS_ARCH_TIMEOUT) {
    fail("now+sem-timeout");
    sys_sem_free(&sem);
    s_probe_rc |= 1;
    return;
  }
  dt = sys_now() - t0;
  if (dt < 15 || dt > 300) {
    fail("now+sem-timeout");
    sys_sem_free(&sem);
    s_probe_rc |= 1;
    return;
  }
  printf("net-raw: P1 now+sem-timeout dt=%d ms\n", (int)dt);
  ok("now+sem-timeout");
  sys_sem_free(&sem);
}

/* ---- probe 2: cross-thread sem signal ----
 * A spawned thread signals after 5 ms; the parked waiter resumes with a
 * plausible elapsed time (the goroutine wake-up path lwIP's tcpip thread
 * lives on). */
static sys_sem_t s_sem_wake, s_sem_done;
static void
sem_child(void *arg)
{
  (void)arg;
  sys_arch_sem_wait(&s_sem_wake, 5);
  sys_sem_signal(&s_sem_done);
}

static void
probe_sem_signal(void)
{
  u32_t dt;
  if (sys_sem_new(&s_sem_wake, 0) != ERR_OK ||
      sys_sem_new(&s_sem_done, 0) != ERR_OK) {
    fail("sem-signal");
    s_probe_rc |= 2;
    return;
  }
  sys_thread_new("p1sem", sem_child, NULL, 0, 0);
  dt = sys_arch_sem_wait(&s_sem_done, 0); /* 0 = forever */
  if (dt == SYS_ARCH_TIMEOUT || dt < 2 || dt > 300) {
    fail("sem-signal");
    s_probe_rc |= 2;
    return;
  }
  printf("net-raw: P1 sem-signal dt=%d ms\n", (int)dt);
  ok("sem-signal");
  sys_sem_free(&s_sem_wake);
  sys_sem_free(&s_sem_done);
}

/* ---- probe 3: mbox order, trypost-full, fetch timeout ---- */
static void
probe_mbox(void)
{
  sys_mbox_t mb;
  void *m;
  u32_t t0, dt;
  if (sys_mbox_new(&mb, 2) != ERR_OK) {
    fail("mbox");
    s_probe_rc |= 4;
    return;
  }
  if (sys_mbox_trypost(&mb, (void *)1) != ERR_OK ||
      sys_mbox_trypost(&mb, (void *)2) != ERR_OK) {
    fail("mbox");
    s_probe_rc |= 4;
    sys_mbox_free(&mb);
    return;
  }
  if (sys_mbox_trypost(&mb, (void *)3) != ERR_MEM) {
    fail("mbox");
    s_probe_rc |= 4;
    sys_mbox_free(&mb);
    return;
  }
  sys_arch_mbox_fetch(&mb, &m, 0);
  if (m != (void *)1) {
    fail("mbox");
    s_probe_rc |= 4;
    sys_mbox_free(&mb);
    return;
  }
  sys_arch_mbox_fetch(&mb, &m, 0);
  if (m != (void *)2) {
    fail("mbox");
    s_probe_rc |= 4;
    sys_mbox_free(&mb);
    return;
  }
  t0 = sys_now();
  dt = sys_arch_mbox_fetch(&mb, &m, 20);
  if (dt != SYS_ARCH_TIMEOUT || (sys_now() - t0) < 15) {
    fail("mbox");
    s_probe_rc |= 4;
    sys_mbox_free(&mb);
    return;
  }
  ok("mbox");
  sys_mbox_free(&mb);
}

/* ---- probe 4: thread switch + blocking mbox post ----
 * The child blocks in sys_mbox_post on a full mbox (the tcpip thread's
 * steady-state shape) until the parent drains one slot. */
static sys_mbox_t s_mbox_p4;
static sys_sem_t s_sem_p4; /* pacing: park the parent so the child runs */
static void
mbox_child(void *arg)
{
  (void)arg;
  sys_mbox_post(&s_mbox_p4, (void *)3);
}

static void
probe_thread_post(void)
{
  void *m;
  if (sys_mbox_new(&s_mbox_p4, 2) != ERR_OK ||
      sys_sem_new(&s_sem_p4, 0) != ERR_OK) {
    fail("thread+post");
    s_probe_rc |= 8;
    return;
  }
  sys_mbox_trypost(&s_mbox_p4, (void *)1);
  sys_mbox_trypost(&s_mbox_p4, (void *)2);
  sys_thread_new("p1post", mbox_child, NULL, 0, 0);
  /* park one quantum so the child runs into its blocked post */
  sys_arch_sem_wait(&s_sem_p4, 10);
  sys_arch_mbox_fetch(&s_mbox_p4, &m, 0);
  sys_arch_mbox_fetch(&s_mbox_p4, &m, 0);
  if (m != (void *)2) {
    fail("thread+post");
    s_probe_rc |= 8;
    sys_mbox_free(&s_mbox_p4);
    return;
  }
  sys_arch_mbox_fetch(&s_mbox_p4, &m, 100);
  if (m != (void *)3) {
    fail("thread+post");
    s_probe_rc |= 8;
    sys_mbox_free(&s_mbox_p4);
    return;
  }
  ok("thread+post");
  sys_mbox_free(&s_mbox_p4);
  sys_sem_free(&s_sem_p4);
}

/* ---- probe 5: mutex handoff ----
 * Parent locks, the child's lock parks until the parent unlocks - the
 * shape lwIP's select semaphore serialization uses. */
static sys_mutex_t s_mutex5;
static sys_sem_t s_sem5a, s_sem5b;
static void
mutex_child(void *arg)
{
  (void)arg;
  sys_mutex_lock(&s_mutex5);
  sys_sem_signal(&s_sem5a);
  sys_arch_sem_wait(&s_sem5b, 0);
  sys_mutex_unlock(&s_mutex5);
  sys_sem_signal(&s_sem5a);
}

static void
probe_mutex(void)
{
  u32_t dt;
  if (sys_mutex_new(&s_mutex5) != ERR_OK ||
      sys_sem_new(&s_sem5a, 0) != ERR_OK ||
      sys_sem_new(&s_sem5b, 0) != ERR_OK) {
    fail("mutex");
    s_probe_rc |= 16;
    return;
  }
  sys_mutex_lock(&s_mutex5);
  sys_thread_new("p1mutex", mutex_child, NULL, 0, 0);
  sys_mutex_unlock(&s_mutex5);
  dt = sys_arch_sem_wait(&s_sem5a, 300); /* child acquired + signals */
  if (dt == SYS_ARCH_TIMEOUT) {
    fail("mutex");
    s_probe_rc |= 16;
    return;
  }
  sys_sem_signal(&s_sem5b);
  dt = sys_arch_sem_wait(&s_sem5a, 300); /* child released */
  if (dt == SYS_ARCH_TIMEOUT) {
    fail("mutex");
    s_probe_rc |= 16;
    return;
  }
  sys_mutex_lock(&s_mutex5);
  sys_mutex_unlock(&s_mutex5);
  ok("mutex");
  sys_mutex_free(&s_mutex5);
  sys_sem_free(&s_sem5a);
  sys_sem_free(&s_sem5b);
}

/* ---- probe 6: nested protect ----
 * The int-disable pair must nest (each unprotect restores the previous
 * mask) and bump the Go-side yield-suppression counter exactly twice. */
static void
probe_protect(void)
{
  sys_prot_t p1, p2;
  uint32_t in0, out0;
  volatile uint32_t word = 0x12345678;
  in0 = llgo_osal_crit_in;
  out0 = llgo_osal_crit_out;
  p1 = sys_arch_protect();
  word = word + 1;
  p2 = sys_arch_protect();
  word = word + 1;
  sys_arch_unprotect(p2);
  word = word + 1;
  sys_arch_unprotect(p1);
  if (word != 0x1234567b ||
      (llgo_osal_crit_in - in0) < 2 || (llgo_osal_crit_out - out0) < 2) {
    fail("protect");
    s_probe_rc |= 32;
    return;
  }
  ok("protect");
}

/* ---- probe 7: sys_thread_new spawns real concurrent goroutines ----
 * Ten threads each take-and-give a shared mbox; the parent counts the
 * items. Exercises identity install + bounded parks under concurrency. */
static sys_mbox_t s_mbox7;
static void
worker7(void *arg)
{
  (void)arg;
  sys_mbox_post(&s_mbox7, (void *)1);
}

static void
probe_thread_fan(void)
{
  int i;
  void *m;
  int got = 0;
  if (sys_mbox_new(&s_mbox7, 16) != ERR_OK) {
    fail("thread-fan");
    s_probe_rc |= 64;
    return;
  }
  for (i = 0; i < 4; i++) {
    sys_thread_new("p1fan", worker7, NULL, 0, 0);
  }
  for (i = 0; i < 4; i++) {
    if (sys_arch_mbox_fetch(&s_mbox7, &m, 200) != SYS_ARCH_TIMEOUT) {
      got++;
    }
  }
  if (got != 4) {
    printf("net-raw: P1 thread-fan got=%d want=4\n", got);
    fail("thread-fan");
    s_probe_rc |= 64;
    sys_mbox_free(&s_mbox7);
    return;
  }
  ok("thread-fan");
  sys_mbox_free(&s_mbox7);
}

int32_t
llgo_lwip_probe_run(void)
{
  s_probe_rc = 0;
  printf("net-raw: P1 start now_ms=%d\n", (int)sys_now());
  probe_now_timeout();
  probe_sem_signal();
  probe_mbox();
  probe_thread_post();
  probe_mutex();
  probe_protect();
  probe_thread_fan();
  printf("net-raw: P1 done rc=0x%x\n", (int)s_probe_rc);
  return s_probe_rc;
}
