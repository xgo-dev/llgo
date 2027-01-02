//go:build llgo && baremetal && (esp32c3 || esp32s31 || esp32s3)

#if defined(LLGO_OPUS)
/*
 * llgo_opus_* - the baremetal (no-ESP-IDF) implementations of the pkg/esp/opus
 * entry points, compiled by llgo's sibling-C collector from this package
 * directory with the flags in opus_baremetal.go. It provides the handle table
 * and opus_* translation used by the bare-metal ESP targets; the esp_err
 * values are spelled numerically (ESP_OK 0, ESP_ERR_NO_MEM 0x101,
 * ESP_ERR_INVALID_STATE 0x103, the values opus.ErrName renders).
 *
 * The error contract: 0 on success, negative Opus errors
 * passed through unchanged, positive codes for conditions this layer owns.
 * Opus is synchronous: every entry runs to completion on the calling
 * goroutine's stack, never from a callback or an interrupt. The codec states
 * come from opus_encoder_create/opus_decoder_create; their malloc/free
 * resolve through the final link (on C3 radio builds that is the shared
 * WiFi arena, otherwise the dedicated _sbrk pool below).
 *
 * On links without the radio's malloc wrapper, newlib's malloc still grows
 * through _sbrk. The bare-metal linker scripts start that heap at _end,
 * immediately before the Go GC heap (_heapStart = _arena_end), so the first
 * codec state allocation would overwrite Go objects. The internal/opus
 * LDFLAGS wrap _sbrk/_sbrk_r for this link; weak wrappers here supply a
 * dedicated 48 KiB pool instead. They stay out of the Go heap, while radio
 * links keep their own strong wrappers and --gc-sections drops this unused
 * pool. The pool holds one encoder + one decoder (42,852 bytes of state at
 * the standard sizes); a second encoder needs a larger pool and reports
 * OPUS_ALLOC_FAIL rather than overlapping the Go heap.
 */

#include <stddef.h> /* NULL */
#include <stdint.h>

#include "opus.h"

#define ESP_OK              0
#define ESP_ERR_NO_MEM      0x101
#define ESP_ERR_INVALID_STATE 0x103

#define OPUS_ENC_SLOTS 2
#define OPUS_DEC_SLOTS 2

static OpusEncoder *s_enc[OPUS_ENC_SLOTS];
static OpusDecoder *s_dec[OPUS_DEC_SLOTS];
static uint32_t s_enc_gen[OPUS_ENC_SLOTS];
static uint32_t s_dec_gen[OPUS_DEC_SLOTS];

/* Newlib's malloc asks _sbrk for heap space. Weak wrappers keep the codec
 * allocator in its own pool; radio links provide strong wrappers and their
 * arena instead, and --gc-sections then discards this pool. */
#define LLGO_OPUS_SBRK_BYTES (48 * 1024)
static uint8_t s_opus_sbrk_pool[LLGO_OPUS_SBRK_BYTES]
    __attribute__((aligned(16), section(".bss.llgo_opus_sbrk")));
static size_t s_opus_sbrk_off;

__attribute__((weak)) void *__wrap__sbrk(ptrdiff_t incr)
{
    if (incr < 0 || (size_t)incr > sizeof(s_opus_sbrk_pool) - s_opus_sbrk_off) {
        return (void *)-1;
    }
    void *p = &s_opus_sbrk_pool[s_opus_sbrk_off];
    s_opus_sbrk_off += (size_t)incr;
    return p;
}

__attribute__((weak)) void *__wrap__sbrk_r(void *reent, ptrdiff_t incr)
{
    (void)reent;
    return __wrap__sbrk(incr);
}

/* Pack (generation, slot) into the handle Go carries around. The slot byte
 * is 1-based so 0 stays an invalid handle. */
static int32_t opus_make_handle(uint32_t *gen, int slot)
{
    (*gen)++;
    return (int32_t)(((*gen) << 8) | (uint32_t)(slot + 1));
}

/* Decode a handle into its state, or NULL when the handle is stale: a slot
 * that has been closed (and not refilled by a codec of a new generation),
 * a slot byte out of range, or a generation mismatch. */
static OpusEncoder *opus_enc_of(int32_t h)
{
    uint32_t u = (uint32_t)h;
    int slot = (int)(u & 0xFF) - 1;
    if (slot < 0 || slot >= OPUS_ENC_SLOTS || (u >> 8) != s_enc_gen[slot]) {
        return NULL;
    }
    return s_enc[slot];
}

static OpusDecoder *opus_dec_of(int32_t h)
{
    uint32_t u = (uint32_t)h;
    int slot = (int)(u & 0xFF) - 1;
    if (slot < 0 || slot >= OPUS_DEC_SLOTS || (u >> 8) != s_dec_gen[slot]) {
        return NULL;
    }
    return s_dec[slot];
}

/* ---- encoder ---- */

int32_t llgo_opus_enc_open(int32_t sample_rate, int32_t channels,
                           int32_t application, int32_t *out)
{
    int slot = -1;
    for (int i = 0; i < OPUS_ENC_SLOTS; i++) {
        if (s_enc[i] == NULL) {
            slot = i;
            break;
        }
    }
    if (slot < 0) {
        return ESP_ERR_NO_MEM; /* both encoder slots are in use */
    }
    int opus_err = OPUS_OK;
    OpusEncoder *st = opus_encoder_create((opus_int32)sample_rate,
                                          (int)channels, (int)application,
                                          &opus_err);
    if (st == NULL || opus_err != OPUS_OK) {
        return (st != NULL) ? (int32_t)opus_err : OPUS_ALLOC_FAIL;
    }
    s_enc[slot] = st;
    *out = opus_make_handle(&s_enc_gen[slot], slot);
    return ESP_OK;
}

