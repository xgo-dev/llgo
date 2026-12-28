package llvm

import (
	"runtime"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/target"
)

func TestCompileIRAsyncUnwindUpgrade(t *testing.T) {
	t.Parallel()
	const rawIR = `; ModuleID = 'reflect_stubs'
define i64 @"reflect.makeFuncStub"(i64 %a0) #0 {
entry:
  ret i64 %a0
}
define i8 @bare_leaf(ptr %p) {
entry:
  %v = load i8, ptr %p, align 1
  ret i8 %v
}
define i8 @sync_leaf(ptr %p) #1 {
entry:
  %v = load i8, ptr %p, align 1
  ret i8 %v
}
attributes #0 = { noinline "frame-pointer"="all" }
attributes #1 = { nounwind uwtable(sync) }
`
	b, err := New(Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	defer b.Close()

	for _, tgt := range [][2]string{{"linux", "arm64"}, {"linux", "amd64"}, {"darwin", "arm64"}, {"windows", "amd64"}} {
		spec, err := target.Resolve(tgt[0], tgt[1], "")
		if err != nil {
			t.Fatal(err)
		}
		out, err := b.CompileIR(rawIR, backend.Options{
			Target:      spec,
			EmitIR:      true,
			AsyncUnwind: true,
		})
		if err != nil {
			t.Fatalf("%v CompileIR(AsyncUnwind=true): %v", tgt, err)
		}
		if strings.Contains(out.IR, "uwtable(sync)") {
			t.Fatalf("%v CompileIR left uwtable(sync):\n%s", tgt, out.IR)
		}
		if !strings.Contains(out.IR, `attributes #0 = { uwtable(async) noinline "frame-pointer"="all" }`) {
			t.Fatalf("%v CompileIR did not add uwtable(async) to #0:\n%s", tgt, out.IR)
		}
		if !strings.Contains(out.IR, `attributes #1 = { nounwind uwtable(async) }`) {
			t.Fatalf("%v CompileIR did not upgrade #1 to uwtable(async):\n%s", tgt, out.IR)
		}
		if !strings.Contains(out.IR, `define i8 @bare_leaf(ptr %p) #2 {`) ||
			!strings.Contains(out.IR, `attributes #2 = { uwtable(async) }`) {
			t.Fatalf("%v CompileIR did not attach synthetic uwtable(async) group to bare_leaf:\n%s", tgt, out.IR)
		}
	}

	if b.ClangPath() != "" && b.SupportsIR21Clang() {
		spec, err := target.Resolve(runtime.GOOS, runtime.GOARCH, "")
		if err != nil {
			t.Fatal(err)
		}
		out, err := b.CompileIR(rawIR, backend.Options{
			Target:      spec,
			OptLevel:    backend.OptO2,
			EmitIR:      true,
			EmitObject:  true,
			AsyncUnwind: true,
		})
		if err != nil {
			t.Fatalf("CompileIR(EmitObject, AsyncUnwind=true): %v", err)
		}
		if len(out.Object) == 0 {
			t.Fatal("CompileIR returned empty object")
		}
	}
}
