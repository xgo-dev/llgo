/* Host coverage harness for opus/_wrap/opus_glue.c. The Opus codec itself is
 * a prebuilt archive, so the harness links small fakes that record the calls
 * the glue makes and let each error branch be driven deterministically. */
#include "../../../opus/_wrap/opus_glue.c"
#include <stdarg.h>
#include <stdio.h>
#include <string.h>

static char enc_state[1];
static char dec_state[1];

static int enc_create_calls;
static int enc_create_fail_null;
static int enc_create_fail_err;
static int enc_destroy_calls;
static int dec_create_calls;
static int dec_create_fail_null;
static int dec_create_fail_err;
static int dec_destroy_calls;
static int ctl_rc;
static int ctl_requests;
static int last_ctl_arg;
static int ctl_lookahead_rc;
static int encode_rc;
static int encode_calls;
static int decode_rc;
static int decode_calls;
static int last_encode_cap;
static int last_decode_len;

OpusEncoder *opus_encoder_create(opus_int32 fs, int channels, int app, int *err) {
    (void)fs; (void)channels; (void)app;
    enc_create_calls++;
    if (enc_create_fail_null) {
        *err = OPUS_OK;
        return NULL;
    }
    if (enc_create_fail_err) {
        *err = OPUS_BAD_ARG;
        return (OpusEncoder *)enc_state;
    }
    *err = OPUS_OK;
    return (OpusEncoder *)enc_state;
}

OpusDecoder *opus_decoder_create(opus_int32 fs, int channels, int *err) {
    (void)fs; (void)channels;
    dec_create_calls++;
    if (dec_create_fail_null) {
        *err = OPUS_OK;
        return NULL;
    }
    if (dec_create_fail_err) {
        *err = OPUS_BAD_ARG;
        return (OpusDecoder *)dec_state;
    }
    *err = OPUS_OK;
    return (OpusDecoder *)dec_state;
}

void opus_encoder_destroy(OpusEncoder *st) { (void)st; enc_destroy_calls++; }
void opus_decoder_destroy(OpusDecoder *st) { (void)st; dec_destroy_calls++; }

opus_int32 opus_encode(OpusEncoder *st, const opus_int16 *pcm, int frame_size,
                       unsigned char *data, opus_int32 max_data_bytes) {
    (void)st; (void)pcm; (void)frame_size; (void)data;
    encode_calls++;
    last_encode_cap = (int)max_data_bytes;
    return encode_rc;
}

int opus_decode(OpusDecoder *st, const unsigned char *data, opus_int32 len,
                opus_int16 *pcm, int frame_size, int decode_fec) {
    (void)st; (void)data; (void)pcm; (void)frame_size; (void)decode_fec;
    decode_calls++;
    last_decode_len = (int)len;
    return decode_rc;
}

int opus_encoder_ctl(OpusEncoder *st, int request, ...) {
    (void)st;
    va_list ap;
    va_start(ap, request);
    ctl_requests++;
    if (request == OPUS_GET_LOOKAHEAD_REQUEST) {
        opus_int32 *v = va_arg(ap, opus_int32 *);
        *v = 312;
        va_end(ap);
        return ctl_lookahead_rc;
    }
    last_ctl_arg = va_arg(ap, int);
    va_end(ap);
    return ctl_rc;
}

int opus_encoder_get_size(int channels) { return 1000 + channels; }
int opus_decoder_get_size(int channels) { return 2000 + channels; }

#define CHECK(cond) do { if (!(cond)) { printf("FAIL %s:%d: %s\n", __FILE__, __LINE__, #cond); return 1; } } while (0)

