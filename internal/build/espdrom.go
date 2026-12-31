package build

import (
	"slices"
	"strings"

	gllvm "github.com/xgo-dev/llvm"
)

// espDromDataSection is the input section assigned to the Go tables in
// espDromDataSymbols. The ESP32-S3 and ESP32-C3 flash linker scripts place it
// in .rodata, which lives in the DROM (flash XIP) window: the read-only data
// is fetched from flash through the cache instead of occupying SRAM. A stray
// write faults instead of silently modifying a table, which is why the list
// is an explicit allow-list of tables that are never written after init.
//
// DROM is also outside the GC root window (.data..bss is the only range the
// collector scans), so a DROM table must not hold a pointer: slice/string/
// interface fields would hide their target from the collector. Every entry
// below is a value-only array, and applyESPDromDataSections re-checks the
// LLVM type before moving a global.
const espDromDataSection = ".dromdata"

// espDromDataSymbols are stdlib lookup tables (crypto precomputation,
// Unicode/IDNA tables, strconv digit tables) that cost ~250 KiB of SRAM on
// the ESP32-S3 net/http image. All of them are package-level arrays with a
// compile-time initializer that no code assigns to; the names are the
// generated global symbol names (llgo emits the backing array of a Go table
// as "<pkg>.<name>" or "<pkg>.<name>$data"). Pointer-bearing tables
// ([]*cipherSuite, []string, RangeTable slice headers, slices of structs
// with string fields) stay in SRAM.
var espDromDataSymbols = map[string]struct{}{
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
	"internal/strconv.pow10Tab": {},
	"strconv.isPrint16$data":    {},
	"strconv.isPrint32$data":    {},
	// math/rand: generator vectors.
	"math/rand.rngCooked": {},
	"math/rand.fe":        {},
	"math/rand.ke":        {},
	"math/rand.we":        {},
	// unicode: category/script/property range tables (the "$data" arrays).
	// unicode.CaseRanges is the exported []Range32 alias of this array; like
	// every DROM table it is read-only, so assigning an element faults.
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
	// compress/flate: offset code tables.
	"compress/flate.offsetCodes":   {},
	"compress/flate.offsetCodes14": {},
	// vendor/golang.org/x/net/http2/hpack: Huffman code lengths.
	"vendor/golang.org/x/net/http2/hpack.huffmanCodes": {},
	// Remaining small read-only lookup tables of the stdlib net/http
	// closure (~13.6 KiB of SRAM on the ESP32-C3 flash profile, whose GC
	// heap window is otherwise too small to initialise the packages).
	"crypto/internal/fips140/aes.sbox0":                           {},
	"crypto/internal/fips140/aes.sbox1":                           {},
	"crypto/internal/fips140/mlkem.gammas":                        {},
	"crypto/internal/fips140/mlkem.zetas":                         {},
	"crypto/internal/fips140/sha256._K":                           {},
	"crypto/internal/fips140/sha512._K":                           {},
	"crypto/internal/fips140/sha3.rc":                             {},
	"crypto/internal/fips140/ecdh.p521Order$data":                 {},
	"crypto/internal/fips140/ecdsa.p521Order$data":                {},
	"crypto/internal/entropy/v1.0.0._K":                           {},
	"crypto/des.sBoxes":                                           {},
	"crypto/tls.signaturePadding$data":                            {},
	"math/rand.fn":                                                {},
	"math/rand.kn":                                                {},
	"math/rand.wn":                                                {},
	"math/bits.deBruijn64tab":                                     {},
	"internal/runtime/sys.deBruijn64tab":                          {},
	"bytes.asciiSpace":                                            {},
	"strings.asciiSpace":                                          {},
	"unicode.asciiFold":                                           {},
	"unicode.properties":                                          {},
	"unicode/utf8.first":                                          {},
	"net/url.table":                                               {},
	"vendor/golang.org/x/net/http/httpguts.isTokenTable":          {},
	"vendor/golang.org/x/net/http/httpguts.validHostByte":         {},
	"vendor/golang.org/x/net/http2/hpack.huffmanCodeLen":          {},
	"vendor/golang.org/x/text/unicode/bidi.controlByteToClass":    {},
	"vendor/golang.org/x/text/unicode/norm.nfcSparseOffset$data":  {},
	"vendor/golang.org/x/text/unicode/norm.nfkcSparseOffset$data": {},
	"compress/flate.lengthCodes1":                                 {},
	"compress/flate.codeOrder":                                    {},
	"strconv.isNotPrint16$data":                                   {},
	"strconv.isNotPrint32$data":                                   {},
	"internal/strconv.uint64pow10":                                {},
	"internal/strconv.float64pow10$data":                          {},
}

