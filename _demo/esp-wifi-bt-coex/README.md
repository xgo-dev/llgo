# esp32s31 WiFi + classic-BT coexistence probe (xiaozhi shape)

BT classic (A2DP source streaming) and WiFi STA (lwip TCP/DNS churn) running
concurrently on the esp32s31-f-flash world, with SRAM budget probes printed at
every stage. This is the verification vehicle for the WiFi+BT memory
optimization: it does not fit in SRAM without the structural changes
documented below.

## The measured budget (esp32s31-f-flash, SRAM window 456,576 B)

Ledgers from `llvm-size -A` on tip builds (Dec 21, blob set = v6.1.1 re-pin):

| world         | .data | .bss   | .stack | SRAM total | headroom | .psram_bss |
|---------------|-------|--------|--------|------------|----------|------------|
| BT+A2DP (tip) | 69,440| 351,952| 8,192  | 429,584    | 26,992   | 42,448     |
| WiFi (tip)    | 43,200| 343,856| 8,192  | 395,248    | 61,328   | 0          |
| coex (naive)  | —     | —      | —      | —          | **−40,192** (link fails) | — |

The naive coex .bss runs 40,192 B past the stack floor (the ld ASSERT binds
.bss end against the stack's fixed placement at the SRAM window top). The overflow is
structural: the OSAL arena (168 K) and the fiber stack pool (112 K) are
SRAM-resident by design (DMA reachability and inquiry-time correctness), and
the WiFi blob + lwip add a disjoint ~100 K of .data/.bss on top of the BT
side.

Arena live telemetry (13301 board, A2DP source streaming, rung2 logs):
post-Init 112,280 / 172,032, steady streaming 156,808-156,856 — the A2DP
increment is ~44.5 K and the arena runs 15 K from its ceiling before WiFi
adds anything. lwip (MEM_LIBC_MALLOC=1) allocates its pbufs/PCBs from that
same arena through the tinygogc malloc hooks.

## The three changes that shrink the coex budget

1. **Profile-layer .bss parks in PSRAM** (`pkg/esp/internal/blobs/esp32s31/
   park-psram-members.txt` + the park pass in `build-bluedroid-v611.sh`):
   the open bluedroid lib's profile/BLE session-time control blocks —
   A2DP/AVDTP/AVCTP/AVRCP/SBC, SPP/JV/SDP, RFCOMM, GATT/SMP/GAP-BLE —
   are passive during BT inquiry windows, the PSRAM load-fault class, so
   their .bss rides the PSRAM NOLOAD section. −23.4 K measured (BT+A2DP
   .bss 351,952 → 328,520); the SRAM-kept core (BTM/L2CAP/DM/alarm/HCI/
   controller/btu) is untouched. The PSRAM bring-up
   (`targets/device/esp/esp32s31-psram.c`) zeroes the whole .psram_bss
   window once, right after the chip comes up, so parked blocks observe
   .bss semantics (crt0 only zeroes SRAM .bss, and PSRAM is not up at
   reset).
2. **lwip allocations route to a PSRAM pool** (`pkg/esp/lwip/_wrap/
   psram_heap.c`, wired through mem.c's `mem_clib_*` seams in lwipopts.h):
   lwip is CPU-only traffic (the WiFi blob's RX callback copies into pbufs;
   no DMA descriptor points into lwip memory) and packet payloads are
   checksum-verified end to end, so a torn read inside a BT inquiry window
   costs a retransmit, not corruption. The pool is carved at runtime from
   the PSRAM region above .psram_bss (targets without PSRAM — esp32c3flash —
   link the weak anchors as 0 and fall through to the plain allocator).
   Effect: the arena's live share for lwip (~15-25 K of pbuf/PCB traffic)
   leaves SRAM, keeping the coex arena demand near the BT-only peak.
3. **psram_seg widened 64 K → 256 K** (`targets/esp32s31-f-flash.memory.ld`):
   ring (32 K) + dead sink block (9.7 K) + parked profile layer (23.5 K) +
   lwip pool (64 K carved at runtime) + headroom.

## Coex budget after the changes

| world              | .data | .bss   | .stack | SRAM total | headroom |
|--------------------|-------|--------|--------|------------|----------|
| BT+A2DP (parked)   | 69,440| 328,520| 8,192  | 406,152    | 50,424   |
| WiFi (lwip routed) | 43,200| 343,856| 8,192  | 395,248    | 61,328   |
| coex (parked)      | —     | —      | —      | —          | **−8,576** (link still fails) |

The remaining 8,576 B gap has one clean passenger left: `s_data`
(8,288 B, `bt_glue_bluedroid.c`'s SPP RX slot ring — streaming-time payload
staging, the exact profile class the a2dp PCM ring set the precedent for).
Parking it via a `.psram_bss` section attribute closes the coex link and
leaves a ~16 K GC SRAM window with PSRAM growth absorbing the working set
(the default posture; the PSRAM segment stays blockable per-app through
llgo_gc_psram_block for inquiry-heavy phases). That file is in-flight in
the parallel A2DP-tick work, so the one-line attribute lands there.

## Running

```
llgo build -target esp32s31-f-flash -goroutine-stack-size 8192 -obin -o app.bin .
```

WiFi credentials come from `creds_local.go` (gitignored, see
creds_local.go.example); without them the demo exercises the BT half only.

Emulator (f-flash boots through the real 2nd-stage bootloader; PSRAM and
the virtual AP are emu flags):

```
esp-emu --chip esp32s31 --firmware <bootloader+pt+app flash image> \
    --psram-size 16M --wifi-ssid myssid --wifi-password mypassword \
    --console usb-jtag --exit-on "coex probe done"
```

Board verification (after the parallel A2DP-tick work releases the 13301
board): W-gates on WiFi alone, B-gates on BT alone, then the coex probe —
arena level at every stage must stay under the arena ceiling with zero
`[M] FAIL` prints, and the stream must carry no silence-growth beyond the
baseline soak numbers.
