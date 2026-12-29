// Package cabi implements target-specific C ABI classification and LLVM
// physical calling-convention planning for Stage 7 (internal/backend/llvm).
// It consumes only backend-agnostic lir.CGU / lir.FuncSig metadata and
// target.Spec, deriving all LLVM-specific attributes (signext, zeroext, sret,
// byval, coerced register chunks, indirect hidden pointers, x86_stdcallcc)
// uniformly across declarations, definitions, direct calls, indirect calls,
// and variadic calls.
package cabi

import (
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/target"
)

// Family identifies the platform C ABI classification family.
type Family uint8

const (
	FamilySysVAMD64 Family = iota
	FamilyAAPCS64
	FamilyWin64
	FamilyX86_32
	FamilyARM32
	FamilyRISCV32
	FamilyRISCV64
	FamilyWasm
	FamilyAVR
	FamilyUnsupported
)

func (f Family) String() string {
	switch f {
	case FamilySysVAMD64:
		return "sysv-amd64"
	case FamilyAAPCS64:
		return "aapcs64"
	case FamilyWin64:
		return "win64"
	case FamilyX86_32:
		return "x86-32"
	case FamilyARM32:
		return "arm32"
	case FamilyRISCV32:
		return "riscv32"
	case FamilyRISCV64:
		return "riscv64"
	case FamilyWasm:
		return "wasm"
	case FamilyAVR:
		return "avr"
	default:
		return "unsupported"
	}
}

// Target holds resolved target C ABI properties derived from target.Spec.
type Target struct {
	Family         Family
	AddrSize       int64
	I64Align       int64
	IsWindows      bool
	IsDarwin       bool
	IsBSD          bool
	IsHardFloat    bool
	SmallRetInRegs bool // x86-32 Windows/Darwin/BSD return 1/2/4/8B structs in EAX[:EDX]
	AVRReducedTiny bool // AVR avrtiny (attiny4/5/9/10/20/40/102/104) 4-byte return cutoff
	Triple         string
	GOOS           string
	GOARCH         string
}

