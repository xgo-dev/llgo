package cabi_test

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/backend/llvm/cabi"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/target"
)

func TestCABI_CallConvRegistrySync(t *testing.T) {
	reg := cabi.DefaultRegistry()
	win32 := cabi.ResolveTarget(&target.Spec{GOOS: "windows", GOARCH: "386", Triple: "i686-pc-windows-msvc"}, 4)
	win64 := cabi.ResolveTarget(&target.Spec{GOOS: "windows", GOARCH: "amd64", Triple: "x86_64-pc-windows-msvc"}, 8)
	sysv := cabi.ResolveTarget(&target.Spec{GOOS: "linux", GOARCH: "amd64", Triple: "x86_64-unknown-linux-gnu"}, 8)

	for _, cc := range lir.AllCallConvs() {
		spec := cc.Spec()
		if got := cabi.NeedsCABI(cc); got != spec.NeedsCABI {
			t.Fatalf("cabi.NeedsCABI(%s) = %v, want %v", spec.Name, got, spec.NeedsCABI)
		}
		if got := reg.NeedsCABI(cc); got != spec.NeedsCABI {
			t.Fatalf("DefaultRegistry().NeedsCABI(%s) = %v, want %v", spec.Name, got, spec.NeedsCABI)
		}
		kw32, err := cabi.LLVMCallConv(win32, cc)
		if err != nil {
			t.Fatalf("LLVMCallConv(win32, %s) failed: %v", spec.Name, err)
		}
		kw64, err := cabi.LLVMCallConv(win64, cc)
		if err != nil {
			t.Fatalf("LLVMCallConv(win64, %s) failed: %v", spec.Name, err)
		}
		if _, err := cabi.LLVMCallConv(sysv, cc); err != nil {
			t.Fatalf("LLVMCallConv(sysv, %s) failed: %v", spec.Name, err)
		}
		if spec.CalleeCleanupOn386 {
			if kw32 != "x86_stdcallcc" {
				t.Fatalf("CalleeCleanupOn386 convention %s on x86-32 = %q, want x86_stdcallcc", spec.Name, kw32)
			}
			if kw64 != "" {
				t.Fatalf("CalleeCleanupOn386 convention %s on win64 = %q, want empty default CC", spec.Name, kw64)
			}
		}
	}

	// Every supported Family must resolve to a distinct named Classifier.
	clfs := reg.Classifiers()
	if len(clfs) < 8 {
		t.Fatalf("DefaultRegistry().Classifiers() len = %d, want >= 8", len(clfs))
	}
	seenNames := make(map[string]cabi.Family, len(clfs))
	for _, fam := range []cabi.Family{
		cabi.FamilySysVAMD64,
		cabi.FamilyAAPCS64,
		cabi.FamilyWin64,
		cabi.FamilyX86_32,
		cabi.FamilyARM32,
		cabi.FamilyRISCV32,
		cabi.FamilyRISCV64,
		cabi.FamilyWasm,
		cabi.FamilyAVR,
		cabi.FamilyXtensa,
	} {
		clf, ok := cabi.LookupClassifier(cabi.Target{Family: fam}, lir.CCC)
		if !ok || clf == nil {
			t.Fatalf("LookupClassifier(%s, CCC) missing", fam)
		}
		if prev, dup := seenNames[clf.Name()]; dup {
			t.Fatalf("duplicate classifier name %q for %s and %s", clf.Name(), prev, fam)
		}
		seenNames[clf.Name()] = fam
	}
	if _, ok := cabi.LookupClassifier(cabi.Target{Family: cabi.FamilyUnsupported}, lir.CCC); ok {
		t.Fatal("FamilyUnsupported must not match any default classifier")
	}

	// ScalarExtAttr across supported and unsupported target families.
	if ext := cabi.ScalarExtAttr(sysv, lir.PhysI8, lir.SignUnknown); ext != cabi.ExtNone {
		t.Fatalf("ScalarExtAttr(sysv, i8 unknown) = %v, want ExtNone", ext)
	}
	if ext := cabi.ScalarExtAttr(cabi.Target{Family: cabi.FamilyUnsupported}, lir.PhysI1, lir.SignUnsigned); ext != cabi.ExtZeroExt {
		t.Fatalf("ScalarExtAttr(unsupported, i1) = %v, want ExtZeroExt", ext)
	}
	if ext := cabi.ScalarExtAttr(cabi.Target{Family: cabi.FamilyUnsupported}, lir.PhysI8, lir.SignSigned); ext != cabi.ExtSignExt {
		t.Fatalf("ScalarExtAttr(unsupported, i8 signed) = %v, want ExtSignExt", ext)
	}

	// Unknown CallConv fails cleanly in both LLVMCallConv and ComputePlan.
	cgu := lir.NewCGU("cabi.badcc", 8)
	if _, err := cabi.LLVMCallConv(sysv, lir.CallConv(99)); err == nil {
		t.Fatal("expected error for unknown CallConv in LLVMCallConv")
	}
	if _, err := cabi.ComputePlan(sysv, cgu, lir.FuncSig{CallConv: lir.CallConv(99)}, false); err == nil {
		t.Fatal("expected error for unknown CallConv in ComputePlan")
	}
}

