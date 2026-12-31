/* netinet/in.h shim: the byte-order macros Bluedroid's bt_defs.h pulls via
 * <arpa/inet.h>. RISC-V is little-endian; the RISC-V bswap builtins are the
 * compiler's job, plain shifts are correct and constant-fold. */
#ifndef NETINET_IN_SHIM_H
#define NETINET_IN_SHIM_H
#include <stdint.h>

static inline uint32_t htonl(uint32_t v) {
    return ((v & 0xffu) << 24) | ((v & 0xff00u) << 8) | ((v >> 8) & 0xff00u) | (v >> 24);
}
static inline uint32_t ntohl(uint32_t v) { return htonl(v); }
static inline uint16_t htons(uint16_t v) {
    return (uint16_t)(((v & 0xffu) << 8) | (v >> 8));
}
static inline uint16_t ntohs(uint16_t v) { return htons(v); }

#endif
