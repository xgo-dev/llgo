//go:build llgo && baremetal && esp32s3

#if defined(__XTENSA__)

/* Stackful vendor C task context for ESP32-S3 (Xtensa windowed ABI).
 *
 * The S3 BLE controller runs a long-lived vendor task (btdm_controller_task)
 * that calls back into Go to yield. A stackless coroutine cannot suspend the
 * C frames on the current machine stack, so each vendor task gets its own
 * stack and swaps to it with the Xtensa windowed-ABI sequence (flush windows,
 * save PS, switch a1, reset WINDOWSTART, retw.n). This mirrors the old
 * context_xtensa.c fiber swap and the RISC-V vendortask backend.
 */
#include <stdint.h>
#include <stddef.h>
#include <string.h>

#define VTASK_FRAME_SIZE 32u
#define VTASK_MAX_TASKS 16u
#define VTASK_CANARY 0x5afec0deu
#define VTASK_STACK_ALIGN 16u
#define VTASK_GUARD_MARGIN 304u

extern void llgo_baremetal_abort(int32_t code) __attribute__((weak));

void espradio_vtask_swap(uintptr_t *from_sp, uintptr_t *to_sp);

typedef struct espradio_vtask {
    uintptr_t task_sp;   /* +0  */
    uintptr_t stack_lo;  /* +4  */
    uintptr_t stack_hi;  /* +8  */
    uintptr_t sched_sp;  /* +12 */
    uintptr_t sched_lo;  /* +16 = 0 so the scheduler side skips the guard */
    uintptr_t sched_hi;  /* +20 = 0 */
    void (*fn)(void *);
    void *param;
    volatile uint32_t done;
    uint32_t in_use;
    uint64_t delay_ns;
} espradio_vtask_t;

static espradio_vtask_t vtask_pool[VTASK_MAX_TASKS];

static uintptr_t vtask_sp(void) {
    uintptr_t sp;
    __asm__ volatile("mov %0, a1" : "=r"(sp));
    return sp;
}

static void vtask_fail(void) {
    if (llgo_baremetal_abort) {
        llgo_baremetal_abort(1);
    }
    for (;;) {
    }
}

static void vtask_check_stack(espradio_vtask_t *t, uintptr_t sp) {
    if (t->stack_lo == 0) return;
    if (*(volatile uint32_t *)t->stack_lo != VTASK_CANARY) vtask_fail();
    if (sp < t->stack_lo + VTASK_GUARD_MARGIN) vtask_fail();
}

static void espradio_vtask_start(void *arg) {
    espradio_vtask_t *t = (espradio_vtask_t *)arg;
    t->fn(t->param);
    vtask_check_stack(t, vtask_sp());
    t->done = 1;
    espradio_vtask_swap(&t->task_sp, &t->sched_sp);
    for (;;) {
    }
}

/* Naked entry stub: after the window underflow reloads a0-a3 from the fresh
 * frame, a1 is the stack top, a2 is the task pointer and a3 is the C entry. */
__attribute__((naked)) static void espradio_vtask_start_stub(void) {
    __asm__ volatile(
        "j .Lstart_code\n"
        ".literal_position\n"
        ".align 4\n"
        ".Lhalt_addr:\n"
        ".long espradio_vtask_halt\n"
        ".Lstart_code:\n"
        "mov.n a5, a1\n"
        "mov.n a6, a2\n"
        "callx4 a3\n"
        "mov.n a5, a1\n"
        "l32r a4, .Lhalt_addr\n"
        "callx4 a4\n"
        "1: j 1b\n");
}

__attribute__((noreturn)) void espradio_vtask_halt(void) {
    for (;;) {
        __asm__ volatile("waiti 0");
    }
}

static unsigned int espradio_vtask_start_addr(void) {
    uintptr_t a = (uintptr_t)&espradio_vtask_start_stub;
    return (unsigned int)((a & ~(uintptr_t)(3u << 30)) | (uintptr_t)(1u << 30));
}

