//go:build llgo && baremetal && esp32s31

#if defined(__riscv)

/* Cache-safe IRAM SPI flash driver for ESP32-S31 (ROM spiflash primitives). */
#include <stdint.h>
#include <stddef.h>
#include <string.h>

typedef int (*rom_spiflash_erase_sector_fn)(uint32_t sector);
typedef int (*rom_spiflash_write_fn)(uint32_t dest_addr, const uint32_t *src, int32_t len);
typedef int (*rom_spiflash_read_fn)(uint32_t src_addr, uint32_t *dest, int32_t len);
typedef int (*rom_spiflash_unlock_fn)(void);
typedef uint32_t (*rom_cache_suspend_fn)(void);
typedef void (*rom_cache_resume_fn)(uint32_t autoload);
typedef int (*rom_cache_inv_all_fn)(uint32_t map);

#define ROM_SPIFLASH_ERASE_SECTOR   ((rom_spiflash_erase_sector_fn)0x2f800160u)
#define ROM_SPIFLASH_WRITE          ((rom_spiflash_write_fn)0x2f800168u)
#define ROM_SPIFLASH_READ           ((rom_spiflash_read_fn)0x2f80016cu)
#define ROM_SPIFLASH_UNLOCK         ((rom_spiflash_unlock_fn)0x2f800170u)
#define ROM_CACHE_SUSPEND_ICACHE0   ((rom_cache_suspend_fn)0x2f800694u)
#define ROM_CACHE_RESUME_ICACHE0    ((rom_cache_resume_fn)0x2f800698u)
#define ROM_CACHE_SUSPEND_DCACHE    ((rom_cache_suspend_fn)0x2f8006b4u)
#define ROM_CACHE_RESUME_DCACHE     ((rom_cache_resume_fn)0x2f8006b8u)
#define ROM_CACHE_INV_ALL           ((rom_cache_inv_all_fn)0x2f8005f8u)
#define ROM_CACHE_WRITEBACK_ALL     ((rom_cache_inv_all_fn)0x2f800600u)
#define CACHE_MAP_IC0_DC            ((1u << 0) | (1u << 4))
#define CACHE_MAP_L1_DCACHE         (1u << 4)

/* The DCACHE covers the PSRAM chip with write-back semantics: an
 * invalidate-all that does not run after a writeback discards dirty PSRAM
 * lines and the PSRAM contents revert to stale data (measured on this
 * board: Cache_Invalidate_All alone lost a freshly-written pattern, while
 * writeback-then-invalidate preserved it). Suspend/resume alone preserves
 * dirty lines, so reads never need the invalidate. Cache_WriteBack_All
 * rejects any map outside the DCACHE bit (BIT4), so the writeback passes
 * CACHE_MAP_L1_DCACHE only - measured rc=1 for the combined IC0|DC map. */

#define FLASH_IRAM __attribute__((noinline, section(".iram1.flash")))

static uint32_t s_chunk[64]; /* 256-byte 4B-aligned RAM staging buffer */
static uint8_t s_unlocked;

static inline uint32_t flash_irq_save(void) {
    uint32_t mstatus;
    __asm__ volatile("csrrci %0, mstatus, 8" : "=r"(mstatus) :: "memory");
    return mstatus;
}

static inline void flash_irq_restore(uint32_t mstatus) {
    if (mstatus & 8u) {
        __asm__ volatile("csrsi mstatus, 8" ::: "memory");
    }
}

FLASH_IRAM static int32_t iram_read_aligned(uint32_t addr, uint32_t *dst, int32_t len) {
    uint32_t irq = flash_irq_save();
    ROM_CACHE_WRITEBACK_ALL(CACHE_MAP_L1_DCACHE);
    uint32_t i_al = ROM_CACHE_SUSPEND_ICACHE0();
    uint32_t d_al = ROM_CACHE_SUSPEND_DCACHE();
    int rc = ROM_SPIFLASH_READ(addr, dst, len);
    ROM_CACHE_RESUME_DCACHE(d_al);
    ROM_CACHE_RESUME_ICACHE0(i_al);
    flash_irq_restore(irq);
    return (int32_t)rc;
}

