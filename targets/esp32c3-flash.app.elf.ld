# ESP32-C3 application layout for the flash (XIP) target, booted through the
# ESP-IDF second-stage bootloader.
#
# The image writer emits one segment per non-empty output section, sorted by
# virtual address ascending, each preceded by an 8-byte segment header, all
# behind a 24-byte image header. The read-only segment (VMAs at 0x3c000000)
# therefore comes first and its data starts at image offset 0x20, exactly
# where the bootloader reads the ESP-IDF application descriptor — provided by
# the .appdesc linker input. The writable segment (VMAs at 0x3fc80000) and
# the code segment (VMAs at 0x42000000) follow in ascending-VMA order, which
# is also the DROM->IROM order the bootloader maps by address range.
#
# The bootloader maps each mapped segment's 64 KiB MMU pages such that the
# segment's virtual address and its flash offset (app partition base + data
# offset in the image file) agree modulo the MMU page size. Placing each
# mapped section at VMA = <window base> + (its data offset in the image
# file) satisfies that unconditionally: the app partition starts at a 64 KiB
# boundary, so both sides reduce to the same file offset, and each segment
# maps linearly inside its page pair. The offsets chain from SIZEOF, which
# is exactly the byte count the writer stores per section.

STACK_SIZE = 16K;

/* Default entry point */
ENTRY(_start)
SECTIONS
{
  /* Read-only data: mapped segment 0 (DROM window); its first 256 bytes
     are the app descriptor read from image offset 0x20. */
  .rodata 0x3C000000 + 0x20 :
  {
    KEEP(*(.appdesc))
    /* Read-only Go tables the build moved out of SRAM .data (allow-list in
       internal/build/espdrom.go); they are read straight from flash. */
    *(.dromdata .dromdata.*)
    *(.rodata .rodata.* .gnu.linkonce.r.*)
    *(.rodata_wlog*)
    *(.srodata .srodata.*)
    *(.rodata1)
    *(.sdata2 .sdata2.* .gnu.linkonce.s2.*)
    *(.sbss2 .sbss2.* .gnu.linkonce.sb2.*)
    . = ALIGN(4);
    __cpu_frequency = .;
    LONG(CPU_FREQUENCY);
    __uart0_clkdiv_reg = .;
    LONG(UART0_CLKDIV_REG);
    __uart0_clkdiv_val = .;
    LONG(UART0_CLKDIV_VAL);
    __uart0_tx_addr = .;
    LONG(UART0_TX_ADDR);
    __uart0_status = .;
    LONG(UART0_STATUS);
    . = ALIGN(4);
  } > drom_seg

  _data_off = 0x20
            + SIZEOF(.rodata)
            + 8;

  /* Writable data: RAM segment, copied (not mapped) by the bootloader. */
  .data ORIGIN(sram_seg) :
  {
    _data_start = .;
    /* newlib's crt objects mark .init_array/.fini_array as WA, so they must
       live in the writable RAM segment: placing them in .rodata made the
       whole flash DROM output section W and dropped the read-only protection
       of the DROM tables. */
    . = ALIGN(4);
    __preinit_array_start = .;
    KEEP (*(.preinit_array))
    __preinit_array_end = .;
    __init_array_start = .;
    KEEP (*(.init_array))
    KEEP (*(.init_array.*))
    KEEP (*(.ctors))
    KEEP (*(.ctors.*))
    __init_array_end = .;
    __fini_array_start = .;
    KEEP (*(.fini_array))
    KEEP (*(.fini_array.*))
    __fini_array_end = .;
    . = ALIGN(4);
    *(.data .data.* .gnu.linkonce.d.*)
    *(.dram1 .dram1.*)
    SORT(CONSTRUCTORS)
    *(.data1)
    PROVIDE(__global_pointer$ = . + 0x800);
    *(.sdata .sdata.* .gnu.linkonce.s.*)
    _edata = .; PROVIDE (edata = .);
    . = ALIGN(16);
  } > sram_seg

  /* .wifiiram only occupies a stored segment when it has content: the
     image writer skips zero-sized sections, so its 8-byte segment header
     may only be counted when the section is non-empty (a blob-less app
     links no .wifiiram content at all, and the unconditional term left an
     8-byte gap between the .text VMA and its actual image file offset -
     the mapped-segment page check then rejects the app at boot). */
  _text_off = _data_off
            + SIZEOF(.data)
            + 8
            + (SIZEOF(.wifiiram) > 0 ? (SIZEOF(.wifiiram) + 8) : 0);

  /* WiFi blob instruction RAM (see esp32c3-flash.memory.ld for the SRAM
   * aliasing rationale). Declared BEFORE .text so the .text.wifi_blob*
   * inputs (the blob's heritage iram sections renamed by
   * normalize-blobs.sh) are claimed here instead of being swallowed by
   * .text's *(.text .text.*). */
  .wifiiram WIFI_IRAM_DATA_BASE + 0x700000 : SUBALIGN(4)
  {
    _wifiiram_start = .;
    KEEP(*(.c3_vectors))
    *(.text.wifi_blob*)
    *(.iram1 .iram1.*)
    *(.wifi0iram .wifi0iram.*)
    *(.wifirxiram .wifirxiram.*)
    *(.wifislpiram .wifislpiram.*)
    *(.wifislprxiram .wifislprxiram.*)
    *(.wifiextrairam .wifiextrairam.*)
    *(.coexiram .coexiram.*)
    . = ALIGN(4);
    _wifiiram_end = .;
  } > iram_seg

  /* Code: mapped segment (IROM window). SUBALIGN(4) keeps the stored input
     placement alignment low so the explicit VMA (which mirrors the image
     file offset, and therefore cannot be rounded up) does not trip lld's
     output-alignment warning; RISC-V code placement has no functional
     16-byte requirement. */
  .text 0x42000000 + _text_off : SUBALIGN(4)
  {
    KEEP(*(.text._start))
    KEEP (*(SORT_NONE(.init)))
    *(.text .stub .text.* .gnu.linkonce.t.*)
    /* .gnu.warning sections are handled specially by elf32.em.  */
    *(.gnu.warning)
    KEEP (*(SORT_NONE(.fini)))
    PROVIDE (__etext = .);
    PROVIDE (_etext = .);
    PROVIDE (etext = .);
    . = ALIGN(4);
  } > flash_seg

  .bss    (NOLOAD)  :
  {
    __bss_start = .;
    *(.dynsbss)
    *(.sbss .sbss.* .gnu.linkonce.sb.*)
    *(.scommon)
    *(.dynbss)
    *(.bss .bss.* .gnu.linkonce.b.*)
    /* lwIP parks its big static tables in .psram_bss.*; with no PSRAM on
       this chip they belong in .bss.  Left as orphans they become separate
       PROGBITS segments, which shifts .text's file offset away from the
       _text_off the layout above promised (the bootloader's MMU-page
       check then rejects the app). */
    *(.psram_bss .psram_bss.*)
    *(COMMON)
    . = ALIGN(. != 0 ? 32 / 8 : 1);

    . = ALIGN(32 / 8);
    . = ALIGN(32 / 8);
    _end = .; PROVIDE (end = .);
  } > sram_seg

  /* Dedicated DRAM for the WiFi/BLE arena. It lives in the high SRAM band
     after the vendor-task stack pool, outside the GC's conservative root
     window (which ends at _globals_end, i.e. the end of .bss) and outside the
     GC heap (which starts at _heapStart), otherwise either the collector
     walks blob buffers as if they were Go objects or the blob's buffers get
     recycled under it. Only programs that reference the section contribute
     bytes; everything else links it empty. */
  .wifiarena _wifiarena_start (NOLOAD) :
  {
    . = ALIGN(16);
    _arena_start = .;
    KEEP(*(.wifiarena))
    . = ALIGN(16);
    _arena_end = .;
  } > sram_seg

  /* The stack sits at the very top of the application SRAM; the heap gets
     everything between .bss and the wifi blob's IRAM segment (whose data
     view occupies the top 50 KiB of the heap range, see
     esp32c3-flash.memory.ld). */
  /* R1139: the trap-path control globals sat in 0x3fc94400..44, inside
     the DRAM window the blob PMP-locks once wifi_hwstart completes -
     stores then faulted and wedged the trap dispatch into a PMP fault
     loop (PC parked at the dispatch's own counter load). This fixed low
     band is proven machine-mode writable: the R1138 gate flags at
     0x3fc80a04/0c live in the same neighborhood and never faulted. */
  .stack ORIGIN(sram_seg) + 0x46000 (NOLOAD) : /* 0x3FCC6000..0x3FCCA000, strictly above .wifiiram (max 0x3FCC6000) */
  {
    _stack_end = .;
    . += STACK_SIZE;
    __stack = .;
    . = ALIGN(16);
  } > sram_seg

  .exc_safe 0x3FCCA000 (NOLOAD) :
  {
    KEEP(*(.exc_safe))
  } > sram_seg

  /* Check physical SRAM non-overlap invariants */
  ASSERT(_end <= _stack_end, "region SRAM overflowed by .data and .bss sections")
  ASSERT((_wifiiram_end - 0x700000) <= _stack_end, ".wifiiram physical SRAM overlaps .stack")
  ASSERT(__stack <= _fiber_stack_pool_start, ".stack overlaps fiber stack pool")
  ASSERT(_fiber_stack_pool_end <= _rom_slot_band_start, "fiber stack pool overlaps ROM slot band")

  /* Stabs debugging sections.  */
  .stab          0 : { *(.stab) }
  .stabstr       0 : { *(.stabstr) }
  .stab.excl     0 : { *(.stab.excl) }
  .stab.exclstr  0 : { *(.stab.exclstr) }
  .stab.index    0 : { *(.stab.index) }
  .stab.indexstr 0 : { *(.stab.indexstr) }
  .comment       0 : { *(.comment) }
  .gnu.build.attributes : { *(.gnu.build.attributes .gnu.build.attributes.*) }
  /* DWARF debug sections.  */
  .debug          0 : { *(.debug) }
  .line           0 : { *(.line) }
  .debug_srcinfo  0 : { *(.debug_sfnames) }
  .debug_aranges  0 : { *(.debug_aranges) }
  .debug_pubnames 0 : { *(.debug_pubtypes) }
  .debug_info 0 : { *(.debug_info .gnu.linkonce.wi.*) }
  .debug_abbrev 0 : { *(.debug_abbrev) }
  .debug_line 0 : { *(.debug_line .debug_line.* .debug_line_end) }
  .debug_frame 0 : { *(.debug_frame) }
  .debug_str 0 : { *(.debug_str) }
  .debug_loc 0 : { *(.debug_loc) }
  .debug_macinfo 0 : { *(.debug_macinfo) }
  .debug_pubtypes 0 : { *(.debug_pubtypes) }
  .gnu.attributes 0 : { KEEP (*(.gnu.attributes)) }
  /DISCARD/ : { *(.note.GNU-stack) *(.gnu_debuglink) *(.gnu.lto_*)
                *(.eh_frame) *(.eh_frame_hdr) *(.eh_frame_entry) *(.eh_frame.*) }
}

_globals_start = ALIGN(_data_start, 4);
_globals_end = ALIGN(_end, 4);   /* end of .bss: the high arena is NOT a root */
_heapStart = ALIGN(_end, 16);
_heapEnd = WIFI_IRAM_DATA_BASE;
PROVIDE(__heap_start = _heapStart);
PROVIDE(__heap_end = _heapEnd);
_stack_top = __stack;

ASSERT(_heapStart < WIFI_IRAM_DATA_BASE, "region SRAM overflowed into .wifiiram / zero GC heap")
ASSERT(_fiber_stack_pool_end <= _arena_start, "fiber stack pool overlaps the WiFi arena")
ASSERT(_arena_end <= 0x3fcde100, "WiFi arena overlaps the ROM lock counter")
