//go:build llgo && baremetal && esp32s3

package radio

// Leave exit to newlib: its _exit call is already wrapped, while wrapping exit
// itself binds crt1-boards.S to llgo-cache lib.c __wrap_exit and can exceed the
// Xtensa call8 range in large S3 images.
//
// The S3 glue is compiled from sibling C files in this package directory;
// ${SRCDIR} resolves here and blobs live one level up under ../blobs/esp32s3.
// The shared espradio C files plus the S3 HAL/ISR/PHY/trap adapters cover the
// S3 WiFi/BT controller glue; this file supplies the link flags.

// #cgo llgo CFLAGS: -I${SRCDIR}/_pure -I${SRCDIR}/../blobs/esp32s3/_include
// #cgo llgo LDFLAGS: -Wl,--start-group ${SRCDIR}/../blobs/esp32s3/_lib/libcore.a ${SRCDIR}/../blobs/esp32s3/_lib/libespnow.a ${SRCDIR}/../blobs/esp32s3/_lib/libmesh.a ${SRCDIR}/../blobs/esp32s3/_lib/libnet80211.a ${SRCDIR}/../blobs/esp32s3/_lib/libpp.a ${SRCDIR}/../blobs/esp32s3/_lib/libsmartconfig.a ${SRCDIR}/../blobs/esp32s3/_lib/libwapi.a ${SRCDIR}/../blobs/esp32s3/_lib/libphy.a ${SRCDIR}/../blobs/esp32s3/_lib/libcoexist.a ${SRCDIR}/../blobs/esp32s3/_lib/libwpa_supplicant.a ${SRCDIR}/../blobs/esp32s3/_lib/libregulatory.a -Wl,--end-group
// #cgo llgo LDFLAGS: -Wl,--wrap=puts -Wl,--wrap=printf -Wl,--wrap=vprintf -Wl,--wrap=putchar -Wl,--wrap=abort -Wl,--wrap=_exit -Wl,--wrap=_sbrk -Wl,--wrap=_sbrk_r -Wl,--wrap=gettimeofday -Wl,--wrap=sleep -Wl,--wrap=usleep -Wl,--wrap=ppCheckTxConnTrafficIdle -Wl,--wrap=malloc -Wl,--wrap=calloc -Wl,--wrap=realloc -Wl,--wrap=free
// #cgo llgo LDFLAGS: -Wl,-T,${SRCDIR}/../blobs/esp32s3/_rom/esp32s3.rom.ld -Wl,-T,${SRCDIR}/../blobs/esp32s3/_rom/esp32s3.rom.api.ld -Wl,-T,${SRCDIR}/../blobs/esp32s3/_rom/esp32s3.rom.libgcc.ld -Wl,-T,${SRCDIR}/../blobs/esp32s3/_rom/esp32s3.rom.version.ld
import "C"
