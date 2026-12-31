# Memory layout for the ESP32-S3 baremetal target with octal PSRAM.
#
# Everything the base esp32s3 target defines stays in place; this file only
# adds the linker-side facts the PSRAM bring-up needs.
#
# The 512-entry MMU table is shared by the IROM window (0x42000000) and the
# DROM window (0x3C000000): the hardware indexes both by
# (vaddr & 0x1FFFFFF) >> 16, so the two windows overlap in the table and the
# base layout maps IROM at entries [0, _irom_mmu_pages) and DROM at
# [_irom_mmu_pages, _irom_mmu_pages + _drom_mmu_pages). The PSRAM mapping
# starts at the first free entry after them and grows upward inside the DROM
# window: _psram_vaddr = 0x3C000000 + _psram_mmu_index * 64 KiB.
# targets/device/esp/esp32s3-psram.c maps the pages and hands the span to the
# collector.
INCLUDE "targets/esp32s3.memory.ld"

_psram_mmu_index = _irom_mmu_pages + _drom_mmu_pages;
