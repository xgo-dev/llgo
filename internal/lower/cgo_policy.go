package lower

import (
	"strings"

	targetlower "github.com/xgo-dev/llgo/internal/lower/target"
	"github.com/xgo-dev/llgo/target"
)

// allowlistedNonBlockingC lists proven pure-leaf C functions that never block,
// never invoke Go callbacks, and never unwind across Go frames, enabling
// direct zero-overhead calls with zero TLS/inCSince/CFence transitions.
var allowlistedNonBlockingC = map[string]bool{
	"abs": true, "labs": true, "llabs": true,
	"fabs": true, "fabsf": true,
	"sqrt": true, "sqrtf": true,
	"sin": true, "sinf": true, "cos": true, "cosf": true, "tan": true, "tanf": true,
	"asin": true, "asinf": true, "acos": true, "acosf": true, "atan": true, "atanf": true,
	"atan2": true, "atan2f": true,
	"exp": true, "expf": true, "log": true, "logf": true, "log2": true, "log2f": true, "log10": true, "log10f": true,
	"pow": true, "powf": true,
	"floor": true, "floorf": true, "ceil": true, "ceilf": true, "trunc": true, "truncf": true, "round": true, "roundf": true,
	"fmod": true, "fmodf": true, "fma": true, "fmaf": true,
	"strlen": true, "strnlen": true, "strcmp": true, "strncmp": true,
	"memchr": true, "memcmp": true, "memcpy": true, "memmove": true, "memset": true,
	"malloc": true, "calloc": true, "realloc": true, "free": true,
	"atoi": true, "atol": true, "atoll": true, "strtol": true, "strtoul": true, "strtod": true,
	"isalpha": true, "isdigit": true, "isalnum": true, "isspace": true, "tolower": true, "toupper": true,
}

// noCFenceC lists returns_twice / non-local-jump C functions that must never
// be wrapped inside a cold $cfence helper.
var noCFenceC = map[string]bool{
	"setjmp": true, "_setjmp": true, "sigsetjmp": true, "__sigsetjmp": true,
	"longjmp": true, "_longjmp": true, "siglongjmp": true,
	"vfork": true, "getcontext": true, "setcontext": true, "makecontext": true, "swapcontext": true,
}

func stripCPrefix(sym string) string {
	sym = strings.TrimPrefix(sym, "C.")
	sym = strings.TrimPrefix(sym, "stdcall.")
	return sym
}

func isAllowlistedNonBlockingC(sym string) bool {
	return allowlistedNonBlockingC[stripCPrefix(sym)]
}

func isNoCFenceC(sym string) bool {
	return noCFenceC[stripCPrefix(sym)]
}

func targetUsesDwarfEH(spec *target.Spec) bool {
	if spec == nil {
		return true
	}
	if spec.UsesDwarfEH() {
		return true
	}
	if targetlower.IsFreestandingOrWasm(spec) {
		return false
	}
	goos := strings.ToLower(strings.TrimSpace(spec.GOOS))
	triple := strings.ToLower(strings.TrimSpace(spec.Triple))
	if goos == "windows" || strings.Contains(triple, "windows") || strings.Contains(triple, "mingw") {
		return false
	}
	return goos == "linux" || goos == "darwin" || goos == "ios" ||
		goos == "freebsd" || goos == "netbsd" || goos == "openbsd" ||
		strings.Contains(triple, "linux") || strings.Contains(triple, "darwin") ||
		strings.Contains(triple, "macosx") || strings.Contains(triple, "freebsd")
}
