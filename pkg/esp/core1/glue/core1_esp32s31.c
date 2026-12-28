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

/* The Go runner loop (//export llgoCore1Main in core1_esp32s31.go). */
extern void llgoCore1Main(void);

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
    /* Core 1 boots with the reset PMA table (the boot ROM only programs core
     * 0), which has no PSRAM window: entry 0 = NAPOT over
     * 0x50000000..0x54000000 (64 MiB), RWX, unlocked. */
    "  li t0, 0x147fffff\n"
    "  csrw 0xbd0, t0\n"
    "  li t0, 0xc000001d\n"
    "  csrw 0xbc0, t0\n"
    "  la sp, llgo_core1_stack\n"
    "  li t0, 16384\n"
    "  add sp, sp, t0\n"
    /* ilp32f Go code needs mstatus.FS off the reset state (Off). */
    "  li t0, 0x2000\n"
    "  csrs mstatus, t0\n"
    /* Interrupts stay enabled on this core: the BT/BLE controller's wakeups
     * land as CLIC lines on core 1 and must preempt the runner loop. */
    "  csrsi mstatus, 8\n"
    "  call llgoCore1Main\n"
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
