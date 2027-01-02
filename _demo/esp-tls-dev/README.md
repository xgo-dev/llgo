# esp-tls-dev

Build-only link probe for `pkg/esp/tls` in the ESP build matrix. The
`esp32c3-flash-basic` and `esp32s31-f-flash` targets link the mbedTLS 4.1.1
archive, lwIP socket ABI and radio entropy provider; other targets compile
the stub. A real TLS session also needs Wi-Fi association, a reachable server
and a valid certificate/wall-clock setup, so this probe is not run in the
emulator smoke.
