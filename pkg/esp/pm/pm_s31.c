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

void llgo_pm_s31_update_cpu_frequency(uint32_t mhz)
{
    ((void (*)(uint32_t))0x2f800044u)(mhz);
}

/* The idle light-sleep hook (llgo_s31_set_idle_light_sleep_hook and
 * llgo_s31_clock_add_ticks in the old runtime) has no counterpart in the dev
 * runtime yet; see pm_baremetal_esp32s31.go for the policy side that stays
 * host-testable. */

#endif /* defined(__riscv) */
