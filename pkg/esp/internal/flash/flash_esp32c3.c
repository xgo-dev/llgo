//go:build llgo && baremetal && esp32c3

#if defined(__riscv)

/* Cache-safe IRAM SPI flash driver for ESP32-C3 (ROM spiflash primitives).
 *
 * All flash I/O runs from IRAM (.iram1.flash) with global interrupts masked
 * and ICache suspended so XIP code fetches cannot collide with SPI0/SPI1
 * flash transactions. Caller buffers may live anywhere (including flash
 * .rodata): every write stages into a 4-byte-aligned RAM chunk buffer BEFORE
 * suspending the cache.
 */
#include <stdint.h>
#include <stddef.h>
#include <string.h>

typedef int (*rom_spiflash_erase_sector_fn)(uint32_t sector);
typedef int (*rom_spiflash_write_fn)(uint32_t dest_addr, const uint32_t *src, int32_t len);
typedef int (*rom_spiflash_read_fn)(uint32_t src_addr, uint32_t *dest, int32_t len);
typedef int (*rom_spiflash_unlock_fn)(void);
typedef uint32_t (*rom_cache_suspend_fn)(void);
typedef void (*rom_cache_resume_fn)(uint32_t autoload);
typedef void (*rom_cache_inv_all_fn)(void);

#define ROM_SPIFLASH_ERASE_SECTOR ((rom_spiflash_erase_sector_fn)0x40000128u)
#define ROM_SPIFLASH_WRITE        ((rom_spiflash_write_fn)0x4000012cu)
#define ROM_SPIFLASH_READ         ((rom_spiflash_read_fn)0x40000130u)
#define ROM_SPIFLASH_UNLOCK       ((rom_spiflash_unlock_fn)0x40000140u)
#define ROM_CACHE_SUSPEND         ((rom_cache_suspend_fn)0x40000524u)
#define ROM_CACHE_RESUME          ((rom_cache_resume_fn)0x40000528u)
#define ROM_CACHE_INV_ALL         ((rom_cache_inv_all_fn)0x400004d8u)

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
    uint32_t al = ROM_CACHE_SUSPEND();
    int rc = ROM_SPIFLASH_READ(addr, dst, len);
    ROM_CACHE_RESUME(al);
    flash_irq_restore(irq);
    return (int32_t)rc;
}

FLASH_IRAM static int32_t iram_write_aligned(uint32_t addr, const uint32_t *src, int32_t len) {
    uint32_t irq = flash_irq_save();
    uint32_t al = ROM_CACHE_SUSPEND();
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
    ROM_CACHE_INV_ALL();
    ROM_CACHE_RESUME(al);
    flash_irq_restore(irq);
    return (int32_t)rc;
}

FLASH_IRAM static int32_t iram_erase_sector(uint32_t sector) {
    uint32_t irq = flash_irq_save();
    uint32_t al = ROM_CACHE_SUSPEND();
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
    ROM_CACHE_INV_ALL();
    ROM_CACHE_RESUME(al);
    flash_irq_restore(irq);
    return (int32_t)rc;
}

int32_t llgo_esp_flash_read_esp32c3(uint32_t offset, void *dst, uint32_t len) {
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

int32_t llgo_esp_flash_write_esp32c3(uint32_t offset, const void *src, uint32_t len) {
    const uint8_t *in = (const uint8_t *)src;
    while (len > 0) {
        uint32_t aligned = offset & ~3u;
        uint32_t lead = offset - aligned;
        uint32_t max_take = sizeof(s_chunk) - lead;
        uint32_t take = len < max_take ? len : max_take;
        uint32_t write_len = (lead + take + 3u) & ~3u;
        /* Preserve unaligned prefix/suffix bytes as 0xFF (NOR flash no-op). */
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

int32_t llgo_esp_flash_erase_sector_esp32c3(uint32_t sector) {
    return iram_erase_sector(sector);
}

#endif /* defined(__riscv) */
