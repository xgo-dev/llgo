# esp-wifi-s3

ESP32-S3 bare-metal WiFi STA: `wifi.Setup`, scan, connect and DHCP, using
the ESP-IDF v6.1.1 S3 radio blobs with no ESP-IDF project scaffolding.

## Build and run

1. Copy `creds_local.go.example` to `creds_local.go` (gitignored) to set
   the AP credentials; an empty pair stops after the scan.
2. Build for the PSRAM profile (the WiFi blobs allocate from the PSRAM
   heap segment):

```
llgo build -target esp32s3-psram -goroutine-stack-size 8192 -obin -o app.bin .
```

The demo is in the `dev/test_esp_demos.sh` matrix as
`esp-wifi-s3:esp32s3-psram`.
