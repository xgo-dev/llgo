# ESP32-S31 f-flash target with the Bluedroid/WiFi OSAL SRAM window reserved.
# Radio builds opt in through this target; plain esp32s31-f-flash leaves the
# arena empty and gives the slack to the Go heap.

S31_OSAL_ARENA_RESERVE = 131072;
INCLUDE "targets/esp32s31-f-flash.memory.ld"
