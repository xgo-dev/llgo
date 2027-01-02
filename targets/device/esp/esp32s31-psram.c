/*
 * SPDX-License-Identifier: Apache-2.0
 *
 * PSRAM bring-up for the ESP32-S31 bare-metal flash target.
 *
 * The on-board 16 MB PSRAM sits behind the MSPI PSRAM controllers
 * (MSPI0 = cache/AXI path, MSPI1 = direct-command path) and is NOT
 * initialized by the second-stage bootloader (no CONFIG_SPIRAM), so the
 * application must do the full sequence: PMU LDO rail, MPLL at 400 MHz,
 * controller clocks, DLL, PHY pads, chip mode registers, MSPI0 cache
 * configuration, and the PSRAM MMU page table.
 *
 * The sequence mirrors esp-hal (esp-hal/src/psram/oct_hex/{mod,esp32s31}.rs
 * and src/soc/esp32s31/clocks.rs), itself a faithful port of ESP-IDF v6.1
 * esp_psram_impl_ap_oct.c. Every register below cites its IDF name; addresses
 * come from components/soc/esp32s31 (soc.h, register + modem headers).
 *
 * ROM helpers are reached through fixed addresses from
 * pkg/esp/internal/blobs/esp32s31/_rom/esp32s31.rom.ld (== IDF esp32s31.rom.ld)
 * so this file links on its own without the blob .ld scripts:
 *   esp_rom_spi_set_op_mode = 0x2f800124
 *   esp_rom_spi_cmd_config  = 0x2f80011c
 *   Cache_Invalidate_Addr   = 0x2f8005e8
 *
 * The GC hook pair at the bottom (llgo_psram_heap_start / llgo_psram_heap_end)
 * lazily runs the bring-up on the first tinygogc growHeap call and reports the
 * detected usable range; 0/0 means PSRAM is absent or failed, which makes the
 * collector fall back to the plain SRAM-window behaviour.
 */

#include <stdint.h>
#include <stddef.h>
#include <unistd.h>

/* ------------------------------------------------------------- console out
 * _write is provided by targets/device/esp/esp32s31.c (USB-Serial/JTAG).
 */
extern ssize_t _write(int fd, const void *buf, size_t count);
extern int printf(const char *, ...);

static unsigned strlen_(const char *s) { unsigned n = 0; while (s[n]) n++; return n; }

static void psram_log(const char *s) { _write(1, s, strlen_(s)); }

static void psram_log_u32(const char *s, uint32_t v) {
    char b[16];
    _write(1, s, strlen_(s));
    for (int i = 0; i < 8; i++) {
        unsigned nib = (v >> (28 - 4 * i)) & 0xf;
        b[i] = nib < 10 ? '0' + nib : 'a' + nib - 10;
    }
    b[8] = ' ';
    _write(1, b, 9);
}

static void delay_us(uint32_t us) {
    /* ROM ets_delay_us is not linked on this target; a calibrated loop is
     * plenty for the one millisecond LDO settle wait. The cycle CSR advances
     * with the CPU clock, so a fixed iteration count is conservative. */
    for (volatile uint32_t i = 0; i < us * 64; i++) {
    }
}

/* ------------------------------------------------------------ register map */

/* HP_SYS_CLKRST @ 0x20587000 */
#define HPSYS_BASE                0x20587000u
#define HPSYS_PSRAM_CTRL0         (HPSYS_BASE + 0x68)  /* PSRAM_CTRL0_REG */
#define   PSRAM_SYS_CLK_EN        (1u << 0)
#define   PSRAM_AXI_RST_EN        (1u << 1)
#define   PSRAM_APB_RST_EN        (1u << 2)
#define   PSRAM_CLK_SRC_SEL(x)    ((x) << 5)           /* [6:5] 0=XTAL 1=MPLL 2=CPLL */
#define   PSRAM_PLL_CLK_EN        (1u << 7)
#define   PSRAM_CORE_CLK_EN       (1u << 8)
#define HPSYS_ANA_PLL_CTRL0       (HPSYS_BASE + 0x174) /* ANA_PLL_CTRL0_REG */
#define   MSPI_CAL_END            (1u << 8)            /* RO */
#define   MSPI_CAL_STOP           (1u << 9)
#define HPSYS_REF_500M_CTRL0      (HPSYS_BASE + 0x178)
#define   REF_500M_SEL            (1u << 0)
#define HPSYS_REF_50M_CTRL0       (HPSYS_BASE + 0x194) /* CLK_DIV_NUM [7:0] */
#define HPSYS_REF_25M_CTRL0       (HPSYS_BASE + 0x198) /* CLK_DIV_NUM [7:0] */

/* HP_ALIVE_SYS @ 0x20589000 */
#define HALIVE_HP_CLK_CTRL        0x20589000u          /* HP_CLK_CTRL_REG */
#define   HP_MPLL_500M_CLK_EN     (1u << 31)

/* PMU @ 0x20704000 */
#define PMU_BASE                  0x20704000u
#define PMU_HP_ACTIVE_HP_CK_POWER (PMU_BASE + 0x1c)
#define   HP_ACTIVE_XPD_MPLL_I2C  (1u << 26)
#define   HP_ACTIVE_XPD_MPLL      (1u << 30)
#define PMU_IMM_HP_CK_POWER_1     (PMU_BASE + 0xf4)
#define   TIE_LOW_GLOBAL_MPLL_ICG (1u << 11)
#define   TIE_LOW_XPD_MPLL        (1u << 7)
#define   TIE_LOW_XPD_MPLL_I2C    (1u << 3)
#define   TIE_HIGH_GLOBAL_MPLL_ICG (1u << 22)
#define   TIE_HIGH_XPD_MPLL_I2C   (1u << 26)
#define   TIE_HIGH_XPD_MPLL       (1u << 30)
#define PMU_PSRAM_CFG             (PMU_BASE + 0x1e8)
#define   PMU_PSRAM_XPD           (1u << 31)
#define PMU_EXT_LDO_CTRL          (PMU_BASE + 0x218)
#define   EXT_LDO_TIE_HIGH        (1u << 0)
#define   EXT_LDO_EN_VDET         (1u << 1)
#define   EXT_CUR_LIM             (1u << 2)
#define   EXT_LDO_MUL(x)          ((x) << 3)           /* [5:3] */
#define   EXT_LDO_DREF(x)         ((x) << 6)           /* [9:6] */

/* LP_AONCLKRST @ 0x20701000 */
#define LPAON_MSPI_DIV            (0x20701000u + 0x54) /* MSPI_DIV_REG */
#define   MSPI_FB_DIV(x)          ((x) << 3)           /* [7:3] */

