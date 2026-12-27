package plan9asm

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/target"
)

func TestPreserveARM64SHA256StateCopies(t *testing.T) {
	goroot := runtime.GOROOT()
	asmPath := filepath.Join(goroot, "src", "crypto", "internal", "fips140", "sha256", "sha256block_arm64.s")
	src, err := os.ReadFile(asmPath)
	if err != nil {
		t.Skipf("sha256block_arm64.s not found in GOROOT: %v", err)
	}

	spec := &target.Spec{
		GOOS:   "darwin",
		GOARCH: "arm64",
		Triple: "arm64-apple-darwin",
	}
	unit, err := Compile(Config{
		PkgPath: "crypto/internal/fips140/sha256",
		Target:  spec,
		Sigs: map[string]FuncSig{
			"blockSHA2": {
				Params: []Slot{
					{Name: "dig", Kind: SlotPtr},
					{Name: "p_base", Kind: SlotPtr},
					{Name: "p_len", Kind: SlotI64},
					{Name: "p_cap", Kind: SlotI64},
				},
			},
		},
	}, []SourceFile{{
		Name: "sha256block_arm64.s",
		Data: src,
	}})
	if err != nil {
		t.Fatalf("Compile(sha256block_arm64.s): %v", err)
	}
	if len(unit.Files) != 1 {
		t.Fatalf("expected 1 compiled file, got %d", len(unit.Files))
	}
	ir := unit.Files[0].IR
	if !strings.Contains(ir, "@llvm.aarch64.crypto.sha256h2(") {
		t.Fatalf("expected sha256h2 intrinsic in translated IR")
	}
	gotCopies := strings.Count(ir, `call <16 x i8> asm "mov $0.16b, $1.16b", "=w,w"(`)
	if gotCopies < 16 {
		t.Fatalf("expected >= 16 preserved sha256 state copies, got %d", gotCopies)
	}
	if strings.Contains(ir, "sideeffect") {
		t.Fatalf("sha256 state copy must remain pure (no sideeffect)")
	}
}

func TestPreserveARM64SHA256StateCopiesNoOpOnNonSHA256(t *testing.T) {
	in := "define void @f() {\nentry:\n  %t1 = load <16 x i8>, ptr %v2\n  store <16 x i8> %t1, ptr %v8\n  ret void\n}\n"
	if got := preserveARM64SHA256StateCopies(in); got != in {
		t.Fatalf("expected non-sha256 IR unchanged, got:\n%s", got)
	}
}
