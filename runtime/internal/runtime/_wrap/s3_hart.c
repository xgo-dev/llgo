/* HP core identity for the ESP32-S3 fiber runtime.
 *
 * Go cannot express a special-register read, and the per-core current-G
 * slots (g_esp32s31.go) need the core id on every getg(). This object is
 * compiled into the runtime core for the esp32s3 targets (see
 * z_hart_files_esp32s3.go), so every S3 binary links it, whether or not it
 * uses pkg/esp/core1.
 *
 * PRID bit 13 is the core id on the dual-core Xtensa LX7 (the same read
 * xt_utils_get_core_id uses).
 */
#include <stdint.h>

uint32_t llgo_core1_hart(void)
{
    uint32_t id;
    __asm__ volatile("rsr.prid %0\n"
                     "extui %0, %0, 13, 1"
                     : "=r"(id));
    return id;
}