void espradio_vtask_overflow(uintptr_t *from) {
    (void)from;
    vtask_fail();
}

__attribute__((naked)) void espradio_vtask_swap(uintptr_t *from_sp, uintptr_t *to_sp) {
    __asm__ volatile(
        "j .Lswap_code\n"
        ".literal_position\n"
        ".align 4\n"
        ".Loverflow_handler:\n"
        ".long espradio_vtask_overflow\n"
        ".Lcanary:\n"
        ".long 0x5afec0de\n"
        ".Lswap_code:\n"
        "l32i a12, a10, 4\n"
        "beqz a12, .Lguard_ok\n"
        "l32i a13, a12, 0\n"
        "beqz a13, .Lcanary_ok\n"
        "l32r a14, .Lcanary\n"
        "bne a13, a14, .Loverflow\n"
        ".Lcanary_ok:\n"
        "addmi a13, a12, 256\n"
        "addi a13, a13, 48\n"
        "bltu a1, a13, .Loverflow\n"
        ".Lguard_ok:\n"
        "entry a1, 32\n"
        "rsil a4, 3\n"
        "s32i a4, a1, 4\n"
        "mov.n a5, a1\n"
        "movi a6, 15\n"
        "call4 .Lspill_windows\n"
        "l32i a4, a1, 4\n"
        "s32i.n a0, a1, 0\n"
        "s32i.n a1, a2, 0\n"
        "l32i.n a6, a3, 0\n"
        "mov.n a1, a6\n"
        "l32i.n a0, a1, 0\n"
        "rsr a6, windowbase\n"
        "movi a5, 1\n"
        "ssl a6\n"
        "sll a5, a5\n"
        "wsr a5, windowstart\n"
        "rsync\n"
        "wsr.ps a4\n"
        "rsync\n"
        "retw.n\n"
        ".Loverflow:\n"
        "l32i a1, a11, 0\n"
        "mov.n a5, a1\n"
        "mov.n a6, a10\n"
        "l32r a3, .Loverflow_handler\n"
        "callx4 a3\n"
        "1: j 1b\n"
        ".balign 4\n"
        ".Lspill_windows:\n"
        "entry a1, 16\n"
        "beqz a2, .Lspill_done\n"
        "addi a2, a2, -1\n"
        "mov a6, a2\n"
        "mov.n a5, a1\n"
        "call4 .Lspill_windows\n"
        ".Lspill_done:\n"
        "retw.n\n");
}

void *espradio_vtask_create(void *fn, void *param, void *stack_lo, void *stack_hi) {
    if (fn == NULL || stack_lo == NULL || stack_hi == NULL) return NULL;
    uintptr_t lo = (uintptr_t)stack_lo;
    uintptr_t hi = (uintptr_t)stack_hi;
    if (hi <= lo || hi - lo < VTASK_FRAME_SIZE + VTASK_GUARD_MARGIN + 64u ||
        (lo & (VTASK_STACK_ALIGN - 1u)) != 0 || (hi & (VTASK_STACK_ALIGN - 1u)) != 0) {
        return NULL;
    }
    espradio_vtask_t *t = NULL;
    for (uint32_t i = 0; i < VTASK_MAX_TASKS; i++) {
        if (!vtask_pool[i].in_use) { t = &vtask_pool[i]; break; }
    }
    if (t == NULL) return NULL;
    memset(t, 0, sizeof(*t));
    t->fn = (void (*)(void *))fn;
    t->param = param;
    t->stack_lo = lo;
    t->stack_hi = hi;
    t->in_use = 1u;
    *(volatile uint32_t *)t->stack_lo = VTASK_CANARY;
    uintptr_t top = (hi & ~(uintptr_t)15u);
    uintptr_t frame = top - VTASK_FRAME_SIZE;
    memset((void *)frame, 0, VTASK_FRAME_SIZE);
    ((uint32_t *)frame)[0] = 0;
    ((uint32_t *)frame)[1] = (uint32_t)top;
    ((uint32_t *)frame)[2] = (uint32_t)(uintptr_t)t;
    ((uint32_t *)frame)[3] = (uint32_t)(uintptr_t)&espradio_vtask_start;
    ((uint32_t *)frame)[4] = espradio_vtask_start_addr();
    t->task_sp = frame + 16;
    t->sched_sp = 0;
    t->sched_lo = 0;
    t->sched_hi = 0;
    return t;
}

