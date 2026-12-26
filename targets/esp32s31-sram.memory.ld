# Memory layout obtained from the ESP32-S31 datasheet and ESP-IDF soc headers.
# SRAM is 512 KiB mapped identically on the IRAM and DRAM buses (DIRAM); the
# mask ROM sits above it at 0x2F800000 and the flash windows start at
# 0x40000000. Only the internal SRAM is used here.
#
# This is the whole-DIRAM window for the SRAM-only targets that link neither
# the BT controller blob nor the WiFi blob (esp32s31-basic, esp32s31-f-basic,
# and everything inheriting them without adding a radio blob): the blob's
# DRAM reserve at the bottom of SRAM and the ROM slot table at the top only
# matter when a radio blob is linked, so those targets pin a smaller window
# via targets/esp32s31.memory.ld (which esp32s31 and esp32s31-f set
# explicitly). TestS31ReflectSmoke asserts exactly this full 512 KiB window.

SRAM_START_ADDRESS = 0x2F000000;
SRAM_LEN = 0x80000;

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
