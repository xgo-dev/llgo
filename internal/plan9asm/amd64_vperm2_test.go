package plan9asm

import (
	"crypto/sha512"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/target"
)

func TestAMD64VPerm2X128ShuffleMasks(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("resolve target: %v", err)
	}
	const src = "#include \"textflag.h\"\n\nTEXT \u00b7permCases(SB), NOSPLIT, $0-0\n" + `
	VPERM2F128 $0x03, Y6, Y7, Y0
	VPERM2F128 $0x00, Y0, Y0, Y4
	VPERM2F128 $0x11, Y7, Y7, Y2
	VPERM2I128 $0x21, Y0, Y1, Y2
	VPERM2I128 $0x83, Y2, Y3, Y4
	VPUNPCKLQDQ Y1, Y2, Y3
	VPUNPCKHQDQ Y1, Y2, Y5
	RET
`
	unit, err := Compile(Config{
		PkgPath: "example.com/vperm2",
		Target:  spec,
	}, []SourceFile{{Name: "vperm2_amd64.s", Data: []byte(src)}})
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	ir := unit.Files[0].IR

	// Ensure temporary source annotations were stripped when AnnotateSource is false.
	if strings.Contains(ir, "; s: ") {
		t.Fatalf("expected temporary source annotations to be stripped when AnnotateSource=false:\n%s", ir)
	}

	// Verify every VPERM2* 128-bit lane selector maps s -> (2*s, 2*s+1).
	wantMasks := []string{
		"<i32 6, i32 7, i32 0, i32 1>", // $0x03: lo=3 -> (6,7), hi=0 -> (0,1)
		"<i32 0, i32 1, i32 0, i32 1>", // $0x00: lo=0 -> (0,1), hi=0 -> (0,1)
		"<i32 2, i32 3, i32 2, i32 3>", // $0x11: lo=1 -> (2,3), hi=1 -> (2,3)
		"<i32 2, i32 3, i32 4, i32 5>", // $0x21: lo=1 -> (2,3), hi=2 -> (4,5)
		"<i32 6, i32 7, i32 0, i32 1>", // $0x83: lo=3 -> (6,7), hi=0 -> (0,1) + zero hi
	}
	for _, mask := range wantMasks {
		if !strings.Contains(ir, mask) {
			t.Errorf("missing expected VPERM2 shuffle mask %s in IR:\n%s", mask, ir)
		}
	}
	// Verify unrelated VPUNPCKLQDQ / VPUNPCKHQDQ masks are preserved untouched.
	for _, preserved := range []string{
		"<i32 0, i32 4, i32 2, i32 6>",
		"<i32 1, i32 5, i32 3, i32 7>",
	} {
		if !strings.Contains(ir, preserved) {
			t.Errorf("VPUNPCK shuffle mask %s was unexpectedly altered in IR:\n%s", preserved, ir)
		}
	}
	// Confirm the broken p9ir masks for $0x03 and $0x21 do not remain.
	for _, broken := range []string{
		"<i32 3, i32 7, i32 0, i32 4>",
		"<i32 1, i32 5, i32 2, i32 6>",
	} {
		if strings.Contains(ir, broken) {
			t.Errorf("broken VPERM2 shuffle mask %s still present in IR:\n%s", broken, ir)
		}
	}
}

func TestAMD64SHA512BlockVPerm2Masks(t *testing.T) {
	shaDir := filepath.Join(runtime.GOROOT(), "src", "crypto", "internal", "fips140", "sha512")
	data, err := os.ReadFile(filepath.Join(shaDir, "sha512block_amd64.s"))
	if err != nil {
		t.Skipf("sha512block_amd64.s not available in GOROOT: %v", err)
	}
	goSrc, err := os.ReadFile(filepath.Join(shaDir, "sha512block.go"))
	if err != nil {
		t.Skipf("sha512block.go not available in GOROOT: %v", err)
	}
	var kElems []string
	for _, line := range strings.Split(string(goSrc), "\n") {
		s := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(line), ","))
		if strings.HasPrefix(s, "0x") && len(s) == 18 {
			kElems = append(kElems, s+"ULL")
		}
	}
	if len(kElems) < 80 {
		t.Fatalf("parsed %d SHA-512 _K constants, want >= 80", len(kElems))
	}
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("resolve target: %v", err)
	}
	blockSig := FuncSig{
		Params: []Slot{
			{Name: "dig", Kind: SlotPtr},
			{Name: "p_base", Kind: SlotPtr},
			{Name: "p_len", Kind: SlotI64},
			{Name: "p_cap", Kind: SlotI64},
		},
	}
	unit, err := Compile(Config{
		PkgPath:        "crypto/internal/fips140/sha512",
		Target:         spec,
		AnnotateSource: true,
		Sigs: map[string]FuncSig{
			"blockAVX2":  blockSig,
			"blockAMD64": blockSig,
		},
	}, []SourceFile{{Name: "sha512block_amd64.s", Data: data}})
	if err != nil {
		t.Fatalf("Compile sha512block_amd64.s: %v", err)
	}
	ir := unit.Files[0].IR

	// Every VPERM2F128 in sha512block_amd64.s must produce consecutive 64-bit
	// lane pairs (2*s, 2*s+1), never p9ir's broken (s, s+4).
	inVPerm2 := false
	checked := 0
	for _, line := range strings.Split(ir, "\n") {
		if strings.HasPrefix(line, "  ; s: ") {
			inVPerm2 = isVPerm2SourceLine(strings.TrimPrefix(line, "  ; s: "))
			continue
		}
		if inVPerm2 && strings.Contains(line, "shufflevector <4 x i64>") {
			checked++
			if !strings.Contains(line, "<i32 6, i32 7, i32 0, i32 1>") &&
				!strings.Contains(line, "<i32 0, i32 1, i32 0, i32 1>") &&
				!strings.Contains(line, "<i32 2, i32 3, i32 2, i32 3>") {
				t.Errorf("unexpected VPERM2F128 shuffle line in sha512block_amd64.s: %s", line)
			}
		}
	}
	if checked == 0 {
		t.Fatal("expected at least one VPERM2F128 shufflevector in sha512block_amd64.s")
	}
}

