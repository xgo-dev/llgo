package plan9asm

import (
	"go/ast"
	goparser "go/parser"
	"go/token"
	gotypes "go/types"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/p9ir"
)

func checkAndExtractPlan9Sigs(t *testing.T, src string, spec *target.Spec) map[string]FuncSig {
	t.Helper()
	fset := token.NewFileSet()
	f, err := goparser.ParseFile(fset, "asm.go", src, goparser.ParseComments)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	dirs := directive.ParseFile(fset, f, spec.GOOS, spec.GOARCH, directive.ScopeStdPatch)
	info := &gotypes.Info{
		Defs: make(map[*ast.Ident]gotypes.Object),
	}
	wordSize, maxAlign := plan9TargetWidths(spec)
	conf := gotypes.Config{Sizes: &gotypes.StdSizes{WordSize: wordSize, MaxAlign: maxAlign}}
	if _, err := conf.Check("example.com/asm", fset, []*ast.File{f}, info); err != nil {
		t.Fatalf("typecheck: %v", err)
	}
	return ExtractSigs("example.com/asm", []*ast.File{f}, []*directive.FileDirectives{dirs}, info, spec)
}

func TestExtractPlan9AsmSigs_StructPaddingAndArrays(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	src := `package asm

type Padded struct {
	A byte
	B int64
	C byte
}

func UsePadded(p Padded, tail byte) int64
func UseArr(arr [2]struct{ X int64; Y byte }, z byte) byte
`
	sigs := checkAndExtractPlan9Sigs(t, src, spec)

	// Padded layout on amd64: A@0(1B), pad(7B), B@8(8B), C@16(1B), trailing pad(7B) => size=24, align=8.
	// Therefore `tail` MUST start at offset 24 (NOT 17), and result MUST start at offset 32 (alignUp(25, 8)).
	pSig, ok := sigs["example.com/asm.UsePadded"]
	if !ok {
		t.Fatalf("missing UsePadded signature: %v", sigs)
	}
	if len(pSig.Params) != 4 || len(pSig.Results) != 1 {
		t.Fatalf("unexpected UsePadded slot counts: params=%+v results=%+v", pSig.Params, pSig.Results)
	}
	wantParamOffs := []int64{0, 8, 16, 24}
	for i, wantOff := range wantParamOffs {
		got := pSig.Params[i]
		if !got.HasOffset || got.Offset != wantOff {
			t.Fatalf("UsePadded param[%d] (%s): HasOffset=%v Offset=%d, want %d", i, got.Name, got.HasOffset, got.Offset, wantOff)
		}
	}
	if !pSig.Results[0].HasOffset || pSig.Results[0].Offset != 32 {
		t.Fatalf("UsePadded result[0]: HasOffset=%v Offset=%d, want 32", pSig.Results[0].HasOffset, pSig.Results[0].Offset)
	}

	// Array of 2 padded structs { X int64; Y byte } (size=16 each):
	// elem0: X@0, Y@8; elem1: X@16, Y@24; z@32; result@40.
	aSig, ok := sigs["example.com/asm.UseArr"]
	if !ok {
		t.Fatalf("missing UseArr signature: %v", sigs)
	}
	wantArrOffs := []int64{0, 8, 16, 24, 32}
	if len(aSig.Params) != len(wantArrOffs) {
		t.Fatalf("UseArr params len = %d, want %d: %+v", len(aSig.Params), len(wantArrOffs), aSig.Params)
	}
	for i, wantOff := range wantArrOffs {
		if aSig.Params[i].Offset != wantOff || !aSig.Params[i].HasOffset {
			t.Fatalf("UseArr param[%d] (%s): Offset=%d HasOffset=%v, want %d", i, aSig.Params[i].Name, aSig.Params[i].Offset, aSig.Params[i].HasOffset, wantOff)
		}
	}
	if len(aSig.Results) != 1 || aSig.Results[0].Offset != 40 {
		t.Fatalf("UseArr result = %+v, want offset 40", aSig.Results)
	}
}

