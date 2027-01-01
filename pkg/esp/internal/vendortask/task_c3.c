//go:build llgo && baremetal && (esp32c3 || esp32s31)

#if defined(__riscv)

/* Minimal stackful context for vendor C tasks on ESP32-C3.
 *
 * Vendor Wi-Fi/OSAL tasks are long-lived C loops that call back into Go to
 * yield (espradio_task_yield_go). A stackless coroutine cannot suspend the
 * C frames on the current machine stack, so each vendor task gets its own
 * small RISC-V stack. The scheduler stack switches to it through
 * espradio_vtask_swap; yielding swaps back and lets the Go task goroutine
 * suspend normally on the scheduler stack.
 *
 * Callee-saved integer registers are always preserved; on RV32F targets
 * (ESP32-S31) the callee-saved F registers and fcsr are saved too.
 */

#include <stdint.h>
#include <stddef.h>
#include <string.h>

#define VTASK_FRAME_SIZE 112u
#define VTASK_MAX_TASKS 16u
#define VTASK_POOL_MAX 16u
#define VTASK_CANARY 0xA5B35705u
#define VTASK_STACK_ALIGN 16u

extern char _fiber_stack_pool_start[] __attribute__((weak));
extern char _fiber_stack_pool_end[] __attribute__((weak));
extern void llgo_baremetal_abort(int32_t code) __attribute__((weak));
/* Radio/Bluedroid builds provide an SRAM arena allocator for permanent
 * vendor-task stacks. The C3 fiber pool is the primary source; on S31 the
 * linker has no fiber pool, so fall back to the OSAL SRAM arena instead of
 * a Go-heap slice (a 4 KiB stack allocation exhausted the S31 Go heap). */
extern void *llgo_osal_task_stack_alloc(unsigned long size) __attribute__((weak));
extern void llgo_osal_task_stack_free(void *ptr) __attribute__((weak));

void espradio_vtask_swap(uintptr_t *from_sp, uintptr_t *to_sp);

typedef struct espradio_vtask {
    uintptr_t task_sp;
    uintptr_t sched_sp;
    void (*fn)(void *);
    void *param;
    uint32_t *stack_lo;
    uint32_t *stack_hi;
    volatile uint32_t done;
    uint32_t in_use;
    uint64_t delay_ns;
} espradio_vtask_t;

static espradio_vtask_t vtask_pool[VTASK_MAX_TASKS];
static uintptr_t pool_allocs[VTASK_POOL_MAX];
static uint32_t pool_sizes[VTASK_POOL_MAX];

/* S31 has no fiber pool: stacks come from the OSAL SRAM arena and may be
 * 8-byte aligned while the context switch needs 16. Keep the raw allocation
 * next to the aligned base so espradio_vtask_stack_free can return it. */
#define VTASK_FALLBACK_MAX 16u
static uintptr_t fallback_raw[VTASK_FALLBACK_MAX];
static uintptr_t fallback_base[VTASK_FALLBACK_MAX];
static uint32_t fallback_sizes[VTASK_FALLBACK_MAX];

static inline uintptr_t align_up(uintptr_t v, uintptr_t a) {
    return (v + (a - 1)) & ~(a - 1);
}

static void vtask_fail(void) {
    if (llgo_baremetal_abort) {
        llgo_baremetal_abort(1);
    }
    for (;;) {
    }
}

static void vtask_check_canary(espradio_vtask_t *t) {
    if (t->stack_lo != NULL && *(volatile uint32_t *)t->stack_lo != VTASK_CANARY) {
        vtask_fail();
    }
}

static void vtask_check_stack(espradio_vtask_t *t, uintptr_t sp) {
    if (t->stack_lo == NULL) {
        return;
    }
    /* Reserve one context frame plus a small call/ISR safety margin. Hardware
     * interrupts use the dedicated trap stack in c3_trap.c, not this stack. */
    if (sp < (uintptr_t)t->stack_lo + VTASK_FRAME_SIZE + 64u) {
        vtask_fail();
    }
    vtask_check_canary(t);
}

