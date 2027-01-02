# pkg/esp/lwip

Bare-metal lwIP 2.2.0 TCP/IP stack for the ESP32-C3 flash target. The
upstream sources are vendored from ESP-IDF v6.1.1 in `_src/include` and the
sibling C files at the package root; `_include/lwipopts.h` is the bare-metal
configuration. The package registers the station/AP netif hooks with
`pkg/esp/internal/radio`, so an association automatically brings up the
netif and starts native DHCP. `GetIP`/`EvGotIP` are delivered through the
`pkg/esp/wifi` glue.

On C3 the lwIP pool shares the radio arena (`LP_SRAM_POOL_BYTES=0`), avoiding
a separate static SRAM pool while keeping pbuf allocations outside the Go GC
heap. Emulation cannot validate the Wi-Fi/DHCP path.