/* MODEM_SYSCON @ 0x20100000+0x9c00, MODEM_LPCON @ 0x2010d000+0x2000 */
#define MSYSCON_BASE              (0x20100000u + 0x9c00)
#define MSYSCON_CLK_CONF          (MSYSCON_BASE + 0x4)
#define   CLK_I2C_MST_SEL_160M    (1u << 12)
#define MSYSCON_CLK_CONF_POWER_ST (MSYSCON_BASE + 0xc)
#define MLPCON_BASE               (0x2010d000u + 0x2000)
#define MLPCON_CLK_CONF           (MLPCON_BASE + 0x18)
#define   CLK_I2C_MST_EN          (1u << 2)
#define MLPCON_CLK_CONF_FORCE_ON  (MLPCON_BASE + 0x1c)
#define   CLK_I2C_MST_FO          (1u << 2)
#define MLPCON_CLK_CONF_POWER_ST  (MLPCON_BASE + 0x20)

/* I2C_ANA_MST @ 0x2010f800 (analog I2C masters for the MPLL PHY) */
#define I2C_ANA_MST_I2C0_CTRL     0x2010f800u
#define I2C_ANA_MST_I2C1_CTRL     (I2C_ANA_MST_I2C0_CTRL + 0x4)
#define I2C_ANA_MST_ANA_CONF1     (I2C_ANA_MST_I2C0_CTRL + 0x1c)
#define I2C_ANA_MST_ANA_CONF2     (I2C_ANA_MST_I2C0_CTRL + 0x20)
#define REGI2C_RTC_BUSY           (1u << 25)
#define REGI2C_RTC_WR_CNTL        (1u << 24)
#define REGI2C_RTC_DATA_S         16
#define REGI2C_RTC_ADDR_S         8
#define REGI2C_MPLL_SLAVE         0x0b                 /* REGI2C_MPLL master id */
#define REGI2C_MPLL_MASK          (1u << 12)           /* ana_conf1/2 slave bit */

/* MSPI0 = PSRAM_MSPI0 @ 0x20502000 (cache/AXI controller, MEMSPI2 in esp-hal) */
#define MSPI0_BASE                0x20502000u
#define MSPI0_CTRL1               (MSPI0_BASE + 0x0c)  /* CTRL1_REG */
#define   AR_SPLICE_EN            (1u << 25)
#define   AW_SPLICE_EN            (1u << 26)
#define MSPI0_CACHE_FCTRL         (MSPI0_BASE + 0x3c)  /* CACHE_FCTRL_REG */
#define   AXI_REQ_EN              (1u << 0)
#define   CLOSE_AXI_INF_EN        (1u << 31)
#define MSPI0_CACHE_SCTRL         (MSPI0_BASE + 0x40)  /* CACHE_SCTRL_REG */
#define   CACHE_USR_SADDR_4BYTE   (1u << 0)
#define   USR_WR_SRAM_DUMMY       (1u << 3)
#define   USR_RD_SRAM_DUMMY       (1u << 4)
#define   CACHE_SRAM_USR_RCMD     (1u << 5)
#define   SRAM_RDUMMY(x)          ((x) << 6)           /* [11:6] */
#define   SRAM_ADDR_BITLEN(x)     ((x) << 14)          /* [19:14] */
#define   CACHE_SRAM_USR_WCMD     (1u << 20)
#define   SRAM_OCT                (1u << 21)
#define   SRAM_WDUMMY(x)          ((x) << 22)          /* [27:22] */
#define MSPI0_SRAM_CMD            (MSPI0_BASE + 0x44)  /* SRAM_CMD_REG */
#define   SDIN_OCT                (1u << 18)
#define   SDOUT_OCT               (1u << 19)
#define   SADDR_OCT               (1u << 20)
#define   SCMD_OCT                (1u << 21)
#define   SDUMMY_WOUT             (1u << 23)
#define MSPI0_SRAM_DRD_CMD        (MSPI0_BASE + 0x48)  /* sync read cmd 0x0000 */
#define MSPI0_SRAM_DWR_CMD        (MSPI0_BASE + 0x4c)  /* sync write cmd 0x8080 */
#define   SRAM_CMD_VALUE(x)       (x)                  /* [15:0] */
#define   SRAM_CMD_BITLEN(x)      ((x) << 28)          /* [31:28] value-1 */
#define MSPI0_SRAM_CLK            (MSPI0_BASE + 0x50)  /* SRAM_CLK_REG */
#define   CLK_EQU_SYSCLK          (1u << 31)
#define MSPI0_DDR                 (MSPI0_BASE + 0xd8)  /* SPI_SMEM_S_DDR_REG */
#define   SMEM_DDR_EN             (1u << 0)
#define   SMEM_VAR_DUMMY          (1u << 1)
#define   SMEM_RDAT_SWP           (1u << 2)
#define   SMEM_WDAT_SWP           (1u << 3)
#define MSPI0_AXI_ADDR_CTRL       (MSPI0_BASE + 0x178) /* SMEM_AXI_ADDR_CTRL_REG */
#define   ALL_TRANSACTION_DONE    0xfc000000u          /* six FIFO-empty bits [31:26] */
#define MSPI0_TIMING_CALI         (MSPI0_BASE + 0x180) /* MEM_TIMING_CALI_REG */
#define MSPI0_SMEM_TIMING_CALI    (MSPI0_BASE + 0x190) /* SMEM_TIMING_CALI_REG */
#define   DLL_TIMING_CALI         (1u << 5)
#define MSPI0_SMEM_AC             (MSPI0_BASE + 0x1a0) /* SMEM_AC_REG */
#define   SMEM_CS_SETUP           (1u << 0)
#define   SMEM_CS_HOLD            (1u << 1)
#define   SMEM_CS_SETUP_TIME(x)   ((x) << 2)           /* [6:2] */
#define   SMEM_CS_HOLD_TIME(x)    ((x) << 7)           /* [11:7] */
#define   SMEM_CS_HOLD_DELAY(x)   ((x) << 25)          /* [30:25] */
#define   SMEM_SPLIT_TRANS_EN     (1u << 31)
#define MSPI0_MMU_ITEM_CONTENT    (MSPI0_BASE + 0x37c)
#define MSPI0_MMU_ITEM_INDEX      (MSPI0_BASE + 0x380)

/* MSPI1 = PSRAM_MSPI1 @ 0x20503000 (direct-command controller, MEMSPI3) */
#define MSPI1_BASE                0x20503000u
#define MSPI1_CMD                 (MSPI1_BASE + 0x00)  /* CMD_REG */
#define   SPI_USR                 (1u << 18)
#define MSPI1_CLOCK               (MSPI1_BASE + 0x14)  /* CLOCK_REG, same layout as SRAM_CLK */
#define MSPI1_MISC                (MSPI1_BASE + 0x34)  /* MISC_REG */
#define   CS0_DIS                 (1u << 0)
#define   CS1_DIS                 (1u << 1)
#define MSPI1_W0                  (MSPI1_BASE + 0x58)  /* W0_REG */

