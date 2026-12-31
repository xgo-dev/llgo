# esp-tls-c3

ESP32-C3 bare-metal Mbed TLS 4.1.1 + X.509 probe: WiFi STA/DHCP, fail-closed
zero-config refusal, verified HTTPS with a GlobalSign Root CA R3 and
SNI/SAN, a wrong-hostname MITM rejection, and `DialNetConn` HTTPS.

## Build and flash

```bash
llgo build -target esp32c3-flash -obin -o app.bin .
```

Copy `creds_local.go.example` to `creds_local.go` (gitignored) and set the
AP credentials. Flash at `0x10000`.

## Expected output

```
T1 PASS WiFi IP=...
T2 PASS fail-closed ErrNoRootCAs verified
T3 PASS verified handshake ver=... cipher=... certDER=...
T3 PASS verified HTTPS status: HTTP/1.1 200 OK
T4 PASS hostname mismatch rejected with ErrCertVerifyFailed
T5 PASS verified net.Conn HTTPS status: HTTP/1.1 200 OK
=== ALL DONE (TLS T1-T5 PASS) ===
```
