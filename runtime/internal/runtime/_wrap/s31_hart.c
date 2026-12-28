/* HP hart identity for the ESP32-S31 fiber runtime.
 *
 * Go cannot express a CSR read, and the per-hart current-G slots
 * (g_esp32s31.go) need the hart id on every getg(). This object is compiled
 * into the runtime core for the esp32s31 targets (see
 * z_hart_files_esp32s31.go), so every S31 binary links it, whether or not it
 * uses pkg/esp/core1.
 *
 * csrr mhartid is read-only, needs no masking or fence, and is valid in
 * M mode on both HP cores.
 */
#include <stdint.h>

uint32_t llgo_core1_hart(void)
{
    uint32_t hart;
    __asm__ volatile("csrr %0, mhartid" : "=r"(hart) :: "memory");
    return hart;
}
