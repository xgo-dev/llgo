/* Host coverage harness for tls/_wrap/tls_baremetal.c. Mbed TLS is stubbed
 * at the API boundary so the context setup, error mapping, BIO callbacks and
 * peer-certificate copying can all be driven without the crypto library. */
#include "../../../tls/_wrap/tls_baremetal.c"
#include <stdio.h>

/* ---- link-time externs the glue references ---- */
const uint32_t llgo_mbedtls_cfg_hash = 0x1234u;
static int32_t net_send_rc, net_recv_rc;
static int32_t net_send_n, net_recv_n;
static int32_t last_fd;
static int send_calls, recv_calls;
static uint32_t now_ms;
static int hw_random_rc;
static int hw_random_calls;
static int64_t wall_time;

int32_t llgo_net_send(int32_t fd, const uint8_t *buf, int32_t len, int32_t *out_n) {
    (void)buf; (void)len;
    send_calls++;
    last_fd = fd;
    *out_n = net_send_n;
    return net_send_rc;
}
int32_t llgo_net_recv(int32_t fd, uint8_t *buf, int32_t len, int32_t *out_n) {
    (void)buf; (void)len;
    recv_calls++;
    last_fd = fd;
    *out_n = net_recv_n;
    return net_recv_rc;
}
uint32_t llgo_net_now_ms(void) { return now_ms; }
int32_t llgo_tls_hw_random(uint8_t *buf, uint32_t len) {
    hw_random_calls++;
    if (hw_random_rc) memset(buf, 0xaa, len);
    return hw_random_rc;
}
int64_t llgo_tls_wall_time(void) { return wall_time; }

/* ---- Mbed TLS stubs ---- */
static int psa_init_rc, psa_init_calls;
static int config_defaults_rc;
static int crt_parse_rc;
static int ssl_setup_rc;
static int set_hostname_rc;
static int handshake_rc;
static int ssl_read_rc, ssl_write_rc;
static size_t bytes_avail;
static int close_notify_rc;
static const char *version_str = "TLSv1.3";
static const char *suite_str = "TLS_AES_128_GCM_SHA256";
static mbedtls_x509_crt peer_cert;
static int peer_cert_is_null;
static int authmode_seen, verify_required_seen;
static int ca_chain_calls;
static int set_hostname_calls;
static char hostname_seen[300];
static int bio_set_calls;
static mbedtls_ssl_send_t *bio_send_seen;
static mbedtls_ssl_recv_t *bio_recv_seen;
static void *bio_ctx_seen;
static int verify_cb_calls;
static int (*verify_cb_seen)(void *, mbedtls_x509_crt *, int, uint32_t *);
static int free_calls, config_free_calls, crt_free_calls;
static int time_cb_set_calls;

