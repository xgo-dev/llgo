package llvm

import (
	"runtime"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

func TestEmitTLSSymAddrUsesThreadLocalAddressIntrinsic(t *testing.T) {
	cgu := lir.NewCGU("example.com/tlsaddr", 8)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	i64T := cgu.AddType(lir.PhysI64, 8, 8)

	cgu.Globals = append(cgu.Globals,
		lir.Global{
			Sym:        "runtime.gTLS",
			TypeID:     cgu.AddArrayType(ptrT, 5),
			Linkage:    lir.LinkExternal,
			TLSModel:   lir.TLSInitialExec,
			ExternDecl: true,
			Align:      8,
		},
		lir.Global{
			Sym:      "example.plainGlobal",
			TypeID:   i64T,
			Linkage:  lir.LinkInternal,
			TLSModel: lir.TLSNone,
			Align:    8,
		},
	)

	fn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/tlsaddr.ReadTLSAndPlain",
		Linkage: lir.LinkExternal,
		Attr:    lir.AttrNoUnwind,
		Sig:     lir.FuncSig{Results: []lir.TypeID{ptrT}},
	})
	b0 := fn.AddBlock()
	tlsBase := fn.AddValue(b0, lir.OpSymAddr, ptrT, 0, "runtime.gTLS")
	tlsOff := fn.AddValue(b0, lir.OpSymAddr, ptrT, 16, "runtime.gTLS")
	plainAddr := fn.AddValue(b0, lir.OpSymAddr, ptrT, 0, "example.plainGlobal")
	_ = fn.AddValue(b0, lir.OpLoad, ptrT, 8, "", tlsBase)
	mPtr := fn.AddValue(b0, lir.OpLoad, ptrT, 8, "", tlsOff)
	_ = fn.AddValue(b0, lir.OpLoad, i64T, 8, "", plainAddr)
	fn.SetBlock(b0, lir.BlockRet, []ssa.ValueID{mPtr}, nil)

	for _, tc := range []struct {
		goos, goarch string
	}{
		{"darwin", "arm64"},
		{"linux", "amd64"},
		{"linux", "arm64"},
		{"windows", "amd64"},
	} {
		spec, err := target.Resolve(tc.goos, tc.goarch, "")
		if err != nil {
			t.Fatal(err)
		}
		ir, err := EmitIR(cgu, backend.Options{Target: spec, OptLevel: backend.OptO2})
		if err != nil {
			t.Fatalf("EmitIR(%s/%s): %v", tc.goos, tc.goarch, err)
		}
		for _, want := range []string{
			`call ptr @"llvm.threadlocal.address.p0"(ptr @"runtime.gTLS")`,
			`getelementptr i8, ptr %tls.1, i64 16`,
			`load i64, ptr @"example.plainGlobal", align 8`,
			`declare ptr @"llvm.threadlocal.address.p0"(ptr)`,
		} {
			if !strings.Contains(ir, want) {
				t.Fatalf("%s/%s IR missing %q:\n%s", tc.goos, tc.goarch, want, ir)
			}
		}
	}

	// Verify real LLVM object compilation succeeds when clang >= 16 is available.
	b, err := New(Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	defer b.Close()
	if b.ClangPath() != "" && (b.ClangMajorVersion() == 0 || b.ClangMajorVersion() >= 16) {
		hostGOOS, hostGOARCH := runtime.GOOS, runtime.GOARCH
		if ^uintptr(0)>>63 == 0 {
			hostGOOS, hostGOARCH = "linux", "amd64"
		}
		hostSpec, err := target.Resolve(hostGOOS, hostGOARCH, "")
		if err != nil {
			t.Fatal(err)
		}
		res, err := b.CompileCGU(cgu, backend.Options{Target: hostSpec, OptLevel: backend.OptO2, EmitObject: true})
		if err != nil {
			t.Fatalf("CompileCGU: %v", err)
		}
		if len(res.Object) == 0 {
			t.Fatal("CompileCGU returned empty object")
		}
	}
}