/* IOMUX_MSPI_PIN @ 0x20584000; DRV field [14:12] (DQS_0: DRV [17:15], XPD bit0) */
#define IOMUX_MSPI_BASE           0x20584000u
#define IOMUX_MSPI_PSRAM_D        (IOMUX_MSPI_BASE + 0x1c)
#define IOMUX_MSPI_PSRAM_Q        (IOMUX_MSPI_BASE + 0x20)
#define IOMUX_MSPI_PSRAM_WP       (IOMUX_MSPI_BASE + 0x24)
#define IOMUX_MSPI_PSRAM_HOLD     (IOMUX_MSPI_BASE + 0x28)
#define IOMUX_MSPI_PSRAM_DQ4      (IOMUX_MSPI_BASE + 0x2c)
#define IOMUX_MSPI_PSRAM_DQ5      (IOMUX_MSPI_BASE + 0x30)
#define IOMUX_MSPI_PSRAM_DQ6      (IOMUX_MSPI_BASE + 0x34)
#define IOMUX_MSPI_PSRAM_DQ7      (IOMUX_MSPI_BASE + 0x38)
#define IOMUX_MSPI_PSRAM_DQS_0    (IOMUX_MSPI_BASE + 0x3c)
#define IOMUX_MSPI_PSRAM_CK       (IOMUX_MSPI_BASE + 0x40)
#define IOMUX_MSPI_PSRAM_CS       (IOMUX_MSPI_BASE + 0x44)
#define   PAD_DRV(x)              ((x) << 12)
#define   DQS0_XPD                (1u << 0)
#define   DQS0_DRV(x)             ((x) << 15)

#define REG32(addr) (*(volatile uint32_t *)(uintptr_t)(addr))

/* PSRAM window and MMU geometry (soc.h, ext_mem_defs.h) */
#define PSRAM_VADDR_BASE          0x50000000u
#define MMU_PAGE_SIZE             (64u * 1024)
#define MMU_ACCESS_PSRAM          (1u << 10)
#define MMU_PSRAM_VALID           (1u << 11)

/* Timing preset: MPLL 400 MHz (esp-hal PsramTimingParams::MHZ_200 latencies).
 *
 * The bus clock runs at 200 MHz (MPLL 400 / 2) and the CPU runs at 320 MHz
 * from the CPLL (esp_s31_boot_cpu_320mhz in esp32s31.c), so the MSPI AXI
 * constraint (cpuMHz*4 >= psramMHz*3, IDF BELOW_FREQ_THRESHOLD) holds. When
 * the CPU clock drops below 150 MHz (a DFS step to 80/53 MHz or the 40 MHz
 * XTAL light-sleep park), the MSPI speed-mode sync in pkg/esp/sleep
 * (sleep_mspi_esp32s31.go, called from the pm CPU frequency switch and the
 * sleep clock park) lowers both PSRAM controller bus clocks to 20 MHz before
 * the switch and restores this rate after it; llgo_sleep_s31_psram_set_bus_clock in
 * pkg/esp/sleep/sleep_s31.c rewrites the bus clock words with the cache
 * frozen. Keep this value in sync with slPsramConfiguredMHz in
 * pkg/esp/sleep/sleep_mspi_esp32s31.go. Latency and dummy settings count
 * chip-side cycles, so they stay valid at either bus clock. */
#define PSRAM_MPLL_MHZ            400u
#define PSRAM_BUS_MHZ             200u
#define MR0_READ_LATENCY          4                    /* cycles = 2*value + 6 */
#define MR4_WRITE_LATENCY         1
#define RD_DUMMY_BITS             25                   /* sync read dummy - 1 */
#define WR_DUMMY_BITS             11                   /* sync write dummy - 1 */
#define REG_DUMMY_BITS            ((RD_DUMMY_BITS - 1) / 2) /* register-read dummy */

/* Mode register pair addresses (AP products, octa DDR) */
#define MR_ADDR_MR0_MR1           0x0u
#define MR_ADDR_MR2_MR3           0x2u
#define MR_ADDR_MR4_MR5           0x4u
#define MR_ADDR_MR8_MR9           0x8u

/* ROM helper signatures (esp32s31.rom.ld; struct layout = esp_rom_spi_cmd_t) */
typedef struct {
    uint16_t cmd;
    uint16_t cmd_bit_len;
    uint32_t *addr;
    uint32_t addr_bit_len;
    uint32_t *tx_data;
    uint32_t tx_data_bit_len;
    uint32_t *rx_data;
    uint32_t rx_data_bit_len;
    uint32_t dummy_bit_len;
} rom_spi_cmd_t;

#define ROM_SPI_SET_OP_MODE       ((void (*)(int32_t, uint32_t))0x2f800124u)
#define ROM_SPI_CMD_CONFIG        ((void (*)(int32_t, rom_spi_cmd_t *))0x2f80011cu)
#define ROM_CACHE_INVALIDATE_ADDR ((void (*)(uint32_t, uint32_t, uint32_t))0x2f8005e8u)
/* Write-back + invalidate the whole DCACHE: on a true cold boot the
 * mapping invalidate used to drop SRAM-window dirty lines the same way
 * the flash-window invalidate did (bf8125924), faulting the first load
 * from a line that never got re-filled with live data. */
#define ROM_CACHE_WB_INV_ALL ((int (*)(uint32_t))0x2f800604u)

#define ROM_SPI_NUM_PSRAM         3
#define ROM_SPI_MODE_OPI_DTR      7

/* --------------------------------------------------- modem domain unlock
 * The MODEM register block (0x2010_xxxx) sits behind HP_SYS_CLKRST modem
 * gates that reset closed on bare metal: reads fault until the domain's
 * APB/core clocks are ungated and every ICG bitmap covers all four PMU
 * states (see pkg/esp/internal/bluedroid/_wrap/bt_clock.c, verified in
 * production on this board). The analog I2C master lives in that block and
 * is the only way to calibrate the MPLL PHY, so unlock it first.
 */
