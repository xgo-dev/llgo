//go:build llgo && baremetal && esp32c3

#if defined(__riscv)

/* Read the SPI flash JEDEC ID with the RDID (0x9F) command, ESP32-C3.
 *
 * Same SPI_MEM user transaction as chipinfo_esp32s3.c (see that file for
 * the phase/register walk-through and the IDF v6.1.1 references); the C3
 * differences are the register addresses below.
 *
 * Registers (soc/esp32c3/register/soc/reg_base.h:21 and
 * soc/esp32c3/register/soc/spi_mem_reg.h):
 *   SPIMEM1 = SPI1 flash host at DR_REG_SPI1_BASE 0x60002000 (the same
 *   offsets as the S3: CMD +0x00, CTRL +0x08, USER +0x18, USER1 +0x1c,
 *   USER2 +0x20, MOSI_DLEN +0x24, MISO_DLEN +0x28, W0 +0x58).
 *   The C3 CTRL has no OCT mode bits; the rest of the read-mode mask is
 *   identical (FREAD_QIO 24, FREAD_DIO 23, FREAD_QUAD 20, FREAD_DUAL 14,
 *   FASTRD_MODE 13, FCMD_QUAD 8, FCMD_DUAL 7).
 *
 * The C3 ROM exposes one Cache_Suspend/Cache_Resume pair covering both
 * caches (components/esp_rom/esp32c3/ld/esp32c3.rom.ld:
 * Cache_Suspend 0x40000524, Cache_Resume 0x40000528), and the RISC-V
 * interrupt enable bit in mstatus is masked around the transaction the way
 * the pkg/esp/internal/flash C3 wrapper does.
 */
#include <stdint.h>
#include <stddef.h>

typedef uint32_t (*rom_cache_suspend_fn)(void);
typedef void (*rom_cache_resume_fn)(uint32_t autoload);
#define ROM_CACHE_SUSPEND ((rom_cache_suspend_fn)0x40000524u)
#define ROM_CACHE_RESUME  ((rom_cache_resume_fn)0x40000528u)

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

/* FREAD_QIO (24), FREAD_DIO (23), FREAD_QUAD (20), FREAD_DUAL (14),
 * FASTRD_MODE (13), FCMD_QUAD (8), FCMD_DUAL (7). */
#define CI_CTRL_MODE_MASK                                                       \
    ((1u << 24) | (1u << 23) | (1u << 20) | (1u << 14) | (1u << 13) |           \
     (1u << 8) | (1u << 7))

#define CI_CMD_USR (1u << 18) /* SPI_MEM_USR */
#define CI_POLL_LIMIT 100000u

#define CI_IRAM __attribute__((noinline, section(".iram1.flash")))

static inline uint32_t ci_irq_save(void) {
    uint32_t mstatus;
    __asm__ volatile("csrrci %0, mstatus, 8" : "=r"(mstatus) :: "memory");
    return mstatus;
}

static inline void ci_irq_restore(uint32_t mstatus) {
    if (mstatus & 8u) {
        __asm__ volatile("csrsi mstatus, 8" ::: "memory");
    }
}

/* Returns 0 and the W0 word in *out, or -1 (host never went idle) / -2
 * (command never completed). */
CI_IRAM static int32_t ci_rdid_iram(uint32_t *out) {
    uint32_t irq = ci_irq_save();
    uint32_t al = ROM_CACHE_SUSPEND();
    uint32_t i;
    int32_t rc = 0;

    for (i = 0; i < CI_POLL_LIMIT && CI_CMD != 0; i++) {
    }
    if (CI_CMD != 0) {
        rc = -1;
    } else {
        uint32_t save_ctrl = CI_CTRL, save_user = CI_USER,
                 save_user1 = CI_USER1, save_user2 = CI_USER2,
                 save_mosi = CI_MOSI_DLEN, save_miso = CI_MISO_DLEN;
        CI_CTRL = save_ctrl & ~CI_CTRL_MODE_MASK;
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
    }

    ROM_CACHE_RESUME(al);
    ci_irq_restore(irq);
    return rc;
}

int32_t llgo_chipinfo_flash_id_esp32c3(uint32_t *out) {
    if (out == NULL) {
        return -1;
    }
    return ci_rdid_iram(out);
}

#endif
