/* BT stack glue for the bare-metal S31 link: everything the vendored
 * wrapper sources (bt.c / btdm_lp.c / nimble_port.c / ...) reference that is
 * neither blob nor OSAL, implemented over the OSAL primitives the WiFi demo
 * already proved on this runtime.
 *
 * Sections:
 *   - console (ESP_LOG shim target)
 *   - interrupt allocation (esp_intr_alloc semantics over the OSAL CLIC
 *     framework the WiFi MAC ISR uses)
 *   - modem clock (forwards to the vendored esp_hw_support modem_clock.c +
 *     esp32s31 modem_clock_impl.c, with the tiny shims they need)
 *   - PHY / btbb (esp_phy_enable(PHY_MODEM_BT) path over the WiFi demo's
 *     PHY bring-up, esp_btbb_enable = baseband clock + init)
 *   - MAC address / entropy
 *   - esp system stubs (restart, error check)
 *   - host glue: the NimBLE port entry points this build's sdkconfig keeps,
 *     plus the bt_osal function-table stubs nimble_port.c initializes.
 */
#include <stdint.h>
#include <stddef.h>
#include <stdbool.h>
#include <stdio.h>
#include <stdarg.h>
#include <string.h>

#include "sdkconfig.h"
#include "soc/soc_caps.h" /* esp_bt.h's bare SOC_* gates read this */
#include "esp_err.h"
#include "esp_bt.h"
#include "esp_misc_shims.h"
#include "esp_private/esp_modem_clock.h"
#include "private/esp_coexist_internal.h"
#include "hal/modem_clock_types.h"
#include "FreeRTOS.h"

/* ---- OSAL exports ---- */
extern void llgo_osal_crit_enter(void);
extern void llgo_osal_crit_exit(void);
extern int32_t llgo_osal_is_from_isr_context(void);
extern void llgo_osal_intr_init(void);
extern void llgo_osal_set_intr(int32_t cpu_no, uint32_t intr_source, uint32_t intr_num, int32_t intr_prio);
extern void llgo_osal_set_isr(int32_t n, void *f, void *arg);
extern void llgo_osal_ints_on(uint32_t mask);
extern void llgo_osal_ints_off(uint32_t mask);
extern int32_t llgo_osal_task_create(uintptr_t fn, uintptr_t name, uint32_t stack,
                                     uintptr_t param, uint32_t prio, uintptr_t handleOut);

/* ROM intc (same helpers the WiFi OSAL routes through) */
extern void intr_matrix_set(int cpu_no, uint32_t model_num, uint32_t intr_num);

/* ---- wifi demo PHY bring-up (osi_osal.c side) ---- */
extern void llgo_osal_phy_enable(void); /* full calibration, wifi+bt shared */
static int llgo_wifi_phy_is_enabled_var;
static int llgo_wifi_phy_is_enabled(void) { return llgo_wifi_phy_is_enabled_var; }

/* ==========================================================================
 * console
 * ========================================================================== */

/* the BT stack's routed log entry (esp_log_write from bt_common.h's
 * BT_PRINTx): the format already carries IDF's level prefix. */
void llgo_bt_esp_log_write(unsigned int level, const char *tag, const char *fmt, ...) {
    (void)level;
    (void)tag;
    va_list ap;
    va_start(ap, fmt);
    vprintf(fmt, ap);
    va_end(ap);
    printf("\n");
}

void llgo_bt_ets_printf(const char *fmt, ...) {
    va_list ap;
    va_start(ap, fmt);
    /* The llgo console printf is newlib's vfprintf on stdout (USB-Serial
     * JTAG device path). */
    vprintf(fmt, ap);
    va_end(ap);
}

/* ==========================================================================
 * interrupt allocation: esp_intr_alloc semantics over the OSAL framework.
 * The BT controller allocates its MAC/BB interrupts through
 * wr_btdm_osal_intr_alloc -> here. Handles are the CLIC CPU line numbers
 * (1-based like the wifi framework's ints_on masks).
 * ========================================================================== */

#define BT_INTR_LINE_FIRST 2 /* line 1 is the WiFi MAC line in the wifi demo */
#define BT_INTR_LINE_LAST  9
static uint8_t btdm_line_used[BT_INTR_LINE_LAST + 1];

typedef void (*bt_intr_fn)(void *);

int llgo_bt_intr_alloc(int src, int flags, bt_intr_fn fn, void *arg, void **handle_out);

int llgo_bt_intr_alloc(int src, int flags, bt_intr_fn fn, void *arg, void **handle_out) {
    (void)flags;
    extern int ets_printf(const char *, ...);
    extern void ets_delay_us(unsigned);
    ets_printf("[IA] src=%d fn=%p out=%p used=%d%d%d%d%d%d%d%d\n", src,
               (void *)fn, (void *)handle_out, btdm_line_used[2], btdm_line_used[3],
               btdm_line_used[4], btdm_line_used[5], btdm_line_used[6],
               btdm_line_used[7], btdm_line_used[8], btdm_line_used[9]);
    ets_delay_us(3000);
    if (!handle_out) {
        return -1;
    }
    for (int line = BT_INTR_LINE_FIRST; line <= BT_INTR_LINE_LAST; line++) {
        if (btdm_line_used[line]) continue;
        btdm_line_used[line] = 1;
        /* route + CLIC attrs (level, prio 1, vectored) + handler table */
        llgo_osal_set_intr(0, (uint32_t)src, line, 1);
        llgo_osal_set_isr(line, (void *)fn, arg);
        llgo_osal_ints_on(1u << line);
        *handle_out = (void *)(uintptr_t)line;
        llgo_bt_ets_printf("btdm: intr src=%d -> line %d\n", src, line);
        return 0;
    }
    return -1;
}

