/* Voice demos call Opus encode/decode on the main C stack; its SILK/CELT
 * frames need more than the default 8 KiB S31 stack.  The plain f-flash
 * profile reserves only the 60 KiB WiFi arena, leaving enough SRAM for a
 * 32 KiB stack while the Go collector spills large buffers to PSRAM. */
STACK_SIZE = 32K;
INCLUDE "targets/esp32s31-f-flash.memory.ld"
