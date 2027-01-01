//go:build llgo && baremetal && esp32s31

#if defined(__riscv) && defined(ESPRADIO_S31)
#include <stdint.h>

/* S31 WiFi/BT OSAL SRAM window. The dev S31 linker script exposes the
 * .wifiarena input section as __osal_arena_start/end; keep the default small
 * enough that the Go collector heap still has room on the SRAM-only profile.
 * A build can override the size with -DLLGO_S31_OSAL_ARENA_BYTES. */
#ifndef LLGO_S31_OSAL_ARENA_BYTES
#define LLGO_S31_OSAL_ARENA_BYTES (60u * 1024u)
#endif

__attribute__((used, aligned(16), section(".wifiarena")))
static uint8_t s31_osal_arena[LLGO_S31_OSAL_ARENA_BYTES];
#endif
