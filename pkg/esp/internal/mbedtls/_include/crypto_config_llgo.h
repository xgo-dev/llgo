/* Minimal TF-PSA-Crypto configuration for llgo bare-metal TLS 1.2 + TLS 1.3
 * client (Mbed TLS 4.1.1 / ESP-IDF v6.1.1).
 */
#ifndef CRYPTO_CONFIG_LLGO_H
#define CRYPTO_CONFIG_LLGO_H

/* Platform & core */
#define MBEDTLS_PLATFORM_C
/* Wall-clock certificate validity: compiled in and gated at runtime by
 * pkg/esp/wallclock through the tls glue's time and verify callbacks. */
#define MBEDTLS_HAVE_TIME
#define MBEDTLS_HAVE_TIME_DATE
#define MBEDTLS_PLATFORM_TIME_ALT
#define MBEDTLS_PLATFORM_MS_TIME_ALT
#define MBEDTLS_ASN1_PARSE_C
#define MBEDTLS_ASN1_WRITE_C
#define MBEDTLS_BASE64_C
#define MBEDTLS_PEM_PARSE_C
#define MBEDTLS_PK_C
#define MBEDTLS_PK_PARSE_C
#define MBEDTLS_MD_C

/* PSA Crypto core + hardware external TRNG (eliminates DRBG/entropy static BSS) */
#define MBEDTLS_PSA_CRYPTO_C
#define MBEDTLS_PSA_CRYPTO_EXTERNAL_RNG

/* Symmetric ciphers & AEAD */
#define PSA_WANT_KEY_TYPE_AES               1
#define PSA_WANT_ALG_GCM                    1
#define PSA_WANT_KEY_TYPE_CHACHA20          1
#define PSA_WANT_ALG_CHACHA20_POLY1305      1

/* Hashes & KDFs */
#define PSA_WANT_ALG_SHA_1                  1
#define PSA_WANT_ALG_SHA_256                1
#define PSA_WANT_ALG_SHA_384                1
#define PSA_WANT_ALG_SHA_512                1
#define PSA_WANT_ALG_HMAC                   1
#define PSA_WANT_ALG_HKDF                   1
#define PSA_WANT_ALG_HKDF_EXTRACT           1
#define PSA_WANT_ALG_HKDF_EXPAND            1
#define PSA_WANT_ALG_TLS12_PRF              1
#define PSA_WANT_ALG_TLS12_PSK_TO_MS        1

/* Elliptic curves (ECDHE + ECDSA) */
#define PSA_WANT_KEY_TYPE_ECC_PUBLIC_KEY    1
#define PSA_WANT_KEY_TYPE_ECC_KEY_PAIR_BASIC 1
#define PSA_WANT_KEY_TYPE_ECC_KEY_PAIR_IMPORT 1
#define PSA_WANT_KEY_TYPE_ECC_KEY_PAIR_EXPORT 1
#define PSA_WANT_KEY_TYPE_ECC_KEY_PAIR_GENERATE 1
#define PSA_WANT_ECC_SECP_R1_256            1
#define PSA_WANT_ECC_SECP_R1_384            1
#define PSA_WANT_ECC_MONTGOMERY_255         1
#define PSA_WANT_ALG_ECDH                   1
#define PSA_WANT_ALG_ECDSA                  1
#define PSA_WANT_ALG_DETERMINISTIC_ECDSA    1

/* RSA verification */
#define PSA_WANT_KEY_TYPE_RSA_PUBLIC_KEY    1
#define PSA_WANT_KEY_TYPE_RSA_KEY_PAIR_BASIC 1
#define PSA_WANT_ALG_RSA_PKCS1V15_SIGN      1
#define PSA_WANT_ALG_RSA_PKCS1V15_CRYPT     1
#define PSA_WANT_ALG_RSA_PSS                1
#define PSA_WANT_ALG_RSA_OAEP               1

/* Size optimizations */
#define MBEDTLS_AES_ROM_TABLES
#define MBEDTLS_SHA256_SMALLER
#define MBEDTLS_ECP_NIST_OPTIM
#define MBEDTLS_ECP_WINDOW_SIZE             2
#define MBEDTLS_ECP_MAX_BITS                384

#endif /* CRYPTO_CONFIG_LLGO_H */
