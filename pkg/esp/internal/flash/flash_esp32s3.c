//go:build llgo && baremetal && esp32s3

#if defined(__XTENSA__)

/* Cache-safe SPI flash driver for ESP32-S3 (ROM spiflash primitives).
 *
 * All flash I/O runs from IRAM (section .iram.flash, whose literal pool
 * clang places in .iram.flash.literal right beside it) with ICache and
 * DCache suspended, so XIP code fetches and cached DROM reads cannot
 * collide with SPI0/SPI1 flash transactions. Caller buffers may live
 * anywhere (including flash .rodata): every write stages into a
 * 4-byte-aligned RAM chunk buffer BEFORE suspending the cache.
 *
 * ROM entry points are the esp_rom_spiflash_* / Cache_* functions from
 * components/esp_rom/esp32s3/ld/esp32s3.rom.ld: esp_rom_spiflash_* at
 * 0x400009fc..0x40000a2c and the cache controls at 0x400016d4..0x400018c0.
 */
#include <stdint.h>
#include <stddef.h>
#include <string.h>

typedef int (*rom_spiflash_erase_sector_fn)(uint32_t sector);
typedef int (*rom_spiflash_write_fn)(uint32_t dest_addr, const uint32_t *src, int32_t len);
typedef int (*rom_spiflash_read_fn)(uint32_t src_addr, uint32_t *dest, int32_t len);
typedef int (*rom_spiflash_unlock_fn)(void);
typedef int (*rom_spiflash_config_param_fn)(uint32_t device_id, uint32_t chip_size,
                                            uint32_t block_size, uint32_t sector_size,
                                            uint32_t page_size, uint32_t status_mask);
typedef uint32_t (*rom_cache_suspend_fn)(void);
typedef void (*rom_cache_resume_fn)(uint32_t autoload);
typedef void (*rom_cache_inv_all_fn)(void);

#define ROM_SPIFLASH_ERASE_SECTOR ((rom_spiflash_erase_sector_fn)0x400009fcu)
#define ROM_SPIFLASH_WRITE        ((rom_spiflash_write_fn)0x40000a14u)
#define ROM_SPIFLASH_READ         ((rom_spiflash_read_fn)0x40000a20u)
#define ROM_SPIFLASH_UNLOCK       ((rom_spiflash_unlock_fn)0x40000a2cu)
#define ROM_CACHE_SUSPEND_ICACHE  ((rom_cache_suspend_fn)0x4000189cu)
#define ROM_CACHE_RESUME_ICACHE   ((rom_cache_resume_fn)0x400018a8u)
#define ROM_CACHE_SUSPEND_DCACHE  ((rom_cache_suspend_fn)0x400018b4u)
#define ROM_CACHE_RESUME_DCACHE   ((rom_cache_resume_fn)0x400018c0u)
#define ROM_CACHE_INV_ICACHE_ALL  ((rom_cache_inv_all_fn)0x400016d4u)
#define ROM_CACHE_INV_DCACHE_ALL  ((rom_cache_inv_all_fn)0x400016e0u)
/* Dirty DCache lines must reach PSRAM before the post-flash invalidate; the
 * write path stages caller buffers through a cache-invalidating loop, so a
 * cached PSRAM/DRAM buffer would otherwise lose its last dirty lines. */
#define ROM_CACHE_WRITEBACK_ALL   ((rom_cache_inv_all_fn)0x400016f8u)
/* esp_rom_spiflash_config_param writes the six-word legacy chip-info struct
 * through the pointer at rom_spiflash_legacy_data (0x3fceffe4). The ROM
 * bootloader leaves chip_size at its 2 MiB default for a raw app image, so
 * raise it to at least 16 MiB (the S3 flash part) before any flash op;
 * otherwise ROM spiflash refuses addresses at or above the old size (for
 * example the 0x400000 model partition). */
#define ROM_SPIFLASH_LEGACY_DATA_PTR (*(volatile uint32_t *const)0x3fceffe4u)
#define ROM_SPIFLASH_CONFIG_PARAM ((rom_spiflash_config_param_fn)0x4004aeb4u)

