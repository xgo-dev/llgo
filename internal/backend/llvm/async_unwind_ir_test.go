package llvm

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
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
define i32 @single_line() { ret i32 1 }
define i64 @multiline_params(
  i64 %a, ; first arg
  i64 %b
) { ; body opening comment
  %s = add i64 %a, %b
  ret i64 %s
}
define { i64, ptr } @struct_ret(ptr %p) {
  %r0 = insertvalue { i64, ptr } zeroinitializer, i64 7, 0
  %r1 = insertvalue { i64, ptr } %r0, ptr %p, 1
  ret { i64, ptr } %r1
}
define void @addrspace_only() addrspace(1) {
  ret void
}
define void @addrspace_with_sec() local_unnamed_addr addrspace(1) align 16 {
  ret void
}
define i8 @direct_sync_hdr(ptr %p) uwtable(sync) {
  %v = load i8, ptr %p, align 1
  ret i8 %v
}
define i8 @sync_leaf(ptr %p) #1 {
entry:
  %v = load i8, ptr %p, align 1
  ret i8 %v
}
define i8 @quoted_async_attr(ptr %p) #2 {
entry:
  %v = load i8, ptr %p, align 1
  ret i8 %v
}
define i8 @quoted_sync_attr(ptr %p) #3 {
entry:
  %v = load i8, ptr %p, align 1
  ret i8 %v
}
attributes #0 = { noinline "frame-pointer"="all" }
attributes #1 = { nounwind uwtable(sync) "spaced"="a   b" }
attributes #2 = { "tag"="uwtable(async)" "keep"="x   y" }
attributes #3 = { "tag"="uwtable(sync)" }
`
	b, err := New(Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	defer b.Close()

	var sampleIR string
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
		sampleIR = out.IR
		for _, want := range []string{
			`define i8 @bare_leaf(ptr %p) #4 {`,
			`define i32 @single_line() #4 { ret i32 1 }`,
			") #4 { ; body opening comment",
			`define { i64, ptr } @struct_ret(ptr %p) #4 {`,
			`define void @addrspace_only() addrspace(1) #4 {`,
			`define void @addrspace_with_sec() local_unnamed_addr addrspace(1) #4 align 16 {`,
			`define i8 @direct_sync_hdr(ptr %p) uwtable(async) {`,
			`attributes #0 = { noinline "frame-pointer"="all" uwtable(async) }`,
			`attributes #1 = { nounwind uwtable(async) "spaced"="a   b" }`,
			`attributes #2 = { "tag"="uwtable(async)" "keep"="x   y" uwtable(async) }`,
			`attributes #3 = { "tag"="uwtable(sync)" uwtable(async) }`,
			`attributes #4 = { uwtable(async) }`,
		} {
			if !strings.Contains(out.IR, want) {
				t.Fatalf("%v CompileIR output missing %q:\n%s", tgt, want, out.IR)
			}
		}
	}

	// Validate rewritten IR parses cleanly with llvm-as (proves legal placement
	// after addrspace(1), valid quoted attribute preservation, and valid syntax).
	llvmAs, err := exec.LookPath("llvm-as")
	if err != nil && b.ClangPath() != "" {
		cand := filepath.Join(filepath.Dir(b.ClangPath()), "llvm-as")
		if _, stErr := os.Stat(cand); stErr == nil {
			llvmAs = cand
		}
	}
	if llvmAs != "" {
		cmd := exec.Command(llvmAs, "-", "-o", os.DevNull)
		cmd.Stdin = bytes.NewReader([]byte(sampleIR))
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("llvm-as rejected rewritten IR: %v\n%s\n--- IR ---\n%s", err, out, sampleIR)
		}
	}

	if b.ClangPath() != "" && b.SupportsIR21Clang() {
		spec, err := target.Resolve(runtime.GOOS, runtime.GOARCH, "")
		if err != nil {
			t.Fatal(err)
		}
		// Compile a non-addrspace(1) subset with host clang to native object code.
		const hostIR = `define i64 @"reflect.makeFuncStub"(i64 %a0) #0 { ret i64 %a0 }
define i8 @bare_leaf(ptr %p) { %v = load i8, ptr %p, align 1
  ret i8 %v }
attributes #0 = { noinline "frame-pointer"="all" "tag"="uwtable(sync)" }
`
		out, err := b.CompileIR(hostIR, backend.Options{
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
