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

/* Idle light-sleep hook glue. The runtime's S31 idle backend exposes the
 * installer; the hook itself is the Go function exported by
 * pm_baremetal_esp32s31.go. Keeping the installer call here means the
 * runtime object never references a symbol that only exists when pkg/esp/pm
 * is linked. */
extern void llgo_s31_set_idle_light_sleep_hook(int (*fn)(uint32_t));
extern int llgo_pm_s31_idle_light_sleep(uint32_t us);

void llgo_pm_s31_set_idle_light_sleep(int enable)
{
    llgo_s31_set_idle_light_sleep_hook(
        enable ? llgo_pm_s31_idle_light_sleep : (int (*)(uint32_t))0);
}
