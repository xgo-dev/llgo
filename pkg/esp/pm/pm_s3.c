//go:build llgo && baremetal && esp32s3

#if defined(__XTENSA__)

/* ROM ets_update_cpu_frequency for the ESP32-S3 bare-metal clock switch.
 *
 * The ROM entry keeps the ticks-per-us variable behind ets_delay_us in step
 * with the core. It is called at its fixed address (0x40001a4c, pinned in
 * esp32s3.rom.ld) so the package links without pulling in the ROM linker
 * script; the boot clock switch in targets/device/esp/esp32s3.c calls the
 * same entry.
 *
 * The runtime clock is the Xtensa CCOUNT cycle counter, which ticks at the
 * CPU frequency. The dev runtime reads a fixed boot rate (llgoTimeTicksPerUs
 * in targets/device/esp/esp32s3.c); a tick-rate hook for the clock switch is
 * still a runtime integration item, so only the ROM variable is updated.
 */
#include <stdint.h>

void llgo_pm_s3_update_cpu_frequency(uint32_t mhz)
{
    ((void (*)(uint32_t))0x40001a4cu)(mhz);
}

#endif /* defined(__XTENSA__) */
