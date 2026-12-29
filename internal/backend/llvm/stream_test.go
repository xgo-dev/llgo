package llvm_test

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

func buildStreamingTestCGU(spec *target.Spec) *lir.CGU {
	addrSize := spec.PtrSize()
	cgu := lir.NewCGU("stream.test", addrSize)
	i8 := cgu.AddType(lir.PhysI8, 1, 1)
	i32 := cgu.AddType(lir.PhysI32, 4, 4)
	i64 := cgu.AddType(lir.PhysI64, 8, 8)
	ptrT := cgu.AddType(lir.PhysPtr, addrSize, addrSize)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	arrT := cgu.AddArrayType(i8, 6)

	cgu.Globals = append(cgu.Globals, lir.Global{
		Sym:     "stream.msg",
		TypeID:  arrT,
		Linkage: lir.LinkOnceODR,
		Vis:     lir.VisHidden,
		Const:   true,
		Align:   1,
		Data:    []byte("hello\x00"),
	})

	fn := cgu.AddFunc(lir.FuncSpec{
		Sym: "stream.Add",
		Sig: lir.FuncSig{
			Params:  []lir.ParamSpec{{TypeID: i64}, {TypeID: i64}},
			Results: []lir.TypeID{i64},
		},
		Linkage: lir.LinkOnceODR,
		Vis:     lir.VisHidden,
	})
	b0 := fn.AddBlock()
	a := fn.AddValue(b0, lir.OpParam, i64, 0, "")
	b := fn.AddValue(b0, lir.OpParam, i64, 1, "")
	sum := fn.AddValue(b0, lir.OpIAdd, i64, 0, "", a, b)
	fn.SetBlock(b0, lir.BlockRet, []ssa.ValueID{sum}, nil)

	caller := cgu.AddFunc(lir.FuncSpec{
		Sym: "stream.Caller",
		Sig: lir.FuncSig{
			Params:  []lir.ParamSpec{{TypeID: i32}},
			Results: []lir.TypeID{i64},
		},
		Linkage: lir.LinkExternal,
	})
	cb0 := caller.AddBlock()
	paramX := caller.AddValue(cb0, lir.OpParam, i32, 0, "")
	ext := caller.AddValue(cb0, lir.OpSExt, i64, 0, "", paramX)
	c7 := caller.AddValue(cb0, lir.OpConstInt, i64, 7, "")
	msgPtr := caller.AddValue(cb0, lir.OpSymAddr, ptrT, 0, "stream.msg")
	_ = caller.AddValue(cb0, lir.OpCall, voidT, int64(lir.CCGo), "stream.externalSink", msgPtr)
	res := caller.AddValue(cb0, lir.OpCall, i64, int64(lir.CCGo), "stream.Add", ext, c7)
	caller.SetBlock(cb0, lir.BlockRet, []ssa.ValueID{res}, nil)

	cgu.Debug = &lir.DebugInfo{
		Producer:     "LLGo",
		UnitName:     "example.com/stream",
		Triple:       spec.Triple,
		GOOS:         spec.GOOS,
		GOARCH:       spec.GOARCH,
		AddrSize:     addrSize,
		DWARFVersion: 5,
		Subprograms: []lir.DebugSubprogram{
			{
				Sym:         "stream.Add",
				LinkageName: "stream.Add",
				IsDefined:   true,
				Line:        10,
				Vars: []lir.DebugVar{
					{Name: "a", TypeID: i64, ArgIdx: 1, LocKind: lir.DebugLocValue, ValueID: a},
					{Name: "b", TypeID: i64, ArgIdx: 2, LocKind: lir.DebugLocValue, ValueID: b},
				},
			},
			{
				Sym:         "stream.Caller",
				LinkageName: "stream.Caller",
				IsDefined:   true,
				Line:        20,
				Vars: []lir.DebugVar{
					{Name: "x", TypeID: i32, ArgIdx: 1, LocKind: lir.DebugLocValue, ValueID: paramX},
				},
			},
		},
	}

	cgu.Freeze()
	return cgu
}

