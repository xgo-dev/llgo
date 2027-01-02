package llvm_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/target"
)

func TestESPDromMovesAllowListedValueOnlyTable(t *testing.T) {
	cgu := lir.NewCGU("espdrom.test", 4)
	i32 := cgu.AddType(lir.PhysI32, 4, 4)
	arrID := cgu.AddArrayType(i32, 4)
	cgu.Globals = append(cgu.Globals,
		lir.Global{Sym: "internal/strconv.pow10Tab", TypeID: arrID, Linkage: lir.LinkExternal, Data: make([]byte, 16)},
		lir.Global{Sym: "vendor/golang.org/x/text/unicode/norm.decomps", TypeID: arrID, Linkage: lir.LinkExternal, Data: make([]byte, 16)},
	)
	opts := backend.Options{
		Target: &target.Spec{GOOS: "none", GOARCH: "riscv32", Triple: "riscv32-esp-elf", BuildTags: []string{"esp32c3flash", "baremetal"}},
		EmitIR: true,
	}
	ir, err := llvm.EmitIR(cgu, opts)
	if err != nil {
		t.Fatalf("EmitIR: %v", err)
	}
	if !strings.Contains(ir, `@"internal/strconv.pow10Tab" = constant`) ||
		!strings.Contains(ir, `section ".dromdata"`) {
		t.Fatalf("allow-listed table not moved to .dromdata:\n%s", ir)
	}
	if !strings.Contains(ir, `@"vendor/golang.org/x/text/unicode/norm.decomps" = constant`) {
		t.Fatalf("second allow-listed table not constant:\n%s", ir)
	}
}

func TestESPDromSkipsPointerTablesAndNonXIPTargets(t *testing.T) {
	cgu := lir.NewCGU("espdrom.test", 4)
	i32 := cgu.AddType(lir.PhysI32, 4, 4)
	ptr := cgu.AddType(lir.PhysPtr, 4, 4)
	arrID := cgu.AddArrayType(i32, 4)
	ptrArr := cgu.AddArrayType(ptr, 4)
	cgu.Globals = append(cgu.Globals,
		lir.Global{Sym: "internal/strconv.pow10Tab", TypeID: arrID, Linkage: lir.LinkExternal, Data: make([]byte, 16)},
		lir.Global{Sym: "vendor/golang.org/x/text/unicode/norm.decomps", TypeID: ptrArr, Linkage: lir.LinkExternal, Data: make([]byte, 16)},
	)
	xip := backend.Options{
		Target: &target.Spec{GOOS: "none", GOARCH: "riscv32", Triple: "riscv32-esp-elf", BuildTags: []string{"esp32c3flash", "baremetal"}},
		EmitIR: true,
	}
	ir, err := llvm.EmitIR(cgu, xip)
	if err != nil {
		t.Fatalf("EmitIR: %v", err)
	}
	if strings.Contains(ir, `@"vendor/golang.org/x/text/unicode/norm.decomps" = constant`) {
		t.Fatalf("pointer-bearing table must stay writable global:\n%s", ir)
	}
	nonXIP := backend.Options{
		Target: &target.Spec{GOOS: "none", GOARCH: "riscv32", Triple: "riscv32-esp-elf", BuildTags: []string{"esp32c3", "baremetal"}},
		EmitIR: true,
	}
	ir2, err := llvm.EmitIR(cgu, nonXIP)
	if err != nil {
		t.Fatalf("EmitIR nonXIP: %v", err)
	}
	if strings.Contains(ir2, `section ".dromdata"`) {
		t.Fatalf("non-XIP target must not move tables to .dromdata:\n%s", ir2)
	}
}

func emitESPDromGlobal(t *testing.T, g lir.Global) string {
	t.Helper()
	cgu := lir.NewCGU("espdrom.test", 4)
	i32 := cgu.AddType(lir.PhysI32, 4, 4)
	arrID := cgu.AddArrayType(i32, 4)
	g.TypeID = arrID
	if !g.ExternDecl && g.Linkage != lir.LinkExternWeak && len(g.Data) == 0 {
		g.Data = make([]byte, 16)
	}
	cgu.Globals = append(cgu.Globals, g)
	opts := backend.Options{
		Target: &target.Spec{GOOS: "none", GOARCH: "riscv32", Triple: "riscv32-esp-elf", BuildTags: []string{"esp32c3flash", "baremetal"}},
		EmitIR: true,
	}
	ir, err := llvm.EmitIR(cgu, opts)
	if err != nil {
		t.Fatalf("EmitIR(%s): %v", g.Sym, err)
	}
	return ir
}

