# Memory layout for the ESP32-S3 PSRAM target booted by the ESP-IDF
# second-stage bootloader.
#
# The bootloader maps the application's DROM/IROM segments into the S3 flash
# cache MMU and copies the RAM segments (.data/.iram) into SRAM.  Segment data
# offsets in the image file must agree with their virtual addresses modulo the
# fixed 64 KiB S3 MMU page size; the explicit VMAs below derive from the exact
# segment sizes and the image/segment header sizes.  The image writer
# (binary-format esp32s3-flash) emits segments in this order: .data, .iram,
# .rodata (DROM), .text (IROM).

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

ENTRY(call_start_cpu0)
_heapEnd = HEAP_END;

SECTIONS
{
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
    /* First RAM segment: the bootloader validates the app descriptor at
       image offset 0x20, the start of this segment's data. */
    KEEP(*(.appdesc))
    _data_start = .;
    *(.data .data.* .gnu.linkonce.d.*)
    *(.dram1 .dram1.*)
    SORT(CONSTRUCTORS)
    *(.data1)
    PROVIDE(__global_pointer$ = . + 0x800);
    *(.srodata.cst16) *(.srodata.cst8) *(.srodata.cst4) *(.srodata.cst2)
    *(.srodata .srodata.*)
    *(.sdata .sdata.* .gnu.linkonce.s.*)
    . = ALIGN(4);
    _edata = .; PROVIDE (edata = .);
    . = ALIGN(16);
  } > dram_seg

  .bss (NOLOAD) :
  {
    __bss_start = .;
    *(.dynsbss)
    *(.sbss .sbss.* .gnu.linkonce.sb.*)
    *(.scommon)
    *(.dynbss)
    *(.bss .bss.* .gnu.linkonce.b.*)
    *(.psram_bss .psram_bss.*)
    *(COMMON)
    . = ALIGN(16);
    _end = .; PROVIDE (end = .);
  } > dram_seg

  ASSERT(_end <= ORIGIN(dram_seg) + LENGTH(dram_seg), "ESP32-S3: DRAM region overflowed")

  .iram_dummy (NOLOAD) :
  {
    . += SIZEOF(.stack) + SIZEOF(.data) + SIZEOF(.bss);
    . = ALIGN(16);
  } > iram_seg

  .iram : ALIGN(4)
  {
    *(.literal.call_start_cpu0)
    *(.text.call_start_cpu0)
    . = ALIGN(0x400);
    KEEP(*(.text.exception_vectors))
    *(.literal.iram .literal.iram.*)
    *(.iram .iram.*)
    *(.text.iram.*)
    *(.iram.flash .iram.flash.*)
    . = ALIGN(4);
    _iram_end = .;
  } > iram_seg

  IMAGE_HEADER_SIZE = 24;
  SEGMENT_HEADER_SIZE = 8;
  /* The S3 bootloader treats the two mapped segments in image order as
     DROM then IROM (shared MMU table), so .rodata is emitted before .text. */
  _rodata_off = IMAGE_HEADER_SIZE
              + SEGMENT_HEADER_SIZE + SIZEOF(.data)
              + SEGMENT_HEADER_SIZE + SIZEOF(.iram)
              + SEGMENT_HEADER_SIZE;
  _drom_mmu_index = 64;

  .rodata 0x3C000000 + _drom_mmu_index * 0x10000 + (_rodata_off & 0xFFFF) : ALIGN(4)
  {
    _drom_start = .;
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
  _text_off = _rodata_off + SIZEOF(.rodata) + SEGMENT_HEADER_SIZE;

  .text 0x42000000 + (_text_off & 0xFFFF) : ALIGN(4)
  {
    _irom_start = .;
    KEEP(*(.text._start))
    KEEP(*(SORT_NONE(.init)))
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
  _psram_mmu_index = _drom_mmu_index + _drom_mmu_pages;

  _heapStart = ALIGN(_iram_end - I_D_SRAM_OFFSET, 16);
  _globals_start = ALIGN(_data_start, 4);
  _globals_end = ALIGN(_end, 4);
PROVIDE(__heap_start = _heapStart);
PROVIDE(__heap_end = _heapEnd);

  ASSERT(_irom_mmu_pages <= _drom_mmu_index, "ESP32-S3: IROM mapping overlaps DROM entries")
  ASSERT(_psram_mmu_index <= 512, "ESP32-S3: flash mapping exceeds MMU entries")

  .stab          0 : { *(.stab) }
  .stabstr       0 : { *(.stabstr) }
  .stab.excl     0 : { *(.stab.excl) }
  .stab.exclstr  0 : { *(.stab.exclstr) }
  .stab.index    0 : { *(.stab.index) }
  .stab.indexstr 0 : { *(.stab.indexstr) }
  .line          0 : { *(.line) }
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
