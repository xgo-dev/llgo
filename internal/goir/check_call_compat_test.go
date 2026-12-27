package goir

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
)

func TestCheckCallCompatPointerAliasDecl(t *testing.T) {
	// Bodyless external declaration taking unsafe.Pointer called with *int64
	// (mirrors //go:linkname reflect.unsafe_New with unsafe.Pointer alongside
	// inlined reflect.New passing *internal/abi.Type).
	t.Run("decl_allows_pointer_interchange", func(t *testing.T) {
		pkg := NewPackage("example.com/linkcompat", 8, 8)
		ptrInt := pkg.AddPointerType(pkg.AddBasicType(TypeInt64))
		uptr := pkg.AddBasicType(TypeUnsafePtr)
		declSig := pkg.AddFuncType([]TypeID{uptr}, []TypeID{uptr}, directive.CallConvGo, false)
		pkg.NewFunc("reflect.unsafe_New", declSig)
		sym := pkg.AddSymbol("reflect.unsafe_New")

		callerSig := pkg.AddFuncType([]TypeID{ptrInt}, []TypeID{ptrInt}, directive.CallConvGo, false)
		fb := pkg.NewFuncBuilder("example.com/linkcompat.Caller", callerSig)
		b0 := fb.NewBlock()
		res, _ := b0.AddCall(fb.InitMem(), sym, []TypeID{ptrInt}, fb.Param(0))
		b0.Set(Ret(res[0].ID()))
		pkg.AddFunc(fb)
		pkg.Freeze()

		if err := pkg.Verify(); err != nil {
			t.Fatalf("pkg.Verify unexpectedly failed for pointer-compatible decl call: %v", err)
		}
	})

	// Bodyless external declaration must still reject non-pointer mismatches.
	t.Run("decl_rejects_non_pointer_mismatch", func(t *testing.T) {
		pkg := NewPackage("example.com/linkcompat_bad", 8, 8)
		uptr := pkg.AddBasicType(TypeUnsafePtr)
		i64 := pkg.AddBasicType(TypeInt64)
		declSig := pkg.AddFuncType([]TypeID{uptr}, nil, directive.CallConvGo, false)
		pkg.NewFunc("reflect.unsafe_New", declSig)
		sym := pkg.AddSymbol("reflect.unsafe_New")

		callerSig := pkg.AddFuncType([]TypeID{i64}, nil, directive.CallConvGo, false)
		fb := pkg.NewFuncBuilder("example.com/linkcompat_bad.Caller", callerSig)
		b0 := fb.NewBlock()
		_, _ = b0.AddCall(fb.InitMem(), sym, nil, fb.Param(0))
		b0.Set(Ret())
		pkg.AddFunc(fb)

		if err := pkg.Verify(); err == nil {
			t.Fatal("pkg.Verify expected error when passing int64 to unsafe.Pointer decl")
		}
	})

	// Defined functions within the package must continue requiring exact types.
	t.Run("defined_func_requires_exact_type", func(t *testing.T) {
		pkg := NewPackage("example.com/defined_exact", 8, 8)
		ptrInt := pkg.AddPointerType(pkg.AddBasicType(TypeInt64))
		uptr := pkg.AddBasicType(TypeUnsafePtr)

		calleeSig := pkg.AddFuncType([]TypeID{uptr}, nil, directive.CallConvGo, false)
		cfb := pkg.NewFuncBuilder("example.com/defined_exact.Callee", calleeSig)
		cb0 := cfb.NewBlock()
		cb0.Set(Ret())
		pkg.AddFunc(cfb)
		sym := pkg.AddSymbol("example.com/defined_exact.Callee")

		callerSig := pkg.AddFuncType([]TypeID{ptrInt}, nil, directive.CallConvGo, false)
		fb := pkg.NewFuncBuilder("example.com/defined_exact.Caller", callerSig)
		b0 := fb.NewBlock()
		_, _ = b0.AddCall(fb.InitMem(), sym, nil, fb.Param(0))
		b0.Set(Ret())
		pkg.AddFunc(fb)

		if err := pkg.Verify(); err == nil {
			t.Fatal("pkg.Verify expected error when calling defined func with mismatched pointer type")
		}
	})
}
