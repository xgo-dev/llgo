# esp-net-s3

ESP32-S3 bare-metal Wi-Fi + lwIP probe for the esp-emu user-mode network.
The emulator provides a WPA2 SoftAP (`myssid` / `mypassword` by default),
DHCP lease `192.168.4.2`, and redirects traffic to gateway `192.168.4.1` to
host loopback `127.0.0.1`.

Run the bundled local services (they listen on 127.0.0.1:18080 TCP echo,
18081 UDP echo, 18082 WebSocket echo and 18443 TLS HTTP; the TLS certificate is
generated per run), then build and run the probe:

```sh
openssl req -x509 -newkey rsa:2048 -nodes -keyout /tmp/emu.key -out /tmp/emu.crt \
  -days 1 -subj "/CN=192.168.4.1" -addext "subjectAltName=IP:192.168.4.1"
python3 emu_servers.py --cert /tmp/emu.crt --key /tmp/emu.key &
LLGO_ROOT=$PWD/../.. llgo build -force-esp-clang -target=esp32s3-psram -obin -o /tmp/esp-net-s3.bin .
esp-emu --chip esp32s3 --firmware /tmp/esp-net-s3.bin --console usb-jtag --timeout 25s
```

Expected markers: `net: scan aps ... ap true`, `net: ip 192.168.4.2`,
`net: TCP OK ping-tcp`, `net: UDP OK ping-udp`, `net: SNTP OK ...`,
`net: TLS OK ...`, `net: WS OK ping-ws`, `net: PASS`.
`net: TLS` uses `InsecureSkipVerify` because the local test server has a
self-signed certificate. The default SNTP check uses `pool.ntp.org` through
emu's user-mode NAT; build with `-tags emu_gate` to run offline (it skips the
public SNTP lookup while keeping TCP/UDP/TLS/WS).

For a board on a real LAN, copy `creds_local.go.example` to the gitignored
`creds_local.go`, fill in `wifiSSID`, `wifiPass`, `peerHost` (the host running
the four local services, with the same ports) and `sntpHost`, then build with
`-tags creds_local` (for example `-target=esp32s3-psram` or `-target=esp32s3`).
The TLS server must listen on the LAN address reachable by the board; the
probe still uses `InsecureSkipVerify` for the self-signed test certificate.
