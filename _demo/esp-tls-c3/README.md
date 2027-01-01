# esp-tls-c3

ESP32-C3 bare-metal TLS smoke. It joins Wi-Fi, performs a real mbedTLS
handshake against a TLS server on the same LAN, prints the negotiated
version/cipher and does one HTTPS-style request/read.

Copy `creds_local.go.example` to `creds_local.go` (gitignored), fill in local
Wi-Fi credentials, build with `-tags creds_local`, and start a TLS server such as:

```sh
# on the LAN peer (example: 192.168.1.101)
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 \
  -keyout /tmp/tls-test.key -out /tmp/tls-test.crt -days 2 -nodes \
  -subj "/CN=192.168.1.101" -addext "subjectAltName=IP:192.168.1.101"
openssl s_server -accept 19443 -cert /tmp/tls-test.crt -key /tmp/tls-test.key -www
```

Build for `esp32c3-flash-basic` and flash at `0x10000` (see
`dev/esp_hw_smoke.sh`). The demo intentionally uses `InsecureSkipVerify` for a
self-signed test server; it is a link/rodata/handshake smoke, not a CA-policy
test. Both TLS 1.2 and TLS 1.3 handshakes and a small HTTP read were verified
against a local server (with the 8 KiB RX buffer configuration).

Expected console markers: `tls: ip ...`, `tls: handshake OK ...`,
`tls: read OK ...`, `tls: DONE`.