/* Both the code and its literal pool must live in IRAM: cache is suspended
 * while the ROM call runs, so a literal fetch from flash would fault. */
#define FLASH_IRAM __attribute__((noinline, section(".iram.flash")))

static uint32_t s_chunk[64]; /* 256-byte 4B-aligned RAM staging buffer */
static uint8_t s_unlocked;

/* WiFi/BT interrupts run flash-resident code. Mask interrupts around the
 * cache-suspended ROM calls, just like the C3/S31 flash drivers; otherwise
 * an ISR fetched from IROM while ICache/DCache are suspended resets the
 * chip (observed during S3 OTA while WiFi is active). */
static inline __attribute__((always_inline)) uint32_t flash_irq_save(void) {
    uint32_t prev;
    __asm__ volatile("rsil %0, 15" : "=r"(prev) : : "memory");
    return prev;
}

static inline __attribute__((always_inline)) void flash_irq_restore(uint32_t prev) {
    __asm__ volatile("wsr.ps %0\n\trsync" :: "r"(prev) : "memory");
}

FLASH_IRAM static int32_t iram_read_aligned(uint32_t addr, uint32_t *dst, int32_t len) {
    uint32_t irq = flash_irq_save();
    uint32_t ia = ROM_CACHE_SUSPEND_ICACHE();
    uint32_t da = ROM_CACHE_SUSPEND_DCACHE();
    int rc = ROM_SPIFLASH_READ(addr, dst, len);
    ROM_CACHE_RESUME_ICACHE(ia);
    ROM_CACHE_RESUME_DCACHE(da);
    flash_irq_restore(irq);
    return (int32_t)rc;
}

FLASH_IRAM static int32_t iram_write_aligned(uint32_t addr, const uint32_t *src, int32_t len) {
    uint32_t irq = flash_irq_save();
    ROM_CACHE_WRITEBACK_ALL();
    uint32_t ia = ROM_CACHE_SUSPEND_ICACHE();
    uint32_t da = ROM_CACHE_SUSPEND_DCACHE();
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
    ROM_CACHE_INV_DCACHE_ALL();
    ROM_CACHE_INV_ICACHE_ALL();
    ROM_CACHE_RESUME_ICACHE(ia);
    ROM_CACHE_RESUME_DCACHE(da);
    flash_irq_restore(irq);
    return (int32_t)rc;
}

FLASH_IRAM static int32_t iram_erase_sector(uint32_t sector) {
    uint32_t irq = flash_irq_save();
    ROM_CACHE_WRITEBACK_ALL();
    uint32_t ia = ROM_CACHE_SUSPEND_ICACHE();
    uint32_t da = ROM_CACHE_SUSPEND_DCACHE();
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
    ROM_CACHE_INV_DCACHE_ALL();
    ROM_CACHE_INV_ICACHE_ALL();
    ROM_CACHE_RESUME_ICACHE(ia);
    ROM_CACHE_RESUME_DCACHE(da);
    flash_irq_restore(irq);
    return (int32_t)rc;
}

static uint8_t s_chip_configured;

static void flash_configure_chip(void) {
    if (s_chip_configured) {
        return;
    }
    uint32_t data = ROM_SPIFLASH_LEGACY_DATA_PTR;
    uint32_t device_id = *(volatile uint32_t *)data;
    uint32_t chip_size = *(volatile uint32_t *)(data + 4u);
    if (chip_size < 16u << 20) {
        chip_size = 16u << 20;
    }
    ROM_SPIFLASH_CONFIG_PARAM(device_id, chip_size, 64u << 10, 4u << 10, 256u, 0xFFFFu);
    s_chip_configured = 1;
}

int32_t llgo_esp_flash_read_esp32s3(uint32_t offset, void *dst, uint32_t len) {
    flash_configure_chip();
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

int32_t llgo_esp_flash_write_esp32s3(uint32_t offset, const void *src, uint32_t len) {
    flash_configure_chip();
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

int32_t llgo_esp_flash_erase_sector_esp32s3(uint32_t sector) {
    flash_configure_chip();
    return iram_erase_sector(sector);
}

#endif /* defined(__XTENSA__) */
