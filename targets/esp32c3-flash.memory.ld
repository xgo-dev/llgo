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
SRAM_LEN = 0x60000; /* extended to the real 400 KiB SRAM top: the fiber pool and .wifiarena2 live in the band the vendor reserved for its ROM slot table */

CPU_FREQUENCY = 40000000; /* SYSTIMER rate on real silicon (40 MHz XTAL); the emu C3 model ticks at 16 MHz, which stretches emulated durations ~2.5x */
UART0_BAUD = 115200;

/* The application console is the USB-Serial/JTAG CDC-ACM FIFO (esp-emu
 * follows --console usb-jtag). The early-panic writer
 * (runtime/internal/runtime/_wrap/earlypanic_riscv32.c) writes bytes to the
 * TX slot and reads the room flag from the STATUS slot; point both at the
 * USJ EP1 pair and mark the layout as USB-Serial/JTAG so the writer waits on
 * EP1_CONF.serial_in_ep_data_free and flushes with wr_done. Without that
 * flag the writer only fills the FIFO and never sends a short panic banner.
 * UART0 at 0x60000000 has no host-side listener on this target. */
UART0_CLKDIV_REG = 0x60000014;
UART0_CLKDIV_VAL = CPU_FREQUENCY / UART0_BAUD;
UART0_STATUS = 0x60043004;
UART0_TX_ADDR = 0x60043000;
__uart0_usbserial = 1;

PROVIDE ( USB_SERIAL_JTAG = 0x60043000 );

/* ROM-shared data band. The C3 ROM and the app exchange pointers through a
 * fixed SRAM slot table above the vendor DRAM boundary (the esp32c3.rom.ld
 * absolute assignments, e.g. coexist_funcs, net80211_funcs, pp_wdev_funcs,
 * g_ic all live here). Those slots hold the only reference to several
 * heap-allocated dispatch tables, so the collector has to scan the band as
 * roots - see runtime/internal/runtime/z_gcroots_esp32c3flash.go. The band
 * starts just above this target's stack top (.stack at 0x3fcca710) and
 * covers the ROM's slot area. */
/* Vendor-task stack pool and WiFi/BLE arena share the free SRAM band between
 * the scheduler stack top and the ROM lock counter. The stackless runtime no
 * longer uses fiber stacks for goroutines; only the WiFi/BLE vendor C tasks
 * take stacks from this 16 KiB pool. The 64 KiB WiFi/BLE arena follows it at
 * 0x3fcce100 and ends at 0x3fcde100, below the ROM lock counter
 * (0x3fcde710). Keeping the arena out of the low .bss band gives the Go GC
 * heap the full band below .wifiiram (61,440 B more than when the arena sat
 * between .bss and the heap). The 64 KiB arena is required for BLE + WiFi
 * coexistence: BLE init uses ~29 KiB and WiFi setup/scan/handshake uses the
 * rest. */
PROVIDE ( _fiber_stack_pool_start = 0x3fcca100 );
PROVIDE ( _fiber_stack_pool_end = 0x3fcce100 ); /* 16 KiB vendor-task stack pool */
PROVIDE ( _wifiarena_start = 0x3fcce100 ); /* 64 KiB WiFi/BLE arena ends at 0x3fcde100, below ROM lock counter 0x3fcde710 */

PROVIDE ( _rom_slot_band_start = 0x3fcdf800 ); /* ROM WiFi/BLE pointer slots (0x3fcdf830..0x3fcdfffc) */
PROVIDE ( _rom_slot_band_end = 0x3fce0000 );

/* WiFi blob IRAM: the blob's heritage sections (.wifi0iram/.iram1/.wifirxiram
 * etc., renamed .text.wifi_blob* by normalize-blobs.sh) execute from SRAM on
 * the vendor firmware, not from the flash XIP window.
 *
 * SRAM is one physical memory aliased at 0x3FC80000 (data view) and
 * 0x40380000 (instruction view), offset 0x700000.
 *
 * Physical SRAM map (384 KiB: 0x3FC80000..0x3FCE0000, zero overlap):
 *   0x3FC80000..0x3FCBA000  232 KiB  .data + .bss + Go GC heap
 *   0x3FCBA000..0x3FCC6000   48 KiB  .wifiiram (IRAM alias 0x403BA000..0x403C6000)
 *   0x3FCC6000..0x3FCCA000   16 KiB  .stack (bootstrap / scheduler stack)
 *   0x3FCCA000..0x3FCCA100  256 B    .exc_safe
 *   0x3FCCA100..0x3FCCE100   16 KiB  vendor-task stack pool (NOLOAD)
 *   0x3FCCE100..0x3FCDE100   64 KiB  WiFi/BLE arena (NOLOAD, non-GC)
 *   0x3FCDF800..0x3FCE0000    2 KiB  ROM WiFi/BLE pointer slots (GC root band)
 */
WIFI_IRAM_DATA_BASE = 0x3FCBA000;

MEMORY
{
  sram_seg  (RW)  : org = SRAM_START_ADDRESS, len = SRAM_LEN
  drom_seg  (R)   : org = DROM_BASE_ADDRESS,  len = FLASH_LEN
  iram_seg  (RX)  : org = WIFI_IRAM_DATA_BASE + 0x700000, len = 0xC000
  flash_seg (RX)  : org = FLASH_BASE_ADDRESS, len = FLASH_LEN
}

INCLUDE "targets/esp32c3-flash.app.elf.ld";
