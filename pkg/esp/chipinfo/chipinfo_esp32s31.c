//go:build llgo && baremetal && esp32s31

#if defined(__riscv)

/* Read the SPI flash JEDEC ID with the RDID (0x9F) command, ESP32-S31.
 *
 * Same SPI_MEM user transaction as chipinfo_esp32s3.c (see that file for
 * the phase/register walk-through and the IDF v6.1.1 references); the S31
 * register block is the SPI1_MEM_C instance below.
 *
 * Registers (soc/esp32s31/register/soc/reg_base.h:51 and
 * soc/esp32s31/register/soc/spi1_mem_c_reg.h):
 *   SPIMEM1 = SPI1 flash host at DR_REG_FLASH_SPI1_BASE 0x20501000; the
 *   field offsets match the S3 (CMD +0x00, CTRL +0x08, USER +0x18,
 *   USER1 +0x1c, USER2 +0x20, MOSI_DLEN +0x24, MISO_DLEN +0x28, W0 +0x58,
 *   DDR +0xd4).
 *   CTRL read-mode mask: FREAD_QIO (24), FREAD_DIO (23), FREAD_QUAD (20),
 *   FREAD_DUAL (14), FASTRD_MODE (13), FCMD_OCT (9), FCMD_QUAD (8),
 *   FADDR_OCT (6), FDIN_OCT (5), FDOUT_OCT (4). The S31 CTRL has no
 *   FCMD_DUAL bit.
 *
 * Cache handling mirrors the S31 flash wrapper in pkg/esp/internal/flash:
 * mask the RISC-V mstatus interrupt bit, write back the PSRAM-side DCACHE
 * lines (the S31 DCACHE is write-back), suspend the ICACHE0 and DCACHE
 * caches around the transaction, then resume them in reverse order
 * (components/esp_rom/esp32s31/ld/esp32s31.rom.ld: Cache_Suspend_ICache0
 * 0x2f800694, Cache_Resume_ICache0 0x2f800698, Cache_Suspend_DCache
 * 0x2f8006b4, Cache_Resume_DCache 0x2f8006b8, Cache_WriteBack_All
 * 0x2f800600).
 */
#include <stdint.h>
#include <stddef.h>

typedef uint32_t (*rom_cache_suspend_fn)(void);
typedef void (*rom_cache_resume_fn)(uint32_t autoload);
typedef int (*rom_cache_wb_fn)(uint32_t map);
#define ROM_CACHE_WRITEBACK_ALL  ((rom_cache_wb_fn)0x2f800600u)
#define ROM_CACHE_SUSPEND_ICACHE0 ((rom_cache_suspend_fn)0x2f800694u)
#define ROM_CACHE_RESUME_ICACHE0  ((rom_cache_resume_fn)0x2f800698u)
#define ROM_CACHE_SUSPEND_DCACHE  ((rom_cache_suspend_fn)0x2f8006b4u)
#define ROM_CACHE_RESUME_DCACHE   ((rom_cache_resume_fn)0x2f8006b8u)
#define CI_CACHE_MAP_L1_DCACHE (1u << 4)

#define CI_SPI1_BASE 0x20501000u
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
 * FASTRD_MODE (13), FCMD_OCT (9), FCMD_QUAD (8), FADDR_OCT (6),
 * FDIN_OCT (5), FDOUT_OCT (4). */
#define CI_CTRL_MODE_MASK                                                       \
    ((1u << 24) | (1u << 23) | (1u << 20) | (1u << 14) | (1u << 13) |           \
     (1u << 9) | (1u << 8) | (1u << 6) | (1u << 5) | (1u << 4))

#define CI_CMD_USR (1u << 18) /* SPI_MEM_C_USR */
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
    ROM_CACHE_WRITEBACK_ALL(CI_CACHE_MAP_L1_DCACHE);
    uint32_t i_al = ROM_CACHE_SUSPEND_ICACHE0();
    uint32_t d_al = ROM_CACHE_SUSPEND_DCACHE();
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

    ROM_CACHE_RESUME_DCACHE(d_al);
    ROM_CACHE_RESUME_ICACHE0(i_al);
    ci_irq_restore(irq);
    return rc;
}

int32_t llgo_chipinfo_flash_id_esp32s31(uint32_t *out) {
    if (out == NULL) {
        return -1;
    }
    return ci_rdid_iram(out);
}

#endif
