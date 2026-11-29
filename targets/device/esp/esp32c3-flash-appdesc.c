/* ESP-IDF application descriptor for the ESP32-C3 flash (XIP) target.
 *
 * The second-stage bootloader validates the app by reading the descriptor at
 * image offset 0x20 — the start of the first image segment. The linker script
 * places this array at the beginning of .rodata, and the image writer emits
 * .rodata as the first segment (its VMA sorts below the other windows), so
 * the bytes land exactly where the bootloader looks.
 *
 * mmu_page_size follows the vendor C3 app image (scan.bin of the esp32c3
 * wifi scan app: log2(64 KiB) = 16), as do the efuse block revision bounds
 * (0..199, the values the vendor build ships). spi_flash_mode matches the
 * image header the llgo writer emits (DIO).
 */

typedef struct {
    unsigned int magic_word;
    unsigned int secure_version;
    unsigned int reserv1[2];
    char version[32];
    char project_name[32];
    char time[16];
    char date[16];
    char idf_ver[32];
    unsigned char app_elf_sha256[32];
    unsigned short min_efuse_blk_rev_full;
    unsigned short max_efuse_blk_rev_full;
    unsigned char mmu_page_size;
    unsigned char spi_flash_mode;
    unsigned char reserv3[2];
    unsigned int reserv2[18];
} esp_app_desc_t;

__attribute__((section(".appdesc"), used, aligned(4)))
const esp_app_desc_t llgo_app_desc = {
    .magic_word = 0xABCD5432u,
    .version = "1.0.0",
    .project_name = "llgo",
    .time = "00:00:00",
    .date = "Jan  1 2025",
    .idf_ver = "llgo-baremetal",
    .min_efuse_blk_rev_full = 0,
    .max_efuse_blk_rev_full = 199,
    .mmu_page_size = 16, /* log2(64 KiB MMU pages), the vendor C3 default */
    .spi_flash_mode = 2, /* DIO, matching the image header */
};