FLASH_IRAM static int32_t iram_write_aligned(uint32_t addr, const uint32_t *src, int32_t len) {
    uint32_t irq = flash_irq_save();
    ROM_CACHE_WRITEBACK_ALL(CACHE_MAP_L1_DCACHE);
    uint32_t i_al = ROM_CACHE_SUSPEND_ICACHE0();
    uint32_t d_al = ROM_CACHE_SUSPEND_DCACHE();
    int rc = 0;
    if (!s_unlocked) {
        rc = ROM_SPIFLASH_UNLOCK();
        if (rc == 0) {
            s_unlocked = 1;
        }
    }
    if (rc == 0) {
        rc = ROM_SPIFLASH_WRITE(addr, src, len);
    }
    ROM_CACHE_INV_ALL(CACHE_MAP_IC0_DC);
    ROM_CACHE_RESUME_DCACHE(d_al);
    ROM_CACHE_RESUME_ICACHE0(i_al);
    flash_irq_restore(irq);
    return (int32_t)rc;
}

FLASH_IRAM static int32_t iram_erase_sector(uint32_t sector) {
    uint32_t irq = flash_irq_save();
    ROM_CACHE_WRITEBACK_ALL(CACHE_MAP_L1_DCACHE);
    uint32_t i_al = ROM_CACHE_SUSPEND_ICACHE0();
    uint32_t d_al = ROM_CACHE_SUSPEND_DCACHE();
    int rc = 0;
    if (!s_unlocked) {
        rc = ROM_SPIFLASH_UNLOCK();
        if (rc == 0) {
            s_unlocked = 1;
        }
    }
    if (rc == 0) {
        rc = ROM_SPIFLASH_ERASE_SECTOR(sector);
    }
    ROM_CACHE_INV_ALL(CACHE_MAP_IC0_DC);
    ROM_CACHE_RESUME_DCACHE(d_al);
    ROM_CACHE_RESUME_ICACHE0(i_al);
    flash_irq_restore(irq);
    return (int32_t)rc;
}

int32_t llgo_esp_flash_read_esp32s31(uint32_t offset, void *dst, uint32_t len) {
    uint8_t *out = (uint8_t *)dst;
    while (len > 0) {
        uint32_t aligned = offset & ~3u;
        uint32_t lead = offset - aligned;
        uint32_t max_take = sizeof(s_chunk) - lead;
        uint32_t take = len < max_take ? len : max_take;
        uint32_t read_len = (lead + take + 3u) & ~3u;
        int32_t rc = iram_read_aligned(aligned, s_chunk, (int32_t)read_len);
        if (rc != 0) {
            return rc;
        }
        memcpy(out, ((const uint8_t *)s_chunk) + lead, take);
        offset += take;
        out += take;
        len -= take;
    }
    return 0;
}

int32_t llgo_esp_flash_write_esp32s31(uint32_t offset, const void *src, uint32_t len) {
    const uint8_t *in = (const uint8_t *)src;
    while (len > 0) {
        uint32_t aligned = offset & ~3u;
        uint32_t lead = offset - aligned;
        uint32_t max_take = sizeof(s_chunk) - lead;
        uint32_t take = len < max_take ? len : max_take;
        uint32_t write_len = (lead + take + 3u) & ~3u;
        if (lead != 0 || (lead + take) != write_len) {
            memset(s_chunk, 0xFF, write_len);
        }
        memcpy(((uint8_t *)s_chunk) + lead, in, take);
        int32_t rc = iram_write_aligned(aligned, s_chunk, (int32_t)write_len);
        if (rc != 0) {
            return rc;
        }
        offset += take;
        in += take;
        len -= take;
    }
    return 0;
}

int32_t llgo_esp_flash_erase_sector_esp32s31(uint32_t sector) {
    return iram_erase_sector(sector);
}

#endif /* defined(__riscv) */
