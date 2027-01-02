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
