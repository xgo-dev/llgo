# esp-init-smoke: package-init scheduling + var-init shape guard

Baremetal smoke test guarding the llgo package-initialization contract on
the ESP32-S31: imported-package init bodies run in dependency order, and
package-level vars initialized by cross-package calls hold their values
both inside init (Go spec order) and afterwards. One binary covers every
shape; every check renders a fixed PASS/FAIL line compared against
`golden/esp32s31.txt`.

Guarded shapes (package `a` inits package-level vars from package `b`):

| shape | var | exercises |
| --- | --- | --- |
| pointer-call | `XP = b.New()` | cross-package call returning a pointer in var-init context |
| iface-assert | `XI = b.NewIface().(*b.T)` | interface return + immediate assertion (the historical esperr sentinel shape), itab method dispatch |
| assert-annotate | `XE = annotate(b.NewErr())` | assertion + field write (the old `newSentinel` helper) |
| plain-error | `XErr = b.NewErr()` | interface var, no assertion |
| composite-literal | `XL = &b.T{...}` | no-call control |

Plus the scheduling checks: init order markers recorded by each package's
init and asserted as exactly `b,a,main`, the spec-order check (vars are
initialized before any init body), and the runtime-call control (the same
call outside the init phase).

Background: the 2026-12 BT campaign saw "nil sentinels in non-nil error
interfaces" blamed on missing package-init scheduling. Investigation
(2026-12-19, session llgo_102226 `llgo-init-bug-REPORT.md`) could not
reproduce any scheduling defect on either current compiler state across
hosted, esp-emu and the board; the smoke pins the healthy contract so a
regression - compiler-side or memory-corruption-shaped - is a one-flash
diagnosis instead of a campaign.

## Run under esp-emu

```sh
cd _demo/esp-init-smoke
LLGO_ROOT=$PWD/../.. llgo build -target esp32s31 -o app.elf .
python3 ../diagnostics/sram-baseline/build_flash.py app.elf flash.bin
while ! mkdir /tmp/esp-emu.lock; do sleep 3; done   # emulator serial lock
~/.local/bin/esp-emu --chip esp32s31 --firmware flash.bin \
    --console usb-jtag --timeout 60s | tr -d '\r' \
  | sed -n '/^esp-init-smoke:/,/smoke done/p' | diff -u golden/esp32s31.txt -
rmdir /tmp/esp-emu.lock
```

Exit 0 from the diff is the pass. After `smoke done` the baremetal exit
path still lockup-resets (a separate known issue), so the console shows
repeated PASS cycles; the sed window covers exactly one.

## Run on the board (esp32s31-flash)

```sh
LLGO_ROOT=$PWD/../.. llgo build -target esp32s31-flash \
    -goroutine-stack-size 6144 -obin -o app-flash .
esptool --chip esp32s31 -p /dev/cu.usbmodem13301 --baud 921600 \
    --after hard-reset write-flash 0x10000 app-flash.bin   # Hash of data verified
# then open the USB-Serial/JTAG port first and reset via DTR/RTS, capture,
# and apply the same sed | diff against golden/esp32s31.txt (one cycle).
```

## Hosted cross-check

`fiber_shim.c` (needed only by the esp32s31 fiber link) makes plain
`go run`/`go run`-style typecheck reject the package directory, so move
`fiber_shim.c` and `llgo_files.go` aside for the hosted runs:

```sh
mv fiber_shim.c llgo_files.go /tmp/
go run .  | sed -n '/^esp-init-smoke:/,/smoke done/p' | diff -u golden/esp32s31.txt -   # gc baseline
LLGO_ROOT=$PWD/../.. llgo run . | ... same comparison ...
mv /tmp/fiber_shim.c /tmp/llgo_files.go .
```

The same scheduling contract is guarded on hosted toolchains without any
shim by `TestPackageInitShapes` (`test/pkginit_test.go`, with the
companion package `test/initorder`), runnable under both gc and llgo:
`llgo test -run TestPackageInitShapes ./test/`.

## BT-linked variant (not yet in this smoke)

The BT-context variant of the same probe (imports `pkg/esp/bt`, checks
`esperr` sentinels before/after `bt.Init`) passed on the board during the
investigation. It builds only against the current bluedroid-glue working
tree (esp32s31-f-flash target); fold it in once that state lands.