static void modem_domain_on(void) {
    volatile uint32_t *pmu_imm_ck1 = (volatile uint32_t *)(uintptr_t)(PMU_BASE + 0x0f4u);
    volatile uint32_t *pmu_act_ck = (volatile uint32_t *)(uintptr_t)(PMU_BASE + 0x01cu);
    volatile uint32_t *hp_clk_ctrl = (volatile uint32_t *)(uintptr_t)HALIVE_HP_CLK_CTRL;
    /* BBPLL power (source of the 160 MHz the analog I2C master runs from). */
    *pmu_imm_ck1 |= (1u << 28) | (1u << 24); /* TIE_HIGH_XPD_BBPLL(_I2C) */
    *pmu_imm_ck1 |= (1u << 20);              /* TIE_HIGH_GLOBAL_BBPLL_ICG */
    *hp_clk_ctrl |= (1u << 30);              /* HP_SPLL_480M_CLK_EN */
    *pmu_act_ck |= (1u << 28) | (1u << 24);  /* HP_ACTIVE_XPD_BBPLL(_I2C) */
    delay_us(100);

    /* HP_SYS_CLKRST modem_ctrl0 (+0x40), ref_160m_ctrl0 (+0x180),
     * modem_conf (+0x1e0): enable, ungate APB/core, select PLL, keep XTAL. */
    volatile uint32_t *modem_ctrl0 = (volatile uint32_t *)(uintptr_t)(HPSYS_BASE + 0x040);
    volatile uint32_t *ref160 = (volatile uint32_t *)(uintptr_t)(HPSYS_BASE + 0x180);
    volatile uint32_t *modem_conf = (volatile uint32_t *)(uintptr_t)(HPSYS_BASE + 0x1e0);
    *modem_ctrl0 |= 1u;
    *ref160 |= (1u << 8); /* reg_ref_160m_clk_en */
    uint32_t v = *modem_conf;
    v |= (1u << 0);       /* modem apb clk en */
    v |= (1u << 2);       /* modem core clk en */
    v |= (1u << 4);       /* modem pll clk en */
    v &= ~(1u << 1);      /* deassert modem rst */
    v |= (1u << 5);       /* keep modem_xtal_clk_en on (BT BB's reference) */
    v |= (1u << 3);       /* modem_clk_source_sel = pll */
    *modem_conf = v;
    /* psram_log, not printf: the bring-up runs before the arena/heap world
     * it feeds is usable (printf's stdio init mallocs; the malloc hooks
     * route into the .psram_bss arena, which is exactly the memory this
     * sequence is still bringing up). */
    psram_log("[psram] modem_conf now=0x");
    psram_log_u32("", *modem_conf);
    psram_log(" (bit5 xtal must be 1)\n");

    /* ICG bitmaps: this bring-up only needs the analog I2C master alive in
     * every PMU state for the MPLL access below. The MODEM_SYSCON power_st
     * stomp this used to do (all-F on every modem domain) ran AFTER the BT
     * bring-up had programmed the working IDF maps (bt/fe/modem domains at
     * 0x4/0x6) and silently reverted them - the BT radio never actually ran
     * with those maps. The analog I2C master lives in MODEM_LPCON
     * i2c_mst[27:24]; leave every other domain bitmap untouched. */
    REG32(MLPCON_CLK_CONF_POWER_ST) = (REG32(MLPCON_CLK_CONF_POWER_ST) & 0xffc0ffffu) | 0x00f00000u;

    /* Analog I2C master: route to the 160 MHz source and force its clocks. */
    REG32(MSYSCON_CLK_CONF) |= CLK_I2C_MST_SEL_160M;
    REG32(MLPCON_CLK_CONF_FORCE_ON) |= CLK_I2C_MST_FO;
    REG32(MLPCON_CLK_CONF) |= CLK_I2C_MST_EN;
}

/* ------------------------------------------------------- analog I2C (MPLL) */

/* Analog-domain I2C reset release (PMU_ANA_PERI_PWR_CTRL_REG): on a true
 * cold boot the peri-I2C block sits in reset, every BUSY bit reads stuck,
 * and the unguarded polls below hang the hart until the WDT fires. This is
 * the same release the BT phy_enable path runs before its own regi2c
 * traffic; the PSRAM/MPLL bring-up needs it equally. */
static void regi2c_release_rstb(void) {
    volatile uint32_t *ana = (volatile uint32_t *)(uintptr_t)(PMU_BASE + 0x208u);
    *ana &= ~(1u << 31); /* RSTB_PERIF_I2C: release reset */
    delay_us(2);
    *ana |= (1u << 30);
    *ana |= (1u << 31);
    delay_us(2);
}

/* Bounded wait: cold silicon can leave BUSY set for a while, and a dead
 * analog domain would spin forever. Returns 0 on timeout. */
static int regi2c_wait_idle(volatile uint32_t *ctrl) {
    uint32_t guard = 100000;
    while (*ctrl & REGI2C_RTC_BUSY) {
        if (--guard == 0) {
            return 0;
        }
    }
    return 1;
}

static void regi2c_enable_block(void) {
    /* esp-hal regi2c_enable_block: disconnect every other slave of the
     * shared ana_conf1 bus and keep the MPLL one connected. ana_conf2
     * reports which physical master (I2C0/I2C1) owns the block after the
     * switch; both masters share the same control-register shape, and the
     * esp-hal reference simply uses master 0's control register. */
    regi2c_release_rstb();
    uint32_t conf2 = REG32(I2C_ANA_MST_ANA_CONF2);
    uint32_t master = (conf2 & (REGI2C_MPLL_MASK << 4)) ? 0u : 1u;
    REG32(I2C_ANA_MST_ANA_CONF1) = (~(REGI2C_MPLL_MASK << 2)) & 0x00ffffffu;
    (void)master;
}

static uint8_t regi2c_read(uint8_t reg_add) {
    regi2c_enable_block();
    volatile uint32_t *ctrl = (volatile uint32_t *)I2C_ANA_MST_I2C0_CTRL;
    if (!regi2c_wait_idle(ctrl)) {
        return 0;
    }
    *ctrl = ((uint32_t)REGI2C_MPLL_SLAVE) | ((uint32_t)reg_add << REGI2C_RTC_ADDR_S);
    if (!regi2c_wait_idle(ctrl)) {
        return 0;
    }
    return (*ctrl >> REGI2C_RTC_DATA_S) & 0xff;
}

static void regi2c_write(uint8_t reg_add, uint8_t data) {
    regi2c_enable_block();
    volatile uint32_t *ctrl = (volatile uint32_t *)I2C_ANA_MST_I2C0_CTRL;
    if (!regi2c_wait_idle(ctrl)) {
        return;
    }
    *ctrl = ((uint32_t)REGI2C_MPLL_SLAVE) | ((uint32_t)reg_add << REGI2C_RTC_ADDR_S) |
            REGI2C_RTC_WR_CNTL | ((uint32_t)data << REGI2C_RTC_DATA_S);
    if (!regi2c_wait_idle(ctrl)) {
        return;
    }
}

