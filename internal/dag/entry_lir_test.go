package dag

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/target"
)

func TestBuildEntryMainCGU_AllTargets(t *testing.T) {
	targets := []struct {
		goos, goarch string
		wantSig      string
	}{
		{"darwin", "arm64", "define i32 @main(i32 %p0, ptr %p1, ptr %p2)"},
		{"linux", "amd64", "define i32 @main(i32 %p0, ptr %p1, ptr %p2)"},
		{"linux", "386", "define i32 @main(i32 %p0, ptr %p1, ptr %p2)"},
		{"windows", "amd64", "define i32 @main(i32 %p0, ptr %p1, ptr %p2)"},
		{"wasip1", "wasm", "define i32 @main(i32 %p0, ptr %p1)"},
	}

	inits := []string{"example.com/a.init", "example.com/b.init"}
	for _, tc := range targets {
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			spec, err := target.Resolve(tc.goos, tc.goarch, "")
			if err != nil {
				t.Fatalf("target.Resolve(%s/%s): %v", tc.goos, tc.goarch, err)
			}
			cgu, err := buildEntryMainCGU(spec, inits, "main.main")
			if err != nil {
				t.Fatalf("buildEntryMainCGU: %v", err)
			}
			if cgu.Hash == ([32]byte{}) {
				t.Fatal("expected non-zero CGU hash")
			}
			ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec, EmitIR: true})
			if err != nil {
				t.Fatalf("llvm.EmitIR: %v", err)
			}
			if !strings.Contains(ir, tc.wantSig) {
				t.Fatalf("IR missing %q:\n%s", tc.wantSig, ir)
			}
			for _, sym := range []string{`@"example.com/a.init"()`, `@"example.com/b.init"()`, `@"main.main"()`} {
				if !strings.Contains(ir, sym) {
					t.Fatalf("IR missing call to %s:\n%s", sym, ir)
				}
			}
			for _, forbid := range []string{"fflush", "stdout", "stdio", "printf"} {
				if strings.Contains(ir, forbid) {
					t.Fatalf("entry main CGU must not reference libc/stdio symbol %q:\n%s", forbid, ir)
				}
			}
		})
	}
}
