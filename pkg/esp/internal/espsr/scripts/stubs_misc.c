/* Misc stubs for the bare-metal wake-word link.
 *
 * Each symbol here is a dead path on this firmware:
 *   - __bufio_*: picolibc's stdio buffer layer. libidf_libc's picolibc_init
 *     carries the __stdout object, whose buffer ops need the picolibc
 *     implementation archive that this link intentionally does not carry -
 *     engine logs route through the esp_log shim, not stdio.
 *   - emit_model_info: the esp-sr model-info debug dump, only reached from
 *     tooling paths.
 * Every stub halts loudly (ebreak) instead of pretending to work.
 *
 * The dl_matrix*_copy_to_psram_spiffs family is NOT stubbed here: the wakenet
 * engine resolves tensor data from the mapped "model" partition through them
 * (libhufzip.a carries the real implementation), so a strong stub in this
 * archive would win the link and halt the engine's create path.
 */
#include <stdint.h>
#include <stddef.h>

static void stub_halt(void) {
#if defined(__riscv)
    __asm__ volatile ("ebreak");
#else
    __builtin_trap();
#endif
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
 * query. The s31 PSRAM window lives at 0x50000000..0x51000000
 * (targets/esp32s31-f-flash.memory.ld); the s3 maps PSRAM inside the DROM
 * window, starting at the MMU entry after the flash windows
 * (targets/esp32s3-psram.memory.ld). */
#if !defined(__riscv)
extern uint32_t _psram_mmu_index __attribute__((weak));
#endif
int esp_ptr_external_ram(const void *p) {
    uintptr_t a = (uintptr_t)p;
#if defined(__riscv)
    return a >= 0x50000000u && a < 0x51000000u;
#else
    uintptr_t idx = (uintptr_t)&_psram_mmu_index;
    if (idx == 0) {
        return 0;
    }
    return a >= 0x3C000000u + idx * 0x10000u && a < 0x3D000000u;
#endif
}

/* psa_* must NOT be stubbed here: TF-PSA-Crypto (libmbedtls_llgo.a)
 * provides the real implementations, and the TLS handshake needs
 * psa_import_key for certificate keys. A strong stub in this archive
 * would win the link resolution and halt the handshake. */

/* ---- AES-128 CTR for esp-sr's encrypted model data ----
 *
 * create_sr_fbs_model() derives a 128-bit key from the model header, then
 * decrypts the flatbuffer with esp_aes_* (CTR mode) before parsing it. The
 * esp32s3 wn10 model files ship encrypted, so these four calls are live.
 * Software AES-128: the block cipher is the FIPS-197 one, CTR needs the
 * forward direction only, and one AES-128 key schedule is cached across the
 * blocks of a stream (the engine runs serialized). */
typedef struct {
    uint8_t key_bytes;
    volatile uint8_t key_in_hardware;
    uint8_t key[32];
} esp_aes_context;

static const uint8_t aes_sbox[256] = {
    0x63, 0x7c, 0x77, 0x7b, 0xf2, 0x6b, 0x6f, 0xc5, 0x30, 0x01, 0x67, 0x2b, 0xfe, 0xd7, 0xab, 0x76,
    0xca, 0x82, 0xc9, 0x7d, 0xfa, 0x59, 0x47, 0xf0, 0xad, 0xd4, 0xa2, 0xaf, 0x9c, 0xa4, 0x72, 0xc0,
    0xb7, 0xfd, 0x93, 0x26, 0x36, 0x3f, 0xf7, 0xcc, 0x34, 0xa5, 0xe5, 0xf1, 0x71, 0xd8, 0x31, 0x15,
    0x04, 0xc7, 0x23, 0xc3, 0x18, 0x96, 0x05, 0x9a, 0x07, 0x12, 0x80, 0xe2, 0xeb, 0x27, 0xb2, 0x75,
    0x09, 0x83, 0x2c, 0x1a, 0x1b, 0x6e, 0x5a, 0xa0, 0x52, 0x3b, 0xd6, 0xb3, 0x29, 0xe3, 0x2f, 0x84,
    0x53, 0xd1, 0x00, 0xed, 0x20, 0xfc, 0xb1, 0x5b, 0x6a, 0xcb, 0xbe, 0x39, 0x4a, 0x4c, 0x58, 0xcf,
    0xd0, 0xef, 0xaa, 0xfb, 0x43, 0x4d, 0x33, 0x85, 0x45, 0xf9, 0x02, 0x7f, 0x50, 0x3c, 0x9f, 0xa8,
    0x51, 0xa3, 0x40, 0x8f, 0x92, 0x9d, 0x38, 0xf5, 0xbc, 0xb6, 0xda, 0x21, 0x10, 0xff, 0xf3, 0xd2,
    0xcd, 0x0c, 0x13, 0xec, 0x5f, 0x97, 0x44, 0x17, 0xc4, 0xa7, 0x7e, 0x3d, 0x64, 0x5d, 0x19, 0x73,
    0x60, 0x81, 0x4f, 0xdc, 0x22, 0x2a, 0x90, 0x88, 0x46, 0xee, 0xb8, 0x14, 0xde, 0x5e, 0x0b, 0xdb,
    0xe0, 0x32, 0x3a, 0x0a, 0x49, 0x06, 0x24, 0x5c, 0xc2, 0xd3, 0xac, 0x62, 0x91, 0x95, 0xe4, 0x79,
    0xe7, 0xc8, 0x37, 0x6d, 0x8d, 0xd5, 0x4e, 0xa9, 0x6c, 0x56, 0xf4, 0xea, 0x65, 0x7a, 0xae, 0x08,
    0xba, 0x78, 0x25, 0x2e, 0x1c, 0xa6, 0xb4, 0xc6, 0xe8, 0xdd, 0x74, 0x1f, 0x4b, 0xbd, 0x8b, 0x8a,
    0x70, 0x3e, 0xb5, 0x66, 0x48, 0x03, 0xf6, 0x0e, 0x61, 0x35, 0x57, 0xb9, 0x86, 0xc1, 0x1d, 0x9e,
    0xe1, 0xf8, 0x98, 0x11, 0x69, 0xd9, 0x8e, 0x94, 0x9b, 0x1e, 0x87, 0xe9, 0xce, 0x55, 0x28, 0xdf,
    0x8c, 0xa1, 0x89, 0x0d, 0xbf, 0xe6, 0x42, 0x68, 0x41, 0x99, 0x2d, 0x0f, 0xb0, 0x54, 0xbb, 0x16,
};

static uint8_t aes_rk[176];
static uint8_t aes_rk_key[16];
static int aes_rk_valid;

static uint8_t aes_xtime(uint8_t x) {
    return (uint8_t)((x << 1) ^ ((x & 0x80u) ? 0x1bu : 0u));
}

static void aes128_expand_key(const uint8_t key[16]) {
    static const uint8_t rcon[10] = {0x01, 0x02, 0x04, 0x08, 0x10, 0x20, 0x40, 0x80, 0x1b, 0x36};
    for (int i = 0; i < 16; i++) {
        aes_rk[i] = key[i];
    }
    for (int i = 16; i < 176; i += 4) {
        uint8_t t[4];
        for (int j = 0; j < 4; j++) {
            t[j] = aes_rk[i - 4 + j];
        }
        if (i % 16 == 0) {
            uint8_t tmp = t[0];
            t[0] = (uint8_t)(aes_sbox[t[1]] ^ rcon[i / 16 - 1]);
            t[1] = aes_sbox[t[2]];
            t[2] = aes_sbox[t[3]];
            t[3] = aes_sbox[tmp];
        }
        for (int j = 0; j < 4; j++) {
            aes_rk[i + j] = (uint8_t)(aes_rk[i - 16 + j] ^ t[j]);
        }
    }
}

static void aes128_encrypt_block(const uint8_t in[16], uint8_t out[16]) {
    uint8_t s[16];
    for (int i = 0; i < 16; i++) {
        s[i] = (uint8_t)(in[i] ^ aes_rk[i]);
    }
    for (int round = 1; round <= 10; round++) {
        for (int i = 0; i < 16; i++) {
            s[i] = aes_sbox[s[i]];
        }
        uint8_t t;
        t = s[1]; s[1] = s[5]; s[5] = s[9]; s[9] = s[13]; s[13] = t;
        t = s[2]; s[2] = s[10]; s[10] = t;
        t = s[6]; s[6] = s[14]; s[14] = t;
        t = s[15]; s[15] = s[11]; s[11] = s[7]; s[7] = s[3]; s[3] = t;
        if (round < 10) {
            for (int c = 0; c < 4; c++) {
                uint8_t *col = s + 4 * c;
                uint8_t a0 = col[0], a1 = col[1], a2 = col[2], a3 = col[3];
                uint8_t x = (uint8_t)(a0 ^ a1 ^ a2 ^ a3);
                col[0] = (uint8_t)(a0 ^ x ^ aes_xtime((uint8_t)(a0 ^ a1)));
                col[1] = (uint8_t)(a1 ^ x ^ aes_xtime((uint8_t)(a1 ^ a2)));
                col[2] = (uint8_t)(a2 ^ x ^ aes_xtime((uint8_t)(a2 ^ a3)));
                col[3] = (uint8_t)(a3 ^ x ^ aes_xtime((uint8_t)(a3 ^ a0)));
            }
        }
        for (int i = 0; i < 16; i++) {
            s[i] ^= aes_rk[16 * round + i];
        }
    }
    for (int i = 0; i < 16; i++) {
        out[i] = s[i];
    }
}

static void aes128_set_key_cached(const uint8_t key[16]) {
    int same = aes_rk_valid;
    for (int i = 0; i < 16 && same; i++) {
        if (aes_rk_key[i] != key[i]) {
            same = 0;
        }
    }
    if (same) {
        return;
    }
    for (int i = 0; i < 16; i++) {
        aes_rk_key[i] = key[i];
    }
    aes128_expand_key(key);
    aes_rk_valid = 1;
}

void esp_aes_init(esp_aes_context *ctx) {
    ctx->key_bytes = 0;
    ctx->key_in_hardware = 0;
    for (int i = 0; i < 32; i++) {
        ctx->key[i] = 0;
    }
}

void esp_aes_free(esp_aes_context *ctx) {
    (void)ctx;
}

int esp_aes_setkey(esp_aes_context *ctx, const unsigned char *key, unsigned int keybits) {
    if (keybits != 128) {
        return -0x0020;
    }
    ctx->key_bytes = 16;
    for (int i = 0; i < 16; i++) {
        ctx->key[i] = key[i];
    }
    return 0;
}

int esp_aes_crypt_ctr(esp_aes_context *ctx, size_t length, size_t *nc_off,
                      unsigned char nonce_counter[16], unsigned char stream_block[16],
                      const unsigned char *input, unsigned char *output) {
    size_t n = (nc_off != 0) ? *nc_off : 0;
    aes128_set_key_cached(ctx->key);
    while (length-- > 0) {
        if (n == 0) {
            aes128_encrypt_block(nonce_counter, stream_block);
            for (int i = 16; i > 0; i--) {
                if (++nonce_counter[i - 1] != 0) {
                    break;
                }
            }
        }
        *output++ = (unsigned char)(*input++ ^ stream_block[n]);
        n = (n + 1) & 15u;
    }
    if (nc_off != 0) {
        *nc_off = n;
    }
    return 0;
}

/* esp-sr model_path.c's esp_partition_mmap path: the bare-metal glue maps
 * the model window itself (llgo_wn_map_model) and calls srmodel_load
 * directly, so the partition-API variant never runs. */
void esp_partition_find_first(void) { stub_halt(); }
void esp_partition_mmap(void) { stub_halt(); }
void esp_partition_munmap(void) { stub_halt(); }
long spi_flash_mmap_get_free_pages(void) { stub_halt(); return 0; }