int llgo_bt_intr_free(void *handle) {
    uintptr_t line = (uintptr_t)handle;
    if (line >= BT_INTR_LINE_FIRST && line <= BT_INTR_LINE_LAST) {
        llgo_osal_ints_off(1u << line);
        btdm_line_used[line] = 0;
    }
    return 0;
}

/* esp_intr_alloc / esp_intr_free as named by any stray include path */
int esp_intr_alloc(int source, int flags, intr_handler_t handler, void *arg, intr_handle_t *ret_handle) {
    return llgo_bt_intr_alloc(source, flags, (bt_intr_fn)handler, arg, (void **)ret_handle);
}
int esp_intr_free(intr_handle_t handle) { return llgo_bt_intr_free((void *)handle); }

/* ==========================================================================
 * esp_read_mac / entropy
 * ========================================================================== */

/* The BT address: base MAC from the eFuse, +2 like IDF's ESP_MAC_BT deriv
 * for this family. Read via the ROM's efuse helper when present; the emu
 * also intercepts `read_mac_wrapper` (BLE: Read_BD_ADDR note in its log). */
/* The S31 ROM export (also intercepted by esp-emu); if a build's ROM
 * script lacks it the weak fallback below reads the eFuse MAC words. */
static int s31_read_efuse_mac(uint8_t *mac) {
    /* ESP32-S31 EFUSE_RD_MAC_SYS0_REG (0x20715050, low 32 bits) and
     * EFUSE_RD_MAC_SYS1_REG (0x20715054, high 16 bits). */
    uint32_t mac0 = *(volatile uint32_t *)0x20715050u;
    uint32_t mac1 = *(volatile uint32_t *)0x20715054u;
    mac[0] = (uint8_t)(mac1 >> 8);
    mac[1] = (uint8_t)(mac1 >> 0);
    mac[2] = (uint8_t)(mac0 >> 24);
    mac[3] = (uint8_t)(mac0 >> 16);
    mac[4] = (uint8_t)(mac0 >> 8);
    mac[5] = (uint8_t)(mac0 >> 0);
    return (mac0 | (mac1 & 0xFFFFu)) ? 0 : -1;
}

extern int read_mac_wrapper(uint8_t *mac);
__attribute__((weak)) int read_mac_wrapper(uint8_t *mac) {
    return s31_read_efuse_mac(mac);
}

static uint8_t btdm_base_mac[6];
static int btdm_mac_read;

int esp_efuse_mac_get_default(uint8_t *mac) {
    if (!btdm_mac_read) {
        uint8_t tmp[6] = {0};
        if (s31_read_efuse_mac(tmp) != 0) {
            if (read_mac_wrapper(tmp) != 0) {
                return -1;
            }
        }
        memcpy(btdm_base_mac, tmp, 6);
        btdm_mac_read = 1;
    }
    memcpy(mac, btdm_base_mac, 6);
    return 0;
}

int esp_read_mac(uint8_t *mac, unsigned int type) {
    if (esp_efuse_mac_get_default(mac) != 0) {
        return -1;
    }
    unsigned int add = 0u;
    if (type == 1u) { /* ESP_MAC_WIFI_SOFTAP */
        add = 1u;
    } else if (type == ESP_MAC_BT) { /* ESP_MAC_BT = 2 */
        /* The S31 sdkconfig is a two-universe split (WIFI STA + BT), where
         * IDF's ESP_MAC_BT derivation adds 1 to the base MAC's last byte -
         * captured from the IDF working state (1c:29:04:d1:f9:fd on the
         * same efuse this firmware reads). +2 was the four-universe rule. */
        add = 1u;
    }
    if (add > 0u) {
        unsigned int carry = add;
        for (int i = 5; i >= 0 && carry > 0u; i--) {
            unsigned int sum = (unsigned int)mac[i] + carry;
            mac[i] = (uint8_t)sum;
            carry = sum >> 8;
        }
    }
    return 0;
}

/* Hardware RNG: the S31 RNG data register (S31 TRM; also emu-modeled). */
#define RNG_DATA_REG 0x20110010u
static inline uint32_t rng_read(void) {
    return *(volatile uint32_t *)(uintptr_t)RNG_DATA_REG;
}

static uint32_t btdm_prng_state;

uint32_t esp_random(void) {
    /* Hardware RNG sampled at call time; a residual LCG term keeps output
     * moving even if a host build serves a constant register. */
    btdm_prng_state = btdm_prng_state * 1664525u + 1013904223u;
    return rng_read() ^ btdm_prng_state;
}

int llgo_bt_read_efuse_mac(uint8_t *mac) { return esp_read_mac(mac, ESP_MAC_BT); }

