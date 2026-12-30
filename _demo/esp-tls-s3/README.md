# esp-tls-s3

ESP32-S3 bare-metal TLS (Mbed TLS 4.1.1) over the WiFi STA link: CA
verification, SNI/SAN, the negative wrong-ServerName check and the
`net.Conn` adapter.

## Build and run

1. Copy `creds_local.go.example` to `creds_local.go` (gitignored) and set
   the AP credentials. An empty pair stops after the WiFi bring-up.
2. Build for the PSRAM profile:

```
llgo build -target esp32s3-psram -goroutine-stack-size 8192 -obin -o app.bin .
```

The demo is in the `dev/test_esp_demos.sh` matrix as
`esp-tls-s3:esp32s3-psram`.
