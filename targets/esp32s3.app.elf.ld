# ESP32-S3 baremetal application layout (flash XIP).
#
# The boot entry point call_start_cpu0 lives in IRAM together with the Xtensa
# exception vector table; everything else runs from the flash XIP windows
# mapped by that startup code:
#   .text   -> IROM at 0x42000000 (entries 0..irom_pages-1)
#   .rodata -> DROM at 0x3C000000 + irom_pages*64KiB (shared MMU table)
#
# Writable data and stack sit in the DRAM view of SRAM1; .iram_dummy skips the
# same physical span in the IRAM view so code and data never overlap.

ENTRY(call_start_cpu0)
_heapEnd = HEAP_END;

SECTIONS
{
  /* Stack at the bottom of DRAM: stack overflow hits the heap, not code. */
  .stack (NOLOAD) :
  {
    _stack_end = .;
    . = ALIGN(16);
    . += STACK_SIZE;
    __stack = .;
    . = ALIGN(16);
    _stack_top = __stack;
  } > dram_seg

  .data :
  {
    /* ESP-IDF application descriptor (bootloader path): the image writer
       emits .data as the first RAM segment, so this lands at image offset
       0x20 where the bootloader validates the app. */
    KEEP(*(.appdesc))
    _data_start = .;
    *(.data .data.* .gnu.linkonce.d.*)
    *(.dram1 .dram1.*)
    SORT(CONSTRUCTORS)
    *(.data1)
    /* Physical flash pages patched by the ESP image writer (see
       internal/firmware/esp.go); the startup code reads them to build the
       cache MMU table. */
    _irom_flash_addr = ABSOLUTE(.);
    LONG(0);
    _drom_flash_addr = ABSOLUTE(.);
    LONG(0);
    . = ALIGN(4);
    _edata = .; PROVIDE (edata = .);
  } > dram_seg

  .sdata :
  {
    PROVIDE(__global_pointer$ = . + 0x800);
    *(.srodata.cst16) *(.srodata.cst8) *(.srodata.cst4) *(.srodata.cst2)
    *(.srodata .srodata.*)
    *(.sdata .sdata.* .gnu.linkonce.s.*)
  } > dram_seg

  .bss (NOLOAD) :
  {
    __bss_start = .;
    *(.dynsbss)
    *(.sbss .sbss.* .gnu.linkonce.sb.*)
    *(.scommon)
    *(.dynbss)
    *(.bss .bss.* .gnu.linkonce.b.*)
    /* lwIP and the WiFi glue park large static tables in .psram_bss.*; with
       no PSRAM on this target they belong in .bss. */
    *(.psram_bss .psram_bss.*)
    *(COMMON)
    . = ALIGN(16);
    _end = .; PROVIDE (end = .);
  } > dram_seg

  ASSERT(_end <= ORIGIN(dram_seg) + LENGTH(dram_seg), "ESP32-S3: DRAM region overflowed")

  /* IRAM and DRAM alias the same SRAM1 cells, 0x6F0000 apart. Reserve the
     DRAM-occupied span in the IRAM view before placing IRAM code. */
  .iram_dummy (NOLOAD) :
  {
    . += SIZEOF(.stack) + SIZEOF(.data) + SIZEOF(.sdata) + SIZEOF(.bss);
    . = ALIGN(16);
  } > iram_seg

  .iram : ALIGN(4)
  {
    /* Boot entry point and its literal pool */
    *(.literal.call_start_cpu0)
    *(.text.call_start_cpu0)

    /* Xtensa window overflow/underflow vectors, 0x400-aligned */
    . = ALIGN(0x400);
    KEEP(*(.text.exception_vectors))

    /* Any other code explicitly marked for RAM execution (e.g. the SPI
       flash driver's .iram.flash section). The wildcard also pulls in the
       .iram.flash.literal pool that clang emits beside it, so flash-resident
       literals never fault while the cache is suspended. */
    *(.literal.iram .literal.iram.*)
    *(.iram .iram.*)
    *(.text.iram.*)
    *(.iram.flash .iram.flash.*)

    _iram_end = .;
  } > iram_seg

  .text : ALIGN(4)
  {
    _irom_start = .;
    KEEP(*(.text._start))
    KEEP(*(SORT_NONE(.init)))
    /* Xtensa l32r reaches a literal pool within +-256 KiB. Keep each input
       file's literal sections next to its code by listing the patterns in a
       single wildcard block: the linker walks input files/sections in order,
       so .literal.<func> lands beside .text.<func>. Pooling every literal at
       the start of .text breaks once the image exceeds ~256 KiB. */
    *(.literal .literal.* .literal1 .literal1.* .text .stub .text.* .gnu.linkonce.t.*
      .wifi0iram .wifi0iram.* .wifirxiram .wifirxiram.*
      .wifislpiram .wifislpiram.* .wifiorslpiram .wifiorslpiram.*
      .wifislprxiram .wifislprxiram.* .wifiextrairam .wifiextrairam.*
      .coexiram .coexiram.* .coexsleepiram .coexsleepiram.*
      .iram1 .iram1.*)
    *(.gnu.warning)
    /* crt1-boards.S is pulled late from libcrt0; keep the wrapped exit stub
       beside it at the end of .text so a large image cannot exceed the
       Xtensa call8 range. lib.c puts the function in .wrap_exit (not
       .text.*) so the wildcard above cannot pull it back to its input-file
       position; its literal section must sit next to it for l32r. */
    KEEP(*(.wrap_exit.literal))
    KEEP(*(.wrap_exit))
    KEEP(*(SORT_NONE(.fini)))
    . = ALIGN(4);
    _irom_end = .;
    PROVIDE(__etext = .);
    PROVIDE(_etext = .);
    PROVIDE(etext = .);
  } > irom_seg

  _irom_mmu_pages = (_irom_end - _irom_start + 0xFFFF) / 0x10000;
  _drom_mmu_index = _irom_mmu_pages;

  /* Advance DROM to the first MMU entry after the IROM pages. */
  .drom_dummy (NOLOAD) :
  {
    . += _irom_mmu_pages * 0x10000;
  } > drom_seg

  .rodata : ALIGN(4)
  {
    _drom_start = .;
    /* Read-only Go tables the build moved out of SRAM .data (allow-list in
       internal/build/espdrom.go); they are read straight from flash. */
    *(.dromdata .dromdata.*)
    *(.rodata .rodata.* .gnu.linkonce.r.*)
    *(.rodata_wlog*)
    *(.rodata1)
    *(.sdata2 .sdata2.* .gnu.linkonce.s2.*)
    . = ALIGN(4);
    PROVIDE_HIDDEN (__preinit_array_start = .);
    KEEP (*(.preinit_array))
    PROVIDE_HIDDEN (__preinit_array_end = .);
    PROVIDE_HIDDEN (__init_array_start = .);
    KEEP (*(SORT_BY_INIT_PRIORITY(.init_array.*) SORT_BY_INIT_PRIORITY(.ctors.*)))
    KEEP (*(.init_array EXCLUDE_FILE (*crtbegin.o *crtbegin?.o *crtend.o *crtend?.o ) .ctors))
    PROVIDE_HIDDEN (__init_array_end = .);
    PROVIDE_HIDDEN (__fini_array_start = .);
    KEEP (*(SORT_BY_INIT_PRIORITY(.fini_array.*) SORT_BY_INIT_PRIORITY(.dtors.*)))
    KEEP (*(.fini_array EXCLUDE_FILE (*crtbegin.o *crtbegin?.o *crtend.o *crtend?.o ) .dtors))
    PROVIDE_HIDDEN (__fini_array_end = .);
    KEEP (*crtbegin.o(.ctors))
    KEEP (*crtbegin?.o(.ctors))
    KEEP (*(EXCLUDE_FILE (*crtend.o *crtend?.o ) .ctors))
    KEEP (*(SORT(.ctors.*)))
    KEEP (*(.ctors))
    KEEP (*crtbegin.o(.dtors))
    KEEP (*crtbegin?.o(.dtors))
    KEEP (*(EXCLUDE_FILE (*crtend.o *crtend?.o ) .dtors))
    KEEP (*(SORT(.dtors.*)))
    KEEP (*(.dtors))
    . = ALIGN(4);
    _drom_end = .;
  } > drom_seg

  _drom_mmu_pages = (_drom_end - _drom_start + 0xFFFF) / 0x10000;

  /* Heap: start after the IRAM section (mapped back into DRAM), stop before
     the ROM-reserved top of SRAM. */
  _heapStart = ALIGN(_iram_end - I_D_SRAM_OFFSET, 16);
  _globals_start = ALIGN(_data_start, 4);
  _globals_end = ALIGN(_end, 4);
PROVIDE(__heap_start = _heapStart);
PROVIDE(__heap_end = _heapEnd);

  ASSERT(_irom_mmu_pages + _drom_mmu_pages <= 512, "ESP32-S3: flash mapping exceeds MMU entries")

  /* Stabs/DWARF sections (kept for the symbolizer). */
  .stab          0 : { *(.stab) }
  .stabstr       0 : { *(.stabstr) }
  .stab.excl     0 : { *(.stab.excl) }
  .stab.exclstr  0 : { *(.stab.exclstr) }
  .stab.index    0 : { *(.stab.index) }
  .stab.indexstr 0 : { *(.stab.indexstr) }
  .line           0 : { *(.line) }
  .comment       0 : { *(.comment) }
  .gnu.build.attributes : { *(.gnu.build.attributes .gnu.build.attributes.*) }
  .debug          0 : { *(.debug) }
  .debug_srcinfo  0 : { *(.debug_srcinfo) }
  .debug_sfnames  0 : { *(.debug_sfnames) }
  .debug_aranges  0 : { *(.debug_aranges) }
  .debug_pubnames 0 : { *(.debug_pubnames) }
  .debug_info     0 : { *(.debug_info .gnu.linkonce.wi.*) }
  .debug_abbrev   0 : { *(.debug_abbrev) }
  .debug_line     0 : { *(.debug_line .debug_line.* .debug_line_end) }
  .debug_frame    0 : { *(.debug_frame) }
  .debug_str      0 : { *(.debug_str) }
  .debug_loc      0 : { *(.debug_loc) }
  .debug_macinfo  0 : { *(.debug_macinfo) }
  .debug_weaknames 0 : { *(.debug_weaknames) }
  .debug_funcnames 0 : { *(.debug_funcnames) }
  .debug_typenames 0 : { *(.debug_typenames) }
  .debug_varnames  0 : { *(.debug_varnames) }
  .debug_pubtypes 0 : { *(.debug_pubtypes) }
  .debug_macro    0 : { *(.debug_macro) }
  .debug_addr     0 : { *(.debug_addr) }
  .gnu.attributes 0 : { KEEP (*(.gnu.attributes)) }
  /DISCARD/ : { *(.note.GNU-stack) *(.gnu_debuglink) *(.gnu.lto_*)
                *(.eh_frame) *(.eh_frame_hdr) *(.eh_frame_entry) *(.eh_frame.*)
                *(.gcc_except_table .gcc_except_table.*) }
}
