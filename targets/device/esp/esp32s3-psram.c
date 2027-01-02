/*
 * PSRAM bring-up for the ESP32-S3 bare-metal flash target (octal OPI PSRAM).
 *
 * The ROM bootloader does not initialize the PSRAM chip, so the application
 * runs the sequence itself, mirroring ESP-IDF v6.1.1
 * components/esp_psram/esp32s3/esp_psram_impl_octal.c:
 *   - IO_MUX pads for the octal pins and their drive strength
 *   - PSRAM CS setup/hold timing
 *   - chip mode registers (MR0 read latency / LT) over the ROM OPI-DTR
 *     command helper
 *   - a write/read connectivity check and density detection (MR2)
 *   - the SPI0 cache phase configuration (OPI DDR commands, dummies)
 *   - the MMU page table mapping into the DROM window
 *
 * The PSRAM clock runs at 40 MHz (MSPI core clock 80 MHz / 2). ESP-IDF only
 * runs timing tuning above 40 MHz in octal DDR mode, so no tuning is done:
 * the sequence drops both the flash and PSRAM clocks to 20 MHz for the
 * register commands and restores 80 MHz / 40 MHz afterwards.
 *
 * Register names below are the IDF ones; addresses come from
 * components/soc/esp32s3 (soc.h, spi_mem_reg.h, io_mux_reg.h, syscon_reg.h).
 * ROM helpers are called by fixed address from
 * pkg/esp/internal/blobs/esp32s3/_rom/esp32s3.rom.ld.
 *
 * The GC hook pair at the bottom (llgo_psram_heap_start / llgo_psram_heap_end)
 * lazily runs the bring-up on the first tinygogc growHeap call and reports
 * the detected usable range; 0/0 means PSRAM is absent or failed, which makes
 * the collector fall back to the plain SRAM-window behaviour.
 */

#include <stdint.h>
#include <stddef.h>
#include <unistd.h>

extern ssize_t _write(int fd, const void *buf, size_t count);

static unsigned psram_strlen(const char *s) { unsigned n = 0; while (s[n]) n++; return n; }
static void psram_log(const char *s) { _write(1, s, psram_strlen(s)); }
static void psram_log_hex(const char *s, uint32_t v) {
    char b[16];
    _write(1, s, psram_strlen(s));
    for (int i = 0; i < 8; i++) {
        unsigned nib = (v >> (28 - 4 * i)) & 0xf;
        b[i] = nib < 10 ? '0' + nib : 'a' + nib - 10;
    }
    b[8] = '\n';
    _write(1, b, 9);
}

#define REG32(addr) (*(volatile uint32_t *)(uintptr_t)(addr))

/* ------------------------------------------------------------ register map */

/* SPI_MEM controllers: SPI0 (cache path) at 0x60003000, SPI1 (user command
 * path) at 0x60002000 (soc.h: DR_REG_SPI0_BASE / DR_REG_SPI1_BASE). */
#define SPI0_BASE                  0x60003000u
#define SPI1_BASE                  0x60002000u

#define SPI_MEM_CLOCK_REG(b)        ((b) + 0x14u)
#define SPI_MEM_CACHE_SCTRL_REG(b)  ((b) + 0x40u)
#define SPI_MEM_SRAM_CMD_REG(b)     ((b) + 0x44u)
#define SPI_MEM_SRAM_DRD_CMD_REG(b) ((b) + 0x48u)
#define SPI_MEM_SRAM_DWR_CMD_REG(b) ((b) + 0x4Cu)
#define SPI_MEM_SRAM_CLK_REG(b)     ((b) + 0x50u)
#define SPI_MEM_SPI_SMEM_AC_REG(b)  ((b) + 0xDCu)
#define SPI_MEM_DDR_REG(b)          ((b) + 0xE0u)
#define SPI_MEM_SPI_SMEM_DDR_REG(b) ((b) + 0xE4u)
#define SPI_MEM_CORE_CLK_SEL_REG(b) ((b) + 0xECu)
#define SPI_MEM_DATE_REG(b)         ((b) + 0x3FCu)

#define SPI_MEM_CLK_EQU_SYSCLK      (1u << 31)

