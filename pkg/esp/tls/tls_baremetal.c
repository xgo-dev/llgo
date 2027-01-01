//go:build llgo && baremetal && (esp32c3flash || esp32s31 || esp32s3)

#if defined(LLGO_TLS_MBEDTLS)
/* Bare-metal Mbed TLS 4.1.1 adapter for pkg/esp/tls.
 *
 * Bridges mbedTLS client SSL/X.509 sessions directly onto pkg/esp/lwip's
 * non-blocking llgo_net_{recv,send} BIO and the radio package's hardware
 * entropy provider (espradio_entropy_fill: SAR/RF on C3, LP TRNG on S31).
 * Zero FreeRTOS, zero ESP-IDF glue.
 */
#include <stdint.h>
#include <stddef.h>
#include <stdlib.h>
#include <string.h>

#include "mbedtls/build_info.h"
#include "mbedtls/platform_time.h"
#include "mbedtls/ssl.h"
#include "mbedtls/x509.h"
#include "mbedtls/x509_crt.h"
#include "psa/crypto.h"

/* Provided by pkg/esp/lwip/net_glue.c. */
extern int32_t llgo_net_recv(int32_t fd, uint8_t *buf, int32_t len, int32_t *out_n);
extern int32_t llgo_net_send(int32_t fd, const uint8_t *buf, int32_t len, int32_t *out_n);
extern uint32_t llgo_net_now_ms(void);

/* Provided by pkg/esp/internal/radio/entropy_c3.c (C3) or entropy_s31.c
 * (S31). The provider is fail-closed: it returns 0 only while its hardware
 * source is ready. A weak reference lets a future target link without the
 * radio provider and report PSA_ERROR_HARDWARE_FAILURE instead of
 * fabricating random bytes. */
extern int espradio_entropy_fill(void *buf, size_t len) __attribute__((weak));

/* Provided by pkg/esp/tls (tls_baremetal.go -> pkg/esp/wallclock). Unix
 * seconds, or -1 while the wall clock has not been anchored. */
extern int64_t llgo_tls_wall_time(void);

/* Reference prebuilt archive config hash guard symbol. */
extern const uint32_t llgo_mbedtls_cfg_hash;

/* pkg/esp/tls 0x7E00 sentinel error codes (matches tls.go). */
#define TLS_ERR_CA_PARSE     0x7E03
#define TLS_ERR_PSA_INIT     0x7E06
#define TLS_ERR_NO_ROOT_CAS  0x7E07
#define TLS_ERR_NO_PEER_CERT 0x7E08

#define LWIP_EAGAIN          11
#define LWIP_EPIPE           32
#define LWIP_ECONNRESET      104

/* Mbed TLS 4.1.1 external TRNG hook (MBEDTLS_PSA_CRYPTO_EXTERNAL_RNG). */
psa_status_t mbedtls_psa_external_get_random(
    mbedtls_psa_external_random_context_t *context,
    uint8_t *output, size_t output_size, size_t *output_length)
{
    (void)context;
    if (output == NULL && output_size > 0) {
        return PSA_ERROR_INVALID_ARGUMENT;
    }
    if (output_size == 0) {
        *output_length = 0;
        return PSA_SUCCESS;
    }
    if (espradio_entropy_fill == NULL || espradio_entropy_fill(output, output_size) != 0) {
        return PSA_ERROR_HARDWARE_FAILURE;
    }
    *output_length = output_size;
    return PSA_SUCCESS;
}

typedef struct {
    mbedtls_ssl_context ssl;
    mbedtls_ssl_config conf;
    mbedtls_x509_crt ca;
    int32_t fd;
    uint8_t has_ca;
} llgo_tls_ctx_t;

static uint8_t s_psa_ready;

/* Mbed TLS platform time (MBEDTLS_PLATFORM_TIME_ALT): the wall clock comes
 * from pkg/esp/wallclock so certificate notBefore/notAfter arithmetic uses
 * the SNTP-synchronized time. While the clock is unanchored the callback
 * returns a fixed epoch and tls_verify_cb clears the date flags below, so
 * TLS without a wall clock keeps its historical date-unchecked behavior. */
static mbedtls_time_t tls_time_cb(mbedtls_time_t *t)
{
    int64_t s = llgo_tls_wall_time();
    if (s < 0) {
        s = 0;
    }
    if (t != NULL) {
        *t = (mbedtls_time_t)s;
    }
    return (mbedtls_time_t)s;
}

/* Mbed TLS monotonic millisecond clock (MBEDTLS_PLATFORM_MS_TIME_ALT) used
 * for TLS 1.3 ticket ages: the lwIP OSAL uptime, extended past the 32-bit
 * millisecond wrap. */
mbedtls_ms_time_t mbedtls_ms_time(void)
{
    static uint32_t last;
    static int64_t total;
    static uint8_t started;
    uint32_t now = llgo_net_now_ms();
    if (!started) {
        started = 1;
        last = now;
        total = (int64_t)now;
        return (mbedtls_ms_time_t)total;
    }
    total += (int64_t)(uint32_t)(now - last);
    last = now;
    return (mbedtls_ms_time_t)total;
}

