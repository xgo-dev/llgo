package build

import (
	"slices"

	gllvm "github.com/xgo-dev/llvm"
)

// esp32s3DromDataSection is the input section assigned to the Go tables in
// esp32s3DromDataSymbols. The ESP32-S3 linker script places it in .rodata,
// which lives in the DROM (flash XIP) window: the read-only data is fetched
// from flash through the cache instead of occupying SRAM. A stray write
// faults instead of silently modifying a table, which is why the list is an
// explicit allow-list of tables that are never written after init.
const esp32s3DromDataSection = ".dromdata"

// esp32s3DromDataSymbols are stdlib lookup tables (crypto precomputation,
// Unicode/IDNA tables, strconv digit tables) that cost ~250 KiB of SRAM on
// the ESP32-S3 net/http image. All of them are package-level arrays with a
// compile-time initializer that no code assigns to; the names are the
// generated global symbol names (llgo emits the backing array of a Go table
// as "<pkg>.<name>" or "<pkg>.<name>$data").
var esp32s3DromDataSymbols = map[string]struct{}{
	// crypto/internal/fips140/nistec: P-256 basepoint precomputation.
	"crypto/internal/fips140/nistec.p256PrecomputedEmbed": {},
	// crypto/internal/fips140/aes: T-tables.
	"crypto/internal/fips140/aes.te0": {},
	"crypto/internal/fips140/aes.te1": {},
	"crypto/internal/fips140/aes.te2": {},
	"crypto/internal/fips140/aes.te3": {},
	"crypto/internal/fips140/aes.td0": {},
	"crypto/internal/fips140/aes.td1": {},
	"crypto/internal/fips140/aes.td2": {},
	"crypto/internal/fips140/aes.td3": {},
	// crypto/internal/fips140/mldsa: NTT twiddle factors.
	"crypto/internal/fips140/mldsa.zetas": {},
	// vendor/golang.org/x/text/unicode/norm: normalization tables.
	"vendor/golang.org/x/text/unicode/norm.decomps":          {},
	"vendor/golang.org/x/text/unicode/norm.nfcValues":        {},
	"vendor/golang.org/x/text/unicode/norm.nfcIndex":         {},
	"vendor/golang.org/x/text/unicode/norm.nfcSparseValues":  {},
	"vendor/golang.org/x/text/unicode/norm.nfkcValues":       {},
	"vendor/golang.org/x/text/unicode/norm.nfkcIndex":        {},
	"vendor/golang.org/x/text/unicode/norm.nfkcSparseValues": {},
	// vendor/golang.org/x/text/unicode/bidi: bidi class tables.
	"vendor/golang.org/x/text/unicode/bidi.bidiValues": {},
	"vendor/golang.org/x/text/unicode/bidi.bidiIndex":  {},
	// vendor/golang.org/x/net/idna: UTS #46 mapping tables.
	"vendor/golang.org/x/net/idna.idnaValues":            {},
	"vendor/golang.org/x/net/idna.idnaIndex":             {},
	"vendor/golang.org/x/net/idna.idnaSparseValues":      {},
	"vendor/golang.org/x/net/idna.mappingIndex$data":     {},
	"vendor/golang.org/x/net/idna.idnaSparseOffset$data": {},
	// internal/strconv and strconv: powers of ten, quoting tables.
	"internal/strconv.pow10Tab":        {},
	"internal/strconv.leftcheats$data": {},
	"strconv.isPrint16$data":           {},
	"strconv.isPrint32$data":           {},
	// math/rand: generator vectors.
	"math/rand.rngCooked": {},
	"math/rand.fe":        {},
	"math/rand.ke":        {},
	"math/rand.we":        {},
	// unicode: category/script/property range tables (the "$data" arrays).
	"unicode._CaseRanges$data":               {},
	"unicode._C$data$value$0":                {},
	"unicode._C$data$value$1":                {},
	"unicode._Cn$data$value$0":               {},
	"unicode._Cn$data$value$1":               {},
	"unicode._L$data$value$0":                {},
	"unicode._L$data$value$1":                {},
	"unicode._Lo$data$value$0":               {},
	"unicode._Lo$data$value$1":               {},
	"unicode._M$data$value$0":                {},
	"unicode._M$data$value$1":                {},
	"unicode._Mn$data$value$0":               {},
	"unicode._Mn$data$value$1":               {},
	"unicode._Common$data$value$0":           {},
	"unicode._Common$data$value$1":           {},
	"unicode._Other_Alphabetic$data$value$0": {},
	"unicode._Other_Alphabetic$data$value$1": {},
	// compress/flate: offset code tables.
	"compress/flate.offsetCodes":   {},
	"compress/flate.offsetCodes14": {},
	// vendor/golang.org/x/net/http2/hpack: Huffman code lengths.
	"vendor/golang.org/x/net/http2/hpack.huffmanCodes": {},
}

// esp32s3FlashDataTarget reports whether the build targets the ESP32-S3 flash
// profile, whose linker script routes esp32s3DromDataSection to the DROM.
func esp32s3FlashDataTarget(ctx *context) bool {
	return ctx.crossCompile.LLVMTarget == "xtensa" &&
		slices.Contains(ctx.crossCompile.BuildTags, "esp32s3")
}

// applyESP32S3DromDataSections moves the allow-listed read-only Go tables of
// mod into esp32s3DromDataSection so the ESP32-S3 linker script can place
// them in the flash DROM window instead of SRAM .data. Only the exact
// allow-listed global names are touched.
func applyESP32S3DromDataSections(ctx *context, mod gllvm.Module) {
	if !esp32s3FlashDataTarget(ctx) {
		return
	}
	for g := mod.FirstGlobal(); !g.IsNil(); g = gllvm.NextGlobal(g) {
		if g.IsDeclaration() {
			continue
		}
		if _, ok := esp32s3DromDataSymbols[g.Name()]; ok {
			g.SetSection(esp32s3DromDataSection)
		}
	}
}
