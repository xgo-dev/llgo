# esp-net-raw: bare-metal TCP/UDP/Resolve for the S31, lwIP on the wifi OSAL

`llgo build -target esp32s31-flash` links lwIP 2.2.0 (OS mode, NO_SYS=0)
directly onto the esp-wifi-raw OSAL and the closed-source S31 wifi blob -
no ESP-IDF project, no FreeRTOS anywhere in the link. `pkg/esp/net`'s Go
API (TCP Dial/Listen/Accept with deadlines, UDP PacketConn, Resolve) then
runs unchanged on top: the same bounded-quantum socket model as the IDF
path, with this demo's C glue (`lwipport/_wrap/net_glue.c`) providing the
`llgo_net_*` ABI against the vendored lwIP instead of the IDF component.

This is the last piece of the bare-metal wireless set: with TCP, the
ws/tls packages have their transport and the xiaozhi protocol stack can
run without the IDF.

## Layout

    idfparts/            pinned inputs, same set as esp-wifi-raw (see its
                         MANIFEST.md; blobs gitignored, sha256-checked)
    osal/                the wifi OSAL, copied from esp-wifi-raw
                         demo-local deltas: retiring task threads
                         (llgo_osal_task_create_retiring), collectable
                         registry slots on free, task-only queue receive
                         (no ISR staging, no 1 ms park slices), gosched
                         export, gated periodic dump, 5 ms poll slices
    lwip/                vendored lwIP 2.2.0 sources - gitignored,
                         regenerate with ./extract-lwip.sh (pinned to the
                         IDF tree the blobs and pkg/esp/net's IDF path come
                         from, commit ad20ded62a2; MANIFEST.sha256)
    lwipport/            the handwritten port (committed)
      _wrap/sys_arch.c   the OS adapter: sem/mbox/mutex/thread/now/protect
      _wrap/probe.c      gate P1 - the sys_arch probes (run pre-lwIP)
      _wrap/netif_wifi.c the ethernet netif: RX (pp callback -> pbuf ->
                         tcpip_input, eb recycled), TX (16-slot malloc'd
                         ring -> ROM esp_wifi_internal_tx)
      _wrap/net_glue.c   the llgo_net_* ABI (IDF template + two deltas:
                         no ESP_PLATFORM guard, now_ms from the OSAL clock)
      lwipopts.h         the config (TCP/UDP/ICMP/ARP/DNS, sockets+netdb,
                         DHCP/autoip/igmp/IPv6 off, malloc-backed pools)
      include/arch/      cc.h, perf.h, sys_arch.h (lwIP 2.2 layout)
    host/peersrv/        the host-side peer: TCP echo :9000 (G2), UDP echo
                         :9201 (G4), connect-in client :9713 (unused by the
                         gates; the emu hostfwd targets a firmware's own
                         softAP, not station inbound - see G3 below)
    golden/              the gate golden + check.sh (floater rules inline)
    build.sh             blobs check -> extract -> cflags.rsp -> LLGoFiles
                         list -> llgo build (esp32s31-flash)
    run-emu.sh           flash merge + esp-emu (caller holds the emu lock)
    run-accept.sh        peersrv + emu in one shot, peersrv log included
    main.go              the gate sequence

## Build & run

    ./build.sh                       # net.bin.elf + net.bin.bin
    ./run-accept.sh peer.log emu.log # peersrv + emu under /tmp/esp-emu.lock
    ./golden/check.sh emu.log        # byte-verify the gate lines

LLGO_BIN overrides the llgo binary (default /tmp/llgo-wifiosal-bin). The
emu lock discipline is the shared one: `while ! mkdir /tmp/esp-emu.lock;
do sleep 2; done` ... `rmdir /tmp/esp-emu.lock`.

## The gates

