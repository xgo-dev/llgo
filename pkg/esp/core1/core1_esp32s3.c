//go:build llgo && baremetal && esp32s3

#if defined(__XTENSA__)

/* Core 1 runtime for the ESP32-S3 (dual-core Xtensa LX7): the core-1 entry,
 * its boot sequence, its static stack, the volatile word accessors the Go
 * work-slot protocol uses and the cross-core wakeup (IPI).
 *
 * Core 0 posts a Go function to a single work slot; core 1 runs a small Go
 * runner loop (llgoCore1Main) that picks it up, calls it and acknowledges it.
 * The slot protocol lives in slot.go / core1_esp32s3.go; this file supplies
 * the target primitives it is built from.
 *
 * The entry mirrors the windowed-ABI setup of call_start_cpu0 in
 * targets/device/esp/esp32s3.S (PS.WOE off, windowstart for the current
 * windowbase, stack, WOE on, CPENABLE, VECBASE, PS.UM). The boot sequence
 * matches IDF's start_other_core() for the ESP32-S3: unstall the app CPU,
 * enable its clock and release it from reset, with the boot address already
 * latched in SYSTEM_CORE_1_CONTROL_1.
 */
#include <stdint.h>
#include <stddef.h>

#define REG32(addr) (*(volatile uint32_t *)(uintptr_t)(addr))

/* SYSTEM block (0x600C0000): core 1 control and the cross-core IPI. */
#define SYS_CORE1_CTRL0        0x600C0000u /* SYSTEM_CORE_1_CONTROL_0_REG */
#define SYS_CORE1_RUNSTALL     (1u << 0)
#define SYS_CORE1_CLKGATE_EN   (1u << 1)
#define SYS_CORE1_RESETING     (1u << 2)
#define SYS_CORE1_CTRL1        0x600C0004u /* app CPU boot address */
#define SYS_CPU_INTR_FROM_CPU1 0x600C0034u /* SYSTEM_CPU_INTR_FROM_CPU_1_REG */

/* RTC_CNTL: the SW stall fields (RTC_CNTL_SW_STALL_APPCPU_C0 in OPTIONS0
 * bits [1:0], SW_STALL_APPCPU_C1 in SW_CPU_STALL bits [25:20]) are what
 * esp_cpu_unstall(1) clears. */
#define RTC_CNTL_OPTIONS0      0x60008000u
#define RTC_CNTL_SW_CPU_STALL  0x600080BCu

/* Interrupt matrix: ETS_FROM_CPU_INTR1_SOURCE (80) is the "interrupt to
 * core 1" source; core 1's matrix maps it to CPU interrupt 22 (level 3, the
 * medium-priority vector slot at VECBASE+0x1C0). CPU interrupt 22 is free on
 * core 1: core 1 enables no other interrupt. */
#define INTR_CORE1_FROM_CPU1_MAP 0x600C2940u
#define CORE1_IPI_CPU_INT        22u
#define CORE1_IPI_INTMASK        (1u << CORE1_IPI_CPU_INT)

#define CORE1_STACK_SIZE (16u << 10)

/* The Go runner loop (//export llgoCore1Main in core1_esp32s3.go). */
/* A weak reference: a build that imports core1 on a chip without the
 * core-1 Go runner (the S31 C file compiles on the RISC-V C3 too, the
 * C collector ignores the build tag) must not fail to link; nothing
 * calls the entry there. */
extern void llgoCore1Main(void) __attribute__((weak));

/* Core 1's static stack: 16 KiB in .data. The Go side reads its bounds
 * through the two getters below so the worker goroutine's stack guards use
 * the same range. */
uint8_t llgo_core1_stack[CORE1_STACK_SIZE]
    __attribute__((aligned(16), section(".data")));

void llgo_core1_entry(void);

