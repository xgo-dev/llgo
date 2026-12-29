//go:build llgo && baremetal && esp32s3

package radio

// LLGoFiles compiles the shared espradio C glue and the ESP32-S3 register and
// PHY adapters against the vendored ESP-IDF v6.1.1 S3 headers.
const LLGoFiles = "-I${LLGO_PKG_DIR}/../blobs/esp32s3/_include: " +
	"_wrap/arena.c; _wrap/osi.c; _wrap/isr.c; _wrap/esp_timer_shim.c; " +
	"_wrap/netif.c; _wrap/radio.c; _wrap/s3_phy_adapter.c; _wrap/s3_isr_base.c; " +
	"_wrap/s3_hal.c; _wrap/s3_trap.c; _wrap/lib.c"

// LLGoPackage links the normalized ESP-IDF v6.1.1 ESP32-S3 WiFi/PHY/Coex/WPA
// archives, ROM symbol scripts, and minimal libc/PM wraps.
const LLGoPackage = "link: --start-group " +
	"${LLGO_PKG_DIR}/../blobs/esp32s3/_lib/libcore.a " +
	"${LLGO_PKG_DIR}/../blobs/esp32s3/_lib/libespnow.a " +
	"${LLGO_PKG_DIR}/../blobs/esp32s3/_lib/libmesh.a " +
	"${LLGO_PKG_DIR}/../blobs/esp32s3/_lib/libnet80211.a " +
	"${LLGO_PKG_DIR}/../blobs/esp32s3/_lib/libpp.a " +
	"${LLGO_PKG_DIR}/../blobs/esp32s3/_lib/libsmartconfig.a " +
	"${LLGO_PKG_DIR}/../blobs/esp32s3/_lib/libwapi.a " +
	"${LLGO_PKG_DIR}/../blobs/esp32s3/_lib/libphy.a " +
	"${LLGO_PKG_DIR}/../blobs/esp32s3/_lib/libcoexist.a " +
	"${LLGO_PKG_DIR}/../blobs/esp32s3/_lib/libwpa_supplicant.a " +
	"${LLGO_PKG_DIR}/../blobs/esp32s3/_lib/libregulatory.a " +
	"--end-group " +
	"--wrap=puts --wrap=printf --wrap=vprintf --wrap=putchar " +
	"--wrap=abort --wrap=_exit --wrap=exit " +
	"--wrap=_sbrk --wrap=_sbrk_r --wrap=gettimeofday --wrap=sleep --wrap=usleep " +
	"--wrap=ppCheckTxConnTrafficIdle " +
	"-T ${LLGO_PKG_DIR}/../blobs/esp32s3/_rom/esp32s3.rom.ld " +
	"-T ${LLGO_PKG_DIR}/../blobs/esp32s3/_rom/esp32s3.rom.api.ld " +
	"-T ${LLGO_PKG_DIR}/../blobs/esp32s3/_rom/esp32s3.rom.libgcc.ld " +
	"-T ${LLGO_PKG_DIR}/../blobs/esp32s3/_rom/esp32s3.rom.version.ld"