/* I2C_MPLL_IR_CAL (reg 1): EXT_CAP [1:0], ENX_CAP bit2; I2C_MPLL_DHREF (reg 3): [5:4] */
#define I2C_MPLL_REG_IR_CAL       1u
#define I2C_MPLL_REG_DHREF        3u

static void mpll_ir_cal_ext_cap(uint8_t v) {
    uint8_t r = regi2c_read(I2C_MPLL_REG_IR_CAL);
    regi2c_write(I2C_MPLL_REG_IR_CAL, (r & ~0x03u) | (v & 0x03u));
}
static void mpll_ir_cal_enx_cap(uint8_t v) {
    uint8_t r = regi2c_read(I2C_MPLL_REG_IR_CAL);
    regi2c_write(I2C_MPLL_REG_IR_CAL, (r & ~0x04u) | ((v & 1u) << 2));
}
static void mpll_dhref(uint8_t v) {
    uint8_t r = regi2c_read(I2C_MPLL_REG_DHREF);
    regi2c_write(I2C_MPLL_REG_DHREF, (r & ~0x30u) | ((v & 0x03u) << 4));
}

/* ------------------------------------------------------------ MPLL 400 MHz */

static int mpll_start_400(void) {
    /* psram_phy_ldo_init: PMU external LDO rail for the MSPI PHY at 1.8 V
     * (ldo_voltage_to_params(1800) = dref 6, mul 5). */
    REG32(PMU_EXT_LDO_CTRL) |= EXT_CUR_LIM;
    REG32(PMU_EXT_LDO_CTRL) = (REG32(PMU_EXT_LDO_CTRL) & ~(EXT_LDO_TIE_HIGH | EXT_LDO_MUL(7) | EXT_LDO_DREF(0xfu))) |
                              EXT_LDO_MUL(5) | EXT_LDO_DREF(6);
    REG32(PMU_EXT_LDO_CTRL) |= EXT_LDO_EN_VDET;
    REG32(PMU_PSRAM_CFG) |= PMU_PSRAM_XPD;
    REG32(PMU_EXT_LDO_CTRL) &= ~EXT_CUR_LIM;
    delay_us(1000);

    /* set_mpll_dividers(400): 25/50/500 MHz REF outputs track the MPLL. */
    REG32(HPSYS_REF_25M_CTRL0) = (REG32(HPSYS_REF_25M_CTRL0) & ~0xffu) | 15;
    REG32(HPSYS_REF_50M_CTRL0) = (REG32(HPSYS_REF_50M_CTRL0) & ~0xffu) | 7;
    REG32(HPSYS_REF_500M_CTRL0) |= REF_500M_SEL;

    /* set_mpll_power(true) */
    REG32(PMU_IMM_HP_CK_POWER_1) |= TIE_HIGH_GLOBAL_MPLL_ICG | TIE_HIGH_XPD_MPLL_I2C | TIE_HIGH_XPD_MPLL;
    REG32(PMU_IMM_HP_CK_POWER_1) &= ~(TIE_LOW_GLOBAL_MPLL_ICG | TIE_LOW_XPD_MPLL | TIE_LOW_XPD_MPLL_I2C);
    REG32(HALIVE_HP_CLK_CTRL) |= HP_MPLL_500M_CLK_EN;
    REG32(PMU_HP_ACTIVE_HP_CK_POWER) |= HP_ACTIVE_XPD_MPLL | HP_ACTIVE_XPD_MPLL_I2C;

    /* set_mpll_frequency(400): analog calibration then fb_div 19
     * (40 MHz XTAL * (19+1) / (1+1) = 400 MHz). */
    mpll_ir_cal_ext_cap(3);
    mpll_ir_cal_enx_cap(1);
    REG32(LPAON_MSPI_DIV) = (REG32(LPAON_MSPI_DIV) & ~(0x1fu << 3)) | MSPI_FB_DIV(9);
    mpll_dhref(3);
    mpll_ir_cal_enx_cap(0);

    REG32(HPSYS_ANA_PLL_CTRL0) &= ~MSPI_CAL_STOP;
    REG32(LPAON_MSPI_DIV) = (REG32(LPAON_MSPI_DIV) & ~(0x1fu << 3)) | MSPI_FB_DIV(19);

    uint32_t guard = 1000000;
    while (!(REG32(HPSYS_ANA_PLL_CTRL0) & MSPI_CAL_END)) {
        if (--guard == 0) {
            psram_log("[psram] mpll calibration timeout\n");
            return 0;
        }
    }
    REG32(HPSYS_ANA_PLL_CTRL0) |= MSPI_CAL_STOP;
    return 1;
}

/* ------------------------------------------------------- MSPI1 register IO */

/* Bus-clock field pattern shared by MSPI0 SRAM_CLK and MSPI1 CLOCK. */
static uint32_t bus_clock_bits(uint32_t div) {
    if (div <= 1) {
        return CLK_EQU_SYSCLK;
    }
    uint32_t n = div - 1;
    uint32_t h = div / 2 - 1;
    return (n << 16) | (h << 8) | n;
}

static int mspi1_kick_collect(uint32_t *out) {
    /* Select the PSRAM CS (CS1) and trigger the direct-command transaction.
     * Bounded poll: a hung controller must surface as an error, not a hang. */
    REG32(MSPI1_MISC) = (REG32(MSPI1_MISC) & ~CS1_DIS) | CS0_DIS;
    REG32(MSPI1_CMD) = SPI_USR;
    uint32_t guard = 1000000;
    while (REG32(MSPI1_CMD) & SPI_USR) {
        if (--guard == 0) {
            return 0;
        }
    }
    *out = REG32(MSPI1_W0);
    return 1;
}

/* 16-bit register access over the OPI-DTR direct path (IDF AP_OCT_REG_READ
 * 0x4040 / REG_WRITE 0xC0C0, 32-bit address phase, 16-bit data). */
static uint16_t psram_reg_read16(uint32_t mr_addr) {
    uint32_t addr = mr_addr;
    uint32_t rx = 0;
    rom_spi_cmd_t cmd = {
        .cmd = 0x4040,
        .cmd_bit_len = 16,
        .addr = &addr,
        .addr_bit_len = 32,
        .tx_data = 0,
        .tx_data_bit_len = 0,
        .rx_data = &rx,
        .rx_data_bit_len = 16,
        .dummy_bit_len = REG_DUMMY_BITS,
    };
    ROM_SPI_SET_OP_MODE(ROM_SPI_NUM_PSRAM, ROM_SPI_MODE_OPI_DTR);
    ROM_SPI_CMD_CONFIG(ROM_SPI_NUM_PSRAM, &cmd);
    uint32_t w0 = 0;
    if (!mspi1_kick_collect(&w0)) {
        return 0; /* timeout reads as zero, as in esp-hal */
    }
    return (uint16_t)w0;
}