type mockVectorCallState struct {
	freeVecRegs int
}

func (s *mockVectorCallState) AccountDirectScalar(ty cabi.Type) {
	if ty.Kind == cabi.KindFloat || ty.Kind == cabi.KindVector {
		if s.freeVecRegs > 0 {
			s.freeVecRegs--
		}
	}
}

type mockVectorCallClassifier struct {
	matchCC lir.CallConv
}

func (m mockVectorCallClassifier) Name() string { return "mock-vectorcall" }

func (m mockVectorCallClassifier) Matches(t cabi.Target, cc lir.CallConv) bool {
	return t.Family == cabi.FamilyWin64 && cc == m.matchCC
}

func (m mockVectorCallClassifier) ScalarExt(_ cabi.Target, kind lir.PhysKind, sign lir.IntSign) cabi.ExtAttr {
	if kind == lir.PhysI1 {
		return cabi.ExtZeroExt
	}
	if kind == lir.PhysI8 && sign == lir.SignSigned {
		return cabi.ExtSignExt
	}
	return cabi.ExtNone
}

func (m mockVectorCallClassifier) ClassifyReturn(_ cabi.Target, ty cabi.Type) cabi.RetPlan {
	if elem, cnt, ok := cabi.ClassifyHFA(ty, 4); ok {
		return cabi.RetPlan{
			Kind:          cabi.RetCoerce,
			CoerceTypes:   []cabi.CoerceType{cabi.CoerceArrayOf(elem, int64(cnt))},
			CoerceOffsets: []int64{0},
			Size:          ty.Size,
			Align:         max(ty.Align, 1),
		}
	}
	return cabi.RetPlan{Kind: cabi.RetSRet, Size: ty.Size, Align: max(ty.Align, 1)}
}

func (m mockVectorCallClassifier) NewState(_ cabi.Target, _ bool) cabi.CallState {
	return &mockVectorCallState{freeVecRegs: 2}
}

func (m mockVectorCallClassifier) ClassifyParam(_ cabi.Target, ty cabi.Type, state cabi.CallState) cabi.ParamPlan {
	if elem, cnt, ok := cabi.ClassifyHFA(ty, 4); ok {
		st, _ := state.(*mockVectorCallState)
		if st == nil || st.freeVecRegs >= cnt {
			if st != nil {
				st.freeVecRegs -= cnt
			}
			return cabi.ParamPlan{
				Kind:          cabi.PassCoerce,
				CoerceTypes:   []cabi.CoerceType{cabi.CoerceArrayOf(elem, int64(cnt))},
				CoerceOffsets: []int64{0},
				Size:          ty.Size,
				Align:         max(ty.Align, 1),
			}
		}
	}
	return cabi.ParamPlan{Kind: cabi.PassIndirect, Size: ty.Size, Align: max(ty.Align, 1)}
}