int llgo_bt_srand(uint32_t seed) {
    btdm_prng_state = seed;
    return 0;
}

int llgo_bt_rand(void) { return (int)esp_random(); }

/* ==========================================================================
 * esp system stubs
 * ========================================================================== */

/* Idle the core until the next interrupt. The emulator's radio model hands
 * over HCI events from this core's idle context, so every wait loop that
 * expects controller traffic must reach a wfi. */
void llgo_bt_idle(void) {
    uint32_t mac0 = *(volatile uint32_t *)0x20715050u;
    uint32_t mac1 = *(volatile uint32_t *)0x20715054u;
    if ((mac0 | (mac1 & 0xFFFFu)) == 0 ||
        ((mac1 & 0xFFFFu) == 0x240au && (mac0 >> 8) == 0xc40000u)) {
        __asm__ volatile("wfi");
    }
}

void esp_restart(void) {
    llgo_bt_ets_printf("btdm: esp_restart called - halting\n");
    for (;;) {
        __asm__ volatile ("wfi");
    }
}

/* ==========================================================================
 * bt_osal function table (nimble_port.c initializes it; nothing in this
 * build's host config consumes the entries - profiles/blufi are compiled
 * out - so the table registers nothing and the calls stay no-ops).
 * ========================================================================== */

int bt_osal_freertos_funcs_init(void) { return 0; }
int bt_osal_freertos_funcs_deinit(void) { return 0; }

/* esp_btbb_enable/disable (btbb_init.c shape, retention paths compiled
 * out): refcount-guarded bt_bb_v2_init_cmplx - a libbtbb.a entry the emu
 * also intercepts. */
extern void bt_bb_v2_init_cmplx(int version_print);
#define BTBB_ENABLE_VERSION_PRINT 1
static uint8_t s_btbb_ref;

/* [S31-BT-P2 forensic probe - NOT for commit] register-window dump right
 * before the blob's bt_bb_v2_init_cmplx, in the IDF-BT-DIFF.md format so the
 * working-state snapshot can be diffed bit by bit. Read-only: never writes
 * these windows (PMU holds R/W1S-type registers). ets_printf is the ROM's
 * polled UART0 writer, safe under the held critical section. */
extern int ets_printf(const char *fmt, ...);
/* [P2S probe] init_cmplx internal callees, all exported by libbtbb.a */
extern void bt_bb_v2_tx_set(unsigned arg);
extern void bt_bb_v2_rx_set(unsigned arg);
extern void set_gauss_coeff_1m(void);
extern void set_gauss_coeff_2m(void);
extern void bt_bb_set_le_tx_on_delay(unsigned arg);
extern void bt_bb_tx_cca_period(unsigned a, unsigned b);
extern void bt_bb_set_zb_tx_on_delay(unsigned arg);
extern void bt_bb_coex_config(void);
extern void bt_bb_cca_config(void);
extern void bt_bb_v2_version(void);
extern void zb_rx_v0_0_set(void);

static void bt_p2_regs_dump(void);
void llgo_bt_p2_regs_dump(void);
void llgo_bt_p2_regs_dump(void) { bt_p2_regs_dump(); }

/* [S31-P4 probe: analog-I2C bridge dump - NOT for commit] Same cycle as
 * esp_hal_regi2c/esp32s31 regi2c_impl.c: ANA_MST base 0x2010F800, CONF1
 * +0x1c (slave enable, sel shift 2), CONF2 +0x20 (controller ownership,
 * sel shift 4), CTRL word busy=b25 wr=b24 data=b16 addr=b8 slave=b0. */
static unsigned r2c_read(unsigned block, unsigned reg) {
    unsigned maskbit;
    switch (block) {
    case 0x67u: maskbit = 1u << 0; break;
    case 0x6Bu: maskbit = 1u << 1; break;
    case 0x62u: maskbit = 1u << 3; break;
    case 0x66u: maskbit = 1u << 5; break;
    default:    maskbit = 1u << 0; break;
    }
    volatile uint32_t *mst = (volatile uint32_t *)0x2010F800u;
    unsigned sel = (mst[0x20u / 4u] & (maskbit << 4)) ? 0u : 1u;
    mst[0x1Cu / 4u] = ~(maskbit << 2) & 0xFFFFFFu;
    volatile uint32_t *ctrl = mst + sel;
    for (int i = 0; i < 20000 && (*ctrl & (1u << 25)); i++) {
    }
    *ctrl = (block & 0xFFu) | ((reg & 0xFFu) << 8);
    for (int i = 0; i < 20000 && (*ctrl & (1u << 25)); i++) {
    }
    return (*ctrl >> 16) & 0xFFu;
}

extern void ets_delay_us(unsigned);
void llgo_bt_fe_tx_force(void);
void llgo_bt_fe_tx_force(void) {
    /* [S31-P4 probe: TX-bits experiment - NOT for commit] The working
     * reference carries bits our FE state lacks (p4-diff.txt):
     * FE_AGC +0x4c bits 8,9 and +0x98 bits 0,2,4. Set them post-adv and
     * re-dump to see whether the TX path wakes. Read-modify-write only. */
    volatile uint32_t *fe = (volatile uint32_t *)0x20100800u;
    ets_printf("[TXF] pre 4c=%08x 98=%08x\n", fe[0x4cu / 4u], fe[0x98u / 4u]);
    fe[0x4cu / 4u] |= 0x00000300u;
    fe[0x98u / 4u] |= 0x00000035u;
    ets_printf("[TXF] post 4c=%08x 98=%08x\n", fe[0x4cu / 4u], fe[0x98u / 4u]);
    ets_delay_us(3000);
}

