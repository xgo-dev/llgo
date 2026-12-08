package llvmfmv

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llvm"
)

func TestNarrowCompressRetainsPassthru(t *testing.T) {
	m := parseModule(t, `target triple = "x86_64-unknown-linux-gnu"
declare i1 @q()
declare <16 x i8> @llvm.experimental.vector.compress.v16i8(<16 x i8>,<16 x i1>,<16 x i8>)
define <16 x i8> @caller(<16 x i8> %x, <16 x i8> %passthru, i16 %bits) {
entry:
 %g = call i1 @q()
 br i1 %g, label %yes, label %out
yes:
 %k = bitcast i16 %bits to <16 x i1>
 %v = call <16 x i8> @llvm.experimental.vector.compress.v16i8(<16 x i8> %x, <16 x i1> %k, <16 x i8> %passthru)
 ret <16 x i8> %v
out:
 ret <16 x i8> %passthru
}`)
	a := newWideABI(m)
	defer a.data.Dispose()
	bit := predicateBits[X86Query("AVX512VBMI2")]
	a.outlineBody(m.NamedFunction("caller"), "v1", map[llvm.Value]uint64{m.NamedFunction("q"): bit}, 0, true)
	if err := llvm.VerifyModule(m, llvm.ReturnStatusAction); err != nil {
		t.Fatal(err, m.String())
	}
	leaf := m.NamedFunction(symbolPrefix + "op_experimental.vector.compress.v16i8")
	if leaf.IsNil() {
		t.Fatal(m.String())
	}
	for _, want := range []string{
		"@llvm.vector.insert.v64i1.v16i1(<64 x i1> zeroinitializer",
		"@llvm.vector.insert.v64i8.v16i8(<64 x i8> zeroinitializer, <16 x i8> %2",
		"@llvm.experimental.vector.compress.v64i8",
		"@llvm.vector.extract.v16i8.v64i8",
	} {
		if !strings.Contains(leaf.String(), want) {
			t.Fatalf("missing %q:\n%s", want, leaf.String())
		}
	}
}

func TestAVX512VLEncodingHonorsTargetOverrides(t *testing.T) {
	m := parseModule(t, `declare void @generic() "target-cpu"="x86-64"
declare void @novl() "target-features"="+avx512vl,-avx512vl"
declare void @vl() "target-features"="-avx512vl,+avx512vl"`)
	if hasAVX512VL(m.NamedFunction("generic"), "v4") || hasAVX512VL(m.NamedFunction("novl"), "v4") || !hasAVX512VL(m.NamedFunction("vl"), "v1") {
		t.Fatal("local overrides must take precedence over the baseline")
	}
}