/* CACHE_SCTRL fields (spi_mem_reg.h) */
#define SCTRL_USR_SCMD_4BYTE        (1u << 0)
#define SCTRL_USR_WR_SRAM_DUMMY     (1u << 3)
#define SCTRL_USR_RD_SRAM_DUMMY     (1u << 4)
#define SCTRL_USR_RCMD              (1u << 5)
#define SCTRL_RDUMMY_S              6
#define SCTRL_ADDR_BITLEN_S         14
#define SCTRL_USR_WCMD              (1u << 20)
#define SCTRL_SRAM_OCT              (1u << 21)
#define SCTRL_WDUMMY_S              22
#define SCTRL_CMD_BITLEN_S          28
#define SCTRL_CMD_VALUE_S           0

/* SRAM_CMD fields */
#define SRAM_CMD_SDIN_OCT           (1u << 18)
#define SRAM_CMD_SDOUT_OCT          (1u << 19)
#define SRAM_CMD_SADDR_OCT          (1u << 20)
#define SRAM_CMD_SCMD_OCT           (1u << 21)
#define SRAM_CMD_SDUMMY_OUT         (1u << 22)

/* SPI_SMEM_DDR fields (SPI_MEM_SPI_SMEM_DDR_REG(0)) */
#define SMEM_DDR_EN                 (1u << 0)
#define SMEM_VAR_DUMMY              (1u << 1)
#define SMEM_RDAT_SWP               (1u << 2)
#define SMEM_WDAT_SWP               (1u << 3)

/* SPI_MEM_DDR_REG(1) (SPI1) */
#define FMEM_VAR_DUMMY              (1u << 1)

/* SPI_SMEM_AC fields (shared by SPI0/SPI1) */
#define SMEM_AC_CS_SETUP            (1u << 0)
#define SMEM_AC_CS_HOLD             (1u << 1)
#define SMEM_AC_CS_SETUP_TIME_S     2
#define SMEM_AC_CS_HOLD_TIME_S      7
#define SMEM_AC_CS_HOLD_DELAY_S     25

/* DATE_REG: pad drive control (mspi_ll.h: mspi_timing_ll_set_all_pin_drive) */
#define DATE_SPICLK_PAD_DRV_CTL_EN  (1u << 4)
#define DATE_FMEM_SPICLK_DRV_S      2
#define DATE_SMEM_SPICLK_DRV_S      0

/* IO_MUX: FUN_IE bit 9, FUN_DRV bits 10-11, MCU_SEL bits 12-14 */
#define IO_MUX_GPIO(n)              (0x60009004u + (n) * 4u)
#define IO_MUX_FUN_IE               (1u << 9)
#define IO_MUX_FUN_DRV_S            10
#define IO_MUX_MCU_SEL_S            12

#define SYSCON_SRAM_ACE0_ATTR_REG   0x60026058u
#define SYSCON_ACE0_ECC_EN          (1u << 8)

#define MMU_TABLE_ADDR              0x600C5000u
#define MMU_ACCESS_SPIRAM           (1u << 15)
#define MMU_PAGE_SIZE               (64u * 1024u)

/* --------------------------------------------------------- ROM entry points */

typedef void (*rom_opiflash_exec_cmd_fn)(int spi_num, int mode, uint32_t cmd,
                                         int cmd_bit_len, uint32_t addr,
                                         int addr_bit_len, int dummy_bits,
                                         uint8_t *mosi_data, int mosi_bit_len,
                                         uint8_t *miso_data, int miso_bit_len,
                                         uint32_t cs_mask, int is_write_erase);
typedef void (*rom_spi_set_dtr_swap_mode_fn)(int spi_num, int wr_swap, int rd_swap);
typedef void (*rom_opiflash_pin_config_fn)(void);
typedef uint32_t (*rom_cache_suspend_fn)(void);
typedef void (*rom_cache_resume_fn)(uint32_t autoload);
typedef void (*rom_cache_op_fn)(void);