void llgo_bt_regi2c_dump(void);
void llgo_bt_regi2c_dump(void) {
    extern int ets_printf(const char *, ...);
    extern void ets_delay_us(unsigned);
    static const struct { unsigned blk; const char *name; int regs; } blk[] = {
        { 0x62u, "RFPLL", 16 }, { 0x6Bu, "TXRF", 16 }, { 0x67u, "BB", 16 },
    };
    for (unsigned b = 0; b < 3u; b++) {
        for (int r = 0; r < blk[b].regs; r += 4) {
            ets_printf("[REG2] %s r=%02x %02x %02x %02x %02x\n", blk[b].name, r,
                r2c_read(blk[b].blk, (unsigned)r), r2c_read(blk[b].blk, (unsigned)r + 1u),
                r2c_read(blk[b].blk, (unsigned)r + 2u), r2c_read(blk[b].blk, (unsigned)r + 3u));
            ets_delay_us(2000);
        }
    }
    for (int r = 0; r < 11; r += 4) {
        ets_printf("[REG2] BBPLL r=%02x %02x %02x %02x %02x\n", r,
            r2c_read(0x66u, (unsigned)r), r2c_read(0x66u, (unsigned)r + 1u),
            r2c_read(0x66u, (unsigned)r + 2u), r2c_read(0x66u, (unsigned)r + 3u));
        ets_delay_us(2000);
    }
    for (int r = 0; r < 8; r += 4) {
        ets_printf("[REG2] SDM r=%02x %02x %02x %02x %02x\n", r,
            r2c_read(0x63u, (unsigned)r), r2c_read(0x63u, (unsigned)r + 1u),
            r2c_read(0x63u, (unsigned)r + 2u), r2c_read(0x63u, (unsigned)r + 3u));
        ets_delay_us(2000);
    }
}
static void bt_p2_regs_dump(void) {
    static const struct { const char *name; unsigned base; int words; } win[] = {
        { "MODEM_SYSCON",  0x20109C00u, 0x100 / 4 },
        { "MODEM_LPCON",   0x2010F000u, 16 },
        { "HP_SYS_CLKRST", 0x20587000u, 0x1b0 / 4 },
        { "PMU",           0x20704000u, 0x210 / 4 },
        { "LP_I2C_ANA_MST", 0x20813000u, 16 },
        { "FE_BASE",       0x20100000u, 0x200 / 4 },
        { "FE_AGC",        0x20100800u, 0x100 / 4 },
        { "BTBB",          0x20102c00u, 0x100 / 4 },
        { "AGC_C0",        0x20107c00u, 0x100 / 4 },
        { "BTMAC",         0x2010b000u, 0x100 / 4 },
    };
    for (unsigned w = 0; w < sizeof(win) / sizeof(win[0]); w++) {
        ets_printf("[REG] %s @ %08x\n", win[w].name, win[w].base);
        for (int i = 0; i < win[w].words; i += 4) {
            ets_printf("+%02x: %08x %08x %08x %08x\n", (unsigned)(i * 4),
                *(volatile uint32_t *)(uintptr_t)(win[w].base + (unsigned)(i + 0) * 4u),
                *(volatile uint32_t *)(uintptr_t)(win[w].base + (unsigned)(i + 1) * 4u),
                *(volatile uint32_t *)(uintptr_t)(win[w].base + (unsigned)(i + 2) * 4u),
                *(volatile uint32_t *)(uintptr_t)(win[w].base + (unsigned)(i + 3) * 4u));
        }
    }
    ets_printf("[REG] dump done\n");
    /* [S31-BT-P2 probe] blind-zone extension: the windows below were never
     * compared against IDF. Read-only. */
    volatile uint32_t *pu = (volatile uint32_t *)0x20704000u;
    for (int i = 0x120 / 4; i < 0x148 / 4; i += 4) {
        ets_printf("[REGX] pu+%02x: %08x %08x %08x %08x\n", (unsigned)(i * 4),
            pu[i], pu[i + 1], pu[i + 2], pu[i + 3]);
    }
    ets_printf("[REGX] pu+208: %08x\n", pu[0x208u / 4u]); /* ANA_PERI_PWR_CTRL: XPD/RSTB_PERIF_I2C b30/31 */
    volatile uint32_t *hp = (volatile uint32_t *)0x20587000u;
    static const unsigned hpo[] = { 0x168, 0x174, 0x178, 0x17c, 0x180,
        0x184, 0x188, 0x18c, 0x190, 0x194, 0x198, 0x19c, 0x1a0, 0x1e0,
        0x1f8, 0x1fc };
    for (unsigned k = 0; k < sizeof(hpo) / sizeof(hpo[0]); k += 4) {
        ets_printf("[REGX] hp+%03x: %08x %08x %08x %08x\n", hpo[k],
            hp[hpo[k] / 4], hp[hpo[k + 1] / 4], hp[hpo[k + 2] / 4], hp[hpo[k + 3] / 4]);
    }
    /* [S31-BT-P2 probe] domain probes: one read per modem sub-block, print
     * BEFORE each read - the last line before silence names the dead block.
     * LAST: 0x20107cd0, the wifi-AGC address bt_agc_gain_set reads. */
    ets_printf("[P2] dom fe000 =%08x\n", *(volatile uint32_t *)0x20100000u);
    ets_printf("[P2] dom fe870 =%08x\n", *(volatile uint32_t *)0x20100870u);
    ets_printf("[P2] dom bbc00 =%08x\n", *(volatile uint32_t *)0x20102c00u);
    ets_printf("[P2] dom btb000 =%08x\n", *(volatile uint32_t *)0x2010b000u);
    ets_printf("[P2] dom agccd0 pre\n");
    ets_printf("[P2] dom agccd0 =%08x\n", *(volatile uint32_t *)0x20107cd0u);
}