static uintptr_t vtask_sp(void) {
    uintptr_t sp;
    __asm__ volatile("mv %0, sp" : "=r"(sp));
    return sp;
}

static void espradio_vtask_entry(void *arg) {
    espradio_vtask_t *t = (espradio_vtask_t *)arg;
    t->fn(t->param);
    vtask_check_stack(t, vtask_sp());
    t->done = 1;
    espradio_vtask_swap(&t->task_sp, &t->sched_sp);
    for (;;) {
    }
}

__attribute__((naked))
void espradio_vtask_swap(uintptr_t *from_sp, uintptr_t *to_sp) {
    __asm__ volatile(
        "addi sp, sp, -112\n"
        "sw ra, 0(sp)\n"
        "sw s0, 4(sp)\n"
        "sw s1, 8(sp)\n"
        "sw s2, 12(sp)\n"
        "sw s3, 16(sp)\n"
        "sw s4, 20(sp)\n"
        "sw s5, 24(sp)\n"
        "sw s6, 28(sp)\n"
        "sw s7, 32(sp)\n"
        "sw s8, 36(sp)\n"
        "sw s9, 40(sp)\n"
        "sw s10, 44(sp)\n"
        "sw s11, 48(sp)\n"
        "sw a0, 52(sp)\n"
#if defined(__riscv_flen) && __riscv_flen >= 32
        "fsw fs0, 56(sp)\n"
        "fsw fs1, 60(sp)\n"
        "fsw fs2, 64(sp)\n"
        "fsw fs3, 68(sp)\n"
        "fsw fs4, 72(sp)\n"
        "fsw fs5, 76(sp)\n"
        "fsw fs6, 80(sp)\n"
        "fsw fs7, 84(sp)\n"
        "fsw fs8, 88(sp)\n"
        "fsw fs9, 92(sp)\n"
        "fsw fs10, 96(sp)\n"
        "fsw fs11, 100(sp)\n"
        "frcsr t0\n"
        "sw t0, 104(sp)\n"
#endif
        "sw sp, 0(a0)\n"
        "lw sp, 0(a1)\n"
        "lw ra, 0(sp)\n"
        "lw s0, 4(sp)\n"
        "lw s1, 8(sp)\n"
        "lw s2, 12(sp)\n"
        "lw s3, 16(sp)\n"
        "lw s4, 20(sp)\n"
        "lw s5, 24(sp)\n"
        "lw s6, 28(sp)\n"
        "lw s7, 32(sp)\n"
        "lw s8, 36(sp)\n"
        "lw s9, 40(sp)\n"
        "lw s10, 44(sp)\n"
        "lw s11, 48(sp)\n"
        "lw a0, 52(sp)\n"
#if defined(__riscv_flen) && __riscv_flen >= 32
        "lw t0, 104(sp)\n"
        "fscsr t0\n"
        "flw fs0, 56(sp)\n"
        "flw fs1, 60(sp)\n"
        "flw fs2, 64(sp)\n"
        "flw fs3, 68(sp)\n"
        "flw fs4, 72(sp)\n"
        "flw fs5, 76(sp)\n"
        "flw fs6, 80(sp)\n"
        "flw fs7, 84(sp)\n"
        "flw fs8, 88(sp)\n"
        "flw fs9, 92(sp)\n"
        "flw fs10, 96(sp)\n"
        "flw fs11, 100(sp)\n"
#endif
        "addi sp, sp, 112\n"
        "ret\n"
        ::: "memory"
    );
}

