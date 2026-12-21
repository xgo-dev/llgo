#include <stdint.h>
#include <stdbool.h>
#include <stddef.h>
#include "esp_private/wifi_os_adapter.h"
/* Local C-only stubs: every slot returns its zero value without touching
 * Go or the OSAL. Discriminator for the board 258 - if init passes with
 * this table, the real table forwarders break blob state; if it still
 * fails, the check is on the config body itself. */

/* discriminator table: same version/magic, C stub slots */
wifi_osi_funcs_t s31_wifi_osi_funcs_cstub = {
    ._version = ESP_WIFI_OS_ADAPTER_VERSION,
    ._magic = ESP_WIFI_OS_ADAPTER_MAGIC,
};