//go:build llgo && baremetal && esp32s31

#if defined(__riscv)

/* ROM ets_update_cpu_frequency for the ESP32-S31 bare-metal clock switch.
 *
 * The ROM entry keeps the ticks-per-us variable behind ets_delay_us in step
 * with the core. It is called at its fixed address (0x2f800044, pinned in
 * esp32s31.rom.ld) so the package links without pulling in the ROM linker
 * script; the boot clock switch in targets/device/esp/esp32s31.c calls the
 * same entry.
 */
#include <stdint.h>

extern void llgoS31SetTicksPerUs(unsigned int mhz) __attribute__((weak));

void llgo_pm_s31_update_cpu_frequency(uint32_t mhz)
{
    ((void (*)(uint32_t))0x2f800044u)(mhz);
    if (llgoS31SetTicksPerUs != 0) {
        llgoS31SetTicksPerUs(mhz);
    }
}

#endif /* defined(__riscv) */
