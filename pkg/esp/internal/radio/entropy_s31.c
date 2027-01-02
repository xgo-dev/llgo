//go:build llgo && baremetal && esp32s31

#if defined(__riscv) && defined(ESPRADIO_S31)

/*
 * Trusted hardware entropy for the ESP32-S31 radio.
 *
 * The S31 has a dedicated LP TRNG block (TRNG base 0x20814000).  Unlike the
 * C3 RNG, it is not an RF-dependent ADC/SAR source: the IDF bootloader
 * enables it with trng_ll_enable() (bus clock, reset pulse, module clock,
 * sample enable, noise CRC enable) and reads TRNG_CRC_SYNC_DATA.  We follow
 * that sequence and space reads by 64 CPU cycles (>= 16 APB cycles, matching
 * hw_random.c's sampling-rate contract) before XORing several samples.
 *
 * Every C ABI entry that can feed authentication (esp_random, esp_fill_random,
 * OSI _rand/_random/_get_random) goes through espradio_entropy_fill here.
 * If the block does not produce plausible changing words we return -1; the
 * callers without an error return abort instead of substituting a PRNG.
 */

#include <stdint.h>
#include <stddef.h>
#include <string.h>

#define S31_LP_PERICLKRST_RNG_CTRL  0x2071003cu
#define S31_TRNG_CONF               0x20814000u
#define S31_TRNG_DATE               0x208140fcu
#define S31_TRNG_CRC_SYNC_DATA      0x20814048u

#define S31_LP_RNG_CLK_EN           (1u << 30)
#define S31_LP_RNG_RST_EN           (1u << 31)
#define S31_TRNG_CLK_EN             (1u << 28)
#define S31_TRNG_NOISE_CRC_EN       (1u << 30)
#define S31_TRNG_SAMPLE_EN          (1u << 31)

static volatile int s_trng_hw_enabled;
static volatile int s_trng_ready;
static uint32_t s_last_word;
static volatile unsigned int s_trng_lock;

/* Serialize the shared TRNG state (s_last_word, enable/ready bits) across
 * cores and same-hart interrupt callers. Mask local interrupts first so a
 * same-hart ISR cannot spin against the interrupted holder, then take the
 * cross-hart amoswap lock. */
static inline uint32_t trng_lock(void) {
    uint32_t mstatus;
    unsigned int w;
    __asm__ volatile("csrrci %0, mstatus, 8" : "=r"(mstatus));
    do {
        w = 1u;
        __asm__ volatile("amoswap.w.aq %0, %0, (%1)"
                         : "+r"(w) : "r"(&s_trng_lock) : "memory");
    } while (w != 0u);
    return mstatus;
}

static inline void trng_unlock(uint32_t mstatus) {
    __asm__ volatile("amoswap.w.rl zero, zero, (%0)"
                     :: "r"(&s_trng_lock) : "memory");
    __asm__ volatile("csrw mstatus, %0" :: "r"(mstatus));
}

static inline uint32_t reg_read(uint32_t addr) {
    return *(volatile uint32_t *)(uintptr_t)addr;
}
static inline void reg_write(uint32_t addr, uint32_t v) {
    *(volatile uint32_t *)(uintptr_t)addr = v;
}

/* Read spacing: hw_random.c requires at least 16 APB cycles between words.
 * CPU:APB is at most 4:1 here, so 64 CPU cycles is conservative.  The cycle
 * CSR is the same board clock source used by the OSAL; fall back to a short
 * delay loop if a host/test link leaves it unavailable. */
static void trng_wait_spacing(void) {
    extern unsigned int llgoRiscv32Cycle(void) __attribute__((weak));
    if (llgoRiscv32Cycle != 0) {
        uint32_t start = llgoRiscv32Cycle();
        while ((uint32_t)(llgoRiscv32Cycle() - start) < 64u) {
        }
        return;
    }
    for (volatile int i = 0; i < 64; i++) {
    }
}