func TestAMD64SHA512BlockAVX2LiveParity(t *testing.T) {
	if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
		t.Skip("live amd64 execution test runs on linux/amd64")
	}
	clang, err := exec.LookPath("clang")
	if err != nil {
		t.Skipf("clang not found: %v", err)
	}
	shaDir := filepath.Join(runtime.GOROOT(), "src", "crypto", "internal", "fips140", "sha512")
	data, err := os.ReadFile(filepath.Join(shaDir, "sha512block_amd64.s"))
	if err != nil {
		t.Skipf("sha512block_amd64.s not available in GOROOT: %v", err)
	}
	goSrc, err := os.ReadFile(filepath.Join(shaDir, "sha512block.go"))
	if err != nil {
		t.Skipf("sha512block.go not available in GOROOT: %v", err)
	}
	var kElems []string
	for _, line := range strings.Split(string(goSrc), "\n") {
		s := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(line), ","))
		if strings.HasPrefix(s, "0x") && len(s) == 18 {
			kElems = append(kElems, s+"ULL")
		}
	}
	if len(kElems) < 80 {
		t.Fatalf("parsed %d SHA-512 _K constants, want >= 80", len(kElems))
	}
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("resolve target: %v", err)
	}
	blockSig := FuncSig{
		Params: []Slot{
			{Name: "dig", Kind: SlotPtr},
			{Name: "p_base", Kind: SlotPtr},
			{Name: "p_len", Kind: SlotI64},
			{Name: "p_cap", Kind: SlotI64},
		},
	}
	unit, err := Compile(Config{
		PkgPath: "sha512live",
		Target:  spec,
		Sigs: map[string]FuncSig{
			"blockAVX2":  blockSig,
			"blockAMD64": blockSig,
		},
	}, []SourceFile{{Name: "sha512block_amd64.s", Data: data}})
	if err != nil {
		t.Fatalf("Compile sha512block_amd64.s: %v", err)
	}

	tmp := t.TempDir()
	llPath := filepath.Join(tmp, "sha512.ll")
	cPath := filepath.Join(tmp, "main.c")
	binPath := filepath.Join(tmp, "run")
	if err := os.WriteFile(llPath, []byte(unit.Files[0].IR), 0o644); err != nil {
		t.Fatal(err)
	}
	cHarness := `#include <stdint.h>
#include <stdio.h>
#include <string.h>

const uint64_t sha512_K[80] __asm__("sha512live._K") = {` + strings.Join(kElems[:80], ",") + `};

extern void blockAVX2(uint64_t *h, const uint8_t *p, int64_t len, int64_t cap) __asm__("sha512live.blockAVX2");

int main(void) {
    uint64_t h[8] = {
        0x6a09e667f3bcc908ULL, 0xbb67ae8584caa73bULL,
        0x3c6ef372fe94f82bULL, 0xa54ff53a5f1d36f1ULL,
        0x510e527fade682d1ULL, 0x9b05688c2b3e6c1fULL,
        0x1f83d9abfb41bd6bULL, 0x5be0cd19137e2179ULL
    };
    uint8_t buf[512];
    for (int i = 0; i < 400; i++) buf[i] = (uint8_t)(i * 31 + 7);
    memset(buf + 400, 0, 512 - 400);
    buf[400] = 0x80;
    buf[510] = 0x0c;
    buf[511] = 0x80;
    blockAVX2(h, buf, 512, 512);
    for (int i = 0; i < 8; i++) printf("%016lx", h[i]);
    printf("\n");
    return 0;
}
`
	if err := os.WriteFile(cPath, []byte(cHarness), 0o644); err != nil {
		t.Fatal(err)
	}
	// Compile IR with portable SSE/SSSE3/BMI2 lowering so it runs on any
	// x86-64 host (even without AVX2 hardware) while executing blockAVX2 IR.
	if out, err := exec.Command(clang, "-O2", "-mno-avx", "-mno-avx2", "-mssse3", "-mbmi2", llPath, cPath, "-o", binPath).CombinedOutput(); err != nil {
		t.Fatalf("clang build failed: %v\n%s", err, out)
	}
	out, err := exec.Command(binPath).CombinedOutput()
	if err != nil {
		t.Fatalf("run blockAVX2 harness failed: %v\n%s", err, out)
	}
	msg := make([]byte, 400)
	for i := range msg {
		msg[i] = byte(i*31 + 7)
	}
	sum := sha512.Sum512(msg)
	want := hex.EncodeToString(sum[:])
	got := strings.TrimSpace(string(out))
	if got != want {
		t.Fatalf("blockAVX2 digest mismatch:\n got: %s\nwant: %s", got, want)
	}
}
