# esp-sleep-s31

ESP32-S31 bare-metal runtime sleep/goroutine regression demo. It exercises
`time.Sleep` (10 ms and 100 ms), `runtime.Gosched`, and a concurrent goroutine
performing 5000 one-millisecond sleeps under the default bare-metal runtime.

## Build and run

```bash
LLGO_ROOT=$PWD/../.. llgo build -force-esp-clang -target=esp32s31-flash \
  -obin -o esp-sleep-s31.bin .
```

Flash the app image to `ota_0` at `0x20000` on the S31 board (back up the
affected flash range first and restore it after testing).

Expected console output:

```
esp-sleep-s31: start
esp-sleep-s31: 10ms done
esp-sleep-s31: 100ms begin
esp-sleep-s31: 100ms done
esp-sleep-s31: ticker done
esp-sleep-s31: all done
```
