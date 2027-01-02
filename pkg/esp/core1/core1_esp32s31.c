//go:build llgo && baremetal && esp32s31

#if defined(__riscv)

/* Core 1 runtime for the ESP32-S31: the one HP-core-1 entry, its boot
 * sequence, its static stack and the volatile word accessors the Go work-slot
 * protocol uses.
 *
 * Every core-1 user shares this entry: the wake-word engine's PIE jobs and
 * the BT/BLE controller's requirement of a running core 1 with interrupts
 * enabled both ride the same boot. The entry sets gp (the C code is built
 * with gp-relative relaxation), opens the PSRAM window in core 1's reset PMA
 * table (the boot ROM only programs core 0's), turns on the FPU state bits
 * for this ilp32f target, keeps MIE=1 and calls the Go runner loop
 * llgoCore1Main, which never returns.
 *
 * The registers are the ones the two former core-1 bring-ups used (bluedroid
 * cpu1.c and wakenet wn_baremetal_glue.c), matching IDF's start_other_core():
 *   PMU_CPU_STALL_SW 0x207041EC  (pmu_reg.h)
 *   HP_SYS_CLKRST_HPCORE1_CTRL0 0x20587020  (hp_sys_clkrst_reg.h)
 *   HP_SYS_CPU_CORESTALLED_ST 0x20586064  (hp_system_reg.h)
 */
#include <stdint.h>
#include <stddef.h>

#define REG32(addr) (*(volatile uint32_t *)(uintptr_t)(addr))

#define CORE1_CLKRST_HPCORE1_CTRL0    0x20587020u
#define CORE1_REG_CLIC_CLK_EN         (1u << 0)
#define CORE1_REG_CPU_CLK_EN          (1u << 1)
#define CORE1_REG_GLOBAL_RST_EN       (1u << 2)

#define CORE1_PMU_CPU_STALL_SW        0x207041ECu
#define CORE1_HPCORE1_STALL_CODE_S    16
#define CORE1_HPCORE1_STALL_CODE_M    (0xFFu << CORE1_HPCORE1_STALL_CODE_S)

#define CORE1_HPSYS_CPU_CORESTALLED   0x20586064u
#define CORE1_REG_CORESTALLED_ST      (1u << 1)

/* ROM ets_set_appcpu_boot_addr, called at its fixed address (pinned in
 * pkg/esp/internal/blobs/esp32s31/_rom/esp32s31.rom.ld) so a binary that
 * imports only pkg/esp/core1 links without a ROM linker script. */
#define CORE1_ROM_SET_APPCPU_BOOT_ADDR 0x2f8000a8u

#define CORE1_STACK_SIZE (16u << 10)

/* C core-1 runner loop, implemented below after the park primitives. */
void llgo_core1_loop(void);
/* Trap-vector setup, called from the entry before interrupts are enabled. */
void llgo_core1_trap_init(void);

/* Core 1's static stack: 16 KiB in .data, the size the wake-word engine's
 * core-1 bring-up used. The Go side reads its bounds through the two getters
 * below so the worker goroutine's stack guards use the same range. */
uint8_t llgo_core1_stack[CORE1_STACK_SIZE]
    __attribute__((aligned(16), section(".data")));

void llgo_core1_entry(void);

__asm__(
    ".section .data,\"aw\",@progbits\n"
    ".type llgo_core1_entry,@function\n"
    "llgo_core1_entry:\n"
    "  la gp, __global_pointer$\n"
    /* Mirror IDF S31's EXTRAM PMA entry: entry 7 covers
     * 0x50000000..0x54000000 (64 MiB), RWX, locked. */
    "  li t0, 0x147fffff\n"
    "  csrw 0xbd7, t0\n"
    "  li t0, 0xe000001d\n"
    "  csrw 0xbc7, t0\n"

    "  la sp, llgo_core1_stack\n"
    "  li t0, 16384\n"
    "  add sp, sp, t0\n"
    /* ilp32f Go code needs mstatus.FS off the reset state (Off). */
    "  li t0, 0x2000\n"
    "  csrs mstatus, t0\n"
    /* Install core 1's own trap vector and arm the cross-core wake line
     * before MIE can take anything. */
    "  call llgo_core1_trap_init\n"
    /* Interrupts stay enabled on this core: the BT/BLE controller's wakeups
     * land as CLIC lines on core 1 and must preempt the runner loop. */
    "  csrsi mstatus, 8\n"
    "  call llgo_core1_loop\n"
    "1: j 1b\n"
    ".size llgo_core1_entry, . - llgo_core1_entry\n"
    ".previous\n");

static volatile uint32_t s_core1_up;

