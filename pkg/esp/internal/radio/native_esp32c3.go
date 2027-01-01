//go:build llgo && baremetal && esp32c3flash

package radio

// The C3 glue is compiled from sibling C files in this package directory;
// ${SRCDIR} resolves here and blobs live one level up under ../blobs/esp32c3.
// Keeping the flags in a flag-only import "C" preamble lets the sibling C
// collector compile the glue and the linker pull in the blob archives and ROM
// symbol scripts.

// #cgo llgo CFLAGS: -I${SRCDIR}/_pure -I${SRCDIR}/../blobs/esp32c3/_include
// #cgo llgo LDFLAGS: -Wl,--start-group ${SRCDIR}/../blobs/esp32c3/_lib/libcore.a ${SRCDIR}/../blobs/esp32c3/_lib/libespnow.a ${SRCDIR}/../blobs/esp32c3/_lib/libmesh.a ${SRCDIR}/../blobs/esp32c3/_lib/libnet80211.a ${SRCDIR}/../blobs/esp32c3/_lib/libpp.a ${SRCDIR}/../blobs/esp32c3/_lib/libsmartconfig.a ${SRCDIR}/../blobs/esp32c3/_lib/libwapi.a ${SRCDIR}/../blobs/esp32c3/_lib/libphy.a ${SRCDIR}/../blobs/esp32c3/_lib/libcoexist.a ${SRCDIR}/../blobs/esp32c3/_lib/libwpa_supplicant.a ${SRCDIR}/../blobs/esp32c3/_lib/libregulatory.a -Wl,--end-group
// #cgo llgo LDFLAGS: -Wl,--wrap=puts -Wl,--wrap=printf -Wl,--wrap=vprintf -Wl,--wrap=putchar -Wl,--wrap=abort -Wl,--wrap=_exit -Wl,--wrap=exit -Wl,--wrap=_sbrk -Wl,--wrap=_sbrk_r -Wl,--wrap=gettimeofday -Wl,--wrap=sleep -Wl,--wrap=usleep -Wl,--wrap=ppCheckTxConnTrafficIdle -Wl,--wrap=malloc -Wl,--wrap=calloc -Wl,--wrap=realloc -Wl,--wrap=free
// #cgo llgo LDFLAGS: -Wl,-T,${SRCDIR}/../blobs/esp32c3/_rom/esp32c3.rom.ld -Wl,-T,${SRCDIR}/../blobs/esp32c3/_rom/esp32c3.rom.api.ld -Wl,-T,${SRCDIR}/../blobs/esp32c3/_rom/esp32c3.rom.libgcc.ld -Wl,-T,${SRCDIR}/../blobs/esp32c3/_rom/esp32c3.rom.version.ld -Wl,-T,${SRCDIR}/../blobs/esp32c3/_rom/esp32c3.rom.eco3.ld
import "C"