#define ROM_OPIFLASH_EXEC_CMD      ((rom_opiflash_exec_cmd_fn)0x400008b8u)
#define ROM_SPI_SET_DTR_SWAP_MODE  ((rom_spi_set_dtr_swap_mode_fn)0x4000093cu)
#define ROM_OPIFLASH_PIN_CONFIG    ((rom_opiflash_pin_config_fn)0x40000894u)
#define ROM_CACHE_SUSPEND_ICACHE   ((rom_cache_suspend_fn)0x4000189cu)
#define ROM_CACHE_RESUME_ICACHE    ((rom_cache_resume_fn)0x400018a8u)
#define ROM_CACHE_SUSPEND_DCACHE   ((rom_cache_suspend_fn)0x400018b4u)
#define ROM_CACHE_RESUME_DCACHE    ((rom_cache_resume_fn)0x400018c0u)
#define ROM_CACHE_INV_ICACHE_ALL   ((rom_cache_op_fn)0x400016d4u)
#define ROM_CACHE_INV_DCACHE_ALL   ((rom_cache_op_fn)0x400016e0u)
#define ROM_CACHE_WB_ALL           ((rom_cache_op_fn)0x400016f8u)

#define ROM_SPIFLASH_OPI_DTR_MODE  7

/* OPI PSRAM command set (esp_psram_impl_octal.c) */
#define OPI_PSRAM_SYNC_READ        0x0000u
#define OPI_PSRAM_SYNC_WRITE       0x8080u
#define OPI_PSRAM_REG_READ         0x4040u
#define OPI_PSRAM_REG_WRITE        0xC0C0u

#define CMD_BITLEN                 16
#define ADDR_BITLEN                32
#define RD_DUMMY_BITS              (2 * (10 - 1))   /* 18 */
#define RD_REG_DUMMY_BITS          (2 * (5 - 1))    /* 8 */
#define WR_DUMMY_BITS              (2 * (5 - 1))    /* 8 */

#define CS_SETUP_TIME              3
#define CS_HOLD_TIME               3
#define CS_HOLD_DELAY              2

#define PSRAM_REF_DATA             0x5a6b7c8du

/* Mode register 0 (MR0) layout: drive_str[1:0], read_latency[4:2], lt[5] */
#define MR0_LT                     (1u << 5)
#define MR0_READ_LATENCY(x)        (((x) & 7u) << 2)
#define MR0_DRIVE_STR(x)           ((x) & 3u)

/* ----------------------------------------------------------------- helpers */

/* Always inlined: the only caller runs with the caches suspended, so it must
 * not call into flash-resident code. */
static inline __attribute__((always_inline)) uint32_t bus_clock_bits(uint32_t div) {
    if (div <= 1) {
        return SPI_MEM_CLK_EQU_SYSCLK;
    }
    uint32_t n = div - 1;
    uint32_t h = div / 2 - 1;
    return (n << 16) | (h << 8) | n;
}

/* All cache-touching register writes run from IRAM: the ICache and DCache are
 * suspended while the flash clock divider changes, so the code and its
 * literal pool must not live in flash. */
#define PSRAM_IRAM __attribute__((noinline, section(".iram.flash")))

PSRAM_IRAM static void psram_set_clocks(uint32_t flash_div, uint32_t psram_div) {
    uint32_t ia = ROM_CACHE_SUSPEND_ICACHE();
    uint32_t da = ROM_CACHE_SUSPEND_DCACHE();
    /* Core clock 80 MHz (0) for both controllers (the register is shared). */
    REG32(SPI_MEM_CORE_CLK_SEL_REG(SPI0_BASE)) &= ~3u;
    uint32_t fb = bus_clock_bits(flash_div);
    REG32(SPI_MEM_CLOCK_REG(SPI0_BASE)) = fb;
    REG32(SPI_MEM_CLOCK_REG(SPI1_BASE)) = fb;
    REG32(SPI_MEM_SRAM_CLK_REG(SPI0_BASE)) = bus_clock_bits(psram_div);
    ROM_CACHE_RESUME_DCACHE(da);
    ROM_CACHE_RESUME_ICACHE(ia);
}

static void psram_reg_read(int spi_num, uint32_t addr, uint16_t *out) {
    uint8_t rx[2] = {0, 0};
    ROM_OPIFLASH_EXEC_CMD(spi_num, ROM_SPIFLASH_OPI_DTR_MODE,
                          OPI_PSRAM_REG_READ, CMD_BITLEN,
                          addr, ADDR_BITLEN,
                          RD_REG_DUMMY_BITS,
                          NULL, 0,
                          rx, 16,
                          2u /* cs1 */, 0);
    *out = (uint16_t)rx[0] | ((uint16_t)rx[1] << 8);
}

