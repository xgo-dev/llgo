package lower_test

import (
	"bytes"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/target"
)

func TestPromotedCVariadicMethodCrossTargetIR(t *testing.T) {
	const depPath = "example.com/cvaragg"
	const depSrc = `package cvaragg

type Single struct {
	V int32
}

type Pair struct {
	A, B int32
}

type Triple struct {
	X, Y, Z int64
}

type BigBase struct {
	Data [20]int32
}

//llgo:link Single.Printf C.single_printf
func (s Single) Printf(fmt *byte, __llgo_va_list ...any) int32 { return 0 }

//llgo:link Pair.Printf C.pair_printf
func (p Pair) Printf(fmt *byte, __llgo_va_list ...any) int32 { return 0 }

//llgo:link (*Pair).PtrPrintf C.pair_ptr_printf
func (p *Pair) PtrPrintf(fmt *byte, __llgo_va_list ...any) int32 { return 0 }

//llgo:link BigBase.BigPrintf C.big_printf
func (b BigBase) BigPrintf(fmt *byte, __llgo_va_list ...any) int32 { return 0 }
`

	const mainSrc = `package main

import "example.com/cvaragg"

type SingleWrap struct {
	Pad int64
	cvaragg.Single
}

type PairWrap struct {
	Pad int64
	cvaragg.Pair
}

type BigWrap struct {
	Pad int64
	cvaragg.BigBase
}

func CallValueAndExpr(sw SingleWrap, pw PairWrap, bw BigWrap, fmt *byte, tr cvaragg.Triple, f32 float32, s8 int8, u16 uint16, flag bool) int32 {
	r := sw.Printf(fmt, f32, s8, u16, flag)
	r += SingleWrap.Printf(sw, fmt, tr, f32)
	r += pw.Printf(fmt, tr, f32, s8)
	r += PairWrap.Printf(pw, fmt, u16, flag)
	r += (*PairWrap).PtrPrintf(&pw, fmt, pw.Pair, f32)
	r += bw.BigPrintf(fmt, f32, s8)
	r += BigWrap.BigPrintf(bw, fmt, u16, flag)
	return r
}
`

	emptyTargetsDir := t.TempDir()
	resolveTarget := func(t *testing.T, goos, goarch, preset string) *target.Spec {
		t.Helper()
		var spec *target.Spec
		var err error
		if preset != "" {
			spec, err = target.ResolveWithTargetsDir("", "", preset, emptyTargetsDir)
		} else {
			spec, err = target.Resolve(goos, goarch, "")
		}
		if err != nil {
			t.Fatalf("resolve target (%s/%s preset=%q): %v", goos, goarch, preset, err)
		}
		return spec
	}

	cases := []struct {
		name            string
		goos, goarch    string
		preset          string
		gcCaps          gc.GCModeCaps
		wantFreestand   bool
		wantSubstrings  []string
		forbidSubstring []string
	}{
		{
			name:   "linux_amd64",
			goos:   "linux",
			goarch: "amd64",
			gcCaps: gc.ProfilePrecise.Caps(),
			wantSubstrings: []string{
				"i32 (i32, ptr, ...) @single_printf(",
				"i32 (i64, ptr, ...) @pair_printf(",
				"i32 (ptr, ptr, ...) @pair_ptr_printf(",
				"i32 (ptr, ptr, ...) @big_printf(ptr byval([80 x i8])",
				"byval([24 x i8])",
				"fpext float ",
				"sext i8 ",
				"zext i16 ",
				"zext i1 ",
			},
		},
		{
			name:   "darwin_arm64",
			goos:   "darwin",
			goarch: "arm64",
			gcCaps: gc.ProfilePrecise.Caps(),
			wantSubstrings: []string{
				"i32 (i64, ptr, ...) @single_printf(",
				"i32 (i64, ptr, ...) @pair_printf(",
				"i32 (ptr, ptr, ...) @pair_ptr_printf(",
				"i32 (ptr, ptr, ...) @big_printf(",
				"fpext float ",
				"sext i8 ",
				"zext i16 ",
				"zext i1 ",
			},
		},
		{
			name:   "windows_amd64",
			goos:   "windows",
			goarch: "amd64",
			gcCaps: gc.ProfilePrecise.Caps(),
			wantSubstrings: []string{
				"i32 (i32, ptr, ...) @single_printf(",
				"i32 (i64, ptr, ...) @pair_printf(",
				"i32 (ptr, ptr, ...) @pair_ptr_printf(",
				"i32 (ptr, ptr, ...) @big_printf(",
				"fpext float ",
				"sext i8 ",
				"zext i16 ",
				"zext i1 ",
			},
		},
		{
			name:          "wasip1_wasm",
			goos:          "wasip1",
			goarch:        "wasm",
			gcCaps:        gc.ProfileLinear.Caps(),
			wantFreestand: true,
			wantSubstrings: []string{
				`target triple = "wasm32-unknown-wasip1"`,
				"call i32 (i32, ptr, ...) @single_printf(",
				"call i32 (ptr, ptr, ...) @pair_printf(ptr byval([8 x i8])",
				"call i32 (ptr, ptr, ...) @pair_ptr_printf(",
				"call i32 (ptr, ptr, ...) @big_printf(ptr byval([80 x i8])",
				"byval([24 x i8])",
				"fpext float ",
				"sext i8 ",
				"zext i16 ",
				"zext i1 ",
			},
			forbidSubstring: []string{
				"runtime.exitsyscall",
				"__llgo_eh_personality",
				"landingpad",
			},
		},
		{
			name:          "js_wasm",
			goos:          "js",
			goarch:        "wasm",
			gcCaps:        gc.ProfileLinear.Caps(),
			wantFreestand: true,
			wantSubstrings: []string{
				"call i32 (i32, ptr, ...) @single_printf(",
				"call i32 (ptr, ptr, ...) @pair_printf(ptr byval([8 x i8])",
				"call i32 (ptr, ptr, ...) @big_printf(ptr byval([80 x i8])",
				"fpext float ",
				"sext i8 ",
				"zext i16 ",
				"zext i1 ",
			},
			forbidSubstring: []string{
				"runtime.exitsyscall",
				"__llgo_eh_personality",
				"landingpad",
			},
		},
		{
			name:          "target_cortex_m4",
			preset:        "cortex-m4",
			gcCaps:        gc.GCModeCaps{},
			wantFreestand: true,
			wantSubstrings: []string{
				`target triple = "thumbv7em-none-eabi"`,
				"call i32 ([1 x i32], ptr, ...) @single_printf(",
				"call i32 ([2 x i32], ptr, ...) @pair_printf(",
				"call i32 (ptr, ptr, ...) @big_printf(ptr byval([80 x i8])",
				"fpext float ",
				"sext i8 ",
				"zext i16 ",
				"zext i1 ",
			},
			forbidSubstring: []string{
				"runtime.exitsyscall",
				"__llgo_eh_personality",
				"landingpad",
			},
		},
		{
			name:          "target_esp32c3_none",
			preset:        "esp32c3-none",
			gcCaps:        gc.GCModeCaps{},
			wantFreestand: true,
			wantSubstrings: []string{
				`target triple = "riscv32-unknown-none-elf"`,
				"call i32 (i32, ptr, ...) @single_printf(",
				"call i32 ([2 x i32], ptr, ...) @pair_printf(",
				"call i32 (ptr, ptr, ...) @big_printf(",
				"fpext float ",
				"sext i8 ",
				"zext i16 ",
				"zext i1 ",
			},
			forbidSubstring: []string{
				"runtime.exitsyscall",
				"__llgo_eh_personality",
				"landingpad",
			},
		},
		{
			name:          "target_aarch64_none_elf",
			preset:        "aarch64-none-elf",
			gcCaps:        gc.GCModeCaps{},
			wantFreestand: true,
			wantSubstrings: []string{
				`target triple = "aarch64-unknown-none-elf"`,
				"call i32 (i64, ptr, ...) @single_printf(",
				"call i32 (i64, ptr, ...) @pair_printf(",
				"call i32 (ptr, ptr, ...) @big_printf(",
				"fpext float ",
				"sext i8 ",
				"zext i16 ",
				"zext i1 ",
			},
			forbidSubstring: []string{
				"runtime.exitsyscall",
				"__llgo_eh_personality",
				"landingpad",
			},
		},
	}

	clangPath, _ := exec.LookPath("clang")

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec := resolveTarget(t, tc.goos, tc.goarch, tc.preset)
			pkg := buildMultiPkgForLower(t, []struct{ path, src string }{{depPath, depSrc}}, "main", mainSrc, spec)
			cgu, err := lower.Run(pkg, nil, lower.Options{
				Target: spec,
				GCCaps: tc.gcCaps,
			})
			if err != nil {
				t.Fatalf("lower.Run: %v", err)
			}
			if err := cgu.Verify(); err != nil {
				t.Fatalf("cgu.Verify: %v", err)
			}
			if err := cgu.VerifyAggregateLimit(lower.MaxScalarAggregateBytes); err != nil {
				t.Fatalf("cgu.VerifyAggregateLimit: %v", err)
			}
			fn := cgu.Func("main.CallValueAndExpr")
			if fn == nil {
				t.Fatal("missing main.CallValueAndExpr")
			}
			if tc.wantFreestand {
				if got := countBlockKind(fn, lir.BlockInvoke); got != 0 {
					t.Errorf("%s freestanding target emitted %d BlockInvoke (want 0)", tc.name, got)
				}
				if got := countOp(fn, lir.OpLandingPad); got != 0 {
					t.Errorf("%s freestanding target emitted %d OpLandingPad (want 0)", tc.name, got)
				}
			}

			ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec, EmitIR: true})
			if err != nil {
				t.Fatalf("llvm.EmitIR: %v", err)
			}
			for _, want := range tc.wantSubstrings {
				if !strings.Contains(ir, want) {
					t.Errorf("%s LLVM IR missing %q:\n%s", tc.name, want, ir)
				}
			}
			for _, forbid := range tc.forbidSubstring {
				if strings.Contains(ir, forbid) {
					t.Errorf("%s LLVM IR unexpectedly contained %q:\n%s", tc.name, forbid, ir)
				}
			}
			if strings.Contains(ir, "$expr") {
				t.Errorf("%s LLVM IR unexpectedly contained $expr Go wrapper:\n%s", tc.name, ir)
			}

			// Verify LLVM IR parses cleanly under clang verifier when clang is present.
			if clangPath != "" {
				cmd := exec.Command(clangPath, "-x", "ir", "-O0", "-S", "-emit-llvm", "-Wno-override-module", "-o", os.DevNull, "-")
				cmd.Stdin = strings.NewReader(ir)
				var stderr bytes.Buffer
				cmd.Stderr = &stderr
				if err := cmd.Run(); err != nil {
					t.Errorf("%s clang IR verification failed: %v\n%s\nIR:\n%s", tc.name, err, stderr.String(), ir)
				}
			}
		})
	}
}

