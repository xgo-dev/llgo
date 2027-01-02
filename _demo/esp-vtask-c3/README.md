# esp-vtask-c3

Stackful vendor C task probe for ESP32-C3. No Wi-Fi blobs are linked.

Build for the C3 flash profile and run on esp-emu or a board:

```sh
LLGO_ROOT=../.. /tmp/llgo-callback build -force-esp-clang -target esp32c3-flash-basic -obin -o /tmp/vtask-probe.bin .
```

The program starts seven vendor-like C tasks; each yields six times and sleeps once while a Go producer interleaves. Expected output ends with `SLEEP_DONE 1000000 canary 1` and `vtask: PASS 7`.