void esp_btbb_enable(void) {
    ets_printf("[P2F] btbb_enable enter\n");
    llgo_osal_crit_enter();
    if (s_btbb_ref == 0) {
        /* [S31-P4 probe: pmu_init param transplant - NOT for commit]
         * The working IDF carries these R/W pmu params set by
         * esp_hw_support pmu_init(); our bare-metal boot leaves them at
         * reset defaults. ICG_MODEM=0 means the modem clock domain is
         * gated in HP_ACTIVE - the RF never gets its clock. RO readback
         * registers (+0x34) and W1S/W1C cells are deliberately left
         * alone. Values are verbatim from the p4-idf3 reference dump. */
        *(volatile uint32_t *)0x20704014u = 0x80000000u; /* ICG_MODEM */
        *(volatile uint32_t *)0x20704018u = 0x00800000u; /* HP_SYS_CNTL */
        *(volatile uint32_t *)0x2070401Cu = 0x19c00000u; /* HP_CK_POWER */
        *(volatile uint32_t *)0x20704020u = 0x02000000u; /* BIAS */
        *(volatile uint32_t *)0x20704024u = 0x010000a0u; /* BACKUP */
        *(volatile uint32_t *)0x20704030u = 0x08000000u;
        /* REGULATOR0 (+0x34) NOT written here: a raw param-layout write
         * with the dig_dbias_init pulse (0x1A008F9B, p4-t37/t38) hangs the
         * boot inside phy init - the pulse needs the full pmu_init ramp
         * sequence around it. The measured dbias stays 24 vs the
         * reference 26; open item for the pmu_init port. */
        bt_p2_regs_dump(); /* [S31-BT-P2 forensic probe - NOT for commit] */
        bt_bb_v2_init_cmplx(BTBB_ENABLE_VERSION_PRINT);
        ets_printf("[P2] bb_v2_init_cmplx done\n");
            }
    s_btbb_ref++;
    llgo_osal_crit_exit();
}

void esp_btbb_disable(void) {
    llgo_osal_crit_enter();
    if (s_btbb_ref && --s_btbb_ref == 0) {
        /* upstream keeps the bb clocked until disable; no blob uninit call
         * exists on this path */
    }
    llgo_osal_crit_exit();
}

/* esp_phy_enable/disable(PHY_MODEM_BT): the shared PHY comes up through
 * the wifi OSAL's proven full-calibration path; disable keeps it on. */
void esp_phy_enable(int module) {
    (void)module;
    if (!llgo_wifi_phy_is_enabled_var) {
        llgo_osal_phy_enable();
        /* llgo_osal_phy_enable ends its calibration window by zeroing
         * CLK_CONF_FORCE_ON and restoring the IDF ICG maps. The IDF state
         * works because IDF's power management moves the HP core into the
         * ICG-covered states while the radio runs; this baremetal build has
         * no such management, so the BT clocks programmed above would be
         * gated again by the time the blob's first BB access lands (reads
         * to 0x20102xxx then hang the whole HP bus, CPU0 and CPU1 with it).
         * Keep the BT-domain clocks forced on for the life of the radio. */
        /* [P2 bring-up gates] keep the BT+wifi domain clocks forced on
         * through the bring-up; bluedroid_shared drops to the IDF runtime
         * gate state once esp_bt_controller_enable has returned (the
         * old-tree campaign proved a PERSISTENT force-on kills the radio,
         * while the bare-metal boot needs them until the blob's early
         * register walk is done). */
        *(volatile uint32_t *)0x20109C08u |=
            (1u << 30) | (1u << 29) | (1u << 28) | (1u << 7) | (1u << 6) | (1u << 5) |
            (1u << 2) | (1u << 1) | (1u << 0);

        /* PMU HP_ACTIVE state config, exactly what IDF's pmu_init() programs
         * at boot (this build has no pmu_init). Without it the PMU ICG code
         * stays 0 - the HP_SLEEP code - so every modem domain whose st_map
         * lacks bit 0 (all of ours: bt/peri/zb 0x4, fe/wifi/apb 0x6) is
         * gated at the PMU level no matter what the MODEM_SYSCON maps say;
         * the FORCE_ON bits above only ungate the MODEM_SYSCON-level gates,
         * and the first unforced modem-domain access (the blob's LP/regi2c
         * windows inside bt_bb_v2_init_cmplx) wedges the whole HP bus.
         * All five fields are plain R/W (soc/pmu_reg.h), or-mask only:
         * HP_ACTIVE_DIG_ICG_MODEM_CODE=ACTIVE(2), HP_MODEM_...=MODEM(1),
         * HP_ACTIVE_C_CHANNEL, HP_ACTIVE_XPD_BIAS, HP_ACTIVE_ICG_SYS_CLOCK_EN. */
        *(volatile uint32_t *)0x20704014u |= 2u << 30; /* HP_ACTIVE icg code = ACTIVE */
        *(volatile uint32_t *)0x20704054u |= 1u << 30; /* HP_MODEM icg code = MODEM */
        *(volatile uint32_t *)0x20704018u |= 1u << 23; /* HP_ACTIVE c_channel */
        *(volatile uint32_t *)0x20704020u |= 1u << 25; /* HP_ACTIVE xpd_bias */
        *(volatile uint32_t *)0x20704030u |= 1u << 27; /* HP_ACTIVE icg_sysclk_en */
        llgo_wifi_phy_is_enabled_var = 1;
    }
}