int main(void) {
    int32_t h = 0, h2 = 0, h3 = 0, out = 0;
    int16_t pcm[4] = {1, 2, 3, 4};
    uint8_t packet[8] = {0};
    int32_t out_len = 0;

    /* ---- encoder ---- */
    /* Open failure paths: NULL state, then state with an error code. */
    enc_create_fail_null = 1;
    CHECK(llgo_opus_enc_open(16000, 1, 2048, &out) == OPUS_ALLOC_FAIL);
    enc_create_fail_null = 0;
    enc_create_fail_err = 1;
    CHECK(llgo_opus_enc_open(16000, 1, 2048, &out) == OPUS_BAD_ARG);
    enc_create_fail_err = 0;

    CHECK(llgo_opus_enc_open(16000, 1, 2048, &h) == 0);
    CHECK(h != 0);
    CHECK(llgo_opus_enc_open(16000, 1, 2048, &h2) == 0);
    CHECK(llgo_opus_enc_open(16000, 1, 2048, &out) == ESP_ERR_NO_MEM);
    CHECK(enc_create_calls == 4);

    /* Invalid handles: zero, out-of-range slot, wrong generation. */
    CHECK(llgo_opus_enc_encode(0, pcm, 4, packet, 8, &out_len) == ESP_ERR_INVALID_STATE);
    CHECK(llgo_opus_enc_encode(0x103, pcm, 4, packet, 8, &out_len) == ESP_ERR_INVALID_STATE);
    CHECK(llgo_opus_enc_encode((int32_t)((h & ~0xFF) + 0x99), pcm, 4, packet, 8, &out_len) == ESP_ERR_INVALID_STATE);

    /* Argument checks. */
    CHECK(llgo_opus_enc_encode(h, NULL, 4, packet, 8, &out_len) == OPUS_BAD_ARG);
    CHECK(llgo_opus_enc_encode(h, pcm, 4, NULL, 8, &out_len) == OPUS_BAD_ARG);
    CHECK(llgo_opus_enc_encode(h, pcm, 4, packet, 8, NULL) == OPUS_BAD_ARG);
    CHECK(llgo_opus_enc_encode(h, pcm, 0, packet, 8, &out_len) == OPUS_BAD_ARG);
    CHECK(llgo_opus_enc_encode(h, pcm, 4, packet, 0, &out_len) == OPUS_BAD_ARG);

    encode_rc = 12;
    CHECK(llgo_opus_enc_encode(h, pcm, 4, packet, 8, &out_len) == 0);
    CHECK(out_len == 12 && encode_calls == 1 && last_encode_cap == 8);
    encode_rc = OPUS_INTERNAL_ERROR;
    CHECK(llgo_opus_enc_encode(h, pcm, 4, packet, 8, &out_len) == OPUS_INTERNAL_ERROR);

    ctl_rc = 0;
    CHECK(llgo_opus_enc_set_bitrate(h, 24000) == 0);
    CHECK(last_ctl_arg == 24000);
    CHECK(llgo_opus_enc_set_complexity(h, 7) == 0);
    CHECK(last_ctl_arg == 7);
    ctl_rc = OPUS_BAD_ARG;
    CHECK(llgo_opus_enc_set_bitrate(h, -1) == OPUS_BAD_ARG);
    CHECK(llgo_opus_enc_set_complexity(h, -1) == OPUS_BAD_ARG);
    CHECK(llgo_opus_enc_set_bitrate(0, 1) == ESP_ERR_INVALID_STATE);
    CHECK(llgo_opus_enc_set_complexity(0, 1) == ESP_ERR_INVALID_STATE);

    ctl_lookahead_rc = 0;
    CHECK(llgo_opus_enc_lookahead(h) == 312);
    ctl_lookahead_rc = OPUS_BAD_ARG;
    CHECK(llgo_opus_enc_lookahead(h) == OPUS_BAD_ARG);
    CHECK(llgo_opus_enc_lookahead(0) == ESP_ERR_INVALID_STATE);
    ctl_lookahead_rc = 0;

    CHECK(llgo_opus_enc_size(2) == 1002);

    CHECK(llgo_opus_enc_close(0) == ESP_ERR_INVALID_STATE);
    CHECK(llgo_opus_enc_close(h) == 0);
    CHECK(enc_destroy_calls == 1);
    CHECK(llgo_opus_enc_close(h) == ESP_ERR_INVALID_STATE); /* stale generation */
    CHECK(llgo_opus_enc_close(h2) == 0);
    CHECK(llgo_opus_enc_close(h2) == ESP_ERR_INVALID_STATE);

    /* ---- decoder ---- */
    dec_create_fail_null = 1;
    CHECK(llgo_opus_dec_open(16000, 1, &out) == OPUS_ALLOC_FAIL);
    dec_create_fail_null = 0;
    dec_create_fail_err = 1;
    CHECK(llgo_opus_dec_open(16000, 1, &out) == OPUS_BAD_ARG);
    dec_create_fail_err = 0;

    CHECK(llgo_opus_dec_open(16000, 1, &h) == 0);
    CHECK(llgo_opus_dec_open(16000, 1, &h2) == 0);
    CHECK(llgo_opus_dec_open(16000, 1, &h3) == ESP_ERR_NO_MEM);
    CHECK(dec_create_calls == 4);

    CHECK(llgo_opus_dec_decode(0, packet, 8, pcm, 4, &out_len) == ESP_ERR_INVALID_STATE);
    CHECK(llgo_opus_dec_decode(h, packet, 8, NULL, 4, &out_len) == OPUS_BAD_ARG);
    CHECK(llgo_opus_dec_decode(h, packet, 8, pcm, 4, NULL) == OPUS_BAD_ARG);
    CHECK(llgo_opus_dec_decode(h, packet, 8, pcm, 0, &out_len) == OPUS_BAD_ARG);

    decode_rc = 4;
    CHECK(llgo_opus_dec_decode(h, packet, 8, pcm, 4, &out_len) == 0);
    CHECK(out_len == 4 && decode_calls == 1 && last_decode_len == 8);
    /* NULL/0 packet is packet-loss concealment and must pass through. */
    decode_rc = 2;
    CHECK(llgo_opus_dec_decode(h, NULL, 0, pcm, 4, &out_len) == 0);
    CHECK(out_len == 2 && last_decode_len == 0);
    decode_rc = OPUS_BAD_ARG;
    CHECK(llgo_opus_dec_decode(h, packet, 8, pcm, 4, &out_len) == OPUS_BAD_ARG);

    CHECK(llgo_opus_dec_size(1) == 2001);

    CHECK(llgo_opus_dec_close(0) == ESP_ERR_INVALID_STATE);
    CHECK(llgo_opus_dec_close(h) == 0);
    CHECK(dec_destroy_calls == 1);
    CHECK(llgo_opus_dec_close(h) == ESP_ERR_INVALID_STATE);
    CHECK(llgo_opus_dec_close(h2) == 0);
    CHECK(llgo_opus_dec_close(h2) == ESP_ERR_INVALID_STATE);

    /* Reopening a freed slot works and hands out a new generation. */
    CHECK(llgo_opus_enc_open(8000, 1, 2048, &out) == 0);
    CHECK(out != h && out != h2);
    CHECK(llgo_opus_enc_close(out) == 0);
    CHECK(llgo_opus_dec_open(8000, 1, &out) == 0);
    CHECK(llgo_opus_dec_close(out) == 0);

    CHECK(llgo_opus_build_hash == 0x6F707573u);
    printf("opus_glue_test ok\n");
    return 0;
}
