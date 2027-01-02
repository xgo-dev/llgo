//go:build llgo && baremetal && esp32s3

#if defined(__XTENSA__)

/* Hardware entropy for the ESP32-S3 radio.
 *
 * The S3 RNG is a register-fed hardware generator (WDEV_RND_REG) that adds
 * entropy while WiFi/BT is enabled. Read it with a short spacing loop and
 * reject stuck values; callers without an error return abort rather than
 * fabricating random bytes.
 */
#include <stdint.h>
#include <stddef.h>
#include <string.h>

#define S3_WDEV_RND_REG 0x6003507Cu

static inline uint32_t s3_rnd_read(void) {
    return *(volatile uint32_t *)(uintptr_t)S3_WDEV_RND_REG;
}

/* The S3 WDEV RNG register is readable without an explicit RF ownership
 * gate, so readiness is reported as 1. The WiFi/BT bring-up enables the PHY
 * before STA/AP authentication; fill() rejects stuck all-zero/all-one words.
 * No strong llgo_baremetal_rand_fill exists here, so crypto/rand stays
 * fail-closed on S3. */
int espradio_entropy_ready(void) { return 1; }
void espradio_entropy_rf_enable(void) {}
void espradio_entropy_rf_disable(void) {}

int espradio_entropy_fill(void *buf, size_t len) {
    if (len == 0) return 0;
    if (buf == NULL) return -1;
    uint8_t *p = (uint8_t *)buf;
    while (len > 0) {
        uint32_t v = 0;
        for (int i = 0; i < 4; i++) {
            for (volatile int d = 0; d < 128; d++) {}
            v ^= s3_rnd_read();
        }
        if (v == 0u || v == 0xffffffffu) return -1;
        size_t n = len < 4 ? len : 4;
        memcpy(p, &v, n);
        p += n;
        len -= n;
    }
    return 0;
}

uint32_t espradio_entropy_u32(void) {
    uint32_t v = 0;
    if (espradio_entropy_fill(&v, sizeof(v)) != 0) {
        extern void __wrap_abort(void);
        __wrap_abort();
    }
    return v;
}

#endif /* __XTENSA__ */
