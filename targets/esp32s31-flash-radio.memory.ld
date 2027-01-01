# ESP32-S31 flash target with the Bluedroid/WiFi OSAL SRAM window reserved.
# Radio builds opt in through this target; plain esp32s31-flash leaves the
# arena empty and gives the slack to the Go heap.

S31_OSAL_ARENA_RESERVE = 131072;
INCLUDE "targets/esp32s31-flash.memory.ld"
