/* cc.h - the compiler/processor layer for the RISC-V RV32IMC bare-metal
 * target (rv32imc, little-endian, soft-float, newlib-esp32 libc). lwIP's
 * own headers supply everything else (lwip/arch.h includes this file as
 * "arch/cc.h").
 */
#ifndef LWIP_CC_H_PORT
#define LWIP_CC_H_PORT

#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
/* LWIP_TIMEVAL_PRIVATE=0: lwip_select takes the libc timeval (the comment
 * in lwip/sockets.h asks for the include here). */
#include <sys/time.h>
/* LWIP_PROVIDE_ERRNO=0 (default): lwip/errno.h and the socket layer use the
 * libc errno (picolibc numbering - the same values pkg/esp/net's ErrName
 * maps). */
#include <errno.h>
#include <fcntl.h>

/* RV32 is little-endian. (newlib's <sys/endian.h>-ish defines already
 * provide the _BYTE_ORDER triple; guard ours.) */
#ifndef BYTE_ORDER
#define BYTE_ORDER LITTLE_ENDIAN
#endif
#ifndef LITTLE_ENDIAN
#define LITTLE_ENDIAN 1234
#endif

/* lwIP types. */
typedef uint8_t   u8_t;
typedef int8_t    s8_t;
typedef uint16_t  u16_t;
typedef int16_t   s16_t;
typedef uint32_t  u32_t;
typedef int32_t   s32_t;
typedef uintptr_t mem_ptr_t;

/* Native byte swaps (rv32ic has no swap instruction; the compiler lowers
 * the builtins to the shift-or sequence). */
#define LWIP_PLATFORM_BYTESWAP 1
#define LWIP_PLATFORM_HTONS(x) ((u16_t)__builtin_bswap16(x))
#define LWIP_PLATFORM_HTONL(x) ((u32_t)__builtin_bswap32(x))

/* Diagnostics go straight to the console (newlib write -> USB-Serial/JTAG,
 * the same path every demo line uses). One line per call, no locking: the
 * cooperative scheduler serializes contexts anyway. */
#define LWIP_PLATFORM_DIAG(x) do { printf x; } while (0)
#define LWIP_PLATFORM_ASSERT(x) do {                                  \
    printf("lwip assert: %s at %s:%d\n", (const char *)(x),           \
           __FILE__, __LINE__);                                       \
    for (;;) { }                                                      \
} while (0)

/* Packed structs (the wire-format headers lwIP defines). */
#define PACK_STRUCT_BEGIN
#define PACK_STRUCT_END
#define PACK_STRUCT_STRUCT __attribute__((packed))
#define PACK_STRUCT_FIELD(x) x

/* DNS transaction IDs from the cycle counter - no libc rand() dependency. */
#define LWIP_RAND() ((u32_t)llgo_osal_esp_timer_get_time() ^ 0x9e3779b9u)
extern int64_t llgo_osal_esp_timer_get_time(void);

#endif /* LWIP_CC_H_PORT */