__asm__(
    ".section .text.llgo_core1_entry,\"ax\",@progbits\n"
    ".align 4\n"
    ".literal_position\n"
    ".Lcore1_stack_top:\n"
    "  .long llgo_core1_stack + 16384\n"
    ".Lcore1_vecbase:\n"
    "  .long _vector_table\n"
    ".Lcore1_intmask:\n"
    "  .long 4194304\n" /* 1 << 22 */
    ".Lcore1_main:\n"
    "  .long llgoCore1Main\n"
    ".global llgo_core1_entry\n"
    ".type llgo_core1_entry,@function\n"
    "llgo_core1_entry:\n"
    /* 1. Windowed-ABI register file: WOE off, mark only the current window
     *    valid, switch to our stack, WOE on. */
    "  rsr.ps a2\n"
    "  movi a3, 1\n"
    "  slli a3, a3, 18\n"
    "  and a3, a2, a3\n"
    "  xor a2, a2, a3\n"
    "  wsr.ps a2\n"
    "  rsync\n"
    "  rsr.windowbase a2\n"
    "  ssl a2\n"
    "  movi a2, 1\n"
    "  sll a2, a2\n"
    "  wsr.windowstart a2\n"
    "  rsync\n"
    "  l32r a1, .Lcore1_stack_top\n"
    "  rsr.ps a2\n"
    "  movi a3, 1\n"
    "  slli a3, a3, 18\n"
    "  or a2, a2, a3\n"
    "  wsr.ps a2\n"
    "  rsync\n"
    /* 2. Enable the single-precision FPU (coprocessor 0). */
    "  movi a2, 1\n"
    "  wsr.cpenable a2\n"
    "  rsync\n"
    /* 3. Point VECBASE at the shared window/exception vector table. */
    "  l32r a2, .Lcore1_vecbase\n"
    "  wsr.vecbase a2\n"
    "  rsync\n"
    /* 4. Clear PS.EXCM and PS.INTLEVEL, set PS.UM (as call_start_cpu0). */
    "  rsr.ps a2\n"
    "  movi a3, ~0x1F\n"
    "  and a2, a2, a3\n"
    "  movi a3, 0x20\n"
    "  or a2, a2, a3\n"
    "  wsr.ps a2\n"
    "  rsync\n"
    /* 5. Enable the IPI (CPU interrupt 22) on this core. */
    "  l32r a2, .Lcore1_intmask\n"
    "  wsr.intenable a2\n"
    "  rsync\n"
    /* 6. Run the Go runner loop; it never returns. */
    "  l32r a2, .Lcore1_main\n"
    "  callx4 a2\n"
    "1: j 1b\n"
    ".size llgo_core1_entry, . - llgo_core1_entry\n");

static volatile uint32_t s_core1_up;

int32_t llgo_core1_boot(void)
{
    if (s_core1_up) {
        return 0;
    }
    /* Unstall the app CPU: clear SW_STALL_APPCPU_C0 and _C1. */
    REG32(RTC_CNTL_OPTIONS0) &= ~0x3u;
    REG32(RTC_CNTL_SW_CPU_STALL) &= ~(0x3Fu << 20);

    /* Route the from-CPU1 source to CPU interrupt 22 on core 1, and latch
     * the entry point before the core leaves reset. */
    REG32(INTR_CORE1_FROM_CPU1_MAP) = CORE1_IPI_CPU_INT;
    REG32(SYS_CORE1_CTRL1) = (uint32_t)(uintptr_t)llgo_core1_entry;

    /* Enable the clock, release the runstall and pulse the core reset. */
    uint32_t v = REG32(SYS_CORE1_CTRL0);
    v |= SYS_CORE1_CLKGATE_EN;
    v &= ~SYS_CORE1_RUNSTALL;
    v |= SYS_CORE1_RESETING;
    REG32(SYS_CORE1_CTRL0) = v;
    v &= ~SYS_CORE1_RESETING;
    REG32(SYS_CORE1_CTRL0) = v;

    s_core1_up = 1;
    return 0;
}

uintptr_t llgo_core1_stack_lo(void)
{
    return (uintptr_t)llgo_core1_stack;
}

uintptr_t llgo_core1_stack_hi(void)
{
    return (uintptr_t)(llgo_core1_stack + CORE1_STACK_SIZE);
}

