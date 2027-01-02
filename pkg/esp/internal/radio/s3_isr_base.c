//go:build llgo && baremetal && esp32s3

#if defined(__XTENSA__)

#include <stdint.h>
#include <stdio.h>
#include "espradio.h"
#include "soc/interrupts.h"

/* Interrupt wiring for the ESP32-S3 WiFi blob.
 *
 * The S3 blob ISR is invoked from the cooperative scheduler goroutine
 * (espradio_call_wifi_isr), not from a hardware trap: the baremetal port
 * keeps the WiFi CPU interrupt disabled and polls the blob's ISR table, so
 * the functions the OSI adapter calls only record the routing the blob asks
 * for and never touch INTENABLE. */

extern void espradio_mark_wifi_isr_slot(int32_t n);

void espradio_prewire_wifi_interrupts(void) {
}

void espradio_set_intr(int32_t cpu_no, uint32_t intr_source, uint32_t intr_num, int32_t intr_prio) {
    (void)intr_prio;
    intr_matrix_set((uint32_t)cpu_no, intr_source, intr_num);
    espradio_mark_wifi_isr_slot((int32_t)intr_num);
}

void espradio_clear_intr(uint32_t intr_source, uint32_t intr_num) {
    (void)intr_source;
    (void)intr_num;
}

void espradio_ints_on(uint32_t mask) {
    (void)mask;
}

void espradio_ints_off(uint32_t mask) {
    (void)mask;
}

void espradio_wifi_int_to_level(void) {
}

void espradio_wifi_int_raise_priority(void) {
}

void espradio_snapshot_intenable(void) {
}

void espradio_wifi_unmask(void) {
}

void espradio_lower_intlevel(void) {
}


/* ---- Hardware level-2 interrupt path for the S3 BLE controller ----
 *
 * The S3 bare-metal runtime has no cooperative tick fast enough for a BLE
 * connection event: connection PDUs need the controller ISR to run inside
 * the connection event (tens of microseconds), while the polling scheduler
 * pump runs at millisecond granularity. Route the BT peripheral sources to
 * CPU interrupts 19..21 (Xtensa level 2; the level-2 vector is free) and
 * dispatch the registered blob handler from a real hardware interrupt.
 *
 * The ISR saves the full windowed-ABI context (all live register windows,
 * loop state, SAR and optional NCP registers) on the interrupted stack,
 * switches to a dedicated 4 KiB ISR stack, calls the C dispatcher in
 * windowed ABI with window overflow enabled, then restores and rfi 2.
 * The bottom 32 bytes of the ISR stack hold a canary checked on every
 * dispatch entry/exit; an overflow latches a flag and an RTC-store marker
 * that survives reset for the next boot's diagnostics.
 */
extern void espradio_set_isr(int32_t n, void *f, void *arg);
extern void espradio_clear_bt_isr_slot(int32_t n);
extern void espradio_invoke_isr_slot(int n);
extern void espradio_enter_hw_isr(void);
extern void espradio_exit_hw_isr(void);
extern void espradio_c3_set_kick(void);

uint8_t llgo_s3_radio_isr_stack[4096u] __attribute__((aligned(16)));

/* The level-2 path is deliberately integer-only.  Xtensa does not save FPU
 * state on interrupt entry, and IDF's high-priority interrupt contract also
 * forbids float use in level-2+ handlers (CONFIG_FREERTOS_FPU_IN_ISR only
 * covers level 1).  The S3 BT blob and this dispatcher are audited to contain
 * no FP instructions on the ISR path, so the interrupted thread's f0-f15,
 * FCR and FSR stay untouched.  If float is ever added here, it must be saved
 * and restored explicitly. */
#define LLGO_S3_ISR_STACK_CANARY_WORDS 8u
#define LLGO_S3_RTC_STORE3_REG 0x6000805Cu
#define LLGO_S3_ISR_STACK_OVERFLOW_MARKER 0x53544B4Fu /* "STKO" */