static void psram_reg_write(int spi_num, uint32_t addr, uint16_t data) {
    uint8_t tx[2] = {(uint8_t)(data & 0xff), (uint8_t)(data >> 8)};
    ROM_OPIFLASH_EXEC_CMD(spi_num, ROM_SPIFLASH_OPI_DTR_MODE,
                          OPI_PSRAM_REG_WRITE, CMD_BITLEN,
                          addr, ADDR_BITLEN,
                          0,
                          tx, 16,
                          NULL, 0,
                          2u /* cs1 */, 0);
}

/* ------------------------------------------------------------- bring-up */

static void psram_pads_init(void) {
    /* Let the ROM apply the efuse SPI pin configuration (the same call
     * IDF's esp_mspi_pin_init makes for octal MSPI boards). */
    ROM_OPIFLASH_PIN_CONFIG();

    /* PSRAM chip select: GPIO26 -> SPICS1 (func 0); the low octal pins
     * (GPIO27..32) are func 0 and the upper data pins (GPIO33..37) are
     * func 4 (SPIIO4..7 / SPIDQS) in the S3 IO_MUX. */
    for (int pin = 26; pin <= 32; pin++) {
        REG32(IO_MUX_GPIO(pin)) &= ~(7u << IO_MUX_MCU_SEL_S);
    }
    for (int pin = 33; pin <= 37; pin++) {
        uint32_t v = REG32(IO_MUX_GPIO(pin));
        v &= ~(7u << IO_MUX_MCU_SEL_S);
        v |= 4u << IO_MUX_MCU_SEL_S;
        REG32(IO_MUX_GPIO(pin)) = v;
    }
    /* Input buffers on the data pins (bidirectional in octal mode). */
    for (int pin = 27; pin <= 37; pin++) {
        if (pin == 29 || pin == 30) {
            continue; /* CS0, CLK: outputs */
        }
        REG32(IO_MUX_GPIO(pin)) |= IO_MUX_FUN_IE;
    }
    /* Drive strength 3 on all MSPI data pins and the clock pads
     * (mspi_timing_ll_set_all_pin_drive(0, 3) + PSRAM CS1). */
    static const uint8_t drv_pins[] = {26, 27, 28, 31, 32, 33, 34, 35, 36, 37};
    for (unsigned i = 0; i < sizeof(drv_pins); i++) {
        uint32_t v = REG32(IO_MUX_GPIO(drv_pins[i]));
        v &= ~(3u << IO_MUX_FUN_DRV_S);
        v |= 3u << IO_MUX_FUN_DRV_S;
        REG32(IO_MUX_GPIO(drv_pins[i])) = v;
    }
    uint32_t d = REG32(SPI_MEM_DATE_REG(SPI0_BASE));
    d |= DATE_SPICLK_PAD_DRV_CTL_EN;
    d &= ~(3u << DATE_SMEM_SPICLK_DRV_S);
    d |= 3u << DATE_SMEM_SPICLK_DRV_S;
    d &= ~(3u << DATE_FMEM_SPICLK_DRV_S);
    d |= 3u << DATE_FMEM_SPICLK_DRV_S;
    REG32(SPI_MEM_DATE_REG(SPI0_BASE)) = d;
}

static void psram_cs_timing(void) {
    /* SPI_SMEM_AC_REG(0): setup/hold 3 cycles, hold delay 2 (IDF
     * s_set_psram_cs_timing). */
    uint32_t v = REG32(SPI_MEM_SPI_SMEM_AC_REG(SPI0_BASE));
    v |= SMEM_AC_CS_SETUP | SMEM_AC_CS_HOLD;
    v &= ~(0x1fu << SMEM_AC_CS_SETUP_TIME_S);
    v |= (uint32_t)CS_SETUP_TIME << SMEM_AC_CS_SETUP_TIME_S;
    v &= ~(0x1fu << SMEM_AC_CS_HOLD_TIME_S);
    v |= (uint32_t)CS_HOLD_TIME << SMEM_AC_CS_HOLD_TIME_S;
    v &= ~(0x3fu << SMEM_AC_CS_HOLD_DELAY_S);
    v |= (uint32_t)CS_HOLD_DELAY << SMEM_AC_CS_HOLD_DELAY_S;
    REG32(SPI_MEM_SPI_SMEM_AC_REG(SPI0_BASE)) = v;
}

