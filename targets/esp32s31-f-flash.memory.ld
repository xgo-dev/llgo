# Memory layout for the esp32s31-f-flash (ilp32f, v6.1.1 source-blob
# vintage) target. The v6.1.1 BT blobs carry no pinned addresses, so the
# master-blob bottom reserve is reclaimed into the app window.
#
# The bootloader maps the app's flash-resident segments into the 64 KiB-page
# XIP window at 0x40000000 and copies the RAM segments into SRAM, then jumps
# to the app entry. Code and read-only data therefore live in flash_seg, and
# the application keeps the SRAM below the ROM stack top for its writable
# data, heap and stack.

# Two SRAM ranges are reserved for the on-chip modem and are never ours;
# both edges are pinned against the IDF master linker scripts, not guessed:
#  - the bottom 0x14700 bytes: the IDF .dram0.bt.data/.bss segments for the
#    BT controller blob occupy exactly [0x2F000000, 0x2F014700); the SPP
#    reference image loads its app .data at 0x2F014700 (ld.dram.sections
#    pins those sections to the start of DRAM),
#  - the top 64KiB (0x2F070000-0x2F080000): the ROM keeps fixed RAM slots
#    there - every entry in our rom.*.ld files lives between 0x2f07fc3c
#    (phy_param_rom) and 0x2f080000 (coexist_funcs 0x2f07ff9c, syscall
#    table 0x2f07ffc8, ets_ops_table_ptr 0x2f07fff4) - plus ROM
#    .data/.bss from 0x2f07cfb0 (SOC_ROM_STACK_START) and the 2nd-stage
#    bootloader's loader/stack working region below that; our data placed
#    inside this window trampled the blob's ISR chain.
# The application keeps a 1 KiB guard on both edges of the remaining
# window so stray alignment growth cannot reach either reserve.
SRAM_START_ADDRESS = 0x2F000400; /* 1 KiB guard off 0x2F000000 */
SRAM_LEN = 0x6F800; /* through 0x2F06FC00 = 0x2F070000 - 1 KiB */
FLASH_BASE_ADDRESS = 0x40000000;
FLASH_LEN = 0x400000; /* 4 MiB flash image */

CPU_FREQUENCY = 40000000;
UART0_BAUD = 115200;

/* The early-panic writer (runtime/internal/runtime/_wrap/earlypanic_riscv32.c)
 * polls a 10-bit FIFO fill count at bits 16..25 of the STATUS slot and writes
 * bytes to the TX slot. This target's console is the USB-Serial/JTAG CDC-ACM
 * FIFO (the same device the runtime console uses), whose ep1 data-free flag
 * lives at +4 bit 1 - a read of 0 or 2, so the 10-bit room count is always 0
 * and the writer never blocks; bytes dropped when the 64-byte packet is full
 * are acceptable for a panic banner. Pointing the slots at the modeled
 * USB-Serial/JTAG registers makes panics visible in the emulator; UART0 at
 * 0x2038A000 has no host-side listener on this target. */
UART0_CLKDIV_REG = 0x2038A014;
UART0_CLKDIV_VAL = CPU_FREQUENCY / UART0_BAUD;
UART0_STATUS = 0x20391004;
UART0_TX_ADDR = 0x20391000;

PROVIDE ( USB_SERIAL_JTAG = 0x20391000 );

MEMORY
{
  sram_seg  (RWX) : org = SRAM_START_ADDRESS, len = SRAM_LEN
  flash_seg (RX)  : org = FLASH_BASE_ADDRESS, len = FLASH_LEN
  /* The PSRAM chip's top 1 MiB, claimed for .psram_bss sections. The
   * PSRAM heap hook (targets/device/esp/esp32s31-psram.c) ends the
   * collector's growth segment at this section's first byte, so the
   * reservation below is honored on both sides of the fence: the linker
   * parks drivers here, the runtime never claims it. NOLOAD: crt0 zeroes only
   * the SRAM .bss, and PSRAM is not even up at crt0 time, so the
   * bring-up in targets/device/esp/esp32s31-psram.c zeroes the whole
   * section once, right after the chip passes its bring-up - every
   * .psram_bss passenger therefore observes .bss semantics (zero-start)
   * as long as its first touch happens after that bring-up, which the
   * flows guarantee: bluedroid init runs after bluedroid.EnsureBoot
   * (the eager psramHeapStartEarly call), and the lwip PSRAM pool is
   * after lwip.EnsureInit's own ensure call. */
  psram_seg (RWX) : org = 0x50F00000, len = 0x100000
}

/* Out-of-SRAM static storage for drivers that buffer in external memory.
   Its own SECTIONS block: ld merges multiple SECTIONS commands across the
   INCLUDE'd scripts, and the image writer sorts segments by VMA, so the
   PSRAM section's placement in script order does not matter. */
SECTIONS
{
  .psram_bss (NOLOAD) :
  {
    __psram_bss_start = .;
    *(.psram_bss*)
    /* Inert net80211 module state: the 802.11 TWT/mesh/NAN management
     * blocks, the NVS config mirror, and the rx-trigger test scaffolding
     * are CPU-only and idle in the coex flows - their storage joins the
     * PSRAM section ahead of the .bss wildcard in the app script. */
    *(.bss.s_dp)
    *(.bss.btwt_setup_timer)
    *(.bss.s_wifi_nvs)
    *(.bss.test_rx_trig_bfrp)
    *(.bss.s_sd)
    *(.bss.s_ni)
    *(.bss.attr_buf.0)
    *(.bss.itwt_information_timer)
    *(.bss.esp_mesh_quick_funcs)
    __psram_bss_end = .;
  } > psram_seg
}

REGION_ALIAS("iram_seg", flash_seg);
REGION_ALIAS("dram_seg", sram_seg);
INCLUDE "targets/esp32s31-flash.app.elf.ld";