static int trng_enable_hw(void) {
    if (s_trng_hw_enabled) {
        return 0;
    }
    /* trng_ll_enable(): LP bus clock, reset pulse, module clock, sample and
     * noise-CRC enables.  Keep the register's other configuration fields. */
    uint32_t ctrl = reg_read(S31_LP_PERICLKRST_RNG_CTRL);
    ctrl |= S31_LP_RNG_CLK_EN;
    ctrl &= ~S31_LP_RNG_RST_EN;
    reg_write(S31_LP_PERICLKRST_RNG_CTRL, ctrl);
    reg_write(S31_LP_PERICLKRST_RNG_CTRL, ctrl | S31_LP_RNG_RST_EN);
    reg_write(S31_LP_PERICLKRST_RNG_CTRL, ctrl & ~S31_LP_RNG_RST_EN);

    reg_write(S31_TRNG_DATE, reg_read(S31_TRNG_DATE) | S31_TRNG_CLK_EN);
    reg_write(S31_TRNG_CONF, reg_read(S31_TRNG_CONF) |
                                  S31_TRNG_NOISE_CRC_EN | S31_TRNG_SAMPLE_EN);
    /* Let the first sample become available. */
    for (volatile int i = 0; i < 1000; i++) {
    }
    s_trng_hw_enabled = 1;
    return 0;
}

static uint32_t trng_read_once(void) {
    trng_wait_spacing();
    return reg_read(S31_TRNG_CRC_SYNC_DATA);
}

static int trng_word(uint32_t *out) {
    uint32_t v = 0;
    /* XOR several spaced samples like hw_random.c, so a single stale read is
     * not returned verbatim and a stuck-low/high source is rejected below. */
    for (int i = 0; i < 4; i++) {
        v ^= trng_read_once();
    }
    v ^= trng_read_once();
    if (v == 0u || v == 0xffffffffu || v == s_last_word) {
        return -1;
    }
    s_last_word = v;
    *out = v;
    return 0;
}

int espradio_entropy_ready(void) {
    /* Ready only after a valid hardware sample has passed trng_word's
     * all-zero/all-one/repeated-word checks. Merely powering the block is
     * not evidence that it is producing entropy. */
    return s_trng_ready ? 1 : 0;
}

/* RF enable/disable hooks exist on the shared radio surface.  The S31 LP
 * TRNG is independent of the RF state, so no ownership transition is needed;
 * keep the calls as explicit state checks for the PHY adapter. */
void espradio_entropy_rf_enable(void) {
    uint32_t lock = trng_lock();
    (void)trng_enable_hw();
    trng_unlock(lock);
}

void espradio_entropy_rf_disable(void) {
}

int espradio_entropy_fill(void *buf, size_t len) {
    if (len == 0) {
        return 0;
    }
    if (buf == NULL) {
        return -1;
    }
    uint32_t lock = trng_lock();
    if (trng_enable_hw() != 0) {
        trng_unlock(lock);
        return -1;
    }
    uint8_t *p = (uint8_t *)buf;
    while (len > 0) {
        uint32_t w = 0;
        int ok = 0;
        for (int tries = 0; tries < 8; tries++) {
            if (trng_word(&w) == 0) {
                ok = 1;
                break;
            }
        }
        if (!ok) {
            trng_unlock(lock);
            return -1;
        }
        s_trng_ready = 1;
        size_t n = len < 4 ? len : 4;
        memcpy(p, &w, n);
        p += n;
        len -= n;
    }
    trng_unlock(lock);
    return 0;
}

/* Callers without an error return use this: a failed hardware source must
 * stop, never emit a fallback PRNG word. */
uint32_t espradio_entropy_u32(void) {
    uint32_t v = 0;
    if (espradio_entropy_fill(&v, sizeof(v)) != 0) {
        extern void __wrap_abort(void);
        __wrap_abort();
    }
    return v;
}

#endif /* __riscv && ESPRADIO_S31 */