int32_t llgo_core1_boot(void)
{
    if (s_core1_up) {
        return 0;
    }
    uint32_t v = REG32(CORE1_PMU_CPU_STALL_SW);
    v = (v & ~CORE1_HPCORE1_STALL_CODE_M) | (0xFFu << CORE1_HPCORE1_STALL_CODE_S);
    REG32(CORE1_PMU_CPU_STALL_SW) = v;
    while (REG32(CORE1_HPSYS_CPU_CORESTALLED) & CORE1_REG_CORESTALLED_ST) {
    }
    v = REG32(CORE1_CLKRST_HPCORE1_CTRL0);
    v |= CORE1_REG_CPU_CLK_EN | CORE1_REG_CLIC_CLK_EN;
    v &= ~CORE1_REG_GLOBAL_RST_EN;
    REG32(CORE1_CLKRST_HPCORE1_CTRL0) = v;
    ((void (*)(uint32_t))CORE1_ROM_SET_APPCPU_BOOT_ADDR)(
        (uint32_t)(uintptr_t)llgo_core1_entry);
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

/* Volatile shared-word accessors for the Go work-slot protocol: the rv32 Go
 * atomics are single-hart (interrupt masking, not hardware atomics) and the
 * compiler may hoist a plain global read out of a polling loop. The fence is
 * the full ordering edge around each handover. */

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
    __asm__ volatile("fence iorw, iorw" ::: "memory");
}

/* ---- cross-core wakeup (IPI) ----
 *
 * The S31's cross-core interrupt is a from-CPU hardware source: writing 1
 * to HP_SYSTEM_CPU_INT_FROM_CPU_1_REG raises ETS_CPU_INTR_FROM_CPU_1_SOURCE
 * (66) on core 1; writing 0 clears it. Core 1's interrupt matrix routes that
 * source to CPU interrupt 20 = CLIC line 36 (the ROM's intr_matrix_set stores
 * intr_num + 16). CPU lines 1 and 2..9 belong to WiFi/BT and line 30 to the
 * runtime idle park, so 20 is free. All CLIC registers below are addressed
 * from core 1, where 0x10801000 is this core's window (the other core sits
 * at +0x10000). */

#define CORE1_IPI_TRIGGER_REG   0x20586014u /* HP_SYSTEM_CPU_INT_FROM_CPU_1_REG */
#define CORE1_IPI_TRIGGER_BIT   (1u << 0)
#define CORE1_IPI_SOURCE        66u         /* ETS_CPU_INTR_FROM_CPU_1_SOURCE */
#define CORE1_IPI_MATRIX_BASE   0x20585800u /* DR_REG_INTERRUPT_CORE1_BASE */
#define CORE1_IPI_CPU_INT       20u
#define CORE1_IPI_CLIC_LINE     (CORE1_IPI_CPU_INT + 16u) /* 36 */
#define CORE1_CLIC_CTRL_BASE    0x10801000u
#define CORE1_CLIC_LINE_CTRL(l) (CORE1_CLIC_CTRL_BASE + 4u * (l))
#define CORE1_CLIC_NUM_INTR     48u

/* Wake-latch and interrupt-mask primitives for the Go runner loop. */
void llgo_core1_intr_off(void)
{
    __asm__ volatile("csrci mstatus, 8" ::: "memory");
}

void llgo_core1_intr_on(void)
{
    __asm__ volatile("csrsi mstatus, 8" ::: "memory");
}

void llgo_core1_wake(void)
{
    __asm__ volatile("fence iorw, iorw" ::: "memory");
    REG32(CORE1_IPI_TRIGGER_REG) = CORE1_IPI_TRIGGER_BIT;
}

void llgo_core1_clear_wake(void)
{
    REG32(CORE1_IPI_TRIGGER_REG) = 0;
}

void llgo_core1_wfi(void)
{
    __asm__ volatile("wfi" ::: "memory");
}

/* Trap state for post-mortem inspection (JTAG) after a core-1 exception. */
volatile uint32_t llgo_core1_trap_cause;
volatile uint32_t llgo_core1_trap_epc;

/* C body of the core-1 trap entry. Interrupts only need the wake latch
 * cleared (level source) before mret; an unhandled CLIC line has its IE bit
 * masked so it cannot storm. A synchronous exception has no reporting path
 * on core 1: record cause/epc and spin. */
__attribute__((section(".iram1.core1_trap")))
void llgo_core1_trap_c(uint32_t mcause)
{
    if ((int32_t)mcause < 0) {
        uint32_t line = mcause & 0x7ffu;
        if (line == CORE1_IPI_CLIC_LINE) {
            REG32(CORE1_IPI_TRIGGER_REG) = 0;
            return;
        }
        REG32(CORE1_CLIC_LINE_CTRL(line)) &= ~(1u << 8);
        return;
    }
    uint32_t epc;
    __asm__ volatile("csrr %0, mepc" : "=r"(epc));
    llgo_core1_trap_cause = mcause;
    llgo_core1_trap_epc = epc;
    for (;;) {
    }
}

