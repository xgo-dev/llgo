package goir_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/goir/summary"
)

func TestPolicyNoRacePropagationAndSyscallStdStamp(t *testing.T) {
	src := `package p

//go:norace
func uninstrumented(x int) int { return x + 1 }

func instrumented(x int) int { return x + 1 }
`
	pkg := buildFromSource(t, "example.com/norace", src, nil, directive.ScopeUser, nil, nil)

	fnNR := pkg.Func("example.com/norace.uninstrumented")
	fnNormal := pkg.Func("example.com/norace.instrumented")
	if !fnNR.Valid() || !fnNR.IsNoRace() {
		t.Fatalf("expected uninstrumented to carry PolicyNoRace")
	}
	if !fnNormal.Valid() || fnNormal.IsNoRace() {
		t.Fatalf("expected instrumented NOT to carry PolicyNoRace")
	}

	// Summary records IsNoRace and survives binary round-trip.
	sum := pkg.Summary()
	bin, err := summary.Encode(sum)
	if err != nil {
		t.Fatalf("summary.Encode: %v", err)
	}
	dec, err := summary.Decode(bin)
	if err != nil {
		t.Fatalf("summary.Decode: %v", err)
	}
	var gotNR, gotNormal *summary.FuncSummary
	for i := range dec.Funcs {
		switch dec.Funcs[i].Sym {
		case "example.com/norace.uninstrumented":
			gotNR = &dec.Funcs[i]
		case "example.com/norace.instrumented":
			gotNormal = &dec.Funcs[i]
		}
	}
	if gotNR == nil || !gotNR.IsNoRace {
		t.Fatalf("decoded summary missing IsNoRace on uninstrumented: %+v", gotNR)
	}
	if gotNormal == nil || gotNormal.IsNoRace {
		t.Fatalf("decoded summary unexpectedly set IsNoRace on instrumented: %+v", gotNormal)
	}

	// PolicyNoRace changes FuncBodyHash and RawSummary.Digest, and survives ExportData codec.
	altSrc := `package p
func uninstrumented(x int) int { return x + 1 }
func instrumented(x int) int { return x + 1 }
`
	altPkg := buildFromSource(t, "example.com/norace", altSrc, nil, directive.ScopeUser, nil, nil)
	if goir.FuncBodyHash(fnNR) == goir.FuncBodyHash(altPkg.Func("example.com/norace.uninstrumented")) {
		t.Fatal("PolicyNoRace must affect FuncBodyHash")
	}
	if sum.Digest() == altPkg.Summary().Digest() {
		t.Fatal("IsNoRace must affect RawSummary.Digest")
	}
	expBytes, err := goir.EncodeExportedBodies(pkg, map[string]bool{
		"example.com/norace.uninstrumented": true,
		"example.com/norace.instrumented":   true,
	})
	if err != nil {
		t.Fatalf("EncodeExportedBodies: %v", err)
	}
	decPkg, err := goir.DecodeExportedBodies(expBytes)
	if err != nil {
		t.Fatalf("DecodeExportedBodies: %v", err)
	}
	if !decPkg.Func("example.com/norace.uninstrumented").IsNoRace() {
		t.Fatal("ExportData round-trip lost PolicyNoRace")
	}
	if decPkg.Func("example.com/norace.instrumented").IsNoRace() {
		t.Fatal("ExportData round-trip unexpectedly set PolicyNoRace")
	}

	// Stdlib syscall post-clone helpers get PolicyNoRace | PolicyNoLoopPreempt
	// strictly under ScopeStdPatch, never under ScopeUser.
	sysSrc := `package syscall

func forkAndExecInChild() {}
func forkAndExecInChild1() {}
func doCheckClonePidfd(pidfd *int32) (uintptr, int) { return 0, 0 }
func capToIndex(cap uintptr) uintptr { return cap >> 5 }
func capToMask(cap uintptr) uint32 { return 1 << uint(cap&31) }
func ordinarySyscallHelper(x int) int { return x + 1 }
`
	stdPkg := buildFromSource(t, "syscall", sysSrc, nil, directive.ScopeStdPatch, nil, nil)
	for _, name := range []string{"forkAndExecInChild", "forkAndExecInChild1", "doCheckClonePidfd", "capToIndex", "capToMask"} {
		fn := stdPkg.Func("syscall." + name)
		if !fn.IsNoRace() || !fn.SuppressLoopPreempt() {
			t.Fatalf("ScopeStdPatch syscall.%s must carry PolicyNoRace and PolicyNoLoopPreempt (noRace=%v noPreempt=%v)",
				name, fn.IsNoRace(), fn.SuppressLoopPreempt())
		}
	}
	if stdPkg.Func("syscall.ordinarySyscallHelper").IsNoRace() {
		t.Fatal("ScopeStdPatch syscall.ordinarySyscallHelper must NOT carry PolicyNoRace")
	}

	userPkg := buildFromSource(t, "syscall", sysSrc, nil, directive.ScopeUser, nil, nil)
	for _, name := range []string{"forkAndExecInChild", "forkAndExecInChild1", "doCheckClonePidfd", "capToIndex", "capToMask"} {
		if userPkg.Func("syscall." + name).IsNoRace() {
			t.Fatalf("ScopeUser syscall.%s must NOT be stamped with PolicyNoRace", name)
		}
	}
}