static const uint32_t s_isr_stack_canary[LLGO_S3_ISR_STACK_CANARY_WORDS] = {
    0x53495352u, 0x43414E41u, 0x52595354u, 0x41434B21u,
    0x5A5A5A5Au, 0xA5A5A5A5u, 0x13572468u, 0x24681357u,
};
static volatile uint32_t s_isr_stack_armed;
static volatile uint32_t s_isr_stack_overflow;

static void s3_isr_stack_arm(void) {
    volatile uint32_t *p = (volatile uint32_t *)llgo_s3_radio_isr_stack;
    for (uint32_t i = 0; i < LLGO_S3_ISR_STACK_CANARY_WORDS; i++) {
        p[i] = s_isr_stack_canary[i];
    }
    __asm__ volatile("memw" ::: "memory");
    s_isr_stack_armed = 1u;
}

static void s3_isr_stack_check(void) {
    if (!s_isr_stack_armed) return;
    const volatile uint32_t *p = (const volatile uint32_t *)llgo_s3_radio_isr_stack;
    for (uint32_t i = 0; i < LLGO_S3_ISR_STACK_CANARY_WORDS; i++) {
        if (p[i] != s_isr_stack_canary[i]) {
            s_isr_stack_overflow = 1u;
            *(volatile uint32_t *)(uintptr_t)LLGO_S3_RTC_STORE3_REG =
                LLGO_S3_ISR_STACK_OVERFLOW_MARKER;
            return;
        }
    }
}

__attribute__((used))
uint32_t espradio_s3_isr_stack_overflowed(void) {
    return s_isr_stack_overflow;
}

static inline uint32_t s3_rsr_intenable(void) {
    uint32_t v;
    __asm__ volatile("rsr %0, intenable" : "=r"(v));
    return v;
}
static inline uint32_t s3_rsr_interrupt(void) {
    uint32_t v;
    __asm__ volatile("rsr %0, interrupt" : "=r"(v));
    return v;
}
static inline void s3_wsr_intclear(uint32_t v) {
    __asm__ volatile("wsr %0, intclear\n\trsync" :: "r"(v) : "memory");
}

static uint32_t s_s3_bt_irq_used;

void espradio_s3_bt_isr_enable(uint32_t inum, int enable) {
    if (inum < 19u || inum > 21u) return;
    uint32_t ie = s3_rsr_intenable();
    if (enable) ie |= (1u << inum);
    else ie &= ~(1u << inum);
    __asm__ volatile("memw\n\twsr %0, intenable\n\trsync" :: "r"(ie) : "memory");
}

int espradio_s3_bt_isr_alloc(uint32_t source, void (*fn)(void *), void *arg, uint32_t *out_inum) {
    uint32_t inum = 0u;
    for (uint32_t cand = 19u; cand <= 21u; cand++) {
        if (!(s_s3_bt_irq_used & (1u << cand))) {
            inum = cand;
            s_s3_bt_irq_used |= (1u << cand);
            break;
        }
    }
    if (inum == 0u) return 0x101; /* ESP_ERR_NO_MEM */
    if (!s_isr_stack_armed) s3_isr_stack_arm();
    intr_matrix_set(0, source, inum);
    espradio_set_isr((int32_t)inum, (void *)fn, arg);
    espradio_mark_bt_isr_slot((int32_t)inum);
    espradio_s3_bt_isr_enable(inum, 1);
    if (out_inum) *out_inum = inum;
    return 0;
}

void espradio_s3_bt_isr_free(uint32_t inum) {
    if (inum < 19u || inum > 21u) return;
    espradio_s3_bt_isr_enable(inum, 0);
    espradio_set_isr((int32_t)inum, NULL, NULL);
    espradio_clear_bt_isr_slot((int32_t)inum);
    s_s3_bt_irq_used &= ~(1u << inum);
}