/* Verification callback: the chain is built and verified in full, but the
 * expired/future flags are cleared while the wall clock is unknown so a
 * device that has not run SNTP can still verify the chain signature, CA
 * anchor and host name exactly as before date checking was compiled in.
 * Once llgo_tls_wall_time() reports a real time the flags stand. */
static int tls_verify_cb(void *data, mbedtls_x509_crt *crt, int depth,
                         uint32_t *flags)
{
    (void)data;
    (void)crt;
    (void)depth;
    if (llgo_tls_wall_time() < 0) {
        *flags &= ~(MBEDTLS_X509_BADCERT_EXPIRED | MBEDTLS_X509_BADCERT_FUTURE);
    }
    return 0;
}

static int bio_send(void *ctx, const unsigned char *buf, size_t len) {
    llgo_tls_ctx_t *c = (llgo_tls_ctx_t *)ctx;
    int32_t n = 0;
    int32_t e = llgo_net_send(c->fd, (const uint8_t *)buf, (int32_t)len, &n);
    if (e == 0) {
        return (int)n;
    }
    if (e == LWIP_EAGAIN) {
        return MBEDTLS_ERR_SSL_WANT_WRITE;
    }
    if (e == LWIP_ECONNRESET || e == LWIP_EPIPE) {
        return -0x004F; /* MBEDTLS_ERR_NET_CONN_RESET */
    }
    return -0x004E; /* MBEDTLS_ERR_NET_SEND_FAILED */
}

static int bio_recv(void *ctx, unsigned char *buf, size_t len) {
    llgo_tls_ctx_t *c = (llgo_tls_ctx_t *)ctx;
    int32_t n = 0;
    int32_t e = llgo_net_recv(c->fd, (uint8_t *)buf, (int32_t)len, &n);
    if (e == 0) {
        return (int)n; /* 0 means clean TCP EOF */
    }
    if (e == LWIP_EAGAIN) {
        return MBEDTLS_ERR_SSL_WANT_READ;
    }
    if (e == LWIP_ECONNRESET || e == LWIP_EPIPE) {
        return -0x004F; /* MBEDTLS_ERR_NET_CONN_RESET */
    }
    return -0x004C; /* MBEDTLS_ERR_NET_RECV_FAILED */
}

int32_t llgo_tls_new(int32_t fd, const uint8_t *ca_pem, int32_t ca_len,
                     const uint8_t *host, int32_t host_len,
                     int32_t verify_none, int32_t min_version,
                     uintptr_t *out_h)
{
    volatile uint32_t hash = llgo_mbedtls_cfg_hash;
    (void)hash;

    if (!verify_none && (ca_pem == NULL || ca_len <= 0)) {
        return TLS_ERR_NO_ROOT_CAS;
    }
    if (!s_psa_ready) {
        if (psa_crypto_init() != PSA_SUCCESS) {
            return TLS_ERR_PSA_INIT;
        }
        s_psa_ready = 1;
    }
    /* Install the wall-clock time source before any mbedtls setup runs. */
    mbedtls_platform_set_time(tls_time_cb);

    llgo_tls_ctx_t *c = (llgo_tls_ctx_t *)calloc(1, sizeof(*c));
    if (c == NULL) {
        return -12; /* ENOMEM */
    }
    c->fd = fd;
    mbedtls_ssl_init(&c->ssl);
    mbedtls_ssl_config_init(&c->conf);
    mbedtls_x509_crt_init(&c->ca);

    int rc = mbedtls_ssl_config_defaults(&c->conf,
                                         MBEDTLS_SSL_IS_CLIENT,
                                         MBEDTLS_SSL_TRANSPORT_STREAM,
                                         MBEDTLS_SSL_PRESET_DEFAULT);
    if (rc != 0) {
        goto fail;
    }

    mbedtls_ssl_conf_verify(&c->conf, tls_verify_cb, NULL);

    if (min_version == 0x0303) {
        mbedtls_ssl_conf_min_tls_version(&c->conf, MBEDTLS_SSL_VERSION_TLS1_2);
    } else if (min_version == 0x0304) {
        mbedtls_ssl_conf_min_tls_version(&c->conf, MBEDTLS_SSL_VERSION_TLS1_3);
    }

    if (verify_none) {
        mbedtls_ssl_conf_authmode(&c->conf, MBEDTLS_SSL_VERIFY_NONE);
    } else {
        /* Copy PEM and ensure trailing NUL (required by mbedtls_x509_crt_parse). */
        uint8_t *pem_buf = (uint8_t *)malloc((size_t)ca_len + 1);
        if (pem_buf == NULL) {
            rc = -12;
            goto fail;
        }
        memcpy(pem_buf, ca_pem, (size_t)ca_len);
        pem_buf[ca_len] = '\0';
        rc = mbedtls_x509_crt_parse(&c->ca, pem_buf, (size_t)ca_len + 1);
        free(pem_buf);
        if (rc != 0) {
            rc = TLS_ERR_CA_PARSE;
            goto fail;
        }
        c->has_ca = 1;
        mbedtls_ssl_conf_ca_chain(&c->conf, &c->ca, NULL);
        mbedtls_ssl_conf_authmode(&c->conf, MBEDTLS_SSL_VERIFY_REQUIRED);
    }

    rc = mbedtls_ssl_setup(&c->ssl, &c->conf);
    if (rc != 0) {
        goto fail;
    }

    if (host != NULL && host_len > 0) {
        char host_z[256];
        int32_t n = host_len < 255 ? host_len : 255;
        memcpy(host_z, host, (size_t)n);
        host_z[n] = '\0';
        rc = mbedtls_ssl_set_hostname(&c->ssl, host_z);
        if (rc != 0) {
            goto fail;
        }
    } else if (!verify_none) {
        /* Deprecated TLSDial with CA but no hostname: explicit opt-out. */
        rc = mbedtls_ssl_set_hostname(&c->ssl, NULL);
        if (rc != 0) {
            goto fail;
        }
    }

    mbedtls_ssl_set_bio(&c->ssl, c, bio_send, bio_recv, NULL);
    *out_h = (uintptr_t)c;
    return 0;

fail:
    mbedtls_ssl_free(&c->ssl);
    mbedtls_ssl_config_free(&c->conf);
    mbedtls_x509_crt_free(&c->ca);
    free(c);
    return (int32_t)rc;
}