void espradio_vtask_destroy(void *ctx) {
    espradio_vtask_t *t = (espradio_vtask_t *)ctx;
    if (t == NULL) return;
    if (t->stack_lo != 0 && *(volatile uint32_t *)t->stack_lo != VTASK_CANARY) vtask_fail();
    if (t->stack_lo != 0 && t->stack_hi > t->stack_lo)
        memset((void *)t->stack_lo, 0, (size_t)(t->stack_hi - t->stack_lo));
    t->task_sp = 0;
    t->sched_sp = 0;
    t->in_use = 0;
}

void espradio_vtask_enter(void *ctx) {
    espradio_vtask_t *t = (espradio_vtask_t *)ctx;
    if (t == NULL) return;
    espradio_vtask_swap(&t->sched_sp, &t->task_sp);
}

void espradio_vtask_yield(void *ctx) {
    espradio_vtask_t *t = (espradio_vtask_t *)ctx;
    if (t == NULL) return;
    vtask_check_stack(t, vtask_sp());
    espradio_vtask_swap(&t->task_sp, &t->sched_sp);
}

int32_t espradio_vtask_done(void *ctx) {
    espradio_vtask_t *t = (espradio_vtask_t *)ctx;
    return t != NULL ? (int32_t)t->done : 1;
}

uintptr_t espradio_vtask_stack_lo(void *ctx) {
    espradio_vtask_t *t = (espradio_vtask_t *)ctx;
    return t != NULL ? t->stack_lo : 0;
}

uintptr_t espradio_vtask_stack_hi(void *ctx) {
    espradio_vtask_t *t = (espradio_vtask_t *)ctx;
    return t != NULL ? t->stack_hi : 0;
}

void *espradio_vtask_current(void) {
    uintptr_t sp = vtask_sp();
    for (uint32_t i = 0; i < VTASK_MAX_TASKS; i++) {
        espradio_vtask_t *t = &vtask_pool[i];
        if (t->in_use && t->stack_lo != 0 && t->stack_hi > t->stack_lo &&
            sp > t->stack_lo && sp <= t->stack_hi) return t;
    }
    return NULL;
}

void espradio_vtask_set_delay(void *ctx, uint64_t ns) {
    espradio_vtask_t *t = (espradio_vtask_t *)ctx;
    if (t != NULL) t->delay_ns = ns;
}

uint64_t espradio_vtask_take_delay(void *ctx) {
    espradio_vtask_t *t = (espradio_vtask_t *)ctx;
    if (t == NULL) return 0;
    uint64_t d = t->delay_ns;
    t->delay_ns = 0;
    return d;
}

int espradio_vtask_on_stack(void *ctx) {
    espradio_vtask_t *t = (espradio_vtask_t *)ctx;
    if (t == NULL || t->stack_lo == 0 || t->stack_hi <= t->stack_lo) return 0;
    uintptr_t sp = vtask_sp();
    return sp > t->stack_lo && sp <= t->stack_hi;
}

void *espradio_vtask_stack_alloc(uint32_t size) {
    (void)size;
    return NULL; /* Go allocStack falls back to a Go-heap slice */
}

void espradio_vtask_stack_free(void *ptr, uint32_t size) {
    (void)ptr; (void)size;
}

#endif /* __XTENSA__ */