func TestExtractPlan9AsmSigs_MethodReceivers(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	src := `package asm

type Vec struct {
	X int64
	Y byte
}

func (v *Vec) AddPtr(d int64) int64
func (v Vec) AddVal(d byte) int64
`
	sigs := checkAndExtractPlan9Sigs(t, src, spec)

	for _, key := range []string{"(*example.com/asm.Vec).AddPtr", "example.com/asm.(*Vec).AddPtr", "(*Vec).AddPtr"} {
		s, ok := sigs[key]
		if !ok {
			t.Fatalf("missing pointer-receiver key %q (have %v)", key, sigs)
		}
		if len(s.Params) != 2 || s.Params[0].Kind != SlotPtr || s.Params[0].Offset != 0 ||
			s.Params[1].Kind != SlotI64 || s.Params[1].Offset != 8 {
			t.Fatalf("AddPtr params = %+v, want [Ptr@0, I64@8]", s.Params)
		}
		if len(s.Results) != 1 || s.Results[0].Offset != 16 {
			t.Fatalf("AddPtr results = %+v, want [I64@16]", s.Results)
		}
	}

	// Value receiver Vec has size 16 (X@0, Y@8, pad 7B), so d starts at 16, result at 24.
	for _, key := range []string{"(example.com/asm.Vec).AddVal", "example.com/asm.Vec.AddVal", "Vec.AddVal"} {
		s, ok := sigs[key]
		if !ok {
			t.Fatalf("missing value-receiver key %q (have %v)", key, sigs)
		}
		if len(s.Params) != 3 || s.Params[0].Offset != 0 || s.Params[1].Offset != 8 || s.Params[2].Offset != 16 {
			t.Fatalf("AddVal params = %+v, want offsets [0, 8, 16]", s.Params)
		}
		if len(s.Results) != 1 || s.Results[0].Offset != 24 {
			t.Fatalf("AddVal results = %+v, want [I64@24]", s.Results)
		}
	}
}