// ResolveTarget maps (spec, addrSize) to its platform C ABI Target descriptor.
func ResolveTarget(spec *target.Spec, addrSize int64) Target {
	if addrSize != 2 && addrSize != 4 && addrSize != 8 {
		addrSize = 8
	}
	if spec == nil {
		if addrSize == 4 {
			return Target{Family: FamilyX86_32, AddrSize: 4, I64Align: 4}
		}
		return Target{Family: FamilySysVAMD64, AddrSize: 8, I64Align: 8}
	}

	goos := strings.ToLower(strings.TrimSpace(spec.GOOS))
	goarch := strings.ToLower(strings.TrimSpace(spec.GOARCH))
	triple := strings.ToLower(strings.TrimSpace(spec.Triple))
	if triple == "" {
		triple = strings.ToLower(strings.TrimSpace(spec.EffectiveTriple()))
	}
	caps := spec.Caps()

	i64Align := addrSize
	if info := spec.Info(); info.I64Align > 0 {
		i64Align = info.I64Align
	}

	isWindows := caps.Has(target.CapWindows) || goos == "windows" ||
		strings.Contains(triple, "windows") || strings.Contains(triple, "mingw") || strings.Contains(triple, "win32")
	isDarwin := caps.Has(target.CapDarwin) || goos == "darwin" || goos == "ios" ||
		strings.Contains(triple, "darwin") || strings.Contains(triple, "macosx") || strings.Contains(triple, "ios")
	isBSD := goos == "freebsd" || goos == "netbsd" || goos == "openbsd" ||
		strings.Contains(triple, "freebsd") || strings.Contains(triple, "netbsd") || strings.Contains(triple, "openbsd")
	isWasm := caps.Has(target.CapWasm) || goarch == "wasm" || goarch == "wasm32" || goarch == "wasm64" ||
		goos == "wasip1" || goos == "js" || strings.HasPrefix(triple, "wasm")

	ct := Target{
		AddrSize:       addrSize,
		I64Align:       i64Align,
		IsWindows:      isWindows,
		IsDarwin:       isDarwin,
		IsBSD:          isBSD,
		SmallRetInRegs: isWindows || isDarwin || isBSD,
		Triple:         spec.Triple,
		GOOS:           spec.GOOS,
		GOARCH:         spec.GOARCH,
	}

	switch {
	case isWasm:
		ct.Family = FamilyWasm
		ct.I64Align = 8
	case goarch == "avr" || strings.HasPrefix(triple, "avr"):
		// AVR target configs set goarch="arm" with llvm-target="avr"; match
		// AVR before ARM32 to preserve 16-bit pointers and 1-byte alignment.
		ct.Family = FamilyAVR
		ct.I64Align = 1
		ct.AVRReducedTiny = isAVRReducedTiny(spec)
	case caps.Has(target.CapAArch64) || goarch == "arm64" || goarch == "aarch64" ||
		strings.HasPrefix(triple, "arm64") || strings.HasPrefix(triple, "aarch64"):
		ct.Family = FamilyAAPCS64
		ct.I64Align = 8
	case caps.Has(target.CapX86_64) || goarch == "amd64" || goarch == "x86_64" ||
		strings.HasPrefix(triple, "x86_64") || strings.HasPrefix(triple, "amd64"):
		if isWindows {
			ct.Family = FamilyWin64
		} else {
			ct.Family = FamilySysVAMD64
		}
		ct.I64Align = 8
	case caps.Has(target.CapX86_32) || goarch == "386" || goarch == "x86" ||
		strings.HasPrefix(triple, "i386") || strings.HasPrefix(triple, "i486") ||
		strings.HasPrefix(triple, "i586") || strings.HasPrefix(triple, "i686"):
		ct.Family = FamilyX86_32
		if isWindows {
			ct.I64Align = 8
		} else {
			ct.I64Align = 4
		}
	case goarch == "riscv64" || strings.HasPrefix(triple, "riscv64"):
		ct.Family = FamilyRISCV64
		ct.I64Align = 8
		ct.IsHardFloat = !strings.Contains(triple, "soft")
	case caps.Has(target.CapRISCV32) || goarch == "riscv32" || strings.HasPrefix(triple, "riscv32"):
		ct.Family = FamilyRISCV32
		ct.I64Align = 8
	case caps.Has(target.CapThumb) || goarch == "arm" || goarch == "thumb" ||
		strings.HasPrefix(triple, "arm") || strings.HasPrefix(triple, "thumb"):
		ct.Family = FamilyARM32
		ct.I64Align = 8
		ct.IsHardFloat = strings.Contains(triple, "eabihf") || strings.Contains(triple, "hf") ||
			(triple == "" && goos == "linux" && goarch == "arm")
	default:
		ct.Family = FamilyUnsupported
	}
	return ct
}

func isAVRReducedTiny(spec *target.Spec) bool {
	if spec == nil {
		return false
	}
	if slices.Contains(spec.BuildTags, "avrtiny") {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(spec.CPU)) {
	case "avrtiny", "attiny4", "attiny5", "attiny9", "attiny10",
		"attiny20", "attiny40", "attiny102", "attiny104":
		return true
	}
	return false
}

// ExtAttr identifies the LLVM scalar integer extension attribute derived for a
// C ABI parameter or return value.
type ExtAttr uint8

const (
	ExtNone ExtAttr = iota
	ExtSignExt
	ExtZeroExt
)

// LLVMString returns the LLVM IR attribute keyword ("signext", "zeroext", or "").
func (e ExtAttr) LLVMString() string {
	switch e {
	case ExtSignExt:
		return "signext"
	case ExtZeroExt:
		return "zeroext"
	default:
		return ""
	}
}

// ScalarExtAttr derives the target-specific LLVM signext/zeroext attribute for
// a scalar C ABI parameter or return value from its physical kind and semantic
// signedness via the matching Classifier in DefaultRegistry.
func ScalarExtAttr(t Target, kind lir.PhysKind, sign lir.IntSign) ExtAttr {
	if clf, ok := defaultRegistry.LookupClassifier(t, lir.CCC); ok {
		return clf.ScalarExt(t, kind, sign)
	}
	return standardScalarExt(kind, sign)
}