func TestESPDromSkipsEligibleGlobalShapes(t *testing.T) {
	cases := []struct {
		name string
		mut  func(*lir.Global)
	}{
		{"relocs", func(g *lir.Global) {
			g.Relocs = []lir.Reloc{{Offset: 0, Sym: "internal/strconv.other", Kind: lir.RelocAbsPtr}}
		}},
		{"tls", func(g *lir.Global) { g.TLSModel = lir.TLSInitialExec }},
		{"section", func(g *lir.Global) { g.Section = ".rodata.custom" }},
		{"extern_decl", func(g *lir.Global) { g.ExternDecl = true; g.Data = nil }},
		{"extern_weak", func(g *lir.Global) { g.Linkage = lir.LinkExternWeak; g.Data = nil }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := lir.Global{Sym: "internal/strconv.pow10Tab", Linkage: lir.LinkExternal, Data: make([]byte, 16)}
			tc.mut(&g)
			ir := emitESPDromGlobal(t, g)
			if strings.Contains(ir, ".dromdata") {
				t.Fatalf("%s global moved to DROM:\n%s", tc.name, ir)
			}
		})
	}
}

func TestESPDromGeneratedNamePatterns(t *testing.T) {
	allowed := []string{
		".Lunicode.$static.0",
		"strconv.isPrint16$slicedata",
		".Linternal/strconv.$static.60",
		"unicode._C$data$value$0",
	}
	for _, sym := range allowed {
		t.Run("allow/"+sym, func(t *testing.T) {
			ir := emitESPDromGlobal(t, lir.Global{Sym: sym, Linkage: lir.LinkExternal})
			if !strings.Contains(ir, ".dromdata") {
				t.Fatalf("generated table %q did not move to DROM:\n%s", sym, ir)
			}
		})
	}
	rejected := []string{
		"unicode.foo$staticBar",
		"unicode.foo$slicedata2",
		".Lmime.$static.0",
		"mime.foo$slicedata",
		"unicode.properties",
	}
	for _, sym := range rejected {
		t.Run("reject/"+sym, func(t *testing.T) {
			ir := emitESPDromGlobal(t, lir.Global{Sym: sym, Linkage: lir.LinkExternal})
			if strings.Contains(ir, ".dromdata") {
				t.Fatalf("unexpected DROM move for %q:\n%s", sym, ir)
			}
		})
	}
}

func TestESPDromS3PSRAMMovesTable(t *testing.T) {
	cgu := lir.NewCGU("espdrom.test", 4)
	i32 := cgu.AddType(lir.PhysI32, 4, 4)
	arrID := cgu.AddArrayType(i32, 4)
	cgu.Globals = append(cgu.Globals,
		lir.Global{Sym: "internal/strconv.pow10Tab", TypeID: arrID, Linkage: lir.LinkExternal, Data: make([]byte, 16)},
	)
	opts := backend.Options{
		Target: &target.Spec{GOOS: "none", GOARCH: "xtensa", Triple: "xtensa", BuildTags: []string{"esp32s3", "esp32s3.psram", "baremetal"}},
		EmitIR: true,
	}
	ir, err := llvm.EmitIR(cgu, opts)
	if err != nil {
		t.Fatalf("EmitIR: %v", err)
	}
	if !strings.Contains(ir, `@"internal/strconv.pow10Tab" = constant`) || !strings.Contains(ir, `.dromdata`) {
		t.Fatalf("S3 PSRAM allow-listed table not moved to .dromdata:\n%s", ir)
	}
}

func TestESPDromS31FlashMovesTable(t *testing.T) {
	cgu := lir.NewCGU("espdrom.test", 4)
	i32 := cgu.AddType(lir.PhysI32, 4, 4)
	arrID := cgu.AddArrayType(i32, 4)
	cgu.Globals = append(cgu.Globals,
		lir.Global{Sym: "internal/strconv.pow10Tab", TypeID: arrID, Linkage: lir.LinkExternal, Data: make([]byte, 16)},
	)
	opts := backend.Options{
		Target: &target.Spec{GOOS: "none", GOARCH: "riscv32", Triple: "riscv32-esp-elf", BuildTags: []string{"esp32s31", "esp32s31.f", "esp32s31.flash", "baremetal"}},
		EmitIR: true,
	}
	ir, err := llvm.EmitIR(cgu, opts)
	if err != nil {
		t.Fatalf("EmitIR: %v", err)
	}
	if !strings.Contains(ir, `@"internal/strconv.pow10Tab" = constant`) || !strings.Contains(ir, `.dromdata`) {
		t.Fatalf("S31 flash allow-listed table not moved to .dromdata:\n%s", ir)
	}
}
