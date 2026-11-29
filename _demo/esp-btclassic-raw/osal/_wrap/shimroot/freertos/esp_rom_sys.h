/* esp_rom_sys.h shim: the ROM console/delay entry points, as plain C
 * symbols the ROM ld scripts provide. */
#ifndef ESP_ROM_SYS_SHIM_H
#define ESP_ROM_SYS_SHIM_H
#include <stdint.h>
int esp_rom_printf(const char *fmt, ...) __attribute__((format(printf, 1, 2)));
void esp_rom_delay_us(uint32_t us);
#endif
