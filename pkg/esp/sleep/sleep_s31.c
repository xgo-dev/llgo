//go:build llgo && baremetal && esp32s31

#if defined(__riscv)

/* Cache-safe PSRAM bus clock switch for the S31 sleep and pm backends.
 *
 * The PSRAM bus clock is constrained by the AXI clock (IDF
 * BELOW_FREQ_THRESHOLD: cpuMHz*4 < psramMHz*3), so the 200 MHz PSRAM bus has
 * to drop to 20 MHz before the CPU moves to a slow clock (the 40 MHz XTAL
 * light-sleep park or a DFS step to 80/53 MHz) and go back after the CPU
 * clock tree is on a fast enough frequency again. IDF runs that switch
 * through mspi_timing_change_speed_mode_cache_safe: freeze the
 * external-memory cache, rewrite the two PSRAM controller bus clock words,
 * unfreeze.
 *
 * The frozen window must not fetch instructions or data from flash/PSRAM, so
 * the helpers below live in .iram1 (the S31 flash layout places that in
 * SRAM) and switch to a static SRAM stack before freezing: the Go stack they
 * are called from can be in PSRAM. Interrupts are masked for the window. The
 * freeze/unfreeze entry points are the ROM cache stub table
 * (rom_cache_internal_table_ptr, pinned in esp32s31.rom.ld), the same ones
 * IDF's cache_hal_freeze uses on this chip.
 *
 * The register addresses match targets/device/esp/esp32s31-psram.c:
 * PSRAM_MSPI0 SRAM_CLK at 0x20502050 and PSRAM_MSPI1 CLOCK at 0x20503014.
 */

#include <stdint.h>

#define S31_PSRAM_MSPI0_CLK 0x20502050u /* PSRAM_MSPI0 SRAM_CLK_REG */
#define S31_PSRAM_MSPI1_CLK 0x20503014u /* PSRAM_MSPI1 CLOCK_REG */
#define S31_ROM_CACHE_TABLE 0x2f07ffbcu /* rom_cache_internal_table_ptr */

/* struct cache_internal_stub_table (esp_rom/esp32s31/rom/cache.h): eleven
 * function pointers precede the six freeze entries used here. */
typedef struct {
    uint32_t (*l1_icache_line_size)(void);
    uint32_t (*l1_dcache_line_size)(void);
    uint32_t (*cache_addr)(uint32_t);
    void (*sync_cache_items)(uint32_t, uint32_t, uint32_t, uint32_t);
    void (*lock_cache_items)(uint32_t, uint32_t, uint32_t, uint32_t);
    uint32_t (*suspend_l1_icache0_autoload)(void);
    void (*resume_l1_icache0_autoload)(uint32_t);
    uint32_t (*suspend_l1_icache1_autoload)(void);
    void (*resume_l1_icache1_autoload)(uint32_t);
    uint32_t (*suspend_l1_dcache_autoload)(void);
    void (*resume_l1_dcache_autoload)(uint32_t);
    void (*freeze_l1_icache0_enable)(uint32_t); /* CACHE_FREEZE_ACK_BUSY = 0 */
    void (*freeze_l1_icache0_disable)(void);
    void (*freeze_l1_icache1_enable)(uint32_t);
    void (*freeze_l1_icache1_disable)(void);
    void (*freeze_l1_dcache_enable)(uint32_t);
    void (*freeze_l1_dcache_disable)(void);
} s31_cache_stub_table;

/* Saved caller context and the scratch stack the frozen window runs on; both
 * live in SRAM (.bss). */
static uint32_t s31_psram_clk_saved_sp __attribute__((used));
static uint32_t s31_psram_clk_saved_ra __attribute__((used));
static uint32_t s31_psram_clk_saved_mstatus __attribute__((used));
static uint32_t s31_psram_clk_stack[64] __attribute__((aligned(16), used));

/* The frozen-cache worker: interrupts are masked and sp points at the SRAM
 * scratch stack. Only immediates, the ROM table and the two MMIO words are
 * touched while the caches are frozen. */
__attribute__((section(".iram1.s31_psram_clk"), noinline, used))
void llgo_sleep_s31_psram_clk_write(uint32_t mspi0_bits, uint32_t mspi1_bits)
{
    const s31_cache_stub_table *tbl =
        *(const s31_cache_stub_table *volatile *)(uintptr_t)S31_ROM_CACHE_TABLE;
    tbl->freeze_l1_icache0_enable(0);
    tbl->freeze_l1_icache1_enable(0);
    tbl->freeze_l1_dcache_enable(0);
    *(volatile uint32_t *)(uintptr_t)S31_PSRAM_MSPI0_CLK = mspi0_bits;
    *(volatile uint32_t *)(uintptr_t)S31_PSRAM_MSPI1_CLK = mspi1_bits;
    tbl->freeze_l1_dcache_disable();
    tbl->freeze_l1_icache1_disable();
    tbl->freeze_l1_icache0_disable();
}

/* llgo_sleep_s31_psram_set_bus_clock(mspi0_bits, mspi1_bits): mask
 * interrupts, move to the SRAM scratch stack, rewrite both bus clock words
 * with the caches frozen, then restore the caller's stack, ra and interrupt
 * state. */
__attribute__((naked, section(".iram1.s31_psram_clk")))
void llgo_sleep_s31_psram_set_bus_clock(uint32_t mspi0_bits, uint32_t mspi1_bits)
{
    __asm__ volatile(
        "csrrci t0, mstatus, 8\n"
        "la t1, s31_psram_clk_saved_mstatus\n"
        "sw t0, 0(t1)\n"
        "la t1, s31_psram_clk_saved_sp\n"
        "sw sp, 0(t1)\n"
        "la t1, s31_psram_clk_saved_ra\n"
        "sw ra, 0(t1)\n"
        "la sp, s31_psram_clk_stack\n"
        "li t0, 256\n"
        "add sp, sp, t0\n"
        "call llgo_sleep_s31_psram_clk_write\n"
        "la t1, s31_psram_clk_saved_sp\n"
        "lw sp, 0(t1)\n"
        "la t1, s31_psram_clk_saved_ra\n"
        "lw ra, 0(t1)\n"
        "la t1, s31_psram_clk_saved_mstatus\n"
        "lw t0, 0(t1)\n"
        "andi t0, t0, 8\n"
        "beqz t0, 1f\n"
        "csrsi mstatus, 8\n"
        "1:\n"
        "ret\n"
    );
}

#endif /* defined(__riscv) */