/* Naked trap entry: saves the integer caller-saved registers, calls the C
 * body and resumes with mret. Both the entry and the C body live in SRAM
 * (.iram1 is placed in .data by the S31 flash linker script) so a trap never
 * depends on the flash cache. The entry touches no FP register, so the
 * interrupted Go code's FP state survives. Core 1 owns this vector table:
 * any new interrupt routed to this hart must be dispatched in the C body. */
__attribute__((naked, aligned(64), section(".iram1.core1_trap")))
void llgo_core1_trap(void)
{
    __asm__ volatile(
        ".option push\n"
        ".option norvc\n"
        "addi sp, sp, -64\n"
        "sw ra, 0(sp)\n"
        "sw a0, 4(sp)\n"
        "sw a1, 8(sp)\n"
        "sw a2, 12(sp)\n"
        "sw a3, 16(sp)\n"
        "sw a4, 20(sp)\n"
        "sw a5, 24(sp)\n"
        "sw a6, 28(sp)\n"
        "sw a7, 32(sp)\n"
        "sw t0, 36(sp)\n"
        "sw t1, 40(sp)\n"
        "sw t2, 44(sp)\n"
        "sw t3, 48(sp)\n"
        "sw t4, 52(sp)\n"
        "sw t5, 56(sp)\n"
        "sw t6, 60(sp)\n"
        "csrr a0, mcause\n"
        "call llgo_core1_trap_c\n"
        "lw ra, 0(sp)\n"
        "lw a0, 4(sp)\n"
        "lw a1, 8(sp)\n"
        "lw a2, 12(sp)\n"
        "lw a3, 16(sp)\n"
        "lw a4, 20(sp)\n"
        "lw a5, 24(sp)\n"
        "lw a6, 28(sp)\n"
        "lw a7, 32(sp)\n"
        "lw t0, 36(sp)\n"
        "lw t1, 40(sp)\n"
        "lw t2, 44(sp)\n"
        "lw t3, 48(sp)\n"
        "lw t4, 52(sp)\n"
        "lw t5, 56(sp)\n"
        "lw t6, 60(sp)\n"
        "addi sp, sp, 64\n"
        "mret\n"
        ".option pop\n");
}

/* One handler address per CLIC line: SHV=1 lines vector through mtvt[line],
 * and exceptions land on mtvec's base, which is the same entry. */
static uint32_t llgo_core1_mtvt[CORE1_CLIC_NUM_INTR]
    __attribute__((aligned(64), section(".iram1.core1_trap_tbl")));

void llgo_core1_trap_init(void)
{
    for (uint32_t i = 0; i < CORE1_CLIC_NUM_INTR; i++) {
        llgo_core1_mtvt[i] = (uint32_t)(uintptr_t)llgo_core1_trap;
    }
    uintptr_t mtvec = ((uintptr_t)llgo_core1_trap & ~(uintptr_t)0x3fu) | 3u;
    uintptr_t mtvt = (uintptr_t)&llgo_core1_mtvt[0];
    __asm__ volatile("csrw 0x307, %0" ::"r"(mtvt) : "memory");
    __asm__ volatile("csrw mtvec, %0" ::"r"(mtvec) : "memory");
    /* mintthresh format: (level << 5) | 0x1f; level 0 admits every line. */
    __asm__ volatile("csrw 0x347, %0" ::"r"(0x1fu) : "memory");

    REG32(CORE1_IPI_MATRIX_BASE + 4u * CORE1_IPI_SOURCE) = CORE1_IPI_CLIC_LINE;
    uint32_t ctl = REG32(CORE1_CLIC_LINE_CTRL(CORE1_IPI_CLIC_LINE));
    ctl &= ~((0xffu << 24) | (3u << 17) | (1u << 8));
    ctl |= (1u << 29); /* priority 1: (1 << 5) << 24 */
    ctl |= (1u << 16); /* SHV: vectored through mtvt[] */
    ctl |= (1u << 8);  /* IE */
    REG32(CORE1_CLIC_LINE_CTRL(CORE1_IPI_CLIC_LINE)) = ctl;
    __asm__ volatile("fence iorw, iorw" ::: "memory");
}

/* Core-1 runner loop.  The park step stays in C: a Go runner loop would keep
 * its shadow frame on gTLS.gcFrame while WFI-parked, splicing core-1 frames
 * into core 0's GC chain.  Pending/run-once are exported Go leaf entries. */
extern int32_t llgoCore1Pending(void);
extern void llgoCore1RunOnce(void);
extern void llgoCore1Ack(void);

void llgo_core1_loop(void)
{
    for (;;) {
        if (llgoCore1Pending()) {
            llgoCore1RunOnce();
            llgoCore1Ack();
            continue;
        }
        llgo_core1_intr_off();
        llgo_core1_clear_wake();
        if (llgoCore1Pending()) {
            llgo_core1_intr_on();
            continue;
        }
        llgo_core1_wfi();
        llgo_core1_clear_wake();
        llgo_core1_intr_on();
    }
}

#endif /* defined(__riscv) */
