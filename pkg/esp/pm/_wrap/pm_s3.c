/* ROM ets_update_cpu_frequency for the ESP32-S3 bare-metal clock switch.
 *
 * The ROM entry keeps the ticks-per-us variable behind ets_delay_us in step
 * with the core. It is called at its fixed address (0x40001a4c, pinned in
 * esp32s3.rom.ld) so the package links without pulling in the ROM linker
 * script; the boot clock switch in targets/device/esp/esp32s3.c calls the
 * same entry.
 *
 * The runtime clock is the Xtensa CCOUNT cycle counter, which ticks at the
 * CPU frequency; llgoS3SetTicksPerUs (in the runtime's clock_xtensa_s3.c)
 * updates the rate every ticks-to-nanoseconds conversion reads.
 */
#include <stdint.h>

extern void llgoS3SetTicksPerUs(unsigned int mhz);

void llgo_pm_s3_update_cpu_frequency(uint32_t mhz)
{
    ((void (*)(uint32_t))0x40001a4cu)(mhz);
    llgoS3SetTicksPerUs(mhz);
}