int32_t llgo_tls_handstep(uintptr_t h) {
    llgo_tls_ctx_t *c = (llgo_tls_ctx_t *)h;
    if (c == NULL) {
        return -9;
    }
    return (int32_t)mbedtls_ssl_handshake(&c->ssl);
}

int32_t llgo_tls_read(uintptr_t h, uint8_t *buf, int32_t len, int32_t *out_n) {
    llgo_tls_ctx_t *c = (llgo_tls_ctx_t *)h;
    if (c == NULL) {
        return -9;
    }
    int r = mbedtls_ssl_read(&c->ssl, buf, (size_t)len);
    if (r >= 0) {
        *out_n = (int32_t)r;
        return 0;
    }
    *out_n = 0;
    return (int32_t)r;
}

int32_t llgo_tls_write(uintptr_t h, const uint8_t *buf, int32_t len, int32_t *out_n) {
    llgo_tls_ctx_t *c = (llgo_tls_ctx_t *)h;
    if (c == NULL) {
        return -9;
    }
    int r = mbedtls_ssl_write(&c->ssl, buf, (size_t)len);
    if (r >= 0) {
        *out_n = (int32_t)r;
        return 0;
    }
    *out_n = 0;
    return (int32_t)r;
}

/* Bytes of decrypted plaintext already sitting in the record layer,
 * readable without touching the socket (mbedtls's own accounting). */
int32_t llgo_tls_bytes_avail(uintptr_t h) {
    llgo_tls_ctx_t *c = (llgo_tls_ctx_t *)h;
    if (c == NULL) {
        return 0;
    }
    return (int32_t)mbedtls_ssl_get_bytes_avail(&c->ssl);
}

int32_t llgo_tls_close_notify(uintptr_t h) {
    llgo_tls_ctx_t *c = (llgo_tls_ctx_t *)h;
    if (c == NULL) {
        return 0;
    }
    return (int32_t)mbedtls_ssl_close_notify(&c->ssl);
}

void llgo_tls_free(uintptr_t h) {
    llgo_tls_ctx_t *c = (llgo_tls_ctx_t *)h;
    if (c == NULL) {
        return;
    }
    mbedtls_ssl_free(&c->ssl);
    mbedtls_ssl_config_free(&c->conf);
    mbedtls_x509_crt_free(&c->ca);
    free(c);
}

const char *llgo_tls_version(uintptr_t h) {
    llgo_tls_ctx_t *c = (llgo_tls_ctx_t *)h;
    if (c == NULL) {
        return NULL;
    }
    return mbedtls_ssl_get_version(&c->ssl);
}

const char *llgo_tls_ciphersuite(uintptr_t h) {
    llgo_tls_ctx_t *c = (llgo_tls_ctx_t *)h;
    if (c == NULL) {
        return NULL;
    }
    return mbedtls_ssl_get_ciphersuite(&c->ssl);
}

int32_t llgo_tls_peer_cert(uintptr_t h, uint8_t *buf, int32_t cap, int32_t *out_len) {
    llgo_tls_ctx_t *c = (llgo_tls_ctx_t *)h;
    if (c == NULL || out_len == NULL) {
        return TLS_ERR_NO_PEER_CERT;
    }
    const mbedtls_x509_crt *cert = mbedtls_ssl_get_peer_cert(&c->ssl);
    if (cert == NULL || cert->raw.p == NULL || cert->raw.len == 0) {
        *out_len = 0;
        return TLS_ERR_NO_PEER_CERT;
    }
    int32_t n = (int32_t)cert->raw.len;
    *out_len = n;
    if (buf != NULL && cap > 0) {
        int32_t copy_n = n < cap ? n : cap;
        memcpy(buf, cert->raw.p, (size_t)copy_n);
    }
    return 0;
}

#endif /* LLGO_TLS_MBEDTLS */