static void psram_reg_write16(uint32_t mr_addr, uint16_t data) {
    uint32_t addr = mr_addr;
    uint32_t tx = (uint32_t)data; /* bytes go out little-endian over the FIFO */
    rom_spi_cmd_t cmd = {
        .cmd = 0xc0c0,
        .cmd_bit_len = 16,
        .addr = &addr,
        .addr_bit_len = 32,
        .tx_data = &tx,
        .tx_data_bit_len = 16,
        .rx_data = 0,
        .rx_data_bit_len = 0,
        .dummy_bit_len = 0,
    };
    ROM_SPI_SET_OP_MODE(ROM_SPI_NUM_PSRAM, ROM_SPI_MODE_OPI_DTR);
    ROM_SPI_CMD_CONFIG(ROM_SPI_NUM_PSRAM, &cmd);
    uint32_t w0;
    (void)mspi1_kick_collect(&w0);
}

/* ------------------------------------------------------------ bring-up main */

static void psram_pads_init(void) {
    /* mspi_timing_ll_pin_drv_set(2) + enable_dqs: drive strength 2 on every
     * PSRAM pad, strobe pad powered. */
    volatile uint32_t *pins[] = {
        (volatile uint32_t *)IOMUX_MSPI_PSRAM_D,  (volatile uint32_t *)IOMUX_MSPI_PSRAM_Q,
        (volatile uint32_t *)IOMUX_MSPI_PSRAM_WP, (volatile uint32_t *)IOMUX_MSPI_PSRAM_HOLD,
        (volatile uint32_t *)IOMUX_MSPI_PSRAM_DQ4, (volatile uint32_t *)IOMUX_MSPI_PSRAM_DQ5,
        (volatile uint32_t *)IOMUX_MSPI_PSRAM_DQ6, (volatile uint32_t *)IOMUX_MSPI_PSRAM_DQ7,
        (volatile uint32_t *)IOMUX_MSPI_PSRAM_CK, (volatile uint32_t *)IOMUX_MSPI_PSRAM_CS,
    };
    for (unsigned i = 0; i < sizeof pins / sizeof pins[0]; i++) {
        *pins[i] = (*pins[i] & ~(7u << 12)) | PAD_DRV(2);
    }
    REG32(IOMUX_MSPI_PSRAM_DQS_0) = (REG32(IOMUX_MSPI_PSRAM_DQS_0) & ~(7u << 15)) | DQS0_DRV(2) | DQS0_XPD;
}

static void psram_mr_init(void) {
    /* init_mr_registers: MR0 (read latency + LT-M), MR4 (write latency),
     * MR8 (burst length 16, linear burst, no x16). */
    uint16_t mr0 = psram_reg_read16(MR_ADDR_MR0_MR1);
    mr0 &= ~(0x03u | (0x07u << 2) | (1u << 5));
    mr0 |= ((MR0_READ_LATENCY & 7u) << 2) | (1u << 5);
    psram_reg_write16(MR_ADDR_MR0_MR1, mr0);

    uint16_t mr4 = psram_reg_read16(MR_ADDR_MR4_MR5);
    mr4 &= ~(0x07u << 5);
    mr4 |= (MR4_WRITE_LATENCY & 7u) << 5;
    psram_reg_write16(MR_ADDR_MR4_MR5, mr4);

    uint16_t mr8 = psram_reg_read16(MR_ADDR_MR8_MR9);
    mr8 &= ~(0x03u | (1u << 2) | (1u << 3) | (1u << 6));
    mr8 |= 3u | (1u << 3);
    psram_reg_write16(MR_ADDR_MR8_MR9, mr8);
}

static void psram_mspi0_cache_config(void) {
    /* s_config_mspi_for_psram: cache-path commands, dummy counts, octal DDR. */
    REG32(MSPI0_CACHE_SCTRL) |= CACHE_USR_SADDR_4BYTE | USR_WR_SRAM_DUMMY | USR_RD_SRAM_DUMMY |
                                CACHE_SRAM_USR_RCMD | CACHE_SRAM_USR_WCMD | SRAM_OCT;
    REG32(MSPI0_CACHE_SCTRL) = (REG32(MSPI0_CACHE_SCTRL) & ~(0x3fu << 6)) | SRAM_RDUMMY(RD_DUMMY_BITS);
    REG32(MSPI0_CACHE_SCTRL) = (REG32(MSPI0_CACHE_SCTRL) & ~(0x3fu << 14)) | SRAM_ADDR_BITLEN(31);
    REG32(MSPI0_CACHE_SCTRL) = (REG32(MSPI0_CACHE_SCTRL) & ~(0x3fu << 22)) | SRAM_WDUMMY(WR_DUMMY_BITS);

    REG32(MSPI0_SRAM_CMD) |= SDIN_OCT | SDOUT_OCT | SADDR_OCT | SCMD_OCT | SDUMMY_WOUT;

    REG32(MSPI0_SRAM_DRD_CMD) = SRAM_CMD_VALUE(0x0000) | SRAM_CMD_BITLEN(15);
    REG32(MSPI0_SRAM_DWR_CMD) = SRAM_CMD_VALUE(0x8080) | SRAM_CMD_BITLEN(15);

    REG32(MSPI0_CTRL1) |= AR_SPLICE_EN | AW_SPLICE_EN;

    REG32(MSPI0_DDR) = (REG32(MSPI0_DDR) & ~(SMEM_RDAT_SWP | SMEM_WDAT_SWP)) | SMEM_VAR_DUMMY | SMEM_DDR_EN;

    REG32(MSPI0_CACHE_FCTRL) |= AXI_REQ_EN;
    REG32(MSPI0_CACHE_FCTRL) &= ~CLOSE_AXI_INF_EN;
}

static uint32_t psram_detect_size_mb(void) {
    /* Density lives in MR2[2:0]: 1=4MB 3=8MB 5=16MB 6=64MB 7=32MB. */
    uint16_t mr2 = psram_reg_read16(MR_ADDR_MR2_MR3);
    psram_log_u32("[psram] mr2=0x", mr2);
    _write(1, "\n", 1);
    switch (mr2 & 0x07u) {
    case 0x1: return 4;
    case 0x3: return 8;
    case 0x5: return 16;
    case 0x6: return 64;
    case 0x7: return 32;
    default:  return 0;
    }
}

