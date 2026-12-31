//go:build llgo && baremetal && esp32s3

#if defined(__XTENSA__)

/* Read the SPI flash JEDEC ID with the RDID (0x9F) command, ESP32-S3.
 *
 * This is the SPI_MEM user transaction IDF's flash HAL builds for
 * spi_flash_hal_common_command (esp_hal_mspi/spi_flash_hal_common.inc:178):
 * only the command phase (8 bits, 0x9F) and the MISO phase (24 bits) are
 * enabled, the controller drops the three received bytes into the W0 data
 * buffer (first byte in the low byte) and the host clears SPI_MEM_USR when
 * the transaction ends.
 *
 * Registers (soc/esp32s3/include/soc/reg_base.h:7 and
 * soc/esp32s3/register/soc/spi_mem_reg.h):
 *   SPIMEM1 = SPI1 flash host at DR_REG_SPI1_BASE 0x60002000
 *   +0x00 CMD, +0x08 CTRL, +0x18 USER, +0x1c USER1, +0x20 USER2,
 *   +0x24 MOSI_DLEN, +0x28 MISO_DLEN, +0x58 W0, +0xe0 DDR.
 *   CMD.USR = BIT(18); USER.USR_COMMAND = BIT(31), USER.USR_MISO = BIT(28);
 *   USER2.USR_COMMAND_BITLEN = [31:28], USER2.USR_COMMAND_VALUE = [15:0];
 *   MISO_DLEN.USR_MISO_DBITLEN = [9:0]; CTRL mode bits in CTRL_MODE_MASK.
 *
 * The flash is memory-mapped through the same pins (cache controller SPI0),
 * so the whole transaction runs with both caches suspended - exactly like
 * the ROM spiflash primitives in pkg/esp/internal/flash - and every
 * instruction between the suspend and the resume executes from IRAM
 * (.iram.flash). The CTRL read-mode bits are parked in single-line
 * slow-read mode for the command (0x9F is a 1-line command) and restored
 * afterwards, so the cache controller's read mode is untouched.
 *
 * ROM entry points from components/esp_rom/esp32s3/ld/esp32s3.rom.ld
 * (Cache_Suspend_ICache 0x4000189c, Cache_Resume_ICache 0x400018a8,
 * Cache_Suspend_DCache 0x400018b4, Cache_Resume_DCache 0x400018c0).
 */
#include <stdint.h>
#include <stddef.h>

typedef uint32_t (*rom_cache_suspend_fn)(void);
typedef void (*rom_cache_resume_fn)(uint32_t autoload);
#define ROM_CACHE_SUSPEND_ICACHE ((rom_cache_suspend_fn)0x4000189cu)
#define ROM_CACHE_RESUME_ICACHE  ((rom_cache_resume_fn)0x400018a8u)
#define ROM_CACHE_SUSPEND_DCACHE ((rom_cache_suspend_fn)0x400018b4u)
#define ROM_CACHE_RESUME_DCACHE  ((rom_cache_resume_fn)0x400018c0u)

#define CI_SPI1_BASE 0x60002000u
#define CI_REG(off)  (*(volatile uint32_t *)(CI_SPI1_BASE + (off)))
#define CI_CMD       CI_REG(0x00u)
#define CI_CTRL      CI_REG(0x08u)
#define CI_USER      CI_REG(0x18u)
#define CI_USER1     CI_REG(0x1cu)
#define CI_USER2     CI_REG(0x20u)
#define CI_MOSI_DLEN CI_REG(0x24u)
#define CI_MISO_DLEN CI_REG(0x28u)
#define CI_W0        CI_REG(0x58u)
#define CI_DDR       CI_REG(0xe0u)

/* Clear the read-mode configuration: FREAD_QIO (24), FREAD_DIO (23),
 * FREAD_QUAD (20), FREAD_DUAL (14), FASTRD_MODE (13), FCMD_OCT (9),
 * FCMD_QUAD (8), FCMD_DUAL (7), FADDR_OCT (6), FDIN_OCT (5), FDOUT_OCT (4). */
#define CI_CTRL_MODE_MASK                                                       \
    ((1u << 24) | (1u << 23) | (1u << 20) | (1u << 14) | (1u << 13) |           \
     (1u << 9) | (1u << 8) | (1u << 7) | (1u << 6) | (1u << 5) | (1u << 4))

#define CI_CMD_USR (1u << 18) /* SPI_MEM_USR */
#define CI_POLL_LIMIT 100000u

#define CI_IRAM __attribute__((noinline, section(".iram.flash")))

/* Returns 0 and the W0 word in *out, or -1 (host never went idle) / -2
 * (command never completed). */
CI_IRAM static int32_t ci_rdid_iram(uint32_t *out) {
    uint32_t ia = ROM_CACHE_SUSPEND_ICACHE();
    uint32_t da = ROM_CACHE_SUSPEND_DCACHE();
    uint32_t i;
    int32_t rc = 0;

    for (i = 0; i < CI_POLL_LIMIT && CI_CMD != 0; i++) {
    }
    if (CI_CMD != 0) {
        rc = -1;
    } else {
        uint32_t save_ctrl = CI_CTRL, save_user = CI_USER,
                 save_user1 = CI_USER1, save_user2 = CI_USER2,
                 save_mosi = CI_MOSI_DLEN, save_miso = CI_MISO_DLEN,
                 save_ddr = CI_DDR;
        CI_CTRL = save_ctrl & ~CI_CTRL_MODE_MASK;
        CI_DDR = save_ddr & ~1u; /* SPI_MEM_SPI_FMEM_DDR_EN: SDR */
        CI_USER = (1u << 31) | (1u << 28); /* USR_COMMAND | USR_MISO */
        CI_USER1 = 0;                      /* no address, no dummy phase */
        CI_USER2 = ((8u - 1u) << 28) | 0x9Fu;
        CI_MOSI_DLEN = 0;
        CI_MISO_DLEN = 24u - 1u; /* three bytes */
        CI_CMD |= CI_CMD_USR;
        for (i = 0; i < CI_POLL_LIMIT && CI_CMD != 0; i++) {
        }
        if (CI_CMD != 0) {
            rc = -2;
        } else {
            *out = CI_W0;
        }
        CI_CTRL = save_ctrl;
        CI_USER = save_user;
        CI_USER1 = save_user1;
        CI_USER2 = save_user2;
        CI_MOSI_DLEN = save_mosi;
        CI_MISO_DLEN = save_miso;
        CI_DDR = save_ddr;
    }

    ROM_CACHE_RESUME_ICACHE(ia);
    ROM_CACHE_RESUME_DCACHE(da);
    return rc;
}

int32_t llgo_chipinfo_flash_id_esp32s3(uint32_t *out) {
    if (out == NULL) {
        return -1;
    }
    return ci_rdid_iram(out);
}

#endif
