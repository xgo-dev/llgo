# Memory layout for the ESP32-S3 baremetal target.
#
# The ESP32-S3 has 512 KiB of internal SRAM:
#   - SRAM0 (32 KiB) 0x40370000-0x40378000: shared with the instruction cache
#     when flash XIP is enabled, so the linker never places static data there.
#   - SRAM1 (416 KiB) is dual-mapped: instruction-bus view at 0x40378000 and
#     data-bus view at 0x3FC88000 (offset 0x6F0000). Both MEMORY regions cover
#     the same physical cells, so the linker script places DRAM first and
#     skips the used DRAM span in the IRAM region with a NOLOAD dummy section.
#   - The top of the DRAM window (0x3FCEB710-0x3FCF0000) belongs to the ROM and
#     must not be handed to the collector heap.
#
# Flash XIP windows: DROM at 0x3C000000 (data readable), IROM at 0x42000000
# (instruction fetch). Both decode through the same 512-entry, 64 KiB-page MMU
# table, indexed by the linear address; the startup code maps IROM first and
# DROM directly after it (the linker reserves the matching dummy DROM span).

SRAM_DRAM_START = 0x3FC88000;
SRAM_LEN = 0x68000;             /* 416 KiB dual-mapped SRAM1 */
IRAM_START = 0x40378000;        /* instruction-bus view of SRAM1 */
I_D_SRAM_OFFSET = 0x6F0000;     /* IRAM addr - DRAM addr */
IROM_START = 0x42000000;
IROM_LEN = 0x800000;            /* 8 MiB flash image window */
DROM_START = 0x3C000000;
DROM_LEN = 0x1000000;           /* 16 MiB data window (upper half is PSRAM) */

STACK_SIZE = 16K;
HEAP_END = 0x3FCEB710;          /* SOC_ROM_STACK_START: top of ROM-reserved RAM */

MEMORY
{
  dram_seg (RW) : org = SRAM_DRAM_START, len = SRAM_LEN
  iram_seg (RX) : org = IRAM_START, len = SRAM_LEN
  irom_seg (RX) : org = IROM_START, len = IROM_LEN
  drom_seg (R)  : org = DROM_START, len = DROM_LEN
}

INCLUDE "targets/esp32s3.app.elf.ld";
