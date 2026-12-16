// Bring up HP core 1 (the "app" core).
//
// The S31 ROM keeps its BLE controller side on core 1: the emulator's radio
// model only runs its controller half while core 1 is executing, so a
// single-core bring-up stalls every HCI command in the queue (commands are
// accepted, no event ever comes back).
//
// Mirrors IDF's start_other_core() (components/esp_system/port/cpu_start.c)
// minus FreeRTOS: unstall the core, enable its clock, release reset, point the
// boot address at a small wait-for-interrupt loop.
//
// Register addresses come from components/soc/esp32s31/register/soc/:
//   hp_sys_clkrst_reg.h  HPCORE1_CTRL0  (base 0x20587000 + 0x20)
//   pmu_reg.h            CPU_STALL_SW   (base 0x20704000 + 0x1ec)
//   hp_system_reg.h      CPU_CORESTALLED_ST (base 0x20586000 + 0x64)

#include <stdint.h>

#define REG32(addr) (*(volatile uint32_t *)(uintptr_t)(addr))

#define HP_SYS_CLKRST_HPCORE1_CTRL0 0x20587020u
#define HP_SYS_REG_CORE1_CLIC_CLK_EN (1u << 0)
#define HP_SYS_REG_CORE1_CPU_CLK_EN (1u << 1)
#define HP_SYS_REG_CORE1_GLOBAL_RST_EN (1u << 2)

#define PMU_CPU_STALL_SW 0x207041ECu
#define PMU_HPCORE1_SW_STALL_CODE_S 16
#define PMU_HPCORE1_SW_STALL_CODE_M (0xFFu << PMU_HPCORE1_SW_STALL_CODE_S)

#define HP_SYS_CPU_CORESTALLED_ST 0x20586064u
#define HP_SYS_REG_CORE1_CORESTALLED_ST (1u << 1)

/* ROM helper, address fixed by esp32s31.rom.ld. */
extern void ets_set_appcpu_boot_addr(uint32_t addr);

void cpu1_entry(void);

/* Core 1 parks here waiting for events: the radio model runs its
 * controller code in this core's idle context. Interrupts stay ENABLED
 * - the controller's wakeups (radio events, IPIs) land as CLIC lines
 * on this core, and a masked park would deafen the controller half
 * exactly like the cold-boot wedge (CPU0 waits for a controller event
 * CPU1 can never deliver). */
uint32_t s_cpu1_stack[1024] __attribute__((aligned(16), section(".data")));

__asm__(
    ".section .data,\"aw\",@progbits\n"
    ".globl cpu1_entry\n"
    ".type cpu1_entry,@function\n"
    "cpu1_entry:\n"
    "  la sp, s_cpu1_stack\n"
    "  li t0, 4096\n"
    "  add sp, sp, t0\n"
    "  csrsi mstatus, 8\n"
    "1:\n"
    "  la a0, cpu1_heartbeat\n"
    "  jalr ra, a0, 0\n"
    "  j 1b\n"
    ".size cpu1_entry, . - cpu1_entry\n"
    ".previous\n");

/* [S31-BT-P2 probe - NOT for commit] CPU1 heartbeat: called from the park
 * loop every ~3 s. Raw UART0 FIFO writes (0x2038A000 TX / +1C status, S31
 * TRM) - ROM ets_printf is not core-safe and CPU0 uses it. If CPU0 wedges
 * on a bus access the shared bus takes CPU1 down with it, so the heartbeat
 * going silent dates the death. NOT ets_delay_us: the cycle CSR freezes
 * under the BT clock sequence - a volatile loop only. */
void cpu1_heartbeat(void) {
    volatile uint32_t *thr = (volatile uint32_t *)0x2038A000u;
    volatile uint32_t *status = (volatile uint32_t *)0x2038A01Cu;
    unsigned char pkt[13];
    static unsigned n;
    unsigned i;
    pkt[0] = 'K';
    pkt[1] = (unsigned char)n++;
    pkt[2] = (unsigned char)(n >> 8);
    pkt[3] = 'h'; pkt[4] = 'b'; pkt[5] = 'K'; pkt[6] = 'h'; pkt[7] = 'b';
    pkt[8] = 'K'; pkt[9] = 'h'; pkt[10] = 'b'; pkt[11] = 'K'; pkt[12] = 'h';
    for (i = 0; i < 13; i++) {
        unsigned spin = 20000;
        while (((*status >> 16) & 0xFFu) >= 32 && spin-- > 0) {
        }
        *thr = pkt[i];
    }
    {
        volatile unsigned d = 240000000u; /* ~3 s */
        while (d-- > 0) {
        }
    }
}

void llgo_bt_start_cpu1(void)
{
    extern int printf(const char *, ...);
    uint32_t v;

    /* Unstall core 1 (PMU stall code 0xFF) and wait for the core to leave
     * the stalled state. */
    v = REG32(PMU_CPU_STALL_SW);
    v = (v & ~PMU_HPCORE1_SW_STALL_CODE_M) | (0xFFu << PMU_HPCORE1_SW_STALL_CODE_S);
    REG32(PMU_CPU_STALL_SW) = v;
    while (REG32(HP_SYS_CPU_CORESTALLED_ST) & HP_SYS_REG_CORE1_CORESTALLED_ST) {
    }

    /* Enable the core's CPU and CLIC clocks, then release its reset. */
    v = REG32(HP_SYS_CLKRST_HPCORE1_CTRL0);
    v |= HP_SYS_REG_CORE1_CPU_CLK_EN | HP_SYS_REG_CORE1_CLIC_CLK_EN;
    v &= ~HP_SYS_REG_CORE1_GLOBAL_RST_EN;
    REG32(HP_SYS_CLKRST_HPCORE1_CTRL0) = v;

    ets_set_appcpu_boot_addr((uint32_t)cpu1_entry);
    printf("bt-raw: cpu1 up entry=%p ctrl0=0x%08x\n", (void *)cpu1_entry,
           (unsigned)REG32(HP_SYS_CLKRST_HPCORE1_CTRL0));
}