func TestEmitIRToWriterMatchesEmitIR(t *testing.T) {
	targets := []struct {
		name   string
		goos   string
		goarch string
	}{
		{"linux_amd64", "linux", "amd64"},
		{"darwin_arm64", "darwin", "arm64"},
		{"windows_amd64", "windows", "amd64"},
		{"wasip1_wasm", "wasip1", "wasm"},
	}
	for _, tc := range targets {
		spec, err := target.Resolve(tc.goos, tc.goarch, "")
		if err != nil {
			t.Fatalf("target.Resolve(%s): %v", tc.name, err)
		}
		cgu := buildStreamingTestCGU(spec)
		for _, dbg := range []bool{false, true} {
			opts := backend.Options{
				Target:    spec,
				OptLevel:  backend.OptO2,
				DebugInfo: dbg,
				EmitIR:    true,
			}
			want, err := llvm.EmitIR(cgu, opts)
			if err != nil {
				t.Fatalf("%s dbg=%v EmitIR: %v", tc.name, dbg, err)
			}
			var buf bytes.Buffer
			if err := llvm.EmitIRToWriter(cgu, opts, &buf); err != nil {
				t.Fatalf("%s dbg=%v EmitIRToWriter: %v", tc.name, dbg, err)
			}
			if buf.String() != want {
				t.Fatalf("%s dbg=%v streamed IR diverged from buffered EmitIR (got %d bytes, want %d bytes)",
					tc.name, dbg, buf.Len(), len(want))
			}
		}
	}
}

func TestCompileCGUStreamingModes(t *testing.T) {
	be, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	defer be.Close()
	if be.ClangPath() == "" {
		t.Skip("clang not available on PATH")
	}

	spec, err := target.Resolve(runtime.GOOS, runtime.GOARCH, "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	cgu := buildStreamingTestCGU(spec)

	streamed, err := be.CompileCGU(cgu, backend.Options{
		Target:     spec,
		OptLevel:   backend.OptO2,
		EmitObject: true,
		EmitIR:     false,
	})
	if err != nil {
		t.Fatalf("CompileCGU(stream object): %v", err)
	}
	if len(streamed.Object) == 0 || streamed.IR != "" {
		t.Fatalf("stream object output invalid: obj=%d ir=%d", len(streamed.Object), len(streamed.IR))
	}

	dual, err := be.CompileCGU(cgu, backend.Options{
		Target:      spec,
		OptLevel:    backend.OptO2,
		EmitObject:  true,
		EmitBitcode: true,
		EmitIR:      false,
	})
	if err != nil {
		t.Fatalf("CompileCGU(stream dual obj+bc): %v", err)
	}
	if len(dual.Object) == 0 || len(dual.Bitcode) == 0 || dual.IR != "" {
		t.Fatalf("stream dual output invalid: obj=%d bc=%d ir=%d", len(dual.Object), len(dual.Bitcode), len(dual.IR))
	}

	if runtime.GOOS != "windows" {
		// Verify clang stderr is returned cleanly even when clang exits early
		// before draining stdin.
		fakeDir := t.TempDir()
		fakeClang := filepath.Join(fakeDir, "fake-clang")
		script := "#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo 'clang version 22.1.0'; exit 0; fi\necho 'synthetic stream failure' >&2\nexit 1\n"
		if err := os.WriteFile(fakeClang, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		failBE, err := llvm.New(llvm.Config{ClangPath: fakeClang})
		if err != nil {
			t.Fatalf("llvm.New(fakeClang): %v", err)
		}
		defer failBE.Close()
		_, err = failBE.CompileCGU(cgu, backend.Options{
			Target:     spec,
			OptLevel:   backend.OptO0,
			EmitObject: true,
		})
		if err == nil || !strings.Contains(err.Error(), "synthetic stream failure") {
			t.Fatalf("expected fake clang stderr in streaming error, got: %v", err)
		}
	}
}
