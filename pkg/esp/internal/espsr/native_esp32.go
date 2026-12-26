//go:build llgo && baremetal && esp32s31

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
// The C++ runtime comes from the toolchain's ilp32f libstdc++/libgcc via
// the LLGO_ESPSR_GCC_LIB / LLGO_ESPSR_GXX_LIB env vars (build.sh exports
// them). The full archive drags the toolchain's libc lock family against
// llgo's newlib; --allow-multiple-definition at the end resolves that
// first-wins. _lib/libespsr_gnu.a is a curated slice kept as an offline
// fallback (scripts/extract-gnu.py).
package espsr

import _ "unsafe"

const (
	LLGoPackage = "link: " +
		"-L${LLGO_PKG_DIR}/_lib " +
		"-lwakenet -ldl_lib -lc_speech_features -lfbs_model -lhufzip " +
		"-lespsr_cpp_llgo " +
		"-L${LLGO_ESPSR_GCC_LIB} -lgcc -L${LLGO_ESPSR_GXX_LIB} -lstdc++ " +
		// the engine's aligned-allocation and free-block queries route to
		// this package's pool shim; the plain malloc/free/calloc trio is
		// already wrapped onto the OSAL arena by the bluedroid shim
		"--wrap=heap_caps_aligned_alloc --wrap=heap_caps_aligned_calloc " +
		"--wrap=heap_caps_aligned_free --wrap=heap_caps_get_largest_free_block " +
		"--wrap=heap_caps_get_free_size --wrap=heap_caps_get_minimum_free_size " +
		// dl_lib's PIE-kernel surface (esp32p4 .S members) carries GNU-ld-only
		// hardware-loop relocations that lld rejects; the c-kernel selection
		// never dispatches there, so every family symbol is wrapped onto the
		// abort stubs in scripts/p4_wrap_stubs.c and none of those members
		// load
		"--wrap=dl_esp32p4_sr_s8_conv2d_11cn " +
		"--wrap=dl_esp32p4_sr_s8_conv2d_11cn_bias " +
		"--wrap=dl_esp32p4_sr_s8_conv2d_11cn_bias_relu " +
		"--wrap=dl_esp32p4_sr_s8_conv2d_11cn_relu " +
		"--wrap=dl_esp32p4_sr_s8_conv2d_33cn " +
		"--wrap=dl_esp32p4_sr_s8_conv2d_33cn_bias " +
		"--wrap=dl_esp32p4_sr_s8_conv2d_33cn_bias_relu " +
		"--wrap=dl_esp32p4_sr_s8_conv2d_33cn_relu " +
		"--wrap=dl_esp32p4_sr_s8_conv2d_hwcn " +
		"--wrap=dl_esp32p4_sr_s8_conv2d_hwcn_bias " +
		"--wrap=dl_esp32p4_sr_s8_conv2d_hwcn_bias_relu " +
		"--wrap=dl_esp32p4_sr_s8_conv2d_hwcn_relu " +
		"--wrap=dl_esp32p4_sr_s8_unaligned_conv2d_11cn " +
		"--wrap=dl_esp32p4_sr_s8_unaligned_conv2d_11cn_bias " +
		"--wrap=dl_esp32p4_sr_s8_unaligned_conv2d_11cn_bias_leakyrelu " +
		"--wrap=dl_esp32p4_sr_s8_unaligned_conv2d_11cn_leakyrelu " +
		"--wrap=dl_esp32p4_sr_s8_unaligned_conv2d_33cn " +
		"--wrap=dl_esp32p4_sr_s8_unaligned_conv2d_33cn_bias " +
		"--wrap=dl_esp32p4_sr_s8_unaligned_conv2d_33cn_bias_leakyrelu " +
		"--wrap=dl_esp32p4_sr_s8_unaligned_conv2d_33cn_leakyrelu " +
		"--wrap=dl_esp32p4_sr_s8_unaligned_conv2d_hwcn " +
		"--wrap=dl_esp32p4_sr_s8_unaligned_conv2d_hwcn_bias " +
		"--wrap=dl_esp32p4_sr_s8_unaligned_conv2d_hwcn_bias_leakyrelu " +
		"--wrap=dl_esp32p4_sr_s8_unaligned_conv2d_hwcn_leakyrelu " +
		// The wake-word stack is also the first guest to pull BOTH libc lock
		// families on one line: newlib's (-lc, early) and libidf_libc's
		// locks.c.obj (loaded for libidf_log's _lock_acquire timestamp
		// reference inside the blob group). The two definitions are the same
		// newlib retarget API; first-definition-wins keeps newlib's for
		// __retarget_*, and locks.c.obj's own _lock_* serves the blob
		// callers.
		"--allow-multiple-definition"
)

//go:linkname cfgHash C.llgo_espsr_cfg_hash
var cfgHash uint32

// EnsureLinked references the compiled archive's config hash symbol so a
// stale or missing libespsr_cpp_llgo.a fails loudly at link time.
func EnsureLinked() uint32 { return cfgHash }
