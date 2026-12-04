# Memory layout for the ESP32-C3 flash (XIP) target, booted through the
# ESP-IDF second-stage bootloader.
#
# The bootloader maps the app's flash-resident segments into the 64 KiB-page
# MMU windows and copies the RAM segments into SRAM, then jumps to the app
# entry. Code and read-only data live in the two flash windows (the C3 MMU
# keeps separate page tables for instruction and data access), and the
# application keeps the SRAM below the vendor DRAM boundary for its writable
# data, heap and stack. The WiFi blob pushes text/rodata far past what the
# 400 KiB SRAM could hold, so the SRAM-only esp32c3 layout is not an option
# here; this is the C3 mirror of targets/esp32s31-flash.memory.ld.
#
# Window bases follow the pinned IDF's C3 layout (the esp32c3 wifi scan
# app's scan.map: iram0_2_seg 0x42000020, drom0_0_seg 0x3c000020,
# dram0_0_seg 0x3fc80000 len 0x4e710). 0x3fc80000 + 0x4e710 is the DRAM
# boundary the vendor firmware itself uses, leaving the SRAM above it to
# the ROM data and the aliased instruction window.

FLASH_BASE_ADDRESS = 0x42000000;
FLASH_LEN = 0x400000; /* 4 MiB flash image */
DROM_BASE_ADDRESS = 0x3C000000;
SRAM_START_ADDRESS = 0x3FC80000;
SRAM_LEN = 0x4E710;

CPU_FREQUENCY = 40000000; /* SYSTIMER rate on real silicon (40 MHz XTAL); the emu C3 model ticks at 16 MHz, which stretches emulated durations ~2.5x */
UART0_BAUD = 115200;

/* The application console is the USB-Serial/JTAG CDC-ACM FIFO (esp-emu
 * follows --console usb-jtag). The early-panic writer
 * (runtime/internal/runtime/_wrap/earlypanic_riscv32.c) polls a 10-bit FIFO
 * fill count at bits 16..25 of the STATUS slot and writes bytes to the TX
 * slot; pointing both at the USJ EP1 pair makes the room count read as the
 * data-free flag (0 or 2), so the writer never blocks - bytes dropped when
 * the 64-byte packet is full are acceptable for a panic banner. UART0 at
 * 0x60000000 has no host-side listener on this target. */
UART0_CLKDIV_REG = 0x60000014;
UART0_CLKDIV_VAL = CPU_FREQUENCY / UART0_BAUD;
UART0_STATUS = 0x60043004;
UART0_TX_ADDR = 0x60043000;

PROVIDE ( USB_SERIAL_JTAG = 0x60043000 );

/* ROM-shared data band. The C3 ROM and the app exchange pointers through a
 * fixed SRAM slot table above the vendor DRAM boundary (the esp32c3.rom.ld
 * absolute assignments, e.g. coexist_funcs, net80211_funcs, pp_wdev_funcs,
 * g_ic all live here). Those slots hold the only reference to several
 * heap-allocated dispatch tables, so the collector has to scan the band as
 * roots - see runtime/internal/runtime/z_gcroots_esp32c3flash.go. The band
 * starts just above this target's stack top (.stack at 0x3fcca710) and
 * covers the ROM's slot area. */
/* Fiber stack arena: the free SRAM between this target's stack top and the
 * ROM slot band (see the band note below). Goroutine stacks are served from
 * here so the largest single allocation a wifi task creation makes never
 * depends on heap contiguity. Live stacks are GC roots through the fiber
 * scheduler's StackRootsHook; free slots stay out of every scan. */
PROVIDE ( _fiber_stack_pool_start = 0x3fcce720 );
PROVIDE ( _fiber_stack_pool_end = 0x3fcdf400 );

PROVIDE ( _rom_slot_band_start = 0x3fcce720 );
PROVIDE ( _rom_slot_band_end = 0x3fce0000 );

MEMORY
{
  sram_seg  (RW)  : org = SRAM_START_ADDRESS, len = SRAM_LEN
  drom_seg  (R)   : org = DROM_BASE_ADDRESS,  len = FLASH_LEN
  flash_seg (RX)  : org = FLASH_BASE_ADDRESS, len = FLASH_LEN
}

INCLUDE "targets/esp32c3-flash.app.elf.ld";