__attribute__((used, noinline))
void llgo_s3_radio_isr_dispatch(void) {
    s3_isr_stack_check();
    const uint32_t mask = (1u << 19) | (1u << 20) | (1u << 21);
    uint32_t pending = s3_rsr_interrupt() & s3_rsr_intenable() & mask;
    if (!pending) return;
    espradio_enter_hw_isr();
    while (pending) {
        int n = __builtin_ctz(pending);
        pending &= pending - 1u;
        s3_wsr_intclear(1u << n);
        espradio_invoke_isr_slot(n);
    }
    espradio_exit_hw_isr();
    s3_isr_stack_check();
    espradio_c3_set_kick();
}

__asm__(
    ".section .iram.llgo_s3_radio_isr,\"ax\",@progbits\n"
    ".align 4\n"
    ".literal_position\n"
    ".Lps_spill:\n"
    "  .long 0x40023\n" /* INTLEVEL=3 | UM | WOE */
    ".Lps_c:\n"
    "  .long 0x40022\n" /* INTLEVEL=2 | UM | WOE */
    ".Lisr_stack_top:\n"
    "  .long llgo_s3_radio_isr_stack + 4096\n"
    ".Ldispatch:\n"
    "  .long llgo_s3_radio_isr_dispatch\n"
    ".global llgo_s3_level2_vector\n"
    ".type llgo_s3_level2_vector,@function\n"
    "llgo_s3_level2_vector:\n"
    "  wsr a0, EXCSAVE2\n"
    "  call0 llgo_s3_medint2\n"
    "1: j 1b\n"
    ".size llgo_s3_level2_vector, . - llgo_s3_level2_vector\n"
    ".align 4\n"
    ".type llgo_s3_medint2,@function\n"
    "llgo_s3_medint2:\n"
    "  mov a0, sp\n"
    "  addi sp, sp, -192\n"
    "  s32i a0, sp, 16\n"
    "  rsr a0, eps2\n"
    "  s32i a0, sp, 8\n"
    "  rsr a0, epc2\n"
    "  s32i a0, sp, 4\n"
    "  rsr a0, excsave2\n"
    "  s32i a0, sp, 12\n"
    "  call0 llgo_s3_context_save\n"
    "  mov a0, sp\n"
    "  wsr a0, EXCSAVE2\n"
    "  l32r a0, .Lisr_stack_top\n"
    "  mov sp, a0\n"
    "  l32r a0, .Lps_c\n"
    "  wsr a0, ps\n"
    "  rsync\n"
    "  l32r a12, .Ldispatch\n"
    "  callx4 a12\n"
    "  rsr a0, EXCSAVE2\n"
    "  mov sp, a0\n"
    "  call0 llgo_s3_context_restore\n"
    "  l32i a0, sp, 8\n"
    "  wsr a0, eps2\n"
    "  l32i a0, sp, 4\n"
    "  wsr a0, epc2\n"
    "  l32i a0, sp, 12\n"
    "  l32i sp, sp, 16\n"
    "  rsync\n"
    "  rfi 2\n"
    ".size llgo_s3_medint2, . - llgo_s3_medint2\n"
    ".align 4\n"
    ".type llgo_s3_context_save,@function\n"
    "llgo_s3_context_save:\n"
    "  s32i a0, sp, 100\n"
    "  s32i a2, sp, 20\n"
    "  s32i a3, sp, 24\n"
    "  s32i a4, sp, 28\n"
    "  s32i a5, sp, 32\n"
    "  s32i a6, sp, 36\n"
    "  s32i a7, sp, 40\n"
    "  s32i a8, sp, 44\n"
    "  s32i a9, sp, 48\n"
    "  s32i a10, sp, 52\n"
    "  s32i a11, sp, 56\n"
    "  s32i a12, sp, 60\n"
    "  s32i a13, sp, 64\n"
    "  s32i a14, sp, 68\n"
    "  s32i a15, sp, 72\n"
    "  rsr a2, sar\n"
    "  s32i a2, sp, 76\n"
    "  rsr a2, lbeg\n"
    "  s32i a2, sp, 88\n"
    "  rsr a2, lend\n"
    "  s32i a2, sp, 92\n"
    "  rsr a2, lcount\n"
    "  s32i a2, sp, 96\n"
    "  movi a3, 0\n"
    "  wsr a3, lcount\n"
    "  rur.THREADPTR a2\n"
    "  s32i a2, sp, 112\n"
    "  rsr.ACCLO a2\n"
    "  s32i a2, sp, 116\n"
    "  rsr.ACCHI a2\n"
    "  s32i a2, sp, 120\n"
    "  rsr.BR a2\n"
    "  s32i a2, sp, 124\n"
    "  rsr.SCOMPARE1 a2\n"
    "  s32i a2, sp, 128\n"
    "  rsr.M0 a2\n"
    "  s32i a2, sp, 132\n"
    "  rsr.M1 a2\n"
    "  s32i a2, sp, 136\n"
    "  rsr.M2 a2\n"
    "  s32i a2, sp, 140\n"
    "  rsr.M3 a2\n"
    "  s32i a2, sp, 144\n"
    "  l32i a12, sp, 60\n"
    "  l32i a13, sp, 64\n"
    "  l32i a9, sp, 48\n"
    "  rsr a2, ps\n"
    "  s32i a2, sp, 104\n"
    "  l32r a3, .Lps_spill\n"
    "  wsr a3, ps\n"
    "  rsync\n"
    "  rsr a3, epc1\n"
    "  s32i a3, sp, 108\n"
    "  addi sp, sp, 192\n"
    "  and a12, a12, a12\n"
    "  rotw 3\n"
    "  and a12, a12, a12\n"
    "  rotw 3\n"
    "  and a12, a12, a12\n"
    "  rotw 3\n"
    "  and a12, a12, a12\n"
    "  rotw 3\n"
    "  and a12, a12, a12\n"
    "  rotw 4\n"
    "  addi sp, sp, -192\n"
    "  l32i a2, sp, 104\n"
    "  wsr a2, ps\n"
    "  rsync\n"
    "  l32i a3, sp, 108\n"
    "  wsr a3, epc1\n"
    "  rsync\n"
    "  l32i a0, sp, 100\n"
    "  ret\n"
    ".size llgo_s3_context_save, . - llgo_s3_context_save\n"
    ".align 4\n"
    ".type llgo_s3_context_restore,@function\n"
    "llgo_s3_context_restore:\n"
    "  l32i a2, sp, 88\n"
    "  wsr a2, lbeg\n"
    "  l32i a2, sp, 92\n"
    "  wsr a2, lend\n"
    "  l32i a2, sp, 96\n"
    "  wsr a2, lcount\n"
    "  l32i a2, sp, 76\n"
    "  wsr a2, sar\n"
    "  l32i a2, sp, 112\n"
    "  wur.THREADPTR a2\n"
    "  l32i a2, sp, 116\n"
    "  wsr.ACCLO a2\n"
    "  l32i a2, sp, 120\n"
    "  wsr.ACCHI a2\n"
    "  l32i a2, sp, 124\n"
    "  wsr.BR a2\n"
    "  l32i a2, sp, 128\n"
    "  wsr.SCOMPARE1 a2\n"
    "  l32i a2, sp, 132\n"
    "  wsr.M0 a2\n"
    "  l32i a2, sp, 136\n"
    "  wsr.M1 a2\n"
    "  l32i a2, sp, 140\n"
    "  wsr.M2 a2\n"
    "  l32i a2, sp, 144\n"
    "  wsr.M3 a2\n"
    "  l32i a2, sp, 20\n"
    "  l32i a3, sp, 24\n"
    "  l32i a4, sp, 28\n"
    "  l32i a5, sp, 32\n"
    "  l32i a6, sp, 36\n"
    "  l32i a7, sp, 40\n"
    "  l32i a8, sp, 44\n"
    "  l32i a9, sp, 48\n"
    "  l32i a10, sp, 52\n"
    "  l32i a11, sp, 56\n"
    "  l32i a12, sp, 60\n"
    "  l32i a13, sp, 64\n"
    "  l32i a14, sp, 68\n"
    "  l32i a15, sp, 72\n"
    "  ret\n"
    ".size llgo_s3_context_restore, . - llgo_s3_context_restore\n");

#endif /* __XTENSA__ */