// espDromDataSafeName reports whether a global may live in the flash DROM:
// an exact allow-list entry, or the compiler-generated backing array of a
// composite range-table literal in the unicode package
// ("unicode._X$data$value$N", []Range16/[]Range32 of plain integers). The
// "unicode._X$data" RangeTable structs themselves and the exported
// []*RangeTable tables (GraphicRanges$data, PrintRanges$data) hold pointers
// and stay in SRAM.
func espDromDataSafeName(name string) bool {
	if _, ok := espDromDataSymbols[name]; ok {
		return true
	}
	// The compiler emits the backing array of a composite range-table literal
	// as "unicode._X$data$value$N" ([]Range16/[]Range32 of plain integers).
	// The RangeTable struct itself ("unicode._X$data", slice headers) and the
	// []*RangeTable tables (GraphicRanges$data, PrintRanges$data) contain
	// pointers and must stay in SRAM.
	return strings.HasPrefix(name, "unicode.") && strings.Contains(name, "$data$value$")
}

// espDromDataTarget reports whether the selected profile's linker script
// routes espDromDataSection into a flash DROM (XIP) window: the ESP32-S3
// flash profile and the ESP32-C3 flash (XIP) profile. The SRAM-only C3 and
// S31 profiles have no DROM window, so their .rodata stays in SRAM.
func espDromDataTarget(ctx *context) bool {
	tags := ctx.crossCompile.BuildTags
	switch ctx.crossCompile.LLVMTarget {
	case "xtensa":
		return slices.Contains(tags, "esp32s3")
	case "riscv32-esp-elf":
		return slices.Contains(tags, "esp32c3flash")
	}
	return false
}

// applyESPDromDataSections moves the allow-listed read-only Go tables of mod
// into espDromDataSection so the target linker script can place them in the
// flash DROM window instead of SRAM .data. Only the exact allow-listed global
// names are touched. The globals are also marked constant so the linker keeps
// the merged .rodata output section read-only: a global left writable would
// make the whole section W in the ELF (and emulator/loader lose the fault a
// stray write must hit), and would count the table against SRAM .data.
func applyESPDromDataSections(ctx *context, mod gllvm.Module) {
	if !espDromDataTarget(ctx) {
		return
	}
	for g := mod.FirstGlobal(); !g.IsNil(); g = gllvm.NextGlobal(g) {
		if g.IsDeclaration() {
			continue
		}
		if !espDromDataSafeName(g.Name()) {
			continue
		}
		// The GC root window is .data..bss; DROM is never scanned. A table
		// that holds a pointer (slice/string/interface or struct field) must
		// therefore stay in SRAM no matter what the name list says.
		if !espDromDataValueOnly(g.GlobalValueType()) {
			continue
		}
		g.SetSection(espDromDataSection)
		g.SetGlobalConstant(true)
	}
}

// espDromDataValueOnly reports whether typ is made of integers, floats and
// arrays/structs of those only. Strings, slices, interfaces and any other
// pointer-bearing shape are rejected: DROM is outside the GC root window, so
// a pointer stored there would not be scanned and its target could be
// collected underneath the table.
func espDromDataValueOnly(typ gllvm.Type) bool {
	switch typ.TypeKind() {
	case gllvm.IntegerTypeKind, gllvm.FloatTypeKind, gllvm.DoubleTypeKind,
		gllvm.X86_FP80TypeKind, gllvm.FP128TypeKind, gllvm.PPC_FP128TypeKind:
		return true
	case gllvm.ArrayTypeKind, gllvm.VectorTypeKind:
		return espDromDataValueOnly(typ.ElementType())
	case gllvm.StructTypeKind:
		if typ.IsStructOpaque() {
			return false
		}
		for _, field := range typ.StructElementTypes() {
			if !espDromDataValueOnly(field) {
				return false
			}
		}
		return true
	}
	return false
}
