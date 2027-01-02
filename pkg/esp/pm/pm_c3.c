//go:build llgo && baremetal && esp32c3

#if defined(__riscv)

/* ROM ticks-per-microsecond update for the ESP32-C3 CPU frequency backend.
 * The address is the ROM entry ets_update_cpu_frequency (esp32c3.rom.ld),
 * the same one targets/device/esp/esp32c3-flash.c uses at boot. */
#include <stdint.h>

#define LLGO_C3_ROM_ETS_UPDATE_CPU_FREQ 0x40000588u

void llgo_pm_c3_update_cpu_frequency(uint32_t mhz)
{
    ((void (*)(uint32_t))LLGO_C3_ROM_ETS_UPDATE_CPU_FREQ)(mhz);
}

#endif
