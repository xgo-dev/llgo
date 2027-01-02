# ESP32-S31 f-flash target with the Bluedroid/WiFi OSAL SRAM window reserved.
# Radio builds opt in through this target; plain esp32s31-f-flash leaves the
# arena empty and gives the slack to the Go heap.

/* radio/s31_arena.c contributes a 60 KiB .wifiarena placeholder; add
 * 84 KiB here to provide a 144 KiB OSAL SRAM window. WiFi + BT/BLE
 * coexistence needs the extra headroom beyond the 128 KiB WiFi-only setup:
 * the controller's SRAM-only packed-pointer allocations and vendor task
 * stacks exhaust 128 KiB, causing small btdm allocations to fail. */
/* The radio layout keeps the full 144 KiB OSAL/coex window; the shared
 * 32K stack would overlap .wifiarena in SRAM, so radio builds use a 20K
 * stack (still 2.5x the original 8K stack; BT/BLE/WiFi callbacks fit). */
STACK_SIZE = 20K;
S31_OSAL_ARENA_RESERVE = 86016;
INCLUDE "targets/esp32s31-f-flash.memory.ld"