func TestPromotedCVariadicMethodWithCFenceCallback(t *testing.T) {
	const src = `package main

type Base struct {
	A, B int32
}

//llgo:link Base.Printf C.base_cb_printf
func (b Base) Printf(fmt *byte, __llgo_va_list ...any) int32 { return 0 }

type Wrap struct {
	Pad int64
	Base
}

//export TriggerCallback
func TriggerCallback(x int32, fmt *byte) int32 {
	w := Wrap{Pad: int64(x), Base: Base{A: x, B: x + 1}}
	return CallPromotedUnderCallback(w, fmt, 1.5, int8(x))
}

//go:noinline
func CallPromotedUnderCallback(w Wrap, fmt *byte, f32 float32, s8 int8) int32 {
	return Wrap.Printf(w, fmt, f32, s8)
}
`
	for _, tc := range []struct{ goos, goarch string }{
		{"linux", "amd64"},
		{"darwin", "arm64"},
	} {
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			spec, err := target.Resolve(tc.goos, tc.goarch, "")
			if err != nil {
				t.Fatal(err)
			}
			pkg := buildMultiPkgForLower(t, nil, "main", src, spec)
			facts := ipa.Analyze([]*goir.RawSummary{pkg.Summary()}, ipa.PlanOptions{EntryID: "main"})
			if !facts.HasCCallback() {
				t.Fatal("expected facts.HasCCallback() == true")
			}
			cgu, err := lower.Run(pkg, facts, lower.Options{
				Target: spec,
				GCCaps: gc.ProfilePrecise.Caps(),
			})
			if err != nil {
				t.Fatalf("lower.Run: %v", err)
			}
			if err := cgu.Verify(); err != nil {
				t.Fatalf("cgu.Verify: %v", err)
			}
			if err := cgu.VerifyAggregateLimit(lower.MaxScalarAggregateBytes); err != nil {
				t.Fatalf("cgu.VerifyAggregateLimit: %v", err)
			}
			ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec, EmitIR: true})
			if err != nil {
				t.Fatalf("llvm.EmitIR: %v", err)
			}
			for _, want := range []string{
				"base_cb_printf.1$cfence",
				"i32 (i64, ptr, ...) @base_cb_printf(",
				"fpext float ",
				"sext i8 ",
			} {
				if !strings.Contains(ir, want) {
					t.Errorf("%s/%s IR missing %q:\n%s", tc.goos, tc.goarch, want, ir)
				}
			}
		})
	}
}
