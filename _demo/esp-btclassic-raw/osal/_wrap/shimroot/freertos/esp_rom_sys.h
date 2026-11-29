/* esp_rom_sys.h shim: the ROM console/delay entry points, as plain C
 * symbols the ROM ld scripts provide. esp_rom_software_reset_system only
 * needs a declaration (the fault-reset macro in ecc_ll.h); the never-called
 * path emits no reference, so the symbol need not resolve at link time. */
#ifndef ESP_ROM_SYS_SHIM_H
#define ESP_ROM_SYS_SHIM_H
#include <stdint.h>
int esp_rom_printf(const char *fmt, ...) __attribute__((format(printf, 1, 2)));
void esp_rom_delay_us(uint32_t us);
void esp_rom_software_reset_system(void);
#endif
