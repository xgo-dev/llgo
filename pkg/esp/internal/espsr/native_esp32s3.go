//go:build llgo && baremetal && esp32s3

// The prebuilt + compiled halves of the esp-sr wake-word stack, linked into
// the bare-metal esp32s3 image (Xtensa LX7):
//
//	_lib-s3/libwakenet.a          Espressif's closed-source wake-word engine
//	_lib-s3/libdl_lib.a           esp-dl tensor kernels it runs on (prebuilt)
//	_lib-s3/libc_speech_features  speech front-end (prebuilt)
//	_lib-s3/libfbs_model.a        flatbuffer model loader (prebuilt)
//	_lib-s3/libhufzip.a           model container decompressor (prebuilt)
//	_lib-s3/libespsr_cpp_llgo.a   built by scripts/build-espsr-s3.sh: esp-dl
//	                              dl::Model/module kernels (c-kernel target),
//	                              dl_fft, cjson and the srmodels.bin container
//	                              parser (esp-sr src/model_path.c)
//	_lib-s3/libespsr_gnu.a        vendored libstdc++/libgcc slice; rebuilt
//	                              by scripts/extract-gnu-s3.py
//
// The prebuilt archives are the esp32s3 builds from esp-sr. The Xtensa
// assembler leaves R_XTENSA_32 addends in the section contents; the build
// script folds them into the RELA addend so lld resolves switch jump tables
// correctly.
package espsr

import _ "unsafe"

const (
	LLGoPackage = "link: " +
		"-L${LLGO_PKG_DIR}/_lib-s3 " +
		"-lwakenet -ldl_lib -lc_speech_features -lfbs_model -lhufzip " +
		"-lespsr_cpp_llgo -lespsr_gnu " +
		// the engine's aligned-allocation and free-block queries route to
		// this package's pool shim; the plain malloc/free/calloc trio is
		// already wrapped onto the OSAL arena by the bluedroid shim
		"--wrap=heap_caps_malloc --wrap=heap_caps_calloc --wrap=heap_caps_free " +
		"--wrap=heap_caps_aligned_alloc --wrap=heap_caps_aligned_calloc " +
		"--wrap=heap_caps_aligned_free --wrap=heap_caps_get_largest_free_block " +
		"--wrap=heap_caps_get_free_size --wrap=heap_caps_get_minimum_free_size " +
		// newlib's reentrant allocator entry points bypass --wrap=malloc
		// (strdup -> _strdup_r -> _malloc_r); route them onto the wrapped
		// malloc family so C allocations stay on the collector heap
		"--wrap=_malloc_r --wrap=_calloc_r --wrap=_realloc_r --wrap=_free_r " +
		"--allow-multiple-definition"
)

//go:linkname cfgHash C.llgo_espsr_cfg_hash
var cfgHash uint32

// EnsureLinked references the compiled archive's config hash symbol so a
// stale or missing libespsr_cpp_llgo.a fails loudly at link time.
func EnsureLinked() uint32 { return cfgHash }
