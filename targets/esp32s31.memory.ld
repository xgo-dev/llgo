# Memory layout obtained from the ESP32-S31 datasheet and ESP-IDF soc headers.
# SRAM is 512 KiB mapped identically on the IRAM and DRAM buses (DIRAM); the
# mask ROM sits above it at 0x2F800000 and the flash windows start at
# 0x40000000. Only the internal SRAM is used here.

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
SRAM_START_ADDRESS = 0x2F015100; /* 0x2F014700 + 1 KiB */
SRAM_LEN = 0x5AB00; /* through 0x2F06FC00 = 0x2F070000 - 1 KiB */

CPU_FREQUENCY = 40000000;
UART0_BAUD = 115200;

UART0_CLKDIV_REG = 0x2038A014;
UART0_CLKDIV_VAL = CPU_FREQUENCY / UART0_BAUD;
UART0_STATUS = 0x2038A01C;
UART0_TX_ADDR = 0x2038A000;

PROVIDE ( USB_SERIAL_JTAG = 0x20391000 );

MEMORY
{
  sram_seg  (RWX) : org = SRAM_START_ADDRESS, len = SRAM_LEN
}

REGION_ALIAS("iram_seg", sram_seg);
REGION_ALIAS("dram_seg", sram_seg);
INCLUDE "targets/esp32s31.app.elf.ld";