| gate | what it proves |
|---|---|
| P1 | every sys_arch primitive, probed before lwIP exists: sem wait/timeout shape (lwIP's 0=forever, SYS_ARCH_TIMEOUT conventions), cross-thread signal, mbox order + trypost-full + fetch timeout, blocking post from a spawned thread, mutex handoff, nested protect, 4-thread fan |
| W1-W4 | wifi bring-up on the OSAL: init / STA_START / association (open AP) / the Go DHCP client's lease of 192.168.4.2 |
| G0 | the pp RX callback runs on a goroutine, not interrupt context (isr=0, nest=0) - the fact that makes a plain int-disable sys_arch_protect sound |
| G1 | netif up, ARP resolves the emu gateway 192.168.4.1 (re-armed on the lwIP timer inside the tcpip thread) |
| G2 | `netapi.Dial` -> host echo through the NAT, 8192 B ping-pong-verified |
| G3 | `netapi.Listen` + `Accept` + `SetDeadline`: a client connects over loopback (see below), echoes 4096 B, then a second Accept must return `ErrTimeout` in its 2 s window - the bounded model, not a hang |
| G4 | UDP round trip in the PacketConn shape (ListenUDP + WriteTo/ReadFrom) + `Resolve("localhost")` through the emu DNS forwarder |

The G3 peer is the firmware itself (a goroutine dialing 127.0.0.1 with
`LWIP_NETIF_LOOPBACK=1`): the full server path - SYN, handshake, backlog,
accept, data, deadline - runs through the socket stack unchanged. The emu
hostfwd maps host ports to a firmware's own softAP, not to a
station-mode guest (observed: the host-side listener accepts instantly
but no SYN reaches the station in an 8 s window), so an external peer
cannot dial in on this emulator build; peersrv still ships the client
for a future emu that can.

## Design notes

**Go layer, verbatim.** The API files (`netapi/net.go`, `netapi/udp.go`)
are byte-identical copies of `pkg/esp/net`'s - renamed package only - and
`netapi/linkname.go` binds the same `llgo_net_*` C ABI `net_idf.go`
binds. The `llgo.idf` build tag cannot be passed here: it is an
IDF-integration switch that also flips runtime/time to their IDF
variants (finalizer -> libffi, vTaskDelay, heap_caps), which a bare-metal
link cannot carry. (A follow-up commit adds the bare-metal variant to
pkg/esp/net itself, so the fork goes away.)

**sys_arch -> OSAL, no OSAL rework.** sys_arch.c binds the existing
exports: `llgo_osal_semphr_*` (counting semaphore = `chan struct{}`
buffer, element-free), `llgo_osal_queue_*` (4-byte pointer slots), `llgo_osal_mutex_*`, `llgo_osal_task_create_*` (goroutine + C
trampoline, sync-start), `llgo_osal_esp_timer_get_time` (cycle-CSR us),
`llgo_osal_wifi_int_disable/restore` (mintthresh mask + the Go-side
yield-suppression counter). lwIP's timeout conventions (0 = forever,
SYS_ARCH_TIMEOUT return) translate at the boundary. lwIP code never runs
in interrupt context on this port - the pp RX callback arrives on the
pp-task goroutine, which probe G0 asserts on the first frame - so the
int-disable critical section is a sound SYS_ARCH_PROTECT, and a blocking
call inside one fails loudly via the OSAL's existing counter.

**Data plane.** RX: pp callback -> pbuf_alloc + pbuf_take ->
tcpip_input, and the L2 buffer (the callback's third argument, the
esf_buf handle) goes back to the pp pool via
`esp_wifi_internal_free_rx_buffer` right after the copy - IDF's
wlanif_input does the same after its L2-to-L3 copy. Two hard-won facts:
freeing the payload pointer (first arg) instead of eb store-faults the
pp, and NOT freeing at all caps sustained RX at the pp's static pool
depth (~10 frames) - the first G2 implementation stalled at a fixed
round count until this was found. TX: the ROM tx consumes a contiguous
frame synchronously (the golden firmware frees its pbuf immediately),
but its STA completion callback never fires (the wifi demo measured
hits=0 too), so the netif keeps a 16-slot malloc'd ring and reuses slots
wraparound - no completion handshake to leak, no use-before-copy race
within 16 frames of headroom.

**libc alignment.** `-include sys/fcntl.h` pins the fcntl family
(O_NONBLOCK 0x4000, POSIX access modes) in every translation unit:
lwIP's sockets.h carries fallback defines (O_NONBLOCK 1, O_RDONLY 2)
behind #ifndef guards, and a sockets.c compiled with the fallbacks made
lwip_fcntl(F_SETFL, libc-O_NONBLOCK) reject its own flag - sockets
silently stayed blocking (surfaced as errno 88 = ENOSYS on the first
Dial).

**Memory (the SRAM ledger).** XIP target: lwIP's text/rodata live in
flash; SRAM holds data/bss + the one heap. .bss: wifi-raw baseline 43.4K
-> this build 59.6K (net +16.2K: the lwIP globals + the tx ring's
bookkeeping - the pools themselves are malloc-backed, see lwipopts.h;
the static-pool variant pinned ~27K more .bss and contributed to a heap
exhaustion). The Go heap window (which the blob's wrapped-malloc
allocations share) ends up ~410K of the 499K SRAM; measured free via
tinygogc.GC(): 381K at boot, ~290K after esp_wifi_init (the blob's
wrapped-malloc churn bursts ~5.7 MB per GC interval during init - a
conservative, non-moving collector retains a slice of that, which is why
the malloc-backed pools and the wider 5 ms park slices matter: the
original 1 ms park/wake cadence of three library goroutines produced
~750 KB/s of garbage that ate the margin). tcpip thread: one goroutine
(8 KiB fiber stack from the Go heap + 8 KiB C backing stack); lwIP pool
peaks ride the same heap. The ledger's raw numbers land in
artifacts/net-osal/REPORT.md.

## Known limitations

- The emu cannot deliver inbound TCP to a station (G3's peer is
  loopback); on hardware, a real LAN peer takes the G3 client role
  unchanged - the gate's server path is identical.
- The blob's TX completion callback never fires; the ring relies on
  16-frame reuse distance instead. A pathological pp stall longer than
  16 segments could corrupt one segment (TCP retransmits recover it).
- G4's UDP path is outbound-only through the NAT (host->guest UDP is
  not forwarded by the emu).
- `esp_wifi_internal_free_rx_buffer` handles one buffer per callback;
  a tcpip_callback post failure leaks that buffer (the pp pool is 10
  deep - the wifi demo lived without any free at all).
