/* Misc stubs for the bare-metal wake-word link.
 *
 * Each symbol here is a dead path on this firmware:
 *   - __bufio_*: picolibc's stdio buffer layer. libidf_libc's picolibc_init
 *     carries the __stdout object, whose buffer ops need the picolibc
 *     implementation archive that this link intentionally does not carry -
 *     engine logs route through the esp_log shim, not stdio.
 *   - dl_*_copy_to_psram_spiffs: dl's SPIFFS model-storage path; models on
 *     this firmware come from the mapped "model" partition, never SPIFFS.
 *   - emit_model_info: the esp-sr model-info debug dump, only reached from
 *     tooling paths.
 * Every stub halts loudly (ebreak) instead of pretending to work.
 */
#include <stdint.h>

static void stub_halt(void) {
    __asm__ volatile ("ebreak");
    for (;;) {}
}

/* picolibc stdio buffer ops (referenced by libidf_libc's __stdout). */
long __bufio_get(void *p) { (void)p; stub_halt(); return 0; }
long __bufio_put(void *p, unsigned char c) { (void)p; (void)c; stub_halt(); return 0; }
long __bufio_seek(void *p, long off, int whence) { (void)p; (void)off; (void)whence; stub_halt(); return 0; }
long __bufio_flush(void *p) { (void)p; stub_halt(); return 0; }
int __bufio_close(void *p) { (void)p; stub_halt(); return 0; }
int __bufio_setvbuf(void *p, char *buf, int mode, long size) {
    (void)p; (void)buf; (void)mode; (void)size;
    stub_halt();
    return 0;
}

/* dl's SPIFFS model-storage paths (never used: the model partition is
 * memory-mapped in place). */
void dl_matrix_copy_to_psram_spiffs(void) { stub_halt(); }
void dl_matrixq_copy_to_psram_spiffs(void) { stub_halt(); }
void dl_matrixq8_copy_to_psram_spiffs(void) { stub_halt(); }

/* esp-sr model-info debug dump (tooling only). */
void emit_model_info(void) { stub_halt(); }

/* ---- live helpers the engine actually calls ---- */

/* GCC emits this for __builtin_isignaling-style FP classification on
 * riscv32; llgo's newlib does not carry it. */
int __issignalingf(float x) {
    union { float f; uint32_t u; } v;
    v.f = x;
    uint32_t biased = (v.u >> 23) & 0xFFu;
    return biased == 0xFFu && ((v.u >> 22) & 1u);
}

/* esp-dl and esp-sr route tensor placement through the IDF memory-utils
 * query; the s31 PSRAM window lives at 0x50000000..0x51000000
 * (targets/esp32s31-f-flash.memory.ld). */
int esp_ptr_external_ram(const void *p) {
    uintptr_t a = (uintptr_t)p;
    return a >= 0x50000000u && a < 0x51000000u;
}

/* fbs_loader's encrypted-model path (psa cipher). The board's models are
 * plaintext; the loader would only reach these on a corrupted/hand-crafted
 * model file. */
void psa_cipher_encrypt_setup(void) { stub_halt(); }
void psa_cipher_set_iv(void) { stub_halt(); }
void psa_cipher_update(void) { stub_halt(); }
void psa_import_key(void) { stub_halt(); }
void psa_reset_key_attributes(void) { stub_halt(); }

/* fbs_model's encrypted-model AES path (psa + esp_aes backends). The
 * board's models are plaintext; the loader would only reach these on a
 * corrupted or hand-crafted model file. */
void esp_aes_crypt_ctr(void) { stub_halt(); }
void esp_aes_free(void) { stub_halt(); }
void esp_aes_init(void) { stub_halt(); }
void esp_aes_setkey(void) { stub_halt(); }
void psa_cipher_finish(void) { stub_halt(); }
void psa_destroy_key(void) { stub_halt(); }

/* esp-sr model_path.c's esp_partition_mmap path: the bare-metal glue maps
 * the model window itself (llgo_wn_map_model) and calls srmodel_load
 * directly, so the partition-API variant never runs. */
void esp_partition_find_first(void) { stub_halt(); }
void esp_partition_mmap(void) { stub_halt(); }
void esp_partition_munmap(void) { stub_halt(); }
long spi_flash_mmap_get_free_pages(void) { stub_halt(); return 0; }