func TestExtractPlan9AsmSigs_BodyFuncsAndLinkname(t *testing.T) {
	spec, err := target.Resolve("linux", "386", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	src := `package asm

func init() {}
func panicUnaligned() { panic("unaligned") }
func GenericHelper[T any](x T) T { return x }

//go:linkname abigen_runtime_cmpstring runtime.cmpstring
func abigen_runtime_cmpstring(a, b string) int
`
	sigs := checkAndExtractPlan9Sigs(t, src, spec)

	if _, ok := sigs["example.com/asm.panicUnaligned"]; !ok {
		t.Fatalf("expected body-bearing func panicUnaligned in sigs, got %v", sigs)
	}
	if _, ok := sigs["panicUnaligned"]; ok {
		t.Fatalf("bare unqualified key panicUnaligned must not be emitted when pkgPath is non-empty")
	}
	if _, ok := sigs["example.com/asm.init"]; ok {
		t.Fatalf("init() must not be exported to asm sigs")
	}
	if _, ok := sigs["example.com/asm.GenericHelper"]; ok {
		t.Fatalf("generic func must not be exported to asm sigs")
	}
	cmpSig, ok := sigs["runtime.cmpstring"]
	if !ok {
		t.Fatalf("missing //go:linkname target runtime.cmpstring in sigs: %v", sigs)
	}
	if len(cmpSig.Params) != 4 || len(cmpSig.Results) != 1 || cmpSig.Results[0].Offset != 16 {
		t.Fatalf("unexpected 386 runtime.cmpstring sig: params=%+v results=%+v", cmpSig.Params, cmpSig.Results)
	}
}

func TestCollectFileSigs_ARM64TailBranchAndUntypedCallerPrecedence(t *testing.T) {
	// Untyped helper appears BEFORE typed wrapper; both tail-branch via ARM64 B
	// to local target(SB) and external other.extTarget(SB). The untyped helper's
	// void placeholder must NOT overwrite or block either target from inheriting
	// typedCaller's signature, and indirect branch B (R0) must be ignored.
	src := strings.ReplaceAll(`TEXT <DOT>untypedCaller(SB), NOSPLIT, $0-0
	B <DOT>target(SB)
	B other<DOT>extTarget(SB)

TEXT <DOT>typedCaller(SB), NOSPLIT, $0-16
	B <DOT>target(SB)
	B other<DOT>extTarget(SB)

TEXT <DOT>indirectJump(SB), NOSPLIT, $0-0
	B (R0)

TEXT <DOT>target(SB), NOSPLIT, $0-16
	MOVD x+0(FP), R0
	ADD  $1, R0, R0
	MOVD R0, ret+8(FP)
	RET
`, "<DOT>", "\u00b7")
	parsed, err := p9ir.Parse(p9ir.ArchARM64, src)
	if err != nil {
		t.Fatalf("p9ir.Parse: %v", err)
	}
	typedSig := FuncSig{
		Params:  []Slot{{Name: "x", Kind: SlotI64, Offset: 0, HasOffset: true}},
		Results: []Slot{{Name: "ret", Kind: SlotI64, Offset: 8, HasOffset: true}},
	}
	cfgSigs := map[string]FuncSig{"example.com/tail.typedCaller": typedSig}
	baseSigs := map[string]p9ir.FuncSig{
		"example.com/tail.typedCaller": toP9IRFuncSig("example.com/tail.typedCaller", typedSig, 8),
	}
	resolveSym := func(raw string) string {
		sym, _, _ := CanonicalSym("example.com/tail", raw)
		return sym
	}
	fileSigs, _ := collectFileSigs(p9ir.ArchARM64, "example.com/tail", parsed, 8, cfgSigs, baseSigs, nil, resolveSym)
	for _, wantSym := range []string{"example.com/tail.target", "other.extTarget"} {
		got, ok := fileSigs[wantSym]
		if !ok {
			t.Fatalf("missing %s in fileSigs: %+v", wantSym, fileSigs)
		}
		if len(got.Args) != 1 || got.Args[0] != p9ir.I64 || got.Ret != p9ir.I64 {
			t.Fatalf("%s sig = %+v, want args=[i64] ret=i64", wantSym, got)
		}
	}
	if _, hasIndirect := fileSigs["(R0)"]; hasIndirect {
		t.Fatalf("indirect branch operand (R0) must not be added to fileSigs: %+v", fileSigs)
	}

	// End-to-end Compile on ARM64 verifying external tail-branch target inherits typed signature in LLVM IR.
	spec := &target.Spec{GOOS: "darwin", GOARCH: "arm64", Triple: "arm64-apple-macosx14.0.0"}
	compileSrc := strings.ReplaceAll(`#include "textflag.h"

TEXT <DOT>typedCaller(SB), NOSPLIT, $0-16
	B other<DOT>extTarget(SB)
`, "<DOT>", "\u00b7")
	unit, err := Compile(Config{
		PkgPath: "example.com/tail",
		Target:  spec,
		Sigs:    cfgSigs,
	}, []SourceFile{{Name: "tail_arm64.s", Data: []byte(compileSrc)}})
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	want := `declare i64 @"other.extTarget"(i64)`
	if !strings.Contains(unit.Files[0].IR, want) {
		t.Fatalf("expected external tail target to inherit typedCaller signature %q, got IR:\n%s", want, unit.Files[0].IR)
	}
}

func TestCollectFileSigs_FixedPointTailBranchChain(t *testing.T) {
	// Untyped helper H1 -> H2 appears BEFORE typed wrapper W -> H1.
	// Fixed-point propagation must infer BOTH H1 and H2 from W.
	src := strings.ReplaceAll(`TEXT <DOT>h1(SB), NOSPLIT, $0-16
	B <DOT>h2(SB)

TEXT <DOT>h2(SB), NOSPLIT, $0-16
	MOVD x+0(FP), R0
	MOVD R0, ret+8(FP)
	RET

TEXT <DOT>wrapper(SB), NOSPLIT, $0-16
	B <DOT>h1(SB)
`, "<DOT>", "\u00b7")
	parsed, err := p9ir.Parse(p9ir.ArchARM64, src)
	if err != nil {
		t.Fatalf("p9ir.Parse: %v", err)
	}
	wSig := FuncSig{
		Params:  []Slot{{Name: "x", Kind: SlotI64, Offset: 0, HasOffset: true}},
		Results: []Slot{{Name: "ret", Kind: SlotI64, Offset: 8, HasOffset: true}},
	}
	cfgSigs := map[string]FuncSig{"example.com/chain.wrapper": wSig}
	baseSigs := map[string]p9ir.FuncSig{
		"example.com/chain.wrapper": toP9IRFuncSig("example.com/chain.wrapper", wSig, 8),
	}
	resolveSym := func(raw string) string {
		sym, _, _ := CanonicalSym("example.com/chain", raw)
		return sym
	}
	fileSigs, _ := collectFileSigs(p9ir.ArchARM64, "example.com/chain", parsed, 8, cfgSigs, baseSigs, nil, resolveSym)
	for _, wantSym := range []string{"example.com/chain.h1", "example.com/chain.h2"} {
		got, ok := fileSigs[wantSym]
		if !ok || len(got.Args) != 1 || got.Args[0] != p9ir.I64 || got.Ret != p9ir.I64 {
			t.Fatalf("%s sig = %+v (ok=%v), want args=[i64] ret=i64", wantSym, got, ok)
		}
	}
}

func TestIsWasmBytealgIndexByteFile_PreservesExtraDefs(t *testing.T) {
	wasmSpec := &target.Spec{GOOS: "wasip1", GOARCH: "wasm"}
	if !isWasmBytealgIndexByteFile("internal/bytealg", wasmSpec,
		[]string{"internal/bytealg.IndexByte", "internal/bytealg.IndexByteString", "memchr"}, nil) {
		t.Fatal("expected standard indexbyte_wasm.s symbols to match")
	}
	if isWasmBytealgIndexByteFile("internal/bytealg", wasmSpec,
		[]string{"internal/bytealg.IndexByte", "internal/bytealg.ExtraHelper"}, nil) {
		t.Fatal("must not replace wasm assembly file containing extra TEXT symbol")
	}
	if isWasmBytealgIndexByteFile("internal/bytealg", wasmSpec,
		[]string{"internal/bytealg.IndexByte"}, []string{"internal/bytealg.extraTable"}) {
		t.Fatal("must not replace wasm assembly file containing GLOBL/DATA symbol")
	}
}

func TestCompileBuiltinRuntimeMemmoveAndMemclr(t *testing.T) {
	copySig := FuncSig{
		Params: []Slot{
			{Name: "dst", Kind: SlotPtr, Offset: 0, HasOffset: true},
			{Name: "src", Kind: SlotPtr, Offset: 8, HasOffset: true},
			{Name: "n", Kind: SlotUintptr, Offset: 16, HasOffset: true},
		},
	}

	arm64Src := strings.ReplaceAll(`#include "textflag.h"

TEXT <DOT>copyAndClear(SB), NOSPLIT, $56-24
	MOVD dst+0(FP), R7
	MOVD src+8(FP), R6
	MOVD n+16(FP), R4
	MOVD R7, 8(RSP)
	MOVD R6, 16(RSP)
	MOVD R4, 24(RSP)
	CALL runtime<DOT>memmove(SB)
	MOVD dst+0(FP), R7
	MOVD n+16(FP), R4
	MOVD R7, 8(RSP)
	MOVD R4, 16(RSP)
	CALL runtime<DOT>memclrNoHeapPointers(SB)
	RET
`, "<DOT>", "\u00b7")

	amd64Src := strings.ReplaceAll(`#include "textflag.h"

TEXT <DOT>copyAndClear(SB), NOSPLIT, $56-24
	MOVQ dst+0(FP), DI
	MOVQ src+8(FP), SI
	MOVQ n+16(FP), CX
	MOVQ DI, 0(SP)
	MOVQ SI, 8(SP)
	MOVQ CX, 16(SP)
	CALL runtime<DOT>memmove(SB)
	MOVQ dst+0(FP), DI
	MOVQ n+16(FP), CX
	MOVQ DI, 0(SP)
	MOVQ CX, 8(SP)
	CALL runtime<DOT>memclrNoHeapPointers(SB)
	RET
`, "<DOT>", "\u00b7")

	cases := []struct {
		name   string
		goos   string
		goarch string
		file   string
		src    string
	}{
		{"darwin_arm64", "darwin", "arm64", "copy_arm64.s", arm64Src},
		{"linux_arm64", "linux", "arm64", "copy_arm64.s", arm64Src},
		{"darwin_amd64", "darwin", "amd64", "copy_amd64.s", amd64Src},
		{"linux_amd64", "linux", "amd64", "copy_amd64.s", amd64Src},
	}

	be, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	defer be.Close()

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec, err := target.Resolve(tc.goos, tc.goarch, "")
			if err != nil {
				t.Fatalf("target.Resolve(%s/%s): %v", tc.goos, tc.goarch, err)
			}
			unit, err := Compile(Config{
				PkgPath: "example.com/s2repro",
				Target:  spec,
				Sigs:    map[string]FuncSig{"example.com/s2repro.copyAndClear": copySig},
			}, []SourceFile{{Name: tc.file, Data: []byte(tc.src)}})
			if err != nil {
				t.Fatalf("Compile(%s): %v", tc.name, err)
			}
			ir := unit.Files[0].IR
			for _, want := range []string{
				`call void @"runtime.memmove"(ptr `,
				`declare void @"runtime.memmove"(ptr, ptr, i64)`,
				`call void @"runtime.memclrNoHeapPointers"(ptr `,
				`declare void @"runtime.memclrNoHeapPointers"(ptr, i64)`,
			} {
				if !strings.Contains(ir, want) {
					t.Fatalf("%s IR missing %q:\n%s", tc.name, want, ir)
				}
			}
			for _, forbid := range []string{
				`call void @"runtime.memmove"()`,
				`call void @"runtime.memclrNoHeapPointers"()`,
			} {
				if strings.Contains(ir, forbid) {
					t.Fatalf("%s IR emitted 0-arg call %q:\n%s", tc.name, forbid, ir)
				}
			}
			if be.ClangPath() != "" {
				out, err := be.CompileIR(ir, backend.Options{
					Target:     spec,
					OptLevel:   backend.OptO2,
					EmitObject: true,
				})
				if err != nil {
					t.Fatalf("CompileIR(%s): %v\nIR:\n%s", tc.name, err, ir)
				}
				if len(out.Object) == 0 {
					t.Fatalf("CompileIR(%s) produced empty object", tc.name)
				}
			}
		})
	}
}
