//go:build llgo && baremetal && esp32c3flash && wifiarena48k

package radio

// wifiArenaCFLAGS shrinks the C3 WiFi arena to 48 KiB: the 12 KiB goes to
// the GC heap window, which is what a net/http image is short of. The blob
// still leaves ~14 KiB of arena headroom at boot (the stdlib net demo and
// the http demo pass with it); builds that serve more traffic should keep
// the 60 KiB default.
const wifiArenaCFLAGS = "-DLLGO_WIFI_ARENA_BYTES=49152u "
