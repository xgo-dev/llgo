# esp-vtask-isr-c3

Vendor-task ISR yield regression probe. A C vendor task enters the modeled
hardware-ISR context, calls `espradio_task_yield_go`, and checks that a
Go producer does not run while the yield is suppressed in the ISR and does
run after the ISR exits.

## Build and run

```sh
LLGO_ROOT=$PWD/../.. llgo build -force-esp-clang \
  -target esp32c3-flash-basic -obin -o vtask-isr-c3.bin .
```

Run in the C3 emulator or on hardware. Expected marker: `isr-vtask: PASS 3`
(bit 0: no Go run inside ISR, bit 1: producer ran after ISR). This guards the
vendortask ISR guard added to `espradio_task_yield_go`.