psa_status_t psa_crypto_init(void) { psa_init_calls++; return psa_init_rc; }
int mbedtls_platform_set_time(mbedtls_time_t (*f)(mbedtls_time_t *)) {
    (void)f;
    time_cb_set_calls++;
    return 0;
}
void mbedtls_ssl_init(mbedtls_ssl_context *ssl) { memset(ssl, 0, sizeof *ssl); }
void mbedtls_ssl_config_init(mbedtls_ssl_config *conf) { memset(conf, 0, sizeof *conf); }
void mbedtls_x509_crt_init(mbedtls_x509_crt *crt) { memset(crt, 0, sizeof *crt); }
int mbedtls_ssl_config_defaults(mbedtls_ssl_config *conf, int endpoint, int transport, int preset) {
    (void)conf; (void)endpoint; (void)transport; (void)preset;
    return config_defaults_rc;
}
void mbedtls_ssl_conf_verify(mbedtls_ssl_config *conf,
                             int (*f)(void *, mbedtls_x509_crt *, int, uint32_t *),
                             void *p) {
    (void)conf; (void)p;
    verify_cb_calls++;
    verify_cb_seen = f;
}
void mbedtls_ssl_conf_authmode(mbedtls_ssl_config *conf, int authmode) {
    (void)conf;
    authmode_seen = authmode;
    if (authmode == MBEDTLS_SSL_VERIFY_REQUIRED) verify_required_seen++;
}
int mbedtls_x509_crt_parse(mbedtls_x509_crt *chain, const unsigned char *buf, size_t buflen) {
    (void)chain;
    if (buflen == 0 || buf[buflen - 1] != 0) return -1;
    return crt_parse_rc;
}
void mbedtls_ssl_conf_ca_chain(mbedtls_ssl_config *conf, mbedtls_x509_crt *ca, mbedtls_x509_crl *crl) {
    (void)conf; (void)ca; (void)crl;
    ca_chain_calls++;
}
int mbedtls_ssl_setup(mbedtls_ssl_context *ssl, const mbedtls_ssl_config *conf) {
    (void)ssl; (void)conf;
    return ssl_setup_rc;
}
int mbedtls_ssl_set_hostname(mbedtls_ssl_context *ssl, const char *hostname) {
    (void)ssl;
    set_hostname_calls++;
    if (hostname) {
        strncpy(hostname_seen, hostname, sizeof hostname_seen - 1);
        hostname_seen[sizeof hostname_seen - 1] = 0;
    } else {
        hostname_seen[0] = 0;
    }
    return set_hostname_rc;
}
void mbedtls_ssl_set_bio(mbedtls_ssl_context *ssl, void *p_bio,
                         mbedtls_ssl_send_t *f_send, mbedtls_ssl_recv_t *f_recv,
                         mbedtls_ssl_recv_timeout_t *f_recv_timeout) {
    (void)ssl; (void)f_recv_timeout;
    bio_set_calls++;
    bio_ctx_seen = p_bio;
    bio_send_seen = f_send;
    bio_recv_seen = f_recv;
}
void mbedtls_ssl_free(mbedtls_ssl_context *ssl) { (void)ssl; free_calls++; }
void mbedtls_ssl_config_free(mbedtls_ssl_config *conf) { (void)conf; config_free_calls++; }
void mbedtls_x509_crt_free(mbedtls_x509_crt *crt) { (void)crt; crt_free_calls++; }
int mbedtls_ssl_handshake(mbedtls_ssl_context *ssl) { (void)ssl; return handshake_rc; }
int mbedtls_ssl_read(mbedtls_ssl_context *ssl, unsigned char *buf, size_t len) {
    (void)ssl; (void)buf; (void)len;
    return ssl_read_rc;
}
int mbedtls_ssl_write(mbedtls_ssl_context *ssl, const unsigned char *buf, size_t len) {
    (void)ssl; (void)buf; (void)len;
    return ssl_write_rc;
}
size_t mbedtls_ssl_get_bytes_avail(const mbedtls_ssl_context *ssl) { (void)ssl; return bytes_avail; }
int mbedtls_ssl_close_notify(mbedtls_ssl_context *ssl) { (void)ssl; return close_notify_rc; }
const char *mbedtls_ssl_get_version(const mbedtls_ssl_context *ssl) { (void)ssl; return version_str; }
const char *mbedtls_ssl_get_ciphersuite(const mbedtls_ssl_context *ssl) { (void)ssl; return suite_str; }
const mbedtls_x509_crt *mbedtls_ssl_get_peer_cert(const mbedtls_ssl_context *ssl) {
    (void)ssl;
    return peer_cert_is_null ? NULL : &peer_cert;
}

#define CHECK(cond) do { if (!(cond)) { printf("FAIL %s:%d: %s\n", __FILE__, __LINE__, #cond); return 1; } } while (0)

