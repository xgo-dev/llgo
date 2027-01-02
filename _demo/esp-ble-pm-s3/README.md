# esp-ble-pm-s3

ESP32-S3 NimBLE BLE advertising with automatic light sleep. It initializes
BLE, starts a 100 ms advertising interval, waits for `EvAdvDone`, configures
`pm` for 80/240 MHz with `LightSleep: true`, and reports the light-sleep
counter delta over a 10 s idle window. It then stops advertising and deinitializes
the BLE stack.

## Build and run

```sh
LLGO_ROOT=$PWD/../.. llgo build -force-esp-clang \
  -target esp32s3 -o ble-pm-s3.elf .
```

Flash the ELF with the target's flash command and watch the serial console.
Expected markers are `blepm: init ok backend= nimble`, `blepm: adv ok`,
`blepm: BLE+PM OK`, `blepm: adv stop ok`, `blepm: deinit ok`, and `blepm: DONE`; `blepm: sleeps
delta` reports the automatic light-sleep entries during the idle window.