static int psram_bringup(void) {
    modem_domain_on();
    if (!mpll_start_400()) {
        return 0;
    }
    psram_log("[psram] mpll 400mhz ok\n");

    /* Enable + pulse-reset the PSRAM MSPI domain, then run it from the MPLL. */
    REG32(HPSYS_PSRAM_CTRL0) |= PSRAM_SYS_CLK_EN;
    REG32(HPSYS_PSRAM_CTRL0) |= PSRAM_AXI_RST_EN | PSRAM_APB_RST_EN;
    REG32(HPSYS_PSRAM_CTRL0) &= ~(PSRAM_AXI_RST_EN | PSRAM_APB_RST_EN);
    REG32(HPSYS_PSRAM_CTRL0) = (REG32(HPSYS_PSRAM_CTRL0) & ~(3u << 5)) | PSRAM_CLK_SRC_SEL(1);
    REG32(HPSYS_PSRAM_CTRL0) |= PSRAM_PLL_CLK_EN | PSRAM_CORE_CLK_EN;

    /* Bus clock 400/200 = div 2 on both controllers. */
    uint32_t clkbits = bus_clock_bits(PSRAM_MPLL_MHZ / PSRAM_BUS_MHZ);
    REG32(MSPI0_SRAM_CLK) = clkbits;
    REG32(MSPI1_CLOCK) = clkbits;

    /* DLL timing calibration on both controllers. */
    REG32(MSPI0_TIMING_CALI) |= DLL_TIMING_CALI;
    REG32(MSPI0_SMEM_TIMING_CALI) |= DLL_TIMING_CALI;

    psram_pads_init();

    /* CS timing: setup/hold 4 cycles, hold delay 3, split transfers on
     * (IDF AP_OCT_PSRAM_CS_* constants). */
    REG32(MSPI0_SMEM_AC) |= SMEM_CS_SETUP | SMEM_CS_HOLD | SMEM_SPLIT_TRANS_EN;
    REG32(MSPI0_SMEM_AC) = (REG32(MSPI0_SMEM_AC) & ~(0x1fu << 2)) | SMEM_CS_SETUP_TIME(4 - 1);
    REG32(MSPI0_SMEM_AC) = (REG32(MSPI0_SMEM_AC) & ~(0x1fu << 7)) | SMEM_CS_HOLD_TIME(4 - 1);
    REG32(MSPI0_SMEM_AC) = (REG32(MSPI0_SMEM_AC) & ~(0x3fu << 25)) | SMEM_CS_HOLD_DELAY(3 - 1);

    psram_mr_init();

    uint32_t mb = psram_detect_size_mb();
    if (mb == 0) {
        psram_log("[psram] unknown density\n");
        return 0;
    }

    psram_mspi0_cache_config();

    /* Map physical page i to window page i (64 KiB pages), then drop every
     * stale cache line over the mapped span. */
    uint32_t pages = (mb * 1024u * 1024u) / MMU_PAGE_SIZE;
    for (uint32_t page = 0; page < pages; page++) {
        REG32(MSPI0_MMU_ITEM_INDEX) = page;
        REG32(MSPI0_MMU_ITEM_CONTENT) = page | MMU_ACCESS_PSRAM | MMU_PSRAM_VALID;
    }
    ROM_CACHE_WB_INV_ALL(1u << 4); /* DCACHE only: write back SRAM dirty lines, then invalidate */

    psram_log("[psram] mapped + cache invalidate ok\n");
    return 1;
}

/* ------------------------------------------------------------- GC hook pair
 * tinygogc's esp32s31.flash segment file calls these from newHeapSegment on
 * the first heap growth.
 *
 * bluedroid.EnsureBoot runs this eagerly (psramHeapStartEarly) BEFORE any
 * BT bring-up: the lazy first call otherwise happens inside the collector
 * lock on a blob-task fiber, minutes into BT operation - and the sequence
 * re-touches the modem clock domains (BBPLL power, modem_conf, POWER_ST
 * i2c_mst bits) that the running BT controller owns. During scan windows
 * that race tore heap objects byte-shifted (B4-FAULT-REPORT rounds 11-14).
 * At EnsureBoot time the console/OSAL are up and the radio is not started,
 * so the modem clock touches are uncontended.
 */

static int s_psram_state; /* 0 = uninitialized, 1 = ok, -1 = failed */
static uintptr_t s_psram_start, s_psram_end;

static void psram_init_once(void) {
    if (s_psram_state != 0) {
        return;
    }
    psram_log("[psram] init\n");
    if (!psram_bringup()) {
        s_psram_state = -1;
        s_psram_start = 0;
        s_psram_end = 0;
        return;
    }
    /* Zero the .psram_bss window. crt0 zeroes only the SRAM .bss and PSRAM
     * is not up at reset, so every NOLOAD passenger in the section would
     * otherwise observe garbage. Doing it here - the single choke point every
     * first PSRAM touch goes through (bluedroid.EnsureBoot's eager call, the
     * lwip pool's ensure call, the lazy collector growth) - gives the whole
     * section .bss semantics once, before any consumer can run. Weak: the
     * SRAM-window esp32s31-flash layout carries no .psram_bss section, so
     * the bounds resolve to 0 there and the pass is skipped. */
    {
        extern uint8_t __psram_bss_start[] __attribute__((weak));
        extern uint8_t __psram_bss_end[] __attribute__((weak));
        uint8_t *z = __psram_bss_start;
        if (z != NULL) {
            for (; z < __psram_bss_end; z++) {
                *z = 0;
            }
        }
    }
    /* Window base and end. The end stops at the linker's .psram_bss
     * section: the top of the chip belongs to that section (the BT blob's
     * parked control blocks live there), and the collector clears a
     * segment it claims - handing it the whole chip swept the section
     * away mid-session (profile state vanished ~2-4 s after BT enable:
     * the PSRAM write pass across ~15.7 MiB at the 20 MHz bus). The
     * symbol resolves to 0 on layouts without the section; the whole
     * chip goes to the collector then, as before. */
    s_psram_state = 1;
    s_psram_start = PSRAM_VADDR_BASE;
    s_psram_end = PSRAM_VADDR_BASE + 16u * 1024u * 1024u;
    {
        extern uint8_t __psram_bss_start[] __attribute__((weak));
        uintptr_t reserved = (uintptr_t)__psram_bss_start;
        if (reserved != 0 && reserved > s_psram_start && reserved < s_psram_end) {
            s_psram_end = reserved;
        }
    }
}

uintptr_t llgo_psram_heap_start(void) {
    psram_init_once();
    return s_psram_start;
}

uintptr_t llgo_psram_heap_end(void) {
    psram_init_once();
    return s_psram_end;
}

