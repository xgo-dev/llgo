package llvm

import (
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/internal/lir"
)

// espDromDataSection is the input section assigned to the allow-listed
// read-only Go tables on the ESP32-C3/S3 flash (XIP) profiles. The ESP linker
// scripts place .dromdata in .rodata, which lives in the DROM flash window:
// the tables are fetched through the cache instead of occupying SRAM.
//
// DROM is outside the GC root window (.data..bss is the only range the
// collector scans), so a DROM table must not hold a pointer. Every entry
// below is a value-only array, and espDromGlobal re-checks the LIR type before
// moving a global.
const espDromDataSection = ".dromdata"

// espDromDataSymbols are stdlib lookup tables (Unicode/IDNA tables, strconv
// digit tables, crypto precomputation, Huffman/range tables) that otherwise
// cost ~250 KiB of SRAM on the ESP32-C3 net/http image. All of them are
// package-level arrays with a compile-time initializer that no code assigns
// to; the names are the generated global symbol names.
var espDromDataSymbols = map[string]struct{}{
	// crypto/internal/fips140/nistec: P-256 basepoint precomputation.
	"crypto/internal/fips140/nistec.p256PrecomputedEmbed": {},
	// crypto/internal/fips140/aes: T-tables and sboxes.
	"crypto/internal/fips140/aes.te0":   {},
	"crypto/internal/fips140/aes.te1":   {},
	"crypto/internal/fips140/aes.te2":   {},
	"crypto/internal/fips140/aes.te3":   {},
	"crypto/internal/fips140/aes.td0":   {},
	"crypto/internal/fips140/aes.td1":   {},
	"crypto/internal/fips140/aes.td2":   {},
	"crypto/internal/fips140/aes.td3":   {},
	"crypto/internal/fips140/aes.sbox0": {},
	"crypto/internal/fips140/aes.sbox1": {},
	// crypto/internal/fips140/mldsa/mlkem: twiddle factors.
	"crypto/internal/fips140/mldsa.zetas":  {},
	"crypto/internal/fips140/mlkem.gammas": {},
	"crypto/internal/fips140/mlkem.zetas":  {},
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
	"internal/strconv.pow10Tab":          {},
	"strconv.isPrint16$data":             {},
	"strconv.isPrint32$data":             {},
	"strconv.isNotPrint16$data":          {},
	"strconv.isNotPrint32$data":          {},
	"internal/strconv.uint64pow10":       {},
	"internal/strconv.float64pow10$data": {},
	// math/rand: generator vectors.
	"math/rand.rngCooked": {},
	"math/rand.fe":        {},
	"math/rand.ke":        {},
	"math/rand.we":        {},
	"math/rand.fn":        {},
	"math/rand.kn":        {},
	"math/rand.wn":        {},
	// unicode: category/script/property range tables (the "$data" arrays).
	"unicode._CaseRanges$data":               {},
	"unicode.caseOrbit$data":                 {},
	"unicode._TurkishCase$data":              {},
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
	"unicode.asciiFold":                      {},
	"unicode/utf8.first":                     {},
	// compress/flate: offset/length code tables.
	"compress/flate.offsetCodes":   {},
	"compress/flate.offsetCodes14": {},
	"compress/flate.lengthCodes1":  {},
	"compress/flate.codeOrder":     {},
	// vendor/golang.org/x/net/http2/hpack: Huffman code tables.
	"vendor/golang.org/x/net/http2/hpack.huffmanCodes":   {},
	"vendor/golang.org/x/net/http2/hpack.huffmanCodeLen": {},
	// net/url and httpguts lookup tables.
	"net/url.table": {},
	"vendor/golang.org/x/net/http/httpguts.isTokenTable":  {},
	"vendor/golang.org/x/net/http/httpguts.validHostByte": {},
	// runtime: static uint64 table used by reflect for small constants.
	"runtime.wasmStaticUint64s": {},
	// misc small read-only tables.
	"crypto/des.sBoxes":                                           {},
	"crypto/internal/fips140/sha256._K":                           {},
	"crypto/internal/fips140/sha512._K":                           {},
	"crypto/internal/fips140/sha3.rc":                             {},
	"crypto/internal/fips140/ecdh.p521Order$data":                 {},
	"crypto/internal/fips140/ecdsa.p521Order$data":                {},
	"crypto/internal/entropy/v1.0.0._K":                           {},
	"math/bits.deBruijn64tab":                                     {},
	"internal/runtime/sys.deBruijn64tab":                          {},
	"bytes.asciiSpace":                                            {},
	"strings.asciiSpace":                                          {},
	"vendor/golang.org/x/text/unicode/norm.nfcSparseOffset$data":  {},
	"vendor/golang.org/x/text/unicode/norm.nfkcSparseOffset$data": {},
	"vendor/golang.org/x/text/unicode/bidi.controlByteToClass":    {},
}

