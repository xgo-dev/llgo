# esp32s31 WiFi + classic-BT coexistence probe (xiaozhi shape)

BT classic (A2DP source streaming) and WiFi STA (lwip TCP/DNS churn) running
concurrently on the esp32s31-f-flash world, with SRAM budget probes printed at
every stage (blob arena level, Go heap).

## Build / run

```
llgo build -target esp32s31-f-flash -goroutine-stack-size 8192 -obin -o app.bin .
esptool --chip esp32s31 -p /dev/cu.usbserial-210 --baud 460800 \
    write-flash 0x10000 app.bin.bin
```

WiFi credentials come from `creds_local.go` (gitignored, see
`creds_local.go.example`); without them the demo runs the BT half only.
The board's console is UART0 (the S31 `_write` falls back to it when
USB-Serial/JTAG has no host), so a CP2102N bridge board shows the log.

## SRAM ledger (current, esp32s31-f-flash)

| item | value |
|------|-------|
| .data | 118,112 B |
| .bss (incl. the arena window) | 322,048 B |
| OSAL SRAM arena window (`__osal_arena_start`..`__osal_arena_end`) | 131,304 B |
| collector SRAM heap (`_end`..`_stack_end`) | 8,192 B |
| OSAL arena PSRAM overflow (`s_osal_arena_low_mem`) | 512 KiB |
| .psram_bss total | 622,240 B |

The OSAL arena is two regions: the linker carves its SRAM window from the
slack between .bss and the collector's SRAM floor
(`OSAL_ARENA_HEAP_RESERVE`), because the BT controller stores the pointers
it hands to OLC as 20-bit SRAM words; the 512 KiB PSRAM arena catches the
rest (the WiFi init bulk outgrows any SRAM window). The SRAM window is a
hard budget: the WiFi SRAM bump pool and the fiber pool share the same
slack, and once the arena's SRAM window runs out the EMS buflink pointers
land in PSRAM, where the 20-bit pack/unpack turns them into wild SRAM
addresses (load fault inside `r_olc_hal_buflink_set_data`). Keep
`WIFI_SRAM_SIZE` at 60 KiB and the fiber pool at 8 x 8 KiB for that reason:
the arena also carries the controller's SRAM-only set (btdm 64,656 B, six
task stacks 45,568 B, elem mempool 2,804 B = 114,028 B), which leaves about
17 KiB of slack in the 131,304 B window.

## How the coex build fits

- host-side (never DMA) state parks in `.psram_bss`: bt glue mailboxes +
  SPP slot ring + uninit semaphore, osal diagnostics + phy cal temp, lwip
  dns/arp/dhcp/netif, radio restore saves, osal_pure recycle buckets;
  net80211's inert `.bss.*` sections are named in the `.psram_bss` output
  section of `targets/esp32s31-f-flash.memory.ld`
- WiFi SRAM bump pool 60 KiB (`WIFI_SRAM_SIZE`): measured watermark is
  33.5 KiB after Start + a 16-AP scan, and the WPA 4-way handshake adds
  another frame's worth of buffers on top
- lwip FD table 16 (C side caps sockets at MEMP_NUM_NETCONN=12), the S31
  lwip SRAM fallback pool compiled out (`LP_SRAM_POOL_BYTES=0`), fiber
  pool 8 x 8 KiB (5 slots: one double + four single)
- coex is armed once: the BT path arms it (`coex_pti_tab_ptr` non-zero),
  WiFi init skips its own coex_init; the coex schm osi slots forward to
  the coex library (the scheduler calls `_coex_schm_get_phase_by_idx`)
- `OSAL_ARENA_HEAP_RESERVE` 8 KiB (the collector's first SRAM segment; the
  next segment comes from PSRAM)

## Verified stages (board run)

```
stage0 boot:             arena: 472 / 655592   gcHeap: 13152 / 15734720
stage1 bt.Init:          arena: 112216 / 655592
stage2 a2dpsrc.Enable:   arena: 115104 / 655592
PASS wifi associated, ip 192.168.1.103
stage3 wifi up:          arena: 130688 / 655592
```

with a2dpsrc.Connect still timing out on S31 (the BT ACL/AVDTP link is not
up yet; the BT-only demo times out the same way). The concurrency probes
(`GapDiscovery` + `wifi.Scan` + WiFi churn during the stream) are in the
demo's tail; they only run once the A2DP stream is up. The churn target is
the `churnAddr` variable (default the gateway, override in
`creds_local.go`); fetches that fall inside a running `wifi.Scan` (the STA
is off-channel) are counted separately instead of as coex failures.

## Emulator

```
esp-emu --chip esp32s31 --firmware <bootloader+pt+app flash image> \
    --psram-size 16M --wifi-ssid myssid --wifi-password mypassword \
    --console usb-jtag --exit-on "coex probe done"
```