func TestCABI_CustomClassifierExtension(t *testing.T) {
	const ccSynthetic = lir.CallConv(200)

	fx := makeFixtures(8)
	win64 := cabi.ResolveTarget(&target.Spec{GOOS: "windows", GOARCH: "amd64", Triple: "x86_64-pc-windows-msvc"}, 8)

	// 1. Register a synthetic calling convention + stateful classifier on an isolated Registry.
	reg := cabi.NewRegistry()
	reg.RegisterLLVMCallConv(cabi.LLVMCallConvRule{
		CallConv:          ccSynthetic,
		DefaultKeyword:    "x86_vectorcallcc",
		NeedsCABIOverride: true,
		NeedsCABI:         true,
	})
	reg.RegisterClassifier(mockVectorCallClassifier{matchCC: ccSynthetic})

	if !reg.NeedsCABI(ccSynthetic) {
		t.Fatal("custom registry NeedsCABI(ccSynthetic) = false, want true")
	}
	if cabi.NeedsCABI(ccSynthetic) {
		t.Fatal("DefaultRegistry/global NeedsCABI(ccSynthetic) must remain false")
	}
	if _, err := cabi.LLVMCallConv(win64, ccSynthetic); err == nil {
		t.Fatal("DefaultRegistry must remain unpolluted and reject ccSynthetic")
	}

	// Pass: (i8 signed, f32 scalar [consumes 1 vec reg], f2 [2 floats -> spills to indirect], vec3 return [coerced [3 x float]]).
	sig := lir.FuncSig{
		CallConv: ccSynthetic,
		Params: []lir.ParamSpec{
			{TypeID: fx.i8, Sign: lir.SignSigned},
			{TypeID: fx.f32},
			{TypeID: fx.f2},
		},
		Results: []lir.TypeID{fx.vec3},
	}
	plan, err := cabi.ComputePlanWithRegistry(reg, win64, fx.cgu, sig, false)
	if err != nil {
		t.Fatalf("ComputePlanWithRegistry(ccSynthetic): %v", err)
	}
	if plan.ClassifierName != "mock-vectorcall" {
		t.Fatalf("plan.ClassifierName = %q, want mock-vectorcall", plan.ClassifierName)
	}
	if plan.LLVMCallConv != "x86_vectorcallcc" {
		t.Fatalf("plan.LLVMCallConv = %q, want x86_vectorcallcc", plan.LLVMCallConv)
	}
	// f32 scalar consumed 1 of 2 vec regs -> 2-float HFA spills to PassIndirect (ptr),
	// while vec3 return coerces to [3 x float] and signed i8 gets custom signext.
	if got, want := formatPlanSig(plan), "x86_vectorcallcc [3 x float](i8 signext, float, ptr)"; got != want {
		t.Fatalf("custom classifier plan sig:\n  got:  %s\n  want: %s", got, want)
	}

	// Without prior float scalar, f2 fits inside the 2-register budget and coerces to [2 x float].
	sigFits := lir.FuncSig{
		CallConv: ccSynthetic,
		Params:   []lir.ParamSpec{{TypeID: fx.f2}},
		Results:  []lir.TypeID{fx.f2},
	}
	planFits, err := cabi.ComputePlanWithRegistry(reg, win64, fx.cgu, sigFits, false)
	if err != nil {
		t.Fatalf("ComputePlanWithRegistry(sigFits): %v", err)
	}
	if got, want := formatPlanSig(planFits), "x86_vectorcallcc [2 x float]([2 x float])"; got != want {
		t.Fatalf("sigFits plan:\n  got:  %s\n  want: %s", got, want)
	}

	// ClassifyVariadicArgWithRegistry routes through custom classifier (nil state -> HFA coerces).
	vpp, err := cabi.ClassifyVariadicArgWithRegistry(reg, win64, ccSynthetic, fx.cgu, fx.vec3, lir.SignUnknown)
	if err != nil {
		t.Fatalf("ClassifyVariadicArgWithRegistry: %v", err)
	}
	if vpp.Kind != cabi.PassCoerce || len(vpp.CoerceTypes) != 1 || vpp.CoerceTypes[0].LLVMString() != "[3 x float]" {
		t.Fatalf("unexpected custom variadic param plan: %+v", vpp)
	}

	// 2. Cloned DefaultRegistry allows last-registered-wins override without mutating DefaultRegistry.
	cloned := cabi.DefaultRegistry().Clone()
	cloned.RegisterClassifier(mockVectorCallClassifier{matchCC: lir.CCC})
	overPlan, err := cabi.ComputePlanWithRegistry(cloned, win64, fx.cgu, lir.FuncSig{
		CallConv: lir.CCC,
		Params:   []lir.ParamSpec{{TypeID: fx.f2}},
		Results:  []lir.TypeID{fx.vec3},
	}, false)
	if err != nil {
		t.Fatalf("ComputePlanWithRegistry(cloned override): %v", err)
	}
	if overPlan.ClassifierName != "mock-vectorcall" {
		t.Fatalf("cloned override ClassifierName = %q, want mock-vectorcall", overPlan.ClassifierName)
	}
	if got, want := formatPlanSig(overPlan), "[3 x float]([2 x float])"; got != want {
		t.Fatalf("cloned override sig:\n  got:  %s\n  want: %s", got, want)
	}
	// DefaultRegistry still produces standard Win64 classification for the exact same signature.
	basePlan, err := cabi.ComputePlan(win64, fx.cgu, lir.FuncSig{
		CallConv: lir.CCC,
		Params:   []lir.ParamSpec{{TypeID: fx.f2}},
		Results:  []lir.TypeID{fx.vec3},
	}, false)
	if err != nil {
		t.Fatalf("ComputePlan(default win64): %v", err)
	}
	if basePlan.ClassifierName != "win64" {
		t.Fatalf("default win64 ClassifierName = %q, want win64", basePlan.ClassifierName)
	}
	if got, want := formatPlanSig(basePlan), "void(ptr sret([12 x i8]) align 4, i64)"; got != want {
		t.Fatalf("default win64 sig:\n  got:  %s\n  want: %s", got, want)
	}

	// 3. Nil Registry safely falls back to DefaultRegistry.
	var nilReg *cabi.Registry
	if nilPlan, err := cabi.ComputePlanWithRegistry(nilReg, win64, fx.cgu, lir.FuncSig{
		CallConv: lir.CCC,
		Params:   []lir.ParamSpec{{TypeID: fx.i32}},
		Results:  []lir.TypeID{fx.i32},
	}, false); err != nil || nilPlan.ClassifierName != "win64" {
		t.Fatalf("nil Registry fallback failed: plan=%+v err=%v", nilPlan, err)
	}
	if !nilReg.NeedsCABI(lir.CCC) || len(nilReg.Classifiers()) < 8 {
		t.Fatal("nil Registry read helpers must delegate to DefaultRegistry")
	}

	// 4. Negative cases & zero-value Registry lazy initialization.
	var zeroReg cabi.Registry
	zeroReg.RegisterLLVMCallConv(cabi.LLVMCallConvRule{CallConv: lir.CCC})
	if _, err := cabi.ComputePlanWithRegistry(&zeroReg, win64, fx.cgu, lir.FuncSig{CallConv: lir.CCC}, false); err == nil {
		t.Fatal("expected error when no Classifier matches in Registry")
	}
	if _, err := cabi.ClassifyVariadicArgWithRegistry(&zeroReg, win64, lir.CCC, fx.cgu, fx.i32, lir.SignUnknown); err == nil {
		t.Fatal("expected ClassifyVariadicArgWithRegistry error when no Classifier matches")
	}

	mustPanic := func(name string, fn func()) {
		t.Helper()
		defer func() {
			if recover() == nil {
				t.Errorf("%s: expected panic, got none", name)
			}
		}()
		fn()
	}
	mustPanic("mutate_default_classifier", func() {
		cabi.DefaultRegistry().RegisterClassifier(mockVectorCallClassifier{matchCC: ccSynthetic})
	})
	mustPanic("mutate_default_llvm_cc", func() {
		cabi.DefaultRegistry().RegisterLLVMCallConv(cabi.LLVMCallConvRule{CallConv: ccSynthetic})
	})
	mustPanic("register_nil_classifier", func() {
		cabi.NewRegistry().RegisterClassifier(nil)
	})
	mustPanic("register_unnamed_classifier", func() {
		cabi.NewRegistry().RegisterClassifier(unnamedClassifier{})
	})
}