int32_t llgo_opus_enc_encode(int32_t h, const opus_int16 *pcm,
                             int32_t frame_size, uint8_t *out,
                             int32_t cap, int32_t *out_len)
{
    OpusEncoder *st = opus_enc_of(h);
    if (st == NULL) {
        return ESP_ERR_INVALID_STATE;
    }
    if (pcm == NULL || out == NULL || out_len == NULL ||
        frame_size <= 0 || cap <= 0) {
        return OPUS_BAD_ARG;
    }
    opus_int32 n = opus_encode(st, pcm, (int)frame_size, out,
                               (opus_int32)cap);
    if (n < 0) {
        return (int32_t)n;
    }
    *out_len = (int32_t)n;
    return ESP_OK;
}

int32_t llgo_opus_enc_set_bitrate(int32_t h, int32_t bps)
{
    OpusEncoder *st = opus_enc_of(h);
    if (st == NULL) {
        return ESP_ERR_INVALID_STATE;
    }
    return (int32_t)opus_encoder_ctl(st, OPUS_SET_BITRATE_REQUEST, (opus_int32)bps);
}

int32_t llgo_opus_enc_set_complexity(int32_t h, int32_t c)
{
    OpusEncoder *st = opus_enc_of(h);
    if (st == NULL) {
        return ESP_ERR_INVALID_STATE;
    }
    return (int32_t)opus_encoder_ctl(st, OPUS_SET_COMPLEXITY_REQUEST, (int)c);
}

/* The encoder's algorithmic delay, in samples per channel (OPUS_GET_LOOKAHEAD):
 * the decoded stream is shifted by this many samples relative to the encode
 * input, so a roundtrip comparison must align by it. */
int32_t llgo_opus_enc_lookahead(int32_t h)
{
    OpusEncoder *st = opus_enc_of(h);
    if (st == NULL) {
        return ESP_ERR_INVALID_STATE;
    }
    opus_int32 v = 0;
    int rc = opus_encoder_ctl(st, OPUS_GET_LOOKAHEAD_REQUEST, &v);
    if (rc != OPUS_OK) {
        return (int32_t)rc;
    }
    return (int32_t)v;
}

int32_t llgo_opus_enc_close(int32_t h)
{
    OpusEncoder *st = opus_enc_of(h);
    if (st == NULL) {
        return ESP_ERR_INVALID_STATE;
    }
    uint32_t u = (uint32_t)h;
    int slot = (int)(u & 0xFF) - 1;
    opus_encoder_destroy(st);
    s_enc[slot] = NULL;
    s_enc_gen[slot]++; /* the next open at this slot gets a new generation */
    return ESP_OK;
}

/* opus_encoder_get_size: the state size a memory ledger prints.
 * The Go layer never allocates states itself; this is reporting only. */
int32_t llgo_opus_enc_size(int32_t channels)
{
    return (int32_t)opus_encoder_get_size((int)channels);
}

/* ---- decoder ---- */

int32_t llgo_opus_dec_open(int32_t sample_rate, int32_t channels, int32_t *out)
{
    int slot = -1;
    for (int i = 0; i < OPUS_DEC_SLOTS; i++) {
        if (s_dec[i] == NULL) {
            slot = i;
            break;
        }
    }
    if (slot < 0) {
        return ESP_ERR_NO_MEM; /* both decoder slots are in use */
    }
    int opus_err = OPUS_OK;
    OpusDecoder *st = opus_decoder_create((opus_int32)sample_rate,
                                          (int)channels, &opus_err);
    if (st == NULL || opus_err != OPUS_OK) {
        return (st != NULL) ? (int32_t)opus_err : OPUS_ALLOC_FAIL;
    }
    s_dec[slot] = st;
    *out = opus_make_handle(&s_dec_gen[slot], slot);
    return ESP_OK;
}

int32_t llgo_opus_dec_decode(int32_t h, const uint8_t *data, int32_t len,
                             opus_int16 *pcm, int32_t frame_cap,
                             int32_t *out_samples)
{
    OpusDecoder *st = opus_dec_of(h);
    if (st == NULL) {
        return ESP_ERR_INVALID_STATE;
    }
    if (pcm == NULL || out_samples == NULL || frame_cap <= 0) {
        return OPUS_BAD_ARG;
    }
    /* data == NULL, len == 0 is Opus' packet-loss concealment request: the
     * decoder invents the continuation of the stream. */
    int n = opus_decode(st, data, (opus_int32)len, pcm, (int)frame_cap, 0);
    if (n < 0) {
        return (int32_t)n;
    }
    *out_samples = (int32_t)n;
    return ESP_OK;
}

int32_t llgo_opus_dec_close(int32_t h)
{
    OpusDecoder *st = opus_dec_of(h);
    if (st == NULL) {
        return ESP_ERR_INVALID_STATE;
    }
    uint32_t u = (uint32_t)h;
    int slot = (int)(u & 0xFF) - 1;
    opus_decoder_destroy(st);
    s_dec[slot] = NULL;
    s_dec_gen[slot]++;
    return ESP_OK;
}

int32_t llgo_opus_dec_size(int32_t channels)
{
    return (int32_t)opus_decoder_get_size((int)channels);
}

/* Build hash of the prebuilt archive this glue resolves against
 * (pkg/esp/internal/opus, fixed-point csrc of the 78/esp-opus 1.0.5
 * snapshot). EnsureLinked in the Go package references it, so a missing or
 * stale archive fails loudly at link time instead of at first codec call. */
const uint32_t llgo_opus_build_hash = 0x6F707573u; /* "opus" */

#endif /* LLGO_OPUS */