int main(void) {
    uintptr_t h = 0;
    const uint8_t ca[] = "PEM-DATA";
    const uint8_t host[] = "example.com";

    /* ---- external RNG hook ---- */
    uint8_t rnd[8];
    size_t outlen = 99;
    CHECK(mbedtls_psa_external_get_random(NULL, NULL, 4, &outlen) == PSA_ERROR_INVALID_ARGUMENT);
    outlen = 99;
    CHECK(mbedtls_psa_external_get_random(NULL, rnd, 0, &outlen) == PSA_SUCCESS && outlen == 0);
    hw_random_rc = 0;
    CHECK(mbedtls_psa_external_get_random(NULL, rnd, 4, &outlen) == PSA_ERROR_HARDWARE_FAILURE);
    hw_random_rc = 1;
    CHECK(mbedtls_psa_external_get_random(NULL, rnd, 8, &outlen) == PSA_SUCCESS);
    CHECK(outlen == 8 && rnd[0] == 0xaa && hw_random_calls == 2);

    /* ---- platform time ---- */
    mbedtls_time_t tt = 5;
    wall_time = -1;
    CHECK(tls_time_cb(&tt) == 0 && tt == 0);
    CHECK(tls_time_cb(NULL) == 0);
    wall_time = 1700000000;
    CHECK(tls_time_cb(&tt) == 1700000000 && tt == 1700000000);

    now_ms = 100;
    CHECK(mbedtls_ms_time() == 100);
    now_ms = 250;
    CHECK(mbedtls_ms_time() == 250);
    now_ms = 50; /* 32-bit wrap: adds the wrapped delta */
    CHECK(mbedtls_ms_time() == 250 + (int64_t)(uint32_t)(50 - 250));

    /* ---- verify callback ---- */
    uint32_t flags = MBEDTLS_X509_BADCERT_EXPIRED | MBEDTLS_X509_BADCERT_FUTURE | MBEDTLS_X509_BADCERT_NOT_TRUSTED;
    wall_time = -1;
    CHECK(tls_verify_cb(NULL, NULL, 0, &flags) == 0);
    CHECK(flags == MBEDTLS_X509_BADCERT_NOT_TRUSTED);
    flags = MBEDTLS_X509_BADCERT_EXPIRED;
    wall_time = 12345;
    CHECK(tls_verify_cb(NULL, NULL, 0, &flags) == 0);
    CHECK(flags == MBEDTLS_X509_BADCERT_EXPIRED);

    /* ---- new: argument/init failures ---- */
    CHECK(llgo_tls_new(3, NULL, 0, host, 11, 0, 0, &h) == TLS_ERR_NO_ROOT_CAS);
    psa_init_rc = PSA_ERROR_INSUFFICIENT_ENTROPY;
    CHECK(llgo_tls_new(3, NULL, 0, host, 11, 1, 0, &h) == TLS_ERR_PSA_INIT);
    psa_init_rc = PSA_SUCCESS;
    CHECK(llgo_tls_new(3, NULL, 0, host, 11, 1, 0, &h) == 0);
    CHECK(psa_init_calls == 2);
    CHECK(h != 0);
    llgo_tls_free(h);

    config_defaults_rc = -1;
    CHECK(llgo_tls_new(3, NULL, 0, host, 11, 1, 0, &h) == -1);
    CHECK(free_calls >= 1);
    config_defaults_rc = 0;

    /* verify with CA: parse failure, then success with authmode required. */
    crt_parse_rc = -2;
    CHECK(llgo_tls_new(3, ca, (int32_t)sizeof ca, host, 11, 0, 0, &h) == TLS_ERR_CA_PARSE);
    crt_parse_rc = 0;
    verify_required_seen = 0;
    ca_chain_calls = 0;
    CHECK(llgo_tls_new(3, ca, (int32_t)sizeof ca, host, 11, 0, 0x0303, &h) == 0);
    CHECK(verify_required_seen == 1 && ca_chain_calls == 1 && authmode_seen == MBEDTLS_SSL_VERIFY_REQUIRED);
    llgo_tls_ctx_t *ctx = (llgo_tls_ctx_t *)h;
    CHECK(ctx->has_ca == 1 && ctx->fd == 3);
    CHECK(ctx->conf.MBEDTLS_PRIVATE(min_tls_version) == MBEDTLS_SSL_VERSION_TLS1_2);
    llgo_tls_free(h);

    /* TLS 1.3 min version, verify_none authmode, and long hostname truncation. */
    uint8_t long_host[300];
    memset(long_host, 'a', sizeof long_host);
    authmode_seen = -1;
    CHECK(llgo_tls_new(4, NULL, 0, long_host, (int32_t)sizeof long_host, 1, 0x0304, &h) == 0);
    ctx = (llgo_tls_ctx_t *)h;
    CHECK(ctx->conf.MBEDTLS_PRIVATE(min_tls_version) == MBEDTLS_SSL_VERSION_TLS1_3);
    CHECK(authmode_seen == MBEDTLS_SSL_VERIFY_NONE);
    CHECK(strlen(hostname_seen) == 255);
    CHECK(bio_set_calls > 0 && bio_ctx_seen == (void *)ctx);
    llgo_tls_free(h);

    /* verify with CA and no hostname: explicit NULL hostname call. */
    set_hostname_calls = 0;
    CHECK(llgo_tls_new(5, ca, (int32_t)sizeof ca, NULL, 0, 0, 0, &h) == 0);
    CHECK(set_hostname_calls == 1 && hostname_seen[0] == 0);
    llgo_tls_free(h);

    /* set_hostname failure, setup failure. */
    set_hostname_rc = -3;
    CHECK(llgo_tls_new(5, ca, (int32_t)sizeof ca, host, 11, 0, 0, &h) == -3);
    set_hostname_rc = 0;
    ssl_setup_rc = -4;
    CHECK(llgo_tls_new(5, ca, (int32_t)sizeof ca, host, 11, 0, 0, &h) == -4);
    ssl_setup_rc = 0;

    /* ---- BIO callbacks ---- */
    CHECK(llgo_tls_new(9, NULL, 0, host, 11, 1, 0, &h) == 0);
    ctx = (llgo_tls_ctx_t *)h;
    unsigned char buf[16] = {0};
    net_send_n = 7; net_send_rc = 0;
    CHECK(bio_send_seen(ctx, buf, 16) == 7 && last_fd == 9 && send_calls == 1);
    net_send_rc = LWIP_EAGAIN;
    CHECK(bio_send_seen(ctx, buf, 16) == MBEDTLS_ERR_SSL_WANT_WRITE);
    net_send_rc = LWIP_ECONNRESET;
    CHECK(bio_send_seen(ctx, buf, 16) == -0x004F);
    net_send_rc = LWIP_EPIPE;
    CHECK(bio_send_seen(ctx, buf, 16) == -0x004F);
    net_send_rc = 99;
    CHECK(bio_send_seen(ctx, buf, 16) == -0x004E);

    net_recv_n = 5; net_recv_rc = 0;
    CHECK(bio_recv_seen(ctx, buf, 16) == 5 && last_fd == 9 && recv_calls == 1);
    net_recv_rc = LWIP_EAGAIN;
    CHECK(bio_recv_seen(ctx, buf, 16) == MBEDTLS_ERR_SSL_WANT_READ);
    net_recv_rc = LWIP_ECONNRESET;
    CHECK(bio_recv_seen(ctx, buf, 16) == -0x004F);
    net_recv_rc = LWIP_EPIPE;
    CHECK(bio_recv_seen(ctx, buf, 16) == -0x004F);
    net_recv_rc = 99;
    CHECK(bio_recv_seen(ctx, buf, 16) == -0x004C);

    /* ---- operations ---- */
    CHECK(llgo_tls_handstep(0) == -9);
    handshake_rc = -0x1234;
    CHECK(llgo_tls_handstep(h) == -0x1234);
    handshake_rc = 0;
    CHECK(llgo_tls_handstep(h) == 0);

    int32_t n = 0;
    CHECK(llgo_tls_read(0, buf, 16, &n) == -9);
    ssl_read_rc = 11;
    CHECK(llgo_tls_read(h, buf, 16, &n) == 0 && n == 11);
    ssl_read_rc = -0x50;
    CHECK(llgo_tls_read(h, buf, 16, &n) == -0x50 && n == 0);

    CHECK(llgo_tls_write(0, buf, 16, &n) == -9);
    ssl_write_rc = 13;
    CHECK(llgo_tls_write(h, buf, 16, &n) == 0 && n == 13);
    ssl_write_rc = -0x51;
    CHECK(llgo_tls_write(h, buf, 16, &n) == -0x51 && n == 0);

    bytes_avail = 42;
    CHECK(llgo_tls_bytes_avail(h) == 42);
    CHECK(llgo_tls_bytes_avail(0) == 0);
    close_notify_rc = 0;
    CHECK(llgo_tls_close_notify(h) == 0);
    CHECK(llgo_tls_close_notify(0) == 0);

    CHECK(llgo_tls_version(0) == NULL);
    CHECK(strcmp(llgo_tls_version(h), "TLSv1.3") == 0);
    CHECK(llgo_tls_ciphersuite(0) == NULL);
    CHECK(strcmp(llgo_tls_ciphersuite(h), "TLS_AES_128_GCM_SHA256") == 0);

    /* ---- peer certificate ---- */
    int32_t out_len = 99;
    uint8_t cert_out[8];
    uint8_t raw_cert[4] = {9, 8, 7, 6};
    CHECK(llgo_tls_peer_cert(0, cert_out, 8, &out_len) == TLS_ERR_NO_PEER_CERT);
    CHECK(llgo_tls_peer_cert(h, cert_out, 8, NULL) == TLS_ERR_NO_PEER_CERT);
    peer_cert_is_null = 1;
    CHECK(llgo_tls_peer_cert(h, cert_out, 8, &out_len) == TLS_ERR_NO_PEER_CERT && out_len == 0);
    peer_cert_is_null = 0;
    memset(&peer_cert, 0, sizeof peer_cert);
    CHECK(llgo_tls_peer_cert(h, cert_out, 8, &out_len) == TLS_ERR_NO_PEER_CERT && out_len == 0);
    peer_cert.raw.p = raw_cert;
    peer_cert.raw.len = 0;
    CHECK(llgo_tls_peer_cert(h, cert_out, 8, &out_len) == TLS_ERR_NO_PEER_CERT);
    peer_cert.raw.len = 4;
    CHECK(llgo_tls_peer_cert(h, NULL, 0, &out_len) == 0 && out_len == 4);
    memset(cert_out, 0, sizeof cert_out);
    CHECK(llgo_tls_peer_cert(h, cert_out, 2, &out_len) == 0 && out_len == 4);
    CHECK(cert_out[0] == 9 && cert_out[1] == 8 && cert_out[2] == 0);
    memset(cert_out, 0, sizeof cert_out);
    CHECK(llgo_tls_peer_cert(h, cert_out, 8, &out_len) == 0);
    CHECK(memcmp(cert_out, raw_cert, 4) == 0);

    llgo_tls_free(0);
    llgo_tls_free(h);

    printf("tls_baremetal_test ok\n");
    return 0;
}
