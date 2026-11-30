/*
 * Copyright (c) 2026 The XGo Authors (xgo.dev). All rights reserved.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package llvmgen

import (
	"fmt"
	llpkgs "github.com/xgo-dev/llgo/cmd/compiler/packages"
	"github.com/xgo-dev/llgo/types"
	"go/token"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/runtime/abi"
	"github.com/xgo-dev/llvm"
)

func requireStdcallPanic(t *testing.T, want string, fn func()) {
	t.Helper()
	defer func() {
		got := recover()
		if got == nil || !strings.Contains(fmt.Sprint(got), want) {
			t.Fatalf("panic = %v, want text containing %q", got, want)
		}
	}()
	fn()
}

func newStdcallType(prog Program, pkgPath, name string, sig *types.Signature) *types.Named {
	pkg := types.NewPackage(pkgPath, "p")
	named := types.NewNamed(types.NewTypeName(token.NoPos, pkg, name, nil), sig, nil)
	prog.SetTypeCallConv(pkgPath+"."+name, Stdcall)
	return named
}

func TestNativeCallbackTypeMetadata(t *testing.T) {
	runtimePkg, err := llpkgs.SourceImporter().Import(PkgRuntime)
	if err != nil {
		t.Fatal(err)
	}
	for _, arch := range []string{"386", "amd64", "arm64"} {
		t.Run(arch, func(t *testing.T) {
			prog := NewProgram(&Target{GOOS: "windows", GOARCH: arch})
			defer prog.Dispose()
			prog.SetRuntime(runtimePkg)
			pkg := prog.NewPackage("p", "example.com/p")
			b := pkg.NewFunc("use", NoArgsNoRet, GoDecl).MakeBody(1)
			for _, cc := range []CallConv{GoDecl, CDecl, Stdcall} {
				name := fmt.Sprintf("Callback%d", cc)
				typ := types.NewNamed(types.NewTypeName(token.NoPos, types.NewPackage(pkg.Path(), "p"), name, nil), NoArgsNoRet, nil)
				if cc != GoDecl {
					prog.SetTypeCallConv(pkg.Path()+"."+name, cc)
				}
				fields := b.abiCommonFields(typ, name, false, nil, false, llvm.Value{})
				flags, kind := fields[3].ZExtValue(), fields[6].ZExtValue()
				directGo := cc == CDecl || cc == Stdcall && arch != "386"
				wantKind := uint64(abi.Func)
				if cc == GoDecl {
					wantKind = uint64(abi.Struct)
				}
				// TFlagDirectGoCallback shares bit 5 with TFlagClosure (kind-specific).
				wantBit5 := directGo
				if cc == GoDecl {
					wantBit5 = true
				}
				if (flags&uint64(abi.TFlagDirectGoCallback) != 0) != wantBit5 ||
					(flags&uint64(abi.TFlagNative) != 0) != (cc != GoDecl) ||
					(kind&uint64(abi.KindStdcall) != 0) != (cc == Stdcall) ||
					kind&uint64(abi.KindMask) != wantKind {
					t.Fatalf("%s: flags=%#x kind=%#x", name, flags, kind)
				}
			}
			scope := types.NewPackage(pkg.Path(), "p")
			alias := func(name string) *types.Alias {
				return types.NewAlias(types.NewTypeName(token.NoPos, scope, name, nil), NoArgsNoRet)
			}
			plainClosure := b.abiType(NoArgsNoRet).impl
			if got := b.abiType(alias("GoAlias")).impl; got != plainClosure {
				t.Fatalf("ordinary function alias has a distinct descriptor: %s", got)
			}
			plain := b.abiPublicType(NoArgsNoRet).impl
			prog.SetTypeCallConv(pkg.Path()+".WinAlias", Stdcall)
			win := b.abiType(alias("WinAlias")).impl
			if win.Name() != plain.Name()+"$stdcall" || win.Initializer().Operand(1) != plain {
				t.Fatalf("stdcall alias has the wrong public descriptor: %s", win)
			}
			entry := win.Initializer().Operand(2)
			if arch == "386" {
				if entry.IsNull() || !strings.Contains(entry.String(), "call x86_stdcallcc") {
					t.Fatalf("missing x86 stdcall call in alias adapter: %s", entry)
				}
			} else if !entry.IsNull() {
				t.Fatalf("compatible windows/%s alias acquired an adapter: %s", arch, entry)
			}
			b.Return()
		})
	}
}

func TestWasm32NativeAliasDescriptors(t *testing.T) {
	prog := NewProgram(&Target{GOOS: "wasip1", GOARCH: "wasm", WasmProfile: "w32"})
	defer prog.Dispose()
	runtimePkg, err := llpkgs.SourceImporter().Import(PkgRuntime)
	if err != nil {
		t.Fatal(err)
	}
	prog.SetRuntime(runtimePkg)
	pkg := prog.NewPackage("callback", "callback")
	b := pkg.NewFunc("use", NoArgsNoRet, GoDecl).MakeBody(1)
	defer b.Return()

	unary := func(param types.Type) *types.Signature {
		arg := types.NewTuple(types.NewVar(token.NoPos, nil, "", param))
		return types.NewSignatureType(nil, nil, nil, arg, arg, false)
	}
	sig := unary(types.Typ[types.Uintptr])
	alias := types.NewAlias(types.NewTypeName(token.NoPos, types.NewPackage("callback", "callback"), "Native", nil), sig)
	prog.SetTypeCallConv("callback.Native", CDecl)

	// Cache the ordinary Go code slot before requesting the native alias.
	plain := b.abiPublicType(sig).impl
	prog.rawType(sig)
	if !prog.hasNativeTypeDirective(prog.rawType(alias).RawType()) {
		t.Fatal("caching the ordinary signature erased the native calling convention")
	}
	scalar := b.abiType(alias).impl
	if scalar.Name() != plain.Name()+"$cdecl" {
		t.Fatalf("native descriptor %q, want %q plus $cdecl", scalar.Name(), plain.Name())
	}
	init := scalar.Initializer()
	header := init.Operand(0).Operand(0)
	if flags := abi.TFlag(header.Operand(3).ZExtValue()); flags&(abi.TFlagNative|abi.TFlagDirectGoCallback) != abi.TFlagNative ||
		init.Operand(1).Operand(0) != plain || init.Operand(2).IsNull() {
		t.Fatalf("native uintptr callback needs its public type and an ABI adapter: %s", scalar)
	}

	plainSig, aliasSig := unary(sig), unary(alias)
	for _, want := range []*types.Signature{plainSig, aliasSig} {
		got := prog.rawType(want).RawType().(*types.Signature)
		if prog.toLLVMFunc(got) != prog.toLLVMFunc(want) {
			t.Fatalf("cached call prototype for %s uses %s", want, got)
		}
	}
	// Request the qualified descriptor before its public counterpart.
	frame := b.abiPublicType(aliasSig).impl
	public := b.abiPublicType(plainSig).impl
	if frame == public || frame.Initializer().Operand(1).Operand(0) != public {
		t.Fatalf("higher-order callback has the wrong public type: %s", frame)
	}
	common := frame.Initializer().Operand(0).Operand(0)
	if common.Operand(6).ZExtValue()&uint64(abi.KindFuncPublic) == 0 || common.Operand(3).ZExtValue()&uint64(abi.TFlagNative) != 0 {
		t.Fatalf("wrong native/public flags on the higher-order Go function: %s", frame)
	}
	for i, slot := range []string{"input", "result"} {
		member := func(desc llvm.Value) llvm.Value {
			table := pkg.Module().NamedGlobal(desc.Name() + "$params")
			if table.IsNil() {
				t.Fatalf("missing parameter table for %q", desc.Name())
			}
			return table.Initializer().Operand(i).Operand(0)
		}
		if member(frame) != scalar || member(public) != plain {
			t.Fatalf("%s of %q and %q lost the native/public distinction", slot, frame.Name(), public.Name())
		}
	}
}

func TestStdcallCallConventions(t *testing.T) {
	if !isNativeCallConv(CDecl) || !isNativeCallConv(Stdcall) || isNativeCallConv(GoDecl) {
		t.Fatal("native function CallConv classification is inconsistent")
	}
	for _, test := range []struct {
		arch string
		want llvm.CallConv
	}{
		{arch: "386", want: llvm.X86StdcallCallConv},
		{arch: "amd64", want: llvm.CCallConv},
		{arch: "arm64", want: llvm.CCallConv},
	} {
		t.Run(test.arch, func(t *testing.T) {
			prog := NewProgram(&Target{GOOS: "windows", GOARCH: test.arch})
			defer prog.Dispose()
			if got := prog.stdcallCallConv(); got != test.want {
				t.Fatalf("stdcallCallConv() = %v, want %v", got, test.want)
			}
			sig := types.NewSignatureType(nil, nil, nil, nil, nil, false)
			pkg := prog.NewPackage("p", "example.com/p")
			callee := pkg.NewFunc("Native", sig, Stdcall)
			if got := callee.impl.FunctionCallConv(); got != test.want {
				t.Fatalf("native declaration convention = %v, want %v", got, test.want)
			}
			caller := pkg.NewFunc("example.com/p.caller", sig, GoDecl)
			body := caller.MakeBody(1)
			call := body.Call(callee.Expr)
			body.Return()
			if got := call.impl.InstructionCallConv(); got != test.want {
				t.Fatalf("direct call convention = %v, want %v", got, test.want)
			}
		})
	}

	prog := NewProgram(&Target{GOOS: "windows", GOARCH: "386"})
	defer prog.Dispose()
	for _, test := range []struct {
		name string
		want string
	}{
		{name: "Undecorated", want: "Undecorated"},
		{name: "_Explicit@4", want: "\x01_Explicit@4"},
		{name: "_NotDecorated", want: "_NotDecorated"},
		{name: "_Bad@bytes", want: "_Bad@bytes"},
		{name: "_a@b@4", want: "_a@b@4"},
		{name: "_4bad@4", want: "_4bad@4"},
	} {
		if got := prog.stdcallSymbolName(test.name); got != test.want {
			t.Errorf("stdcallSymbolName(%q) = %q, want %q", test.name, got, test.want)
		}
	}
	for _, arch := range []string{"amd64", "arm64"} {
		prog := NewProgram(&Target{GOOS: "windows", GOARCH: arch})
		if got := prog.stdcallSymbolName("_Explicit@4"); got != "Explicit" {
			t.Errorf("windows/%s stdcallSymbolName(_Explicit@4) = %q, want Explicit", arch, got)
		}
		prog.Dispose()
	}

	for _, test := range []struct {
		target *Target
		want   string
	}{
		{target: &Target{GOOS: "linux", GOARCH: "amd64"}, want: "only defined for Windows"},
		// LLVM's official Windows package does not build the Mips backend.
		// RISC-V exercises the same unsupported-stdcall path while remaining a
		// target that the package can instantiate.
		{target: &Target{GOOS: "windows", GOARCH: "riscv64"}, want: "not supported on windows/riscv64"},
	} {
		prog := NewProgram(test.target)
		requireStdcallPanic(t, test.want, func() { prog.stdcallCallConv() })
		prog.Dispose()
	}
}

func TestStdcallTypeValidationAndIndirectCall(t *testing.T) {
	prog := NewProgram(&Target{GOOS: "windows", GOARCH: "386"})
	defer prog.Dispose()
	param := types.NewVar(token.NoPos, nil, "value", types.Typ[types.Int32])
	result := types.NewVar(token.NoPos, nil, "result", types.Typ[types.Int32])
	sig := types.NewSignatureType(nil, nil, nil, types.NewTuple(param), types.NewTuple(result), false)
	callback := newStdcallType(prog, "example.com/p", "Callback", sig)
	if !prog.isStdcallType(callback) || prog.isStdcallType(sig) {
		t.Fatal("stdcall named-type recognition is inconsistent")
	}

	pkg := prog.NewPackage("p", "example.com/p")
	callerSig := types.NewSignatureType(nil, nil, nil,
		types.NewTuple(types.NewVar(token.NoPos, nil, "callback", callback)),
		types.NewTuple(result), false)
	caller := pkg.NewFunc("example.com/p.indirect", callerSig, GoDecl)
	body := caller.MakeBody(1)
	call := body.Call(caller.Param(0), prog.IntVal(7, prog.Int32()))
	body.Return(call)
	if got := call.impl.InstructionCallConv(); got != llvm.X86StdcallCallConv {
		t.Fatalf("indirect call convention = %v, want x86_stdcallcc", got)
	}

	variadic := types.NewSignatureType(nil, nil, nil,
		types.NewTuple(types.NewVar(token.NoPos, nil, "values", types.NewSlice(types.Typ[types.Int32]))),
		nil, true)
	requireStdcallPanic(t, "does not support variadic", func() { prog.validateStdcallSignature(variadic) })
	requireStdcallPanic(t, "requires a function type", func() { prog.validateStdcallType(types.Typ[types.Int]) })
}

func TestStdcallCallbackAdapters(t *testing.T) {
	for _, resultCount := range []int{0, 1, 2} {
		t.Run(fmt.Sprintf("results-%d", resultCount), func(t *testing.T) {
			prog := NewProgram(&Target{GOOS: "windows", GOARCH: "386"})
			defer prog.Dispose()
			results := make([]*types.Var, resultCount)
			for i := range results {
				results[i] = types.NewVar(token.NoPos, nil, fmt.Sprintf("result%d", i), types.Typ[types.Int32])
			}
			params := types.NewTuple(types.NewVar(token.NoPos, nil, "value", types.Typ[types.Int32]))
			sig := types.NewSignatureType(nil, nil, nil, params, types.NewTuple(results...), false)
			callback := newStdcallType(prog, "example.com/p", "Callback", sig)
			pkg := prog.NewPackage("p", "example.com/p")

			sourceName := fmt.Sprintf("example.com/p.source%d", resultCount)
			source := pkg.NewFunc(sourceName, sig, GoDecl)
			sourceBody := source.MakeBody(1)
			values := make([]Expr, resultCount)
			for i := range values {
				values[i] = prog.IntVal(uint64(i+1), prog.Int32())
			}
			sourceBody.Return(values...)

			adapterOwner := pkg.NewFunc(fmt.Sprintf("example.com/p.adapterOwner%d", resultCount), NoArgsNoRet, GoDecl)
			body := adapterOwner.MakeBody(1)
			consumerSig := types.NewSignatureType(nil, nil, nil, types.NewTuple(
				types.NewVar(token.NoPos, nil, "callback", callback),
			), nil, false)
			consumer := pkg.NewFunc(fmt.Sprintf("Consume%d", resultCount), consumerSig, Stdcall)
			nativeCall := body.Call(consumer.Expr, source.Expr)
			dst := prog.Type(callback, GoDecl)
			first := body.ChangeType(dst, source.Expr)
			second := body.ChangeType(dst, source.Expr)
			body.Return()
			if first.impl != second.impl {
				t.Fatal("repeated callback conversion did not reuse its adapter")
			}
			wrapperName := pkg.Path() + ".__llgo_stdcall$" + sourceName + "$" + prog.abi.FuncName(sig)
			wrapper := pkg.FuncOf(wrapperName)
			if wrapper == nil || first.impl != wrapper.impl {
				t.Fatalf("stdcall adapter %q was not generated", wrapperName)
			}
			if !strings.Contains(nativeCall.impl.String(), wrapperName) {
				t.Fatalf("native argument conversion did not use the stdcall adapter: %s", nativeCall.impl.String())
			}
			if wrapper.impl.Linkage() != llvm.InternalLinkage || wrapper.impl.FunctionCallConv() != llvm.X86StdcallCallConv {
				t.Fatalf("adapter linkage/convention = %v/%v", wrapper.impl.Linkage(), wrapper.impl.FunctionCallConv())
			}
			var sourceCall llvm.Value
			for block := wrapper.impl.FirstBasicBlock(); !block.IsNil(); block = llvm.NextBasicBlock(block) {
				for instruction := block.FirstInstruction(); !instruction.IsNil(); instruction = llvm.NextInstruction(instruction) {
					if call := instruction.IsACallInst(); !call.IsNil() && call.CalledValue() == source.impl {
						sourceCall = call
					}
				}
			}
			if sourceCall.IsNil() || sourceCall.InstructionCallConv() != llvm.CCallConv {
				t.Fatalf("adapter did not call the Go entry with its original convention:\n%s", wrapper.impl.String())
			}
			if err := llvm.VerifyModule(pkg.Module(), llvm.ReturnStatusAction); err != nil {
				t.Fatalf("invalid callback adapter module: %v\n%s", err, pkg.String())
			}
		})
	}
}

func TestStdcallCallbackConversionWithoutX86Adapter(t *testing.T) {
	for _, arch := range []string{"amd64", "arm64"} {
		t.Run(arch, func(t *testing.T) {
			prog := NewProgram(&Target{GOOS: "windows", GOARCH: arch})
			defer prog.Dispose()
			sig := types.NewSignatureType(nil, nil, nil, nil, nil, false)
			callback := newStdcallType(prog, "example.com/p", "Callback", sig)
			pkg := prog.NewPackage("p", "example.com/p")
			source := pkg.NewFunc("example.com/p.source", sig, GoDecl)
			source.MakeBody(1).Return()
			owner := pkg.NewFunc("example.com/p.owner", sig, GoDecl)
			body := owner.MakeBody(1)
			converted := body.ChangeType(prog.Type(callback, GoDecl), source.Expr)
			body.Return()
			if converted.impl != source.impl {
				t.Fatalf("windows/%s unnecessarily wrapped the callback", arch)
			}
			wrapperPrefix := pkg.Path() + ".__llgo_stdcall$" + source.Name() + "$"
			for name := range pkg.fns {
				if strings.HasPrefix(name, wrapperPrefix) {
					t.Fatalf("windows/%s emitted an x86-only adapter %q", arch, name)
				}
			}
		})
	}
}

func TestStdcallFuncvalAdapters(t *testing.T) {
	for _, resultCount := range []int{0, 1, 2} {
		t.Run(fmt.Sprintf("results-%d", resultCount), func(t *testing.T) {
			prog := NewProgram(&Target{GOOS: "windows", GOARCH: "386"})
			defer prog.Dispose()
			params := types.NewTuple(types.NewVar(token.NoPos, nil, "value", types.Typ[types.Int32]))
			results := make([]*types.Var, resultCount)
			for i := range results {
				results[i] = types.NewVar(token.NoPos, nil, fmt.Sprintf("result%d", i), types.Typ[types.Int32])
			}
			sig := types.NewSignatureType(nil, nil, nil, params, types.NewTuple(results...), false)
			callback := newStdcallType(prog, "example.com/p", fmt.Sprintf("Callback%d", resultCount), sig)
			pkg := prog.NewPackage("p", "example.com/p")
			ownerSig := types.NewSignatureType(nil, nil, nil, types.NewTuple(
				types.NewVar(token.NoPos, nil, "callback", callback),
			), nil, false)
			owner := pkg.NewFunc(fmt.Sprintf("example.com/p.owner%d", resultCount), ownerSig, GoDecl)
			body := owner.MakeBody(1)
			goFunc := prog.Type(sig, GoDecl)
			converted := body.ChangeType(goFunc, owner.Param(0))
			body.Return()

			wrapperName := pkg.Path() + ".__llgo_stdcall_funcval$" + prog.abi.FuncName(
				goFunc.raw.Type.Underlying().(*types.Signature),
			)
			wrapper := pkg.FuncOf(wrapperName)
			if wrapper == nil || !wrapper.NeedsEnv() {
				t.Fatalf("stdcall funcval adapter %q was not generated with an environment", wrapperName)
			}
			if wrapper.impl.Linkage() != llvm.InternalLinkage {
				t.Fatalf("stdcall funcval adapter linkage = %v, want internal", wrapper.impl.Linkage())
			}
			if converted.kind != vkClosure {
				t.Fatalf("converted stdcall value kind = %v, want closure", converted.kind)
			}
			if converted.impl.Operand(1) != owner.Param(0).impl {
				t.Fatalf("funcval context does not carry the native function pointer: %s", converted.impl)
			}

			var nativeCall llvm.Value
			for block := wrapper.impl.FirstBasicBlock(); !block.IsNil(); block = llvm.NextBasicBlock(block) {
				for instruction := block.FirstInstruction(); !instruction.IsNil(); instruction = llvm.NextInstruction(instruction) {
					call := instruction.IsACallInst()
					if !call.IsNil() {
						nativeCall = call
						break
					}
				}
			}
			if nativeCall.IsNil() {
				t.Fatalf("adapter has no native call:\n%s", wrapper.impl.String())
			}
			if nativeCall.InstructionCallConv() != prog.stdcallCallConv() {
				t.Fatalf("adapter native call convention = %v, want %v:\n%s",
					nativeCall.InstructionCallConv(), prog.stdcallCallConv(), wrapper.impl.String())
			}
			if strings.Contains(pkg.String(), "runtime.AllocU") {
				t.Fatalf("stdcall funcval conversion unexpectedly allocated:\n%s", pkg.String())
			}
			if err := llvm.VerifyModule(pkg.Module(), llvm.ReturnStatusAction); err != nil {
				t.Fatalf("invalid stdcall funcval adapter module: %v\n%s", err, pkg.String())
			}
		})
	}
}

func TestStdcallFuncvalWithoutAdapter(t *testing.T) {
	for _, arch := range []string{"amd64", "arm64"} {
		t.Run(arch, func(t *testing.T) {
			prog := NewProgram(&Target{GOOS: "windows", GOARCH: arch})
			defer prog.Dispose()
			param := types.NewVar(token.NoPos, nil, "value", types.Typ[types.Int32])
			result := types.NewVar(token.NoPos, nil, "result", types.Typ[types.Int32])
			sig := types.NewSignatureType(nil, nil, nil, types.NewTuple(param), types.NewTuple(result), false)
			callback := newStdcallType(prog, "example.com/p", "Callback", sig)
			pkg := prog.NewPackage("p", "example.com/p")
			ownerSig := types.NewSignatureType(nil, nil, nil, types.NewTuple(
				types.NewVar(token.NoPos, nil, "callback", callback),
			), nil, false)
			owner := pkg.NewFunc("example.com/p.owner", ownerSig, GoDecl)
			body := owner.MakeBody(1)
			converted := body.ChangeType(prog.Type(sig, GoDecl), owner.Param(0))
			body.Return()

			if converted.kind != vkClosure {
				t.Fatalf("converted stdcall value kind = %v, want closure", converted.kind)
			}
			code := converted.impl.Operand(0).Operand(1)
			if code != owner.Param(0).impl {
				t.Fatalf("funcval code does not contain the native function pointer: %s", converted.impl)
			}
			env := converted.impl.Operand(1)
			if !env.IsNull() {
				t.Fatalf("funcval environment = %s, want nil", env)
			}
			wrapperPrefix := pkg.Path() + ".__llgo_stdcall_funcval$"
			for name := range pkg.fns {
				if strings.HasPrefix(name, wrapperPrefix) {
					t.Fatalf("windows/%s emitted an unnecessary stdcall funcval adapter %q", arch, name)
				}
			}
			if err := llvm.VerifyModule(pkg.Module(), llvm.ReturnStatusAction); err != nil {
				t.Fatalf("invalid compatible stdcall funcval module: %v\n%s", err, pkg.String())
			}
		})
	}
}

func TestStdcallFuncvalAdapterSelection(t *testing.T) {
	tests := []struct {
		name  string
		arch  string
		named bool
		want  bool
	}{
		{name: "386-direct", arch: "386", want: true},
		{name: "386-named", arch: "386", named: true, want: true},
		{name: "amd64-direct", arch: "amd64"},
		{name: "amd64-named", arch: "amd64", named: true},
		{name: "arm64-direct", arch: "arm64"},
		{name: "arm64-named", arch: "arm64", named: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			prog := NewProgram(&Target{GOOS: "windows", GOARCH: test.arch})
			defer prog.Dispose()
			sig := types.NewSignatureType(nil, nil, nil, nil, nil, false)
			pkg := prog.NewPackage("p", "example.com/p")

			owner := pkg.NewFunc("example.com/p.owner", NoArgsNoRet, GoDecl)
			body := owner.MakeBody(1)
			var value Expr
			if test.named {
				typ := newStdcallType(prog, pkg.Path(), "Callback", sig)
				ownerSig := types.NewSignatureType(nil, nil, nil,
					types.NewTuple(types.NewVar(token.NoPos, nil, "fn", typ)), nil, false)
				owner = pkg.NewFunc("example.com/p.namedOwner", ownerSig, GoDecl)
				body = owner.MakeBody(1)
				value = owner.Param(0)
			} else {
				value = pkg.NewFunc("Native", sig, Stdcall).Expr
			}
			if got := body.needsStdcallFuncval(value); got != test.want {
				t.Fatalf("needsStdcallFuncval() = %v, want %v", got, test.want)
			}
		})
	}
}

func TestStdcallRejectsNonDirectCallback(t *testing.T) {
	prog := NewProgram(&Target{GOOS: "windows", GOARCH: "386"})
	defer prog.Dispose()
	setTestRuntime(t, prog)
	sig := types.NewSignatureType(nil, nil, nil, nil, nil, false)
	callback := newStdcallType(prog, "example.com/p", "Callback", sig)
	pkg := prog.NewPackage("p", "example.com/p")
	envStruct := types.NewStruct([]*types.Var{
		types.NewField(token.NoPos, nil, "value", types.Typ[types.Int], false),
	}, nil)
	env := types.NewVar(token.NoPos, nil, "$env", types.NewPointer(envStruct))
	source := pkg.NewEnvFunc("example.com/p.capturing", sig, GoDecl, env, false)
	source.MakeBody(1).Return()
	owner := pkg.NewFunc("example.com/p.owner", sig, GoDecl)
	body := owner.MakeBody(1)
	closure := body.MakeClosure(source.Expr, []Expr{prog.Val(1)})
	requireStdcallPanic(t, "must be a direct function reference", func() {
		body.ChangeType(prog.Type(callback, GoDecl), closure)
	})
}