/* ------------------------------------------------------------ BT bring-up probe
 * Locates which stage of the BT bring-up breaks PSRAM. The probe demo
 * registers an 8 MiB GC block that provably lives in PSRAM, fills it with an
 * address-keyed pattern, and every llgo_bt_stage_probe() call between the
 * bring-up stages re-checks a sampled stride (escalating to a full scan on
 * the first mismatch) plus diffs the MSPI/PMU/clock register set against the
 * healthy baseline captured at registration. Idle until
 * llgo_psram_probe_set arms it, so production firmware pays nothing.
 */

static uint32_t *s_probe_buf;
static uint32_t s_probe_words;

#define PROBE_NREGS 36
/* Addresses live in .bss, written back from immediate operands at arm time:
 * a rodata-resident table would make the baseline loop itself depend on the
 * exact memory path under test (the first armed run died on a rodata load
 * that returned zero). Names are 4-char tags, likewise immediate-built. */
static uint32_t s_probe_addr[PROBE_NREGS];
static uint32_t s_probe_base[PROBE_NREGS];

static uint32_t probe_reg_addr(int r) {
    switch (r) {
    case 0: return 0x20587068u; /* psram_ctrl0 */
    case 1: return 0x20587020u; /* hpcore1_ctrl0 */
    case 2: return 0x20587040u; /* modem_ctrl0 */
    case 3: return 0x20587174u; /* ana_pll_ctrl0 */
    case 4: return 0x20587178u; /* ref500_ctrl0 */
    case 5: return 0x20587180u; /* ref160_ctrl0 */
    case 6: return 0x20587194u; /* ref50_ctrl0 */
    case 7: return 0x20587198u; /* ref25_ctrl0 */
    case 8: return 0x205871e0u; /* modem_conf */
    case 9: return 0x20589000u; /* halive_clk_ctrl */
    case 10: return 0x2070401cu; /* pmu_act_ck */
    case 11: return 0x207040f4u; /* pmu_imm_ck1 */
    case 12: return 0x207041e8u; /* pmu_psram_cfg */
    case 13: return 0x20704218u; /* pmu_ext_ldo */
    case 14: return 0x20701054u; /* lpaon_mspi_div */
    case 15: return 0x2050200cu; /* m0_ctrl1 */
    case 16: return 0x2050203cu; /* m0_fctrl */
    case 17: return 0x20502040u; /* m0_sctrl */
    case 18: return 0x20502044u; /* m0_sram_cmd */
    case 19: return 0x20502048u; /* m0_drd */
    case 20: return 0x2050204cu; /* m0_dwr */
    case 21: return 0x20502050u; /* m0_sram_clk */
    case 22: return 0x205020d8u; /* m0_ddr */
    case 23: return 0x20502178u; /* m0_axi_addr */
    case 24: return 0x20502180u; /* m0_timing_cali */
    case 25: return 0x20502190u; /* m0_smem_cali */
    case 26: return 0x205021a0u; /* m0_smem_ac */
    case 27: return 0x20503014u; /* m1_clock */
    case 28: return 0x20503034u; /* m1_misc */
    case 29: return 0x20109c04u; /* msys_clk_conf */
    case 30: return 0x20109c0cu; /* msys_pwst */
    case 31: return 0x2010f018u; /* mlp_clk_conf */
    case 32: return 0x2010f01cu; /* mlp_force_on */
    case 33: return 0x2010f020u; /* mlp_pwst */
    case 34: return 0x20109c08u; /* msys_force_on */
    default: return 0x20109c00u; /* msys_id */
    }
}

static uint32_t probe_pattern(uint32_t i) {
    return i * 0x9E3779B1u ^ 0xA5A5A5A5u;
}

void llgo_psram_probe_set(uintptr_t buf, uint32_t words) {
    if (s_probe_words != 0) {
        return;
    }
    s_probe_buf = (uint32_t *)buf;
    s_probe_words = words;
    psram_log("[pv] arming\n");
    for (int r = 0; r < PROBE_NREGS; r++) {
        s_probe_addr[r] = probe_reg_addr(r);
        s_probe_base[r] = REG32(s_probe_addr[r]);
        if (r % 4 == 3) {
            psram_log_u32("[pv] r", (uint32_t)r);
            _write(1, "\n", 1);
            for (volatile int d = 0; d < 20000; d++) {
            }
        }
    }
    psram_log("[pv] armed\n");
}

void llgo_psram_probe_fill(void) {
    for (uint32_t i = 0; i < s_probe_words; i++) {
        s_probe_buf[i] = probe_pattern(i);
    }
}

/* Returns -1 when the sampled stride (or the whole buffer when full) still
 * holds the pattern, else the first bad word index. */
int32_t llgo_psram_probe_verify(int32_t stage, int32_t full) {
    if (s_probe_words == 0) {
        return -1;
    }
    uint32_t step = full ? 1 : 64;
    for (uint32_t i = 0; i < s_probe_words; i += step) {
        if (s_probe_buf[i] != probe_pattern(i)) {
            uint32_t bad = s_probe_words;
            for (uint32_t j = 0; j < s_probe_words; j++) {
                if (s_probe_buf[j] != probe_pattern(j)) {
                    bad = j;
                    break;
                }
            }
            if (bad == s_probe_words) {
                psram_log("[pv] S");
                psram_log_u32("", (uint32_t)stage);
                psram_log(" marginal\n");
                return -1;
            }
            psram_log("[pv] S");
            psram_log_u32("", (uint32_t)stage);
            psram_log(" BAD w");
            psram_log_u32("=", bad);
            psram_log_u32(" a=", (uint32_t)(uintptr_t)(s_probe_buf + bad));
            psram_log_u32(" want=", probe_pattern(bad));
            psram_log_u32(" got=", s_probe_buf[bad]);
            _write(1, "\n", 1);
            return (int32_t)bad;
        }
    }
    psram_log("[pv] S");
    psram_log_u32("", (uint32_t)stage);
    psram_log(" ok\n");
    return -1;
}

static void probe_regdump(int stage) {
    for (int r = 0; r < PROBE_NREGS; r++) {
        uint32_t now = REG32(s_probe_addr[r]);
        if (now != s_probe_base[r]) {
            psram_log_u32("[rd] r", (uint32_t)r);
            psram_log_u32(" ", s_probe_addr[r]);
            psram_log_u32(" ", s_probe_base[r]);
            psram_log_u32(">", now);
            _write(1, "\n", 1);
            s_probe_base[r] = now;
        }
    }
}

/* Strong hook the BT bring-up sequence calls between its stages; idle (and
 * free) whenever no probe buffer is armed. */
void llgo_bt_stage_probe(int stage) {
    if (s_probe_words == 0) {
        return;
    }
    llgo_psram_probe_verify(stage, 0);
    probe_regdump(stage);
}