void *espradio_vtask_create(void *fn, void *param, void *stack_lo, void *stack_hi) {
    if (fn == NULL || stack_lo == NULL || stack_hi == NULL) {
        return NULL;
    }
    uintptr_t lo = (uintptr_t)stack_lo;
    uintptr_t hi = (uintptr_t)stack_hi;
    if (hi <= lo || hi - lo < VTASK_FRAME_SIZE + 64u ||
        (lo & (VTASK_STACK_ALIGN - 1u)) != 0 ||
        (hi & (VTASK_STACK_ALIGN - 1u)) != 0) {
        return NULL;
    }
    espradio_vtask_t *t = NULL;
    for (uint32_t i = 0; i < VTASK_MAX_TASKS; i++) {
        if (!vtask_pool[i].in_use) {
            t = &vtask_pool[i];
            break;
        }
    }
    if (t == NULL) {
        return NULL;
    }
    memset(t, 0, sizeof(*t));
    t->fn = (void (*)(void *))fn;
    t->param = param;
    t->stack_lo = (uint32_t *)lo;
    t->stack_hi = (uint32_t *)hi;
    t->in_use = 1u;
    *(volatile uint32_t *)t->stack_lo = VTASK_CANARY;
    uintptr_t sp = hi - VTASK_FRAME_SIZE;
    memset((void *)sp, 0, VTASK_FRAME_SIZE);
    ((uint32_t *)sp)[0] = (uint32_t)(uintptr_t)&espradio_vtask_entry; /* ra */
    ((uint32_t *)sp)[13] = (uint32_t)(uintptr_t)t;                      /* a0 */
    t->task_sp = sp;
    return t;
}

void espradio_vtask_destroy(void *ctx) {
    espradio_vtask_t *t = (espradio_vtask_t *)ctx;
    if (t == NULL) {
        return;
    }
    vtask_check_canary(t);
    if (t->stack_lo != NULL && t->stack_hi > t->stack_lo) {
        memset(t->stack_lo, 0, (size_t)((uintptr_t)t->stack_hi - (uintptr_t)t->stack_lo));
    }
    t->task_sp = 0;
    t->sched_sp = 0;
    t->in_use = 0;
}

void espradio_vtask_enter(void *ctx) {
    espradio_vtask_t *t = (espradio_vtask_t *)ctx;
    if (t == NULL) {
        return;
    }
    vtask_check_canary(t);
    espradio_vtask_swap(&t->sched_sp, &t->task_sp);
    vtask_check_canary(t);
}

void espradio_vtask_yield(void *ctx) {
    espradio_vtask_t *t = (espradio_vtask_t *)ctx;
    if (t == NULL) {
        return;
    }
    vtask_check_stack(t, vtask_sp());
    espradio_vtask_swap(&t->task_sp, &t->sched_sp);
}

int32_t espradio_vtask_done(void *ctx) {
    espradio_vtask_t *t = (espradio_vtask_t *)ctx;
    return t != NULL ? (int32_t)t->done : 1;
}

uintptr_t espradio_vtask_stack_lo(void *ctx) {
    espradio_vtask_t *t = (espradio_vtask_t *)ctx;
    return t != NULL ? (uintptr_t)t->stack_lo : 0;
}

uintptr_t espradio_vtask_stack_hi(void *ctx) {
    espradio_vtask_t *t = (espradio_vtask_t *)ctx;
    return t != NULL ? (uintptr_t)t->stack_hi : 0;
}

void *espradio_vtask_current(void) {
    uintptr_t sp = vtask_sp();
    for (uint32_t i = 0; i < VTASK_MAX_TASKS; i++) {
        espradio_vtask_t *t = &vtask_pool[i];
        if (t->in_use && t->stack_lo != NULL && t->stack_hi > t->stack_lo &&
            sp > (uintptr_t)t->stack_lo && sp <= (uintptr_t)t->stack_hi) {
            return t;
        }
    }
    return NULL;
}

void espradio_vtask_set_delay(void *ctx, uint64_t ns) {
    espradio_vtask_t *t = (espradio_vtask_t *)ctx;
    if (t != NULL) {
        t->delay_ns = ns;
    }
}

uint64_t espradio_vtask_take_delay(void *ctx) {
    espradio_vtask_t *t = (espradio_vtask_t *)ctx;
    if (t == NULL) {
        return 0;
    }
    uint64_t d = t->delay_ns;
    t->delay_ns = 0;
    return d;
}

