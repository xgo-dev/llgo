//go:build llgo && baremetal && esp32s31

/* Compatibility shims for the dev bare-metal runtime.
 *
 * The S31 OSAL was originally written against the old fiber runtime's C
 * hooks. Dev has no such exported GC/fiber hooks; keep the symbols linkable
 * with inert fallbacks so the verified S31 OSAL and WiFi glue can be built.
 * These are intentionally weak so a future runtime implementation can replace
 * them without duplicate-symbol errors. */
#include <stddef.h>
#include <stdint.h>
#include <stdlib.h>

__attribute__((weak)) void llgo_gc_set_deferred(int deferred) { (void)deferred; }
__attribute__((weak)) void llgo_gc_disable(void) {}
__attribute__((weak)) void *llgo_gc_realloc_unhooked(void *ptr, size_t size) { return realloc(ptr, size); }
__attribute__((weak)) void llgo_gc_free_unhooked(void *ptr) { free(ptr); }
__attribute__((weak)) void llgo_gc_set_alloc_hooks(void *m, void *c, void *r, void *f) {
    (void)m; (void)c; (void)r; (void)f;
}
__attribute__((weak)) void llgo_gc_set_world_hooks(void *suspend_fn, void *resume_fn) {
    (void)suspend_fn; (void)resume_fn;
}

#if defined(__riscv)
/* The dev S31 board hook does not export the old runtime cycle reader.
 * The S31 OSAL clock needs the same cycle CSR source as the board clock. */
__attribute__((weak)) unsigned int llgoRiscv32Cycle(void)
{
    unsigned int v;
    __asm__ volatile("csrr %0, cycle" : "=r"(v));
    return v;
}
#endif


/* The OSAL timer service runs on a stackful vendor task so a timer callback
 * can block/yield without publishing a stackless suspend frame. */
extern void llgo_timer_service_iter(void);
static void llgo_bluedroid_timer_task(void *arg) {
    (void)arg;
    for (;;) {
        llgo_timer_service_iter();
    }
}
void *llgo_timer_task_fn = (void *)llgo_bluedroid_timer_task;

/* BT-only builds link bluedroid without the radio package. The real S31
 * entropy provider lives in internal/radio; keep these weak fail-closed
 * fallbacks so an unpaired build cannot return predictable bytes. */
__attribute__((weak)) int espradio_entropy_fill(void *buf, size_t len) {
    (void)buf;
    (void)len;
    return -1;
}

__attribute__((weak)) uint32_t espradio_entropy_u32(void) {
    extern void llgo_baremetal_abort(int32_t) __attribute__((weak));
    if (llgo_baremetal_abort != 0) {
        llgo_baremetal_abort(1);
    }
    for (;;) {
    }
}