static void psram_ecc_off(void) {
    /* ECC is not enabled: clear the ACE0 attribute bit (IDF
     * s_configure_psram_ecc). */
    REG32(SYSCON_SRAM_ACE0_ATTR_REG) &= ~SYSCON_ACE0_ECC_EN;
}

static int psram_check_connected(int spi_num) {
    uint32_t ref = PSRAM_REF_DATA;
    uint32_t got = 0;
    ROM_OPIFLASH_EXEC_CMD(spi_num, ROM_SPIFLASH_OPI_DTR_MODE,
                          OPI_PSRAM_SYNC_WRITE, CMD_BITLEN,
                          0, ADDR_BITLEN, WR_DUMMY_BITS,
                          (uint8_t *)&ref, 32,
                          NULL, 0,
                          2u, 0);
    ROM_OPIFLASH_EXEC_CMD(spi_num, ROM_SPIFLASH_OPI_DTR_MODE,
                          OPI_PSRAM_SYNC_READ, CMD_BITLEN,
                          0, ADDR_BITLEN, RD_DUMMY_BITS,
                          NULL, 0,
                          (uint8_t *)&got, 32,
                          2u, 0);
    return got == ref;
}

static uint32_t psram_detect_size(void) {
    uint16_t mr2 = 0;
    psram_reg_read(1, 0x2, &mr2);
    psram_log_hex("[psram] mr2=", mr2);
    switch (mr2 & 0x7u) {
    case 0x1: return 4u * 1024u * 1024u;
    case 0x3: return 8u * 1024u * 1024u;
    case 0x5: return 16u * 1024u * 1024u;
    case 0x7: return 32u * 1024u * 1024u;
    case 0x6: return 64u * 1024u * 1024u;
    default:  return 0;
    }
}

static void psram_config_spi_phases(void) {
    /* IDF s_config_psram_spi_phases: cache-path OPI DDR commands 0x8080
     * (write) / 0x0000 (read), 32-bit address, octal, variable dummy. */
    uint32_t sctrl = REG32(SPI_MEM_CACHE_SCTRL_REG(SPI0_BASE));
    sctrl |= SCTRL_USR_WCMD | SCTRL_USR_RCMD | SCTRL_USR_SCMD_4BYTE |
             SCTRL_USR_WR_SRAM_DUMMY | SCTRL_USR_RD_SRAM_DUMMY | SCTRL_SRAM_OCT;
    sctrl &= ~(0x3fu << SCTRL_ADDR_BITLEN_S);
    sctrl |= 31u << SCTRL_ADDR_BITLEN_S;
    sctrl &= ~(0x3fu << SCTRL_RDUMMY_S);
    sctrl |= (uint32_t)(RD_DUMMY_BITS - 1) << SCTRL_RDUMMY_S;
    sctrl &= ~(0x3fu << SCTRL_WDUMMY_S);
    sctrl |= (uint32_t)(WR_DUMMY_BITS - 1) << SCTRL_WDUMMY_S;
    REG32(SPI_MEM_CACHE_SCTRL_REG(SPI0_BASE)) = sctrl;

    uint32_t drd = REG32(SPI_MEM_SRAM_DRD_CMD_REG(SPI0_BASE));
    drd &= ~(0x3fu << SCTRL_CMD_BITLEN_S);
    drd &= ~(0xffffu << SCTRL_CMD_VALUE_S);
    drd |= (uint32_t)(CMD_BITLEN - 1) << SCTRL_CMD_BITLEN_S;
    drd |= OPI_PSRAM_SYNC_READ;
    REG32(SPI_MEM_SRAM_DRD_CMD_REG(SPI0_BASE)) = drd;

    uint32_t dwr = REG32(SPI_MEM_SRAM_DWR_CMD_REG(SPI0_BASE));
    dwr &= ~(0x3fu << SCTRL_CMD_BITLEN_S);
    dwr &= ~(0xffffu << SCTRL_CMD_VALUE_S);
    dwr |= (uint32_t)(CMD_BITLEN - 1) << SCTRL_CMD_BITLEN_S;
    dwr |= OPI_PSRAM_SYNC_WRITE;
    REG32(SPI_MEM_SRAM_DWR_CMD_REG(SPI0_BASE)) = dwr;

    uint32_t cmd = REG32(SPI_MEM_SRAM_CMD_REG(SPI0_BASE));
    cmd |= SRAM_CMD_SDIN_OCT | SRAM_CMD_SDOUT_OCT | SRAM_CMD_SADDR_OCT |
           SRAM_CMD_SCMD_OCT | SRAM_CMD_SDUMMY_OUT;
    REG32(SPI_MEM_SRAM_CMD_REG(SPI0_BASE)) = cmd;

    uint32_t ddr = REG32(SPI_MEM_SPI_SMEM_DDR_REG(SPI0_BASE));
    ddr &= ~(SMEM_RDAT_SWP | SMEM_WDAT_SWP);
    ddr |= SMEM_VAR_DUMMY | SMEM_DDR_EN;
    REG32(SPI_MEM_SPI_SMEM_DDR_REG(SPI0_BASE)) = ddr;
}

