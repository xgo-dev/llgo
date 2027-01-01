//go:build llgo && baremetal && esp32s31

/* Compatibility shims for the dev bare-metal runtime.
 *
 * The S31 OSAL was originally written against the old fiber runtime's C
 * hooks. Dev has no such exported GC/fiber hooks; keep the symbols linkable
 * with inert fallbacks so the verified S31 OSAL and WiFi glue can be built.
 * These are intentionally weak so a future runtime implementation can replace
 * them without duplicate-symbol errors. */
#include <stddef.h>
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
