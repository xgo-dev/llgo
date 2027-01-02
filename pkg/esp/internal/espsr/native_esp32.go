//go:build llgo && baremetal && esp32s31 && esp32s31.f

// The prebuilt + compiled halves of the esp-sr wake-word stack, linked into
// the bare-metal s31 image:
//
//	_lib/libwakenet.a          Espressif's closed-source wake-word engine
//	_lib/libdl_lib.a           esp-dl tensor kernels it runs on (prebuilt)
//	_lib/libc_speech_features  speech front-end (prebuilt)
//	_lib/libespsr_cpp_llgo.a   built by scripts/build-espsr.sh: esp-dl
//	                           dl::Model/module kernels (c-kernel target),
//	                           dl_fft, cjson and the srmodels.bin container
//	                           parser (esp-sr src/model_path.c)
//	_lib/libespsr_gnu.a        vendored libstdc++/libgcc slice; rebuild
//	                           with scripts/extract-gnu.py
//
// The kernel selection is the 'c' (esp32-class) set: the esp32p4 PIE
// kernels ship GNU-ld-only relocations that lld rejects, and the s31's
// 400 MHz hard-float core runs the C kernels inside the 32 ms chunk
// budget. Moving to the pie_v2 set is a branch-level linker story.
//
// The C++ runtime slice comes from the vendored _lib/libespsr_gnu.a
// (scripts/extract-gnu.py closes over the espsr archive set). The full
// toolchain archive drags its own libc lock family against llgo's newlib;
// --allow-multiple-definition at the end resolves that first-wins.
// This target is the hard-float esp32s31-f-flash profile; the soft-float
// esp32s31 build keeps the stub (the archive ABI is ilp32f).
package espsr

// #cgo llgo LDFLAGS: -Wl,--start-group ${SRCDIR}/_lib/libwakenet.a ${SRCDIR}/_lib/libdl_lib.a ${SRCDIR}/_lib/libc_speech_features.a ${SRCDIR}/_lib/libfbs_model.a ${SRCDIR}/_lib/libhufzip.a ${SRCDIR}/_lib/libespsr_cpp_llgo.a ${SRCDIR}/_lib/libespsr_gnu.a -Wl,--end-group -Wl,--wrap=heap_caps_aligned_alloc -Wl,--wrap=heap_caps_aligned_calloc -Wl,--wrap=heap_caps_aligned_free -Wl,--wrap=heap_caps_get_largest_free_block -Wl,--wrap=heap_caps_get_free_size -Wl,--wrap=heap_caps_get_minimum_free_size -Wl,--wrap=dl_esp32p4_sr_s8_conv2d_11cn -Wl,--wrap=dl_esp32p4_sr_s8_conv2d_11cn_bias -Wl,--wrap=dl_esp32p4_sr_s8_conv2d_11cn_bias_relu -Wl,--wrap=dl_esp32p4_sr_s8_conv2d_11cn_relu -Wl,--wrap=dl_esp32p4_sr_s8_conv2d_33cn -Wl,--wrap=dl_esp32p4_sr_s8_conv2d_33cn_bias -Wl,--wrap=dl_esp32p4_sr_s8_conv2d_33cn_bias_relu -Wl,--wrap=dl_esp32p4_sr_s8_conv2d_33cn_relu -Wl,--wrap=dl_esp32p4_sr_s8_conv2d_hwcn -Wl,--wrap=dl_esp32p4_sr_s8_conv2d_hwcn_bias -Wl,--wrap=dl_esp32p4_sr_s8_conv2d_hwcn_bias_relu -Wl,--wrap=dl_esp32p4_sr_s8_conv2d_hwcn_relu -Wl,--wrap=dl_esp32p4_sr_s8_unaligned_conv2d_11cn -Wl,--wrap=dl_esp32p4_sr_s8_unaligned_conv2d_11cn_bias -Wl,--wrap=dl_esp32p4_sr_s8_unaligned_conv2d_11cn_bias_leakyrelu -Wl,--wrap=dl_esp32p4_sr_s8_unaligned_conv2d_11cn_leakyrelu -Wl,--wrap=dl_esp32p4_sr_s8_unaligned_conv2d_33cn -Wl,--wrap=dl_esp32p4_sr_s8_unaligned_conv2d_33cn_bias -Wl,--wrap=dl_esp32p4_sr_s8_unaligned_conv2d_33cn_bias_leakyrelu -Wl,--wrap=dl_esp32p4_sr_s8_unaligned_conv2d_33cn_leakyrelu -Wl,--wrap=dl_esp32p4_sr_s8_unaligned_conv2d_hwcn -Wl,--wrap=dl_esp32p4_sr_s8_unaligned_conv2d_hwcn_bias -Wl,--wrap=dl_esp32p4_sr_s8_unaligned_conv2d_hwcn_bias_leakyrelu -Wl,--wrap=dl_esp32p4_sr_s8_unaligned_conv2d_hwcn_leakyrelu -Wl,--wrap=_sbrk -Wl,--wrap=_sbrk_r -Wl,--wrap=heap_caps_malloc -Wl,--wrap=heap_caps_calloc -Wl,--wrap=heap_caps_free -Wl,--allow-multiple-definition
import "C"

import _ "unsafe"

//go:linkname cfgHash C.llgo_espsr_cfg_hash
var cfgHash uint32

// EnsureLinked references the compiled archive's config hash symbol so a
// stale or missing libespsr_cpp_llgo.a fails loudly at link time.
func EnsureLinked() uint32 { return cfgHash }