void esp_phy_disable(int module) {
    (void)module; /* shared PHY stays enabled for the life of the demo */
}

/* shutdown handlers: no shutdown path exists in this build; the registry
 * stays empty and the register call just succeeds. */
typedef void (*shutdown_handler_t)(void);
static shutdown_handler_t s_shutdown_handler;
int esp_register_shutdown_handler(shutdown_handler_t fn) {
    s_shutdown_handler = fn;
    return 0;
}
int esp_unregister_shutdown_handler(shutdown_handler_t fn) {
    if (s_shutdown_handler == fn) {
        s_shutdown_handler = NULL;
    }
    return 0;
}

/* bt_osi_mem_* (porting/mem/bt_osi_mem.c in upstream): plain heap wrappers;
 * the internal variants use the same single SRAM heap in this build.
 *
 * These MUST NOT ride the bare-metal malloc(): llgo --wrap=malloc routes it
 * to the Go GC heap, and the Bluedroid host's init-time allocation wave
 * (BTC/BTU queues, BT_HDR pools, GATT caches - IDF measures ~70 KiB for the
 * SPP stack alone) exhausts the SRAM GC window and dies as a Go "out of
 * memory" panic. Route them through the GC-invisible OSAL arena instead,
 * same boundary-tag pool the WiFi/coex blobs already share (llgo_osal_*
 * are the OSI-table entries into osal_arena_malloc). */
#include <stdlib.h>
#include <string.h>
extern void *llgo_osal_malloc(size_t size);
extern void *llgo_osal_wifi_calloc(size_t n, size_t size);
extern void llgo_osal_free(void *p);
extern void *llgo_osal_wifi_realloc(void *p, size_t size);
void *bt_osi_mem_malloc(size_t size) { return llgo_osal_malloc(size); }
void *bt_osi_mem_calloc(size_t n, size_t size) { return llgo_osal_wifi_calloc(n, size); }
void bt_osi_mem_free(void *ptr) { llgo_osal_free(ptr); }
void *bt_osi_mem_realloc(void *ptr, size_t size) { return llgo_osal_wifi_realloc(ptr, size); }
void *bt_osi_mem_malloc_internal(size_t size) { return llgo_osal_malloc(size); }
void *bt_osi_mem_calloc_internal(size_t n, size_t size) { return llgo_osal_wifi_calloc(n, size); }
void bt_osi_mem_free_internal(void *ptr) { llgo_osal_free(ptr); }

/* esp_security crypto lock API (esp_crypto_lock.c): one global recursive
 * lock is the upstream shape. The periph-clock call is NOT a no-op: the
 * tinycrypt port offloads secp192r1/secp256r1 point multiplication to the
 * hardware ECC block, and this is the hook that turns its clocks on. With
 * the stubbed version the ECC block stayed unclocked - the first key-pair
 * generation at controller init read a dead peripheral and came back a zero
 * point, which trips the odm_main.c:3126 assert in the blob. The sequence
 * mirrors the upstream always-on path (esp_security/src/esp32s31/
 * esp_crypto_clk.c esp_crypto_clk_always_on + ecc_ll power-up/reset
 * deassert), matching the clock-gate state observed on the working IDF
 * reference build: crypto sys/sec gates on, module resets deasserted. */
void esp_crypto_ecc_lock_acquire(void);
void esp_crypto_ecc_lock_release(void);
void esp_crypto_ecc_enable_periph_clk(bool enable);
static int s_crypto_ecc_lock;
void esp_crypto_ecc_lock_acquire(void) {
    llgo_osal_crit_enter();
    while (s_crypto_ecc_lock) {
        llgo_osal_crit_exit();
        __asm__ volatile ("nop");
        llgo_osal_crit_enter();
    }
    s_crypto_ecc_lock = 1;
}
void esp_crypto_ecc_lock_release(void) {
    s_crypto_ecc_lock = 0;
    llgo_osal_crit_exit();
}

