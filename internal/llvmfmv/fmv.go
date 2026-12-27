// Package llvmfmv implements pure-Go Function Multi-Versioning (FMV) directly
// on Layer-2 LIR (internal/lir) with zero LLVM CGo dependencies.
//
// It detects runtime CPU feature guards (simd/archsimd.X86.* and ARM64.*),
// clones feature-specialized noinline function variants tagged with LLVM
// "target-features", prunes unreachable guarded branches from baseline clones,
// outlines isolated feature-requiring intrinsics into noinline leaves, and
// synthesizes baseline-safe branch dispatchers so LLVM never hoists AVX2,
// AVX-512, VPCLMULQDQ, VBMI2, or ARM64 PMULL instructions above runtime guards.
package llvmfmv

import (
	"fmt"
	"strings"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/target"
)

const symbolPrefix = ".__llgo_fmv_"

// Run analyzes cgu for target spec and, when FMV specialization or feature-leaf
// outlining applies, returns a newly verified and frozen *lir.CGU. When no FMV
// transformation is required, Run returns (cgu, nil) with zero allocations.
func Run(cgu *lir.CGU, spec *target.Spec) (*lir.CGU, error) {
	if cgu == nil || spec == nil {
		return cgu, nil
	}
	if !NeedsTransform(cgu, spec) {
		return cgu, nil
	}
	mut := cgu.CloneMutable()
	changed, err := RunMutable(mut, spec)
	if err != nil {
		return nil, err
	}
	if !changed {
		return cgu, nil
	}
	if err := mut.VerifyAndFreeze(); err != nil {
		return nil, fmt.Errorf("llvmfmv: verify transformed CGU %s: %w", cgu.ID, err)
	}
	return mut, nil
}

// RunMutable applies pure-Go FMV specialization and leaf outlining in place on
// a mutable *lir.CGU. Callers own verifying/freezing cgu afterward.
func RunMutable(cgu *lir.CGU, spec *target.Spec) (bool, error) {
	if cgu == nil || spec == nil {
		return false, nil
	}
	switch canonicalArch(spec) {
	case "amd64":
		return planX86(cgu, spec)
	case "arm64":
		return planARM64(cgu, spec)
	default:
		return false, nil
	}
}

// NeedsTransform performs a fast, allocation-light read-only scan to report
// whether cgu contains any FMV guard queries, guarded wide vector kernels, or
// feature-gated intrinsics for spec.
func NeedsTransform(cgu *lir.CGU, spec *target.Spec) bool {
	if cgu == nil || spec == nil {
		return false
	}
	switch canonicalArch(spec) {
	case "amd64":
		return x86NeedsTransform(cgu, spec)
	case "arm64":
		return arm64NeedsTransform(cgu, spec)
	default:
		return false
	}
}

func canonicalArch(spec *target.Spec) string {
	if spec == nil {
		return ""
	}
	arch := strings.ToLower(strings.TrimSpace(spec.GOARCH))
	if arch == "" && spec.Triple != "" {
		a, _, _ := strings.Cut(strings.ToLower(spec.Triple), "-")
		arch = a
	}
	switch arch {
	case "amd64", "x86_64", "x86_64h":
		return "amd64"
	case "arm64", "arm64e", "aarch64", "aarch64_be":
		return "arm64"
	default:
		return arch
	}
}

func isGeneratedFMVFunc(sym string) bool {
	return strings.Contains(sym, symbolPrefix) || strings.HasPrefix(sym, "__llgo_simd_")
}

func mergeFeatureStrings(base, extra string) string {
	var out []string
	seen := make(map[string]bool)
	add := func(s string) {
		for _, tok := range strings.Split(s, ",") {
			tok = strings.TrimSpace(tok)
			if tok == "" || seen[tok] {
				continue
			}
			seen[tok] = true
			out = append(out, tok)
		}
	}
	add(base)
	add(extra)
	return strings.Join(out, ",")
}

func hasFeatureToken(features, want string) bool {
	for _, tok := range strings.Split(features, ",") {
		if strings.TrimSpace(tok) == want {
			return true
		}
	}
	return false
}

func checkSymbolCollisions(cgu *lir.CGU, baseSym string, suffixes []string) error {
	existing := make(map[string]bool, len(cgu.Funcs)+len(cgu.Globals))
	for _, fn := range cgu.Funcs {
		existing[fn.Spec.Sym] = true
	}
	for i := range cgu.Globals {
		existing[cgu.Globals[i].Sym] = true
	}
	for _, suf := range suffixes {
		name := baseSym + suf
		if existing[name] {
			return fmt.Errorf("llvmfmv: symbol collision %q", name)
		}
	}
	return nil
}
