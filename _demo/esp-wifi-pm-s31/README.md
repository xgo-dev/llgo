# esp-wifi-pm-s31

ESP32-S31 station with modem sleep and automatic light sleep. The demo
connects to the configured AP, primes the ARP cache with one HTTP request,
selects `PowerSaveMinModem`, enables automatic light sleep through
`pm.Configure`, and then runs a periodic UDP echo (one round per second) while
the scheduler idles in light sleep. It prints the `pm.GetStats()` light-sleep
counter deltas before and after the idle window, and verifies that HTTP still
works while light sleep is active. It finishes with a `PowerSaveMaxModem`
listen-interval comparison (3 vs 10 beacons) and checks that leaving modem
sleep re-acquires the `NoLightSleep` lock.

Credentials live in the gitignored `creds_local.go` (`wifiSSID`, `wifiPass`).
The peer host (`peer` in `main.go`) needs an HTTP server on port 18080 and a
UDP echo server on port 18081.

## Build and run

```sh
LLGO_ROOT=$PWD/../.. llgo build -tags creds_local -force-esp-clang \
  -target esp32s31-f-flash -obin -o wifi-pm-s31.bin .
```

Flash the app image at the factory partition offset of the board's partition
table (`0x10000` on the IDF 6.3-dev layout). Expected markers:
`pmdemo: ps MIN_MODEM`, `pmdemo: idle-start ls true`, non-zero
`pmdemo: idle sleeps delta`, `pmdemo: HTTP OK`, and `pmdemo: WIFI+PM OK`.
