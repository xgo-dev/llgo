/* Minimal bare-metal TLS 1.2 + TLS 1.3 client configuration for llgo
 * (Mbed TLS 4.1.1 from ESP-IDF v6.1.1, shared RV32IMC static archive for
 * ESP32-C3 and ESP32-S31).
 *
 * Designed for low-SRAM embedded targets:
 *   - Client-only (no server / DTLS / debug strings / error tables)
 *   - 8 KiB RX buffer (fits the C3 WiFi arena shared with the radio blob) +
 *     4 KiB TX buffer + variable buffer length (saves ~12 KiB SRAM/conn)
 *   - Hardware TRNG via MBEDTLS_PSA_CRYPTO_EXTERNAL_RNG (near-zero static BSS)
 *   - Certificate date checks are compiled in (MBEDTLS_HAVE_TIME_DATE in
 *     crypto_config_llgo.h) and gated at runtime by the wall clock: an
 *     unanchored clock clears the expired/future flags in the tls verify
 *     callback, keeping the old date-unchecked behavior until
 *     pkg/esp/wallclock is set (e.g. by pkg/esp/sntp.Sync)
 */
#ifndef MBEDTLS_CONFIG_LLGO_H
#define MBEDTLS_CONFIG_LLGO_H

/* X.509 certificate parsing and verification */
#define MBEDTLS_X509_USE_C
#define MBEDTLS_X509_CRT_PARSE_C
#define MBEDTLS_X509_RSASSA_PSS_SUPPORT

/* TLS 1.2 + TLS 1.3 client stack */
#define MBEDTLS_SSL_TLS_C
#define MBEDTLS_SSL_CLI_C
#define MBEDTLS_SSL_PROTO_TLS1_2
#define MBEDTLS_SSL_PROTO_TLS1_3
#define MBEDTLS_SSL_TLS1_3_COMPATIBILITY_MODE
#define MBEDTLS_SSL_TLS1_3_KEY_EXCHANGE_MODE_EPHEMERAL_ENABLED
#define MBEDTLS_SSL_KEYING_MATERIAL_EXPORT

/* Common TLS extensions */
#define MBEDTLS_SSL_SERVER_NAME_INDICATION
#define MBEDTLS_SSL_EXTENDED_MASTER_SECRET
#define MBEDTLS_SSL_RENEGOTIATION
#define MBEDTLS_SSL_MAX_FRAGMENT_LENGTH
#define MBEDTLS_SSL_ALPN
#define MBEDTLS_SSL_KEEP_PEER_CERTIFICATE

/* Key exchanges (TLS 1.2) */
#define MBEDTLS_KEY_EXCHANGE_ECDHE_RSA_ENABLED
#define MBEDTLS_KEY_EXCHANGE_ECDHE_ECDSA_ENABLED

/* Memory-tuned I/O buffers */
#define MBEDTLS_SSL_IN_CONTENT_LEN  8192
#define MBEDTLS_SSL_OUT_CONTENT_LEN 4096
#define MBEDTLS_SSL_VARIABLE_BUFFER_LENGTH

/* AES/SHA smaller tables to save Flash/RAM */
#define MBEDTLS_AES_ROM_TABLES
#define MBEDTLS_SHA256_SMALLER

#endif /* MBEDTLS_CONFIG_LLGO_H */