/* Volatile shared-word accessors for the Go work-slot protocol: the xtensa
 * Go atomics are single-hart (interrupt masking, not hardware atomics) and
 * the compiler may hoist a plain global read out of a polling loop. The
 * fence is the full ordering edge around each handover (memw on Xtensa). */

uint32_t llgo_core1_load32(const uint32_t *p)
{
    return *(const volatile uint32_t *)p;
}

void llgo_core1_store32(uint32_t *p, uint32_t v)
{
    *(volatile uint32_t *)p = v;
}

void llgo_core1_fence(void)
{
    __asm__ volatile("memw" ::: "memory");
}

/* ---- cross-core wakeup (IPI) ----
 *
 * Writing 1 to SYSTEM_CPU_INTR_FROM_CPU_1_REG raises the from-CPU1 source
 * (80) on core 1; writing 0 drops the source. Core 1's matrix routes that
 * source to CPU interrupt 22, a level-3 (medium priority) interrupt, so the
 * wakeup lands in the level-3 vector slot of the shared vector table.
 * llgo_s3_level3_vector below overrides the default trap-halt handler. */

void llgo_core1_intr_off(void)
{
    uint32_t tmp;
    __asm__ volatile("rsil %0, 15" : "=r"(tmp) : : "memory");
}

void llgo_core1_intr_on(void)
{
    uint32_t tmp;
    __asm__ volatile("rsil %0, 0" : "=r"(tmp) : : "memory");
}

void llgo_core1_wake(void)
{
    __asm__ volatile("memw" ::: "memory");
    REG32(SYS_CPU_INTR_FROM_CPU1) = 1;
}

void llgo_core1_clear_wake(void)
{
    REG32(SYS_CPU_INTR_FROM_CPU1) = 0;
}

/* WFI: waiti 0 sets PS.INTLEVEL to 0 (unmasking the IPI) and sleeps until an
 * enabled interrupt becomes pending. */
void llgo_core1_wfi(void)
{
    __asm__ volatile("waiti 0" ::: "memory");
}

/* Level-3 interrupt handler (medium-priority vector slot, VECBASE+0x1C0).
 * Only core 1 enables an interrupt (the IPI at CPU interrupt 22), so this
 * only runs on core 1. The hardware does not save a0 on an interrupt; the
 * handler keeps it in EXCSAVE3 and borrows EXCSAVE4 for a2 so the
 * interrupted code's registers survive.
 *
 * Two acknowledgements are needed: clearing the from-CPU1 register drops the
 * source, and CPU interrupt 22 is an edge-triggered (latched) one, so its
 * pending bit must be cleared through INTCLEAR or the vector is re-entered
 * forever. The literals are loaded with l32r only: the handler lives in IRAM,
 * whose 0x4038xxxx alias is reachable by literal loads but not by data loads. */
__asm__(
    ".section .iram.llgo_s3_level3_vector,\"ax\",@progbits\n"
    ".align 4\n"
    ".literal_position\n"
    ".Lipi_reg:\n"
    "  .long 0x600C0034\n"
    ".Lipimask:\n"
    "  .long 0x400000\n"
    ".global llgo_s3_level3_vector\n"
    ".type llgo_s3_level3_vector,@function\n"
    "llgo_s3_level3_vector:\n"
    "  wsr a0, EXCSAVE3\n"
    "  wsr a2, EXCSAVE4\n"
    "  l32r a0, .Lipi_reg\n"
    "  movi a2, 0\n"
    "  memw\n"
    "  s32i a2, a0, 0\n"
    "  memw\n"
    "  l32r a2, .Lipimask\n"
    "  wsr a2, intclear\n"
    "  rsync\n"
    "  rsr a2, EXCSAVE4\n"
    "  rsr a0, EXCSAVE3\n"
    "  rfi 3\n"
    ".size llgo_s3_level3_vector, . - llgo_s3_level3_vector\n");

#endif /* defined(__XTENSA__) */