type unnamedClassifier struct {
	mockVectorCallClassifier
}

func (unnamedClassifier) Name() string { return "" }

func TestCABI_AllTargetsRegressionMatrix(t *testing.T) {
	f64 := makeFixtures(8)
	f32 := makeFixtures(4)

	type row struct {
		name           string
		spec           *target.Spec
		addrSize       int64
		fx             fixtureTypes
		cc             lir.CallConv
		wantClassifier string
		wantVec3       string
		wantSChar      string
		wantS24        string
	}

	rows := []row{
		{
			name:           "sysv-amd64-linux",
			spec:           &target.Spec{GOOS: "linux", GOARCH: "amd64", Triple: "x86_64-unknown-linux-gnu"},
			addrSize:       8,
			fx:             f64,
			cc:             lir.CCC,
			wantClassifier: "sysv-amd64",
			wantVec3:       "{ <2 x float>, float }(<2 x float>, float)",
			wantSChar:      "signext i8(i8 signext)",
			wantS24:        "void(ptr sret([24 x i8]) align 8, ptr byval([24 x i8]) align 8)",
		},
		{
			name:           "aapcs64-darwin",
			spec:           &target.Spec{GOOS: "darwin", GOARCH: "arm64", Triple: "arm64-apple-darwin"},
			addrSize:       8,
			fx:             f64,
			cc:             lir.CCC,
			wantClassifier: "aapcs64",
			wantVec3:       "[3 x float]([3 x float])",
			wantSChar:      "signext i8(i8 signext)",
			wantS24:        "void(ptr sret([24 x i8]) align 8, ptr)",
		},
		{
			name:           "aapcs64-linux",
			spec:           &target.Spec{GOOS: "linux", GOARCH: "arm64", Triple: "aarch64-unknown-linux-gnu"},
			addrSize:       8,
			fx:             f64,
			cc:             lir.CCC,
			wantClassifier: "aapcs64",
			wantVec3:       "[3 x float]([3 x float] alignstack(8))",
			wantSChar:      "i8(i8)",
			wantS24:        "void(ptr sret([24 x i8]) align 8, ptr)",
		},
		{
			name:           "win64-cdecl",
			spec:           &target.Spec{GOOS: "windows", GOARCH: "amd64", Triple: "x86_64-pc-windows-msvc"},
			addrSize:       8,
			fx:             f64,
			cc:             lir.CCC,
			wantClassifier: "win64",
			wantVec3:       "void(ptr sret([12 x i8]) align 4, ptr)",
			wantSChar:      "i8(i8)",
			wantS24:        "void(ptr sret([24 x i8]) align 8, ptr)",
		},
		{
			name:           "win64-stdcall",
			spec:           &target.Spec{GOOS: "windows", GOARCH: "amd64", Triple: "x86_64-pc-windows-msvc"},
			addrSize:       8,
			fx:             f64,
			cc:             lir.CCStdcall,
			wantClassifier: "win64",
			wantVec3:       "void(ptr sret([12 x i8]) align 4, ptr)",
			wantSChar:      "i8(i8)",
			wantS24:        "void(ptr sret([24 x i8]) align 8, ptr)",
		},
		{
			name:           "linux-386-cdecl",
			spec:           &target.Spec{GOOS: "linux", GOARCH: "386", Triple: "i686-unknown-linux-gnu"},
			addrSize:       4,
			fx:             f32,
			cc:             lir.CCC,
			wantClassifier: "x86-32",
			wantVec3:       "void(ptr sret([12 x i8]) align 4, float, float, float)",
			wantSChar:      "signext i8(i8 signext)",
			wantS24:        "void(ptr sret([24 x i8]) align 8, ptr byval([24 x i8]) align 4)",
		},
		{
			name:           "win32-386-cdecl",
			spec:           &target.Spec{GOOS: "windows", GOARCH: "386", Triple: "i686-pc-windows-msvc"},
			addrSize:       4,
			fx:             f32,
			cc:             lir.CCC,
			wantClassifier: "x86-32",
			wantVec3:       "void(ptr sret([12 x i8]) align 4, float, float, float)",
			wantSChar:      "signext i8(i8 signext)",
			wantS24:        "void(ptr sret([24 x i8]) align 8, ptr byval([24 x i8]) align 4)",
		},
		{
			name:           "win32-386-stdcall",
			spec:           &target.Spec{GOOS: "windows", GOARCH: "386", Triple: "i686-pc-windows-msvc"},
			addrSize:       4,
			fx:             f32,
			cc:             lir.CCStdcall,
			wantClassifier: "x86-32",
			wantVec3:       "x86_stdcallcc void(ptr sret([12 x i8]) align 4, float, float, float)",
			wantSChar:      "x86_stdcallcc signext i8(i8 signext)",
			wantS24:        "x86_stdcallcc void(ptr sret([24 x i8]) align 8, ptr byval([24 x i8]) align 4)",
		},
		{
			name:           "arm32-hf",
			spec:           &target.Spec{GOOS: "linux", GOARCH: "arm", Triple: "armv7-unknown-linux-gnueabihf"},
			addrSize:       4,
			fx:             f32,
			cc:             lir.CCC,
			wantClassifier: "arm32",
			wantVec3:       "[3 x float]([3 x float])",
			wantSChar:      "signext i8(i8 signext)",
			wantS24:        "void(ptr sret([24 x i8]) align 8, [3 x i64])",
		},
		{
			name:           "arm32-sf",
			spec:           &target.Spec{GOOS: "linux", GOARCH: "arm", Triple: "arm-unknown-linux-gnueabi"},
			addrSize:       4,
			fx:             f32,
			cc:             lir.CCC,
			wantClassifier: "arm32",
			wantVec3:       "void(ptr sret([12 x i8]) align 4, [3 x i32])",
			wantSChar:      "signext i8(i8 signext)",
			wantS24:        "void(ptr sret([24 x i8]) align 8, [3 x i64])",
		},
		{
			name:           "riscv32",
			spec:           &target.Spec{GOOS: "linux", GOARCH: "riscv32", Triple: "riscv32-unknown-elf"},
			addrSize:       4,
			fx:             f32,
			cc:             lir.CCC,
			wantClassifier: "riscv32",
			wantVec3:       "void(ptr sret([12 x i8]) align 4, ptr)",
			wantSChar:      "signext i8(i8 signext)",
			wantS24:        "void(ptr sret([24 x i8]) align 8, ptr)",
		},
		{
			name:           "riscv64",
			spec:           &target.Spec{GOOS: "linux", GOARCH: "riscv64", Triple: "riscv64-unknown-linux-gnu"},
			addrSize:       8,
			fx:             f64,
			cc:             lir.CCC,
			wantClassifier: "riscv64",
			wantVec3:       "[2 x i64]([2 x i64])",
			wantSChar:      "signext i8(i8 signext)",
			wantS24:        "void(ptr sret([24 x i8]) align 8, ptr)",
		},
		{
			name:           "wasm32",
			spec:           &target.Spec{GOOS: "wasip1", GOARCH: "wasm", Triple: "wasm32-unknown-wasi"},
			addrSize:       4,
			fx:             f32,
			cc:             lir.CCC,
			wantClassifier: "wasm",
			wantVec3:       "void(ptr sret([12 x i8]) align 4, ptr byval([12 x i8]) align 4)",
			wantSChar:      "signext i8(i8 signext)",
			wantS24:        "void(ptr sret([24 x i8]) align 8, ptr byval([24 x i8]) align 8)",
		},
	}

	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			ct := cabi.ResolveTarget(r.spec, r.addrSize)
			check := func(label string, sig lir.FuncSig, want string) {
				t.Helper()
				plan, err := cabi.ComputePlan(ct, r.fx.cgu, sig, false)
				if err != nil {
					t.Fatalf("%s: ComputePlan: %v", label, err)
				}
				if plan.ClassifierName != r.wantClassifier {
					t.Errorf("%s: ClassifierName = %q, want %q", label, plan.ClassifierName, r.wantClassifier)
				}
				if got := formatPlanSig(plan); got != want {
					t.Errorf("%s:\n  got:  %s\n  want: %s", label, got, want)
				}
				if len(plan.PiecesForSourceArg(1)) == 0 {
					t.Errorf("%s: missing DWARF ParamPieces for source arg 1", label)
				}
			}
			check("vec3", lir.FuncSig{CallConv: r.cc, Params: []lir.ParamSpec{{TypeID: r.fx.vec3}}, Results: []lir.TypeID{r.fx.vec3}}, r.wantVec3)
			check("schar", lir.FuncSig{CallConv: r.cc, Params: []lir.ParamSpec{{TypeID: r.fx.i8, Sign: lir.SignSigned}}, Results: []lir.TypeID{r.fx.i8}, ResultSpecs: []lir.ResultSpec{{TypeID: r.fx.i8, Sign: lir.SignSigned}}}, r.wantSChar)
			check("s24", lir.FuncSig{CallConv: r.cc, Params: []lir.ParamSpec{{TypeID: r.fx.s24}}, Results: []lir.TypeID{r.fx.s24}}, r.wantS24)
		})
	}
}