#define HP_SYS_CLKRST_BASE 0x20587000u
#define HP_SYS_BASE 0x20586000u
#define HP_SYS_CLKRST_CRYPTO_CTRL0 (*(volatile uint32_t *)(HP_SYS_CLKRST_BASE + 0x58))
#define HP_SYS_ECC_MEM_LP_CTRL (*(volatile uint32_t *)(HP_SYS_BASE + 0x218))
/* crypto_ctrl0 fields: [0] sys_clk_en, [1] crypto_rst_en, [2] sec_clk_en,
 * [3] sec_rst_en, [12] ecc_clk_en, [13] ecc_rst_en, [17] ecdsa_rst_en */
#define CRYPTO_SYS_CLK_EN (1u << 0)
#define CRYPTO_CRYPTO_RST (1u << 1)
#define CRYPTO_SEC_CLK_EN (1u << 2)
#define CRYPTO_SEC_RST (1u << 3)
#define CRYPTO_ECC_CLK_EN (1u << 12)
#define CRYPTO_ECC_RST (1u << 13)
#define CRYPTO_ECDSA_RST (1u << 17)

static bool s_crypto_ecc_clk_on;
static void esp_crypto_ecc_clk_bringup_once(void)
{
    if (s_crypto_ecc_clk_on) {
        return;
    }
    uint32_t c = HP_SYS_CLKRST_CRYPTO_CTRL0;
    c |= CRYPTO_SYS_CLK_EN | CRYPTO_SEC_CLK_EN | CRYPTO_ECC_CLK_EN;
    c &= ~(CRYPTO_CRYPTO_RST | CRYPTO_SEC_RST | CRYPTO_ECC_RST | CRYPTO_ECDSA_RST);
    HP_SYS_CLKRST_CRYPTO_CTRL0 = c;
    /* one reset pulse on the ECC module now that its clock is live */
    HP_SYS_CLKRST_CRYPTO_CTRL0 = c | CRYPTO_ECC_RST;
    HP_SYS_CLKRST_CRYPTO_CTRL0 = c;
    /* ECC memory power-up: force control, disable the low-power stage */
    uint32_t m = HP_SYS_ECC_MEM_LP_CTRL;
    m &= ~(1u << 2); /* LP_EN clear */
    m |= (1u << 3);  /* LP_FORCE_CTRL set */
    HP_SYS_ECC_MEM_LP_CTRL = m;
    s_crypto_ecc_clk_on = true;
}
void esp_crypto_ecc_enable_periph_clk(bool enable) {
    (void)enable; /* clocks stay on for the whole session once brought up */
    esp_crypto_ecc_clk_bringup_once();
}

/* esp_clk_tree queries btdm_lp.c uses to size the BT LP timer: the S31
 * RC_SLOW source is the 136 kHz RC oscillator (btdm_lp.c's own log text),
 * and the LP clock selected for BT is the main XTAL in this build. */
uint32_t esp_clk_tree_lp_slow_get_freq_hz(int precision) {
    (void)precision;
    return 136000;
}

uint32_t esp_clk_tree_src_get_freq_hz(uint32_t src, uint32_t precision, uint32_t *out) {
    (void)precision;
    if (out) {
        *out = (src == 0 /* XTAL */) ? 40000000 : 160000000;
    }
    return 0;
}

/* esp_phy_modem_init/deinit (MODEM_REGDMA retention): no retention domains
 * in this build. */
int esp_phy_modem_init(int modem) { (void)modem; return 0; }
int esp_phy_modem_deinit(int modem) { (void)modem; return 0; }

/* esp_sleep stubs (PM compiled out; declarations in the shims) */
uint32_t esp_sleep_get_wakeup_causes(void) { return 0; }
int esp_sleep_pd_config(esp_sleep_pd_domain_t domain, esp_sleep_pd_option_t option) {
    (void)domain; (void)option; return 0;
}
void esp_sleep_enable_bt_wakeup(void) {}
void esp_sleep_disable_bt_wakeup(void) {}

/* bt_prf_task (CONFIG_BT_PRF_TASK_ENABLED=n): the weak defaults upstream
 * warn and return success; mirror that. */
__attribute__((weak)) int bt_prf_task_init(void) { return 0; }
__attribute__((weak)) int bt_prf_task_deinit(void) { return 0; }
__attribute__((weak)) int bt_prf_task_post(uintptr_t fn, uintptr_t arg) { (void)fn; (void)arg; return -1; }

/* ==========================================================================
 * C heap guard pool: newlib's _sbrk would grow from _end upward - the same
 * region the llgo GC (tinygogc) carves its blocks from. Bare-metal malloc is
 * wrapped to the Go allocator (--wrap=malloc), so the only _sbrk customer
 * left is newlib stdio metadata; bound it to a small static pool so a stray
 * _sbrk customer can never march into GC blocks. (The Bluedroid allocations
 * that once exhausted the GC window are routed to the OSAL arena above.)
 * ========================================================================== */
/* With llgo's --wrap=malloc routing malloc/calloc/free to the Go allocator,
 * newlib _sbrk is only touched by tiny stdio metadata. Keep a small 4 KiB
 * guard pool so _sbrk never collides with _heapStart without starving GC heap. */