int espradio_vtask_on_stack(void *ctx) {
    espradio_vtask_t *t = (espradio_vtask_t *)ctx;
    if (t == NULL || t->stack_lo == NULL || t->stack_hi <= t->stack_lo) {
        return 0;
    }
    uintptr_t sp = vtask_sp();
    return sp > (uintptr_t)t->stack_lo && sp <= (uintptr_t)t->stack_hi;
}

void *espradio_vtask_stack_alloc(uint32_t size) {
    if (size < VTASK_FRAME_SIZE + 64u) {
        return NULL;
    }
    size = (uint32_t)align_up(size, VTASK_STACK_ALIGN);
    uintptr_t start = (uintptr_t)_fiber_stack_pool_start;
    uintptr_t end = (uintptr_t)_fiber_stack_pool_end;
    if (start == 0 || end <= start) {
        if (llgo_osal_task_stack_alloc != NULL) {
            void *raw = llgo_osal_task_stack_alloc(size + VTASK_STACK_ALIGN - 1u);
            if (raw == NULL) {
                return NULL;
            }
            uintptr_t aligned = align_up((uintptr_t)raw, VTASK_STACK_ALIGN);
            for (uint32_t i = 0; i < VTASK_FALLBACK_MAX; i++) {
                if (fallback_base[i] == 0) {
                    fallback_raw[i] = (uintptr_t)raw;
                    fallback_base[i] = aligned;
                    fallback_sizes[i] = size;
                    return (void *)aligned;
                }
            }
            if (llgo_osal_task_stack_free != NULL) {
                llgo_osal_task_stack_free(raw);
            }
            return NULL;
        }
        return NULL;
    }
    start = align_up(start, VTASK_STACK_ALIGN);
    if (end <= start || (uintptr_t)size > end - start) {
        return NULL;
    }
    uintptr_t cursor = start;
    for (;;) {
        uintptr_t next = end;
        for (uint32_t i = 0; i < VTASK_POOL_MAX; i++) {
            if (pool_sizes[i] != 0 && pool_allocs[i] >= cursor && pool_allocs[i] < next) {
                next = pool_allocs[i];
            }
        }
        if (next - cursor >= (uintptr_t)size) {
            for (uint32_t i = 0; i < VTASK_POOL_MAX; i++) {
                if (pool_sizes[i] == 0) {
                    pool_allocs[i] = cursor;
                    pool_sizes[i] = size;
                    return (void *)cursor;
                }
            }
            return NULL;
        }
        if (next == end) {
            return NULL;
        }
        cursor = next;
        uint32_t next_size = 0;
        for (uint32_t i = 0; i < VTASK_POOL_MAX; i++) {
            if (pool_allocs[i] == next) {
                next_size = pool_sizes[i];
                break;
            }
        }
        cursor = align_up(cursor + next_size, VTASK_STACK_ALIGN);
        if (cursor > end) {
            return NULL;
        }
    }
}

void espradio_vtask_stack_free(void *ptr, uint32_t size) {
    (void)size;
    if (ptr == NULL) {
        return;
    }
    uintptr_t start = (uintptr_t)_fiber_stack_pool_start;
    uintptr_t end = (uintptr_t)_fiber_stack_pool_end;
    uintptr_t p = (uintptr_t)ptr;
    if (start != 0 && end > start && p >= start && p < end) {
        for (uint32_t i = 0; i < VTASK_POOL_MAX; i++) {
            if (pool_sizes[i] != 0 && pool_allocs[i] == p &&
                (size == 0 || pool_sizes[i] == size)) {
                memset((void *)p, 0, pool_sizes[i]);
                pool_allocs[i] = 0;
                pool_sizes[i] = 0;
                return;
            }
        }
        return;
    }
    for (uint32_t i = 0; i < VTASK_FALLBACK_MAX; i++) {
        if (fallback_base[i] == p && (size == 0 || fallback_sizes[i] == size)) {
            uintptr_t raw = fallback_raw[i];
            fallback_raw[i] = 0;
            fallback_base[i] = 0;
            fallback_sizes[i] = 0;
            if (llgo_osal_task_stack_free != NULL) {
                llgo_osal_task_stack_free((void *)raw);
            }
            return;
        }
    }
}

#endif /* __riscv */
