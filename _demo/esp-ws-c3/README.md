# esp-ws-c3

ESP32-C3 station + lwIP WebSocket client probe. Copy `creds_local.go.example`
to the gitignored `creds_local.go` and fill in local credentials; build with `-tags creds_local`. Run a
WebSocket echo server on port 18082 at `192.168.1.101` (for example a small
RFC 6455 echo server). Build with the `wifiarena48k` tag so the Go heap window
has room for the handshake response buffer:

```sh
llgo build -force-esp-clang -tags wifiarena48k -target esp32c3-flash-basic -obin -o app.bin .
```

Flash at `0x10000` and reset. Expected markers: `ws: ip <address>`,
`ws: handshake ok`, `ws: OK ping-ws`, `ws: DONE`.