static int psram_bringup(void) {
    psram_pads_init();
    psram_cs_timing();
    psram_ecc_off();

    /* Low speed for the chip register commands. */
    psram_set_clocks(4, 4); /* 80 MHz core -> 20 MHz flash and PSRAM */

    /* SPI1 variable dummy + no DTR data swap (IDF esp_psram_impl_enable). */
    REG32(SPI_MEM_DDR_REG(SPI1_BASE)) |= FMEM_VAR_DUMMY;
    ROM_SPI_SET_DTR_SWAP_MODE(1, 0, 0);

    /* MR0: fixed latency, read latency 2, drive strength 0. */
    uint16_t mr0 = 0;
    psram_reg_read(1, 0x0, &mr0);
    mr0 &= ~(MR0_DRIVE_STR(3) | MR0_READ_LATENCY(7) | MR0_LT);
    mr0 |= MR0_LT | MR0_READ_LATENCY(2) | MR0_DRIVE_STR(0);
    psram_reg_write(1, 0x0, mr0);

    if (!psram_check_connected(1)) {
        psram_log("[psram] not connected\n");
        return 0;
    }

    uint32_t size = psram_detect_size();
    if (size == 0) {
        psram_log("[psram] unknown density\n");
        return 0;
    }

    /* High speed: flash back to 80 MHz, PSRAM at 40 MHz (core 80 / 2).
     * No timing tuning is needed at 40 MHz in octal DDR mode. */
    psram_set_clocks(1, 2);

    psram_config_spi_phases();
    return (int)(size / MMU_PAGE_SIZE);
}

/* ------------------------------------------------------------- GC hook pair */

extern uint32_t _psram_mmu_index;

static int s_psram_state; /* 0 = uninitialized, 1 = ok, -1 = failed */
static uintptr_t s_psram_start, s_psram_end;

static void psram_init_once(void) {
    if (s_psram_state != 0) {
        return;
    }
    int pages = psram_bringup();
    if (pages <= 0) {
        s_psram_state = -1;
        return;
    }
    uint32_t idx = (uint32_t)(uintptr_t)&_psram_mmu_index;
    if (idx + (uint32_t)pages > 512u) {
        psram_log("[psram] no MMU entries\n");
        s_psram_state = -1;
        return;
    }
    /* Map physical page p to the first free MMU entries; the virtual window
     * is the DROM window: 0x3C000000 + index * 64 KiB. */
    volatile uint32_t *table = (volatile uint32_t *)(uintptr_t)MMU_TABLE_ADDR;
    for (uint32_t p = 0; p < (uint32_t)pages; p++) {
        table[idx + p] = p | MMU_ACCESS_SPIRAM;
    }
    ROM_CACHE_WB_ALL();
    ROM_CACHE_INV_DCACHE_ALL();
    s_psram_start = 0x3C000000u + idx * MMU_PAGE_SIZE;
    s_psram_end = s_psram_start + (uintptr_t)pages * MMU_PAGE_SIZE;
    s_psram_state = 1;
    psram_log_hex("[psram] pages=", (uint32_t)pages);
    psram_log_hex("[psram] vaddr=", (uint32_t)s_psram_start);
}

uintptr_t llgo_psram_heap_start(void) {
    psram_init_once();
    return s_psram_start;
}

uintptr_t llgo_psram_heap_end(void) {
    psram_init_once();
    return s_psram_end;
}