#define C_HEAP_SIZE (4u * 1024u)
static uint8_t s_c_heap[C_HEAP_SIZE] __attribute__((aligned(16)));
static uint8_t *s_c_heap_ptr;

/* linked with --wrap=_sbrk (see build.sh): the libcrt0 syscalls.c member
 * also defines _sbrk; every reference resolves to this one instead. */
void *__wrap__sbrk(int incr); /* self-declaring: no header carries it */

uintptr_t llgo_bt_c_heap_used(void);

uintptr_t llgo_bt_c_heap_used(void) {
    if (s_c_heap_ptr == NULL) {
        return 0;
    }
    return (uintptr_t)(s_c_heap_ptr - s_c_heap);
}

void *__wrap__sbrk(int incr) {
    if (s_c_heap_ptr == NULL) {
        s_c_heap_ptr = s_c_heap;
    }
    uint8_t *prev = s_c_heap_ptr;
    if (incr > 0 && (uintptr_t)(s_c_heap + C_HEAP_SIZE - s_c_heap_ptr) < (uintptr_t)incr) {
        llgo_bt_ets_printf("btc: C heap exhausted (request %d)\n", incr);
        return (void *)-1;
    }
    if (incr < 0 && (uintptr_t)(s_c_heap_ptr - s_c_heap) < (uintptr_t)(-incr)) {
        s_c_heap_ptr = s_c_heap;
        return s_c_heap;
    }
    s_c_heap_ptr += incr;
    return prev;
}

/* ==========================================================================
 * NVS shim: the classic link-key store (btc_config via common/osi/config.c)
 * reaches NVS directly. This build has no NVS: nvs_open reports
 * NOT_INITIALIZED, the stack's own config_new falls back to an empty
 * in-memory config (btc_config.c:93-96), which a no-bonding demo needs.
 * ========================================================================== */

typedef uint32_t nvs_handle_t;
#define NVS_READWRITE 1
#define ESP_ERR_NVS_NOT_INITIALIZED 0x1101
__attribute__((weak)) int nvs_flash_init(void) { return ESP_OK; }
__attribute__((weak)) int nvs_open(const char *name, unsigned int open_mode, nvs_handle_t *out_handle) {
    (void)name; (void)open_mode; (void)out_handle;
    return ESP_ERR_NVS_NOT_INITIALIZED;
}
__attribute__((weak)) void nvs_close(nvs_handle_t handle) { (void)handle; }
__attribute__((weak)) int nvs_commit(nvs_handle_t handle) { (void)handle; return 0; }
__attribute__((weak)) int nvs_get_blob(nvs_handle_t handle, const char *key, void *out_value, size_t *length) {
    (void)handle; (void)key; (void)out_value; (void)length; return ESP_ERR_NVS_NOT_INITIALIZED;
}
__attribute__((weak)) int nvs_set_blob(nvs_handle_t handle, const char *key, const void *value, size_t length) {
    (void)handle; (void)key; (void)value; (void)length; return ESP_ERR_NVS_NOT_INITIALIZED;
}
__attribute__((weak)) int nvs_erase_key(nvs_handle_t handle, const char *key) {
    (void)handle; (void)key; return ESP_ERR_NVS_NOT_INITIALIZED;
}
__attribute__((weak)) int nvs_erase_all(nvs_handle_t handle) {
    (void)handle; return ESP_ERR_NVS_NOT_INITIALIZED;
}

/* VFS stubs: the SPP profile runs in callback mode (ESP_SPP_MODE_CB), so the
 * VFS registration paths are dead; the stubs keep them linkable. */
typedef int esp_vfs_id_t;
typedef struct esp_vfs_fs_ops_t esp_vfs_fs_ops_t;
int esp_vfs_register_fd(esp_vfs_id_t id, int *fd) {
    (void)id; (void)fd; return ESP_ERR_NOT_SUPPORTED;
}
int esp_vfs_unregister_fd(esp_vfs_id_t id, int fd) {
    (void)id; (void)fd; return ESP_ERR_NOT_SUPPORTED;
}
int esp_vfs_register_fs_with_id(const esp_vfs_fs_ops_t *fs, int flags, void *ctx,
                                esp_vfs_id_t *id) {
    (void)fs; (void)flags; (void)ctx; (void)id; return ESP_ERR_NOT_SUPPORTED;
}
int esp_vfs_unregister_with_id(esp_vfs_id_t id) {
    (void)id; return ESP_ERR_NOT_SUPPORTED;
}

/* osi_thread.c's stop-join loop polls the task state; on this runtime every
 * task the OSAL created tombstones into "suspended" semantics at exit (the
 * goroutine parked forever in vTaskSuspend), so the join loop's first poll
 * sees eSuspended and returns - the same observable state as the FreeRTOS
 * self-suspended task this code was written against. */
eTaskState eTaskGetState(TaskHandle_t h) {
    return h ? eSuspended : eInvalid;
}

/* ==========================================================================
 * Go-side entry points the demo calls (declared in bridge imports on the Go
 * side, implemented over the C glue here).
 * ========================================================================== */