// espDromDataSafeName reports whether a global may live in the flash DROM: an
// exact allow-list entry, or the compiler-generated backing array of a
// composite range-table literal in the unicode package
// ("unicode._X$data$value$N", []Range16/[]Range32 of plain integers).
//
// The prefix rules are deliberately limited to compiler-generated literal
// arrays in packages whose Go tables are immutable (Unicode/IDNA/strconv and
// internal/godebugs). DROM is flash: a future Go/stdlib update that adds a
// mutable value-only array under one of these prefixes would be placed in
// read-only storage and fault on its first store. Re-audit this list when the
// vendored Go version or x/text version changes; do not broaden it to
// arbitrary package symbols.
func espDromDataSafeName(name string) bool {
	if _, ok := espDromDataSymbols[name]; ok {
		return true
	}
	if strings.HasPrefix(name, "unicode._") && strings.Contains(name, "$data$value$") {
		return true
	}
	// The backend emits composite literal backing arrays as local
	// ".L<pkg>.$static.N" / ".L<pkg>.<name>$slicedata" symbols. Require the
	// compiler's suffix shape here, not an arbitrary symbol merely containing
	// "$static"; espDromGlobal still requires a value-only type.
	isGenerated := strings.Contains(name, "$static.") || strings.HasSuffix(name, "$slicedata")
	if !isGenerated {
		return false
	}
	for _, pkg := range []string{
		"unicode.",
		".Lunicode.",
		"strconv.",
		".Lstrconv.",
		"internal/strconv.",
		".Linternal/strconv.",
		"internal/godebugs.",
		".Linternal/godebugs.",
		"vendor/golang.org/x/net/idna.",
		".Lvendor/golang.org/x/net/idna.",
		"vendor/golang.org/x/text/unicode/",
		".Lvendor/golang.org/x/text/unicode/",
	} {
		if strings.HasPrefix(name, pkg) {
			return true
		}
	}
	return false
}

func (e *emitter) espDromEnabled() bool {
	if e.opts.Target == nil {
		return false
	}
	tags := e.opts.Target.BuildTags
	return slices.Contains(tags, "esp32c3flash") || slices.Contains(tags, "esp32s3") || slices.Contains(tags, "esp32s3.flash") || slices.Contains(tags, "esp32s31.flash")
}

func (e *emitter) espDromValueOnly(typ lir.PhysType) bool {
	switch typ.Kind() {
	case lir.PhysI1, lir.PhysI8, lir.PhysI16, lir.PhysI32, lir.PhysI64, lir.PhysF32, lir.PhysF64:
		return true
	case lir.PhysVec, lir.PhysArray:
		return e.espDromValueOnly(typ.Elem())
	case lir.PhysStruct:
		for i := 0; i < typ.NumFields(); i++ {
			if !e.espDromValueOnly(typ.FieldType(i)) {
				return false
			}
		}
		return true
	}
	return false
}

func (e *emitter) espDromGlobal(g *lir.Global) bool {
	if !e.espDromEnabled() || g.ExternDecl || g.Linkage == lir.LinkExternWeak ||
		g.TLSModel != lir.TLSNone || g.Section != "" || len(g.Relocs) != 0 {
		return false
	}
	if !espDromDataSafeName(g.Sym) {
		return false
	}
	return e.espDromValueOnly(e.cgu.Type(g.TypeID))
}
