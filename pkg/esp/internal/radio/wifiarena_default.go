//go:build llgo && baremetal && esp32c3flash && !wifiarena48k

package radio

// wifiArenaCFLAGS leaves the C3 WiFi arena at the 60 KiB default in
// _wrap/arena.c: the blob keeps ~34 KiB live, so 60 KiB leaves ~26 KiB for
// scans, HTTP and TLS.
const wifiArenaCFLAGS = ""
