package goir_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
)

func TestSummaryDeclNoPanicContracts(t *testing.T) {
	buildDeclPkg := func(pkgPath string, wordSize, addrSize int64, syms []string) *goir.RawSummary {
		p := goir.NewPackage(pkgPath, wordSize, addrSize)
		sig := p.AddFuncType(nil, nil, directive.CallConvGo, false)
		for _, sym := range syms {
			p.AddFunc(p.NewFuncBuilder(sym, sig))
		}
		p.Freeze()
		return goir.ComputeSummary(p)
	}

	atomic32AndPtr := []string{
		"sync/atomic.LoadInt32",
		"sync/atomic.LoadUint32",
		"sync/atomic.StoreInt32",
		"sync/atomic.StoreUint32",
		"sync/atomic.AddInt32",
		"sync/atomic.AddUint32",
		"sync/atomic.SwapInt32",
		"sync/atomic.SwapUint32",
		"sync/atomic.CompareAndSwapInt32",
		"sync/atomic.CompareAndSwapUint32",
		"sync/atomic.LoadUintptr",
		"sync/atomic.StoreUintptr",
		"sync/atomic.AddUintptr",
		"sync/atomic.SwapUintptr",
		"sync/atomic.CompareAndSwapUintptr",
		"internal/runtime/atomic.Load",
		"internal/runtime/atomic.LoadAcq",
		"internal/runtime/atomic.Store",
		"internal/runtime/atomic.StoreRel",
		"internal/runtime/atomic.Xadd",
		"internal/runtime/atomic.Xchg",
		"internal/runtime/atomic.Cas",
		"internal/runtime/atomic.CasRel",
		"internal/runtime/atomic.Loaduintptr",
		"internal/runtime/atomic.LoadAcquintptr",
		"internal/runtime/atomic.Storeuintptr",
		"internal/runtime/atomic.StoreReluintptr",
		"internal/runtime/atomic.Xadduintptr",
		"internal/runtime/atomic.Xchguintptr",
		"internal/runtime/atomic.Casuintptr",
	}
	atomic64 := []string{
		"sync/atomic.LoadInt64",
		"sync/atomic.LoadUint64",
		"sync/atomic.StoreInt64",
		"sync/atomic.StoreUint64",
		"sync/atomic.AddInt64",
		"sync/atomic.AddUint64",
		"sync/atomic.SwapInt64",
		"sync/atomic.SwapUint64",
		"sync/atomic.CompareAndSwapInt64",
		"sync/atomic.CompareAndSwapUint64",
		"internal/runtime/atomic.Load64",
		"internal/runtime/atomic.LoadAcq64",
		"internal/runtime/atomic.Store64",
		"internal/runtime/atomic.StoreRel64",
		"internal/runtime/atomic.Xadd64",
		"internal/runtime/atomic.Xchg64",
		"internal/runtime/atomic.Cas64",
	}
	otherNoPanic := []string{
		"runtime.printstring",
		"runtime.printint",
		"runtime.memequal8",
		"internal/bytealg.Equal",
		"internal/bytealg.Compare",
		"internal/runtime/maps.memHash64AES",
		"runtime.linuxSigreturnPtr",
	}
	allSyms := append(append(append([]string(nil), atomic32AndPtr...), atomic64...), otherNoPanic...)
	allSyms = append(allSyms, "example.com/ext.UnknownAsm")

	// On 64-bit targets, all hardware atomics (32/64/uintptr) and audited/readonly decls are !LocalMayPanic.
	sum64 := buildDeclPkg("sync/atomic", 8, 8, allSyms)
	for _, sym := range append(append(append([]string(nil), atomic32AndPtr...), atomic64...), otherNoPanic...) {
		fs, ok := sum64.Func(sym)
		if !ok || !fs.IsDecl {
			t.Fatalf("64-bit: missing decl summary for %s", sym)
		}
		if fs.LocalMayPanic {
			t.Errorf("64-bit: %s must have LocalMayPanic=false, got true", sym)
		}
	}
	if fs, _ := sum64.Func("example.com/ext.UnknownAsm"); !fs.LocalMayPanic {
		t.Error("64-bit: unknown bodyless decl must remain LocalMayPanic=true")
	}

	// On 32-bit targets, 32-bit/uintptr atomics stay !LocalMayPanic while 64-bit atomics
	// stay LocalMayPanic=true so alignment-check panicUnaligned paths remain unwindable.
	sum32 := buildDeclPkg("sync/atomic", 4, 4, allSyms)
	for _, sym := range atomic32AndPtr {
		if fs, _ := sum32.Func(sym); fs.LocalMayPanic {
			t.Errorf("32-bit: %s must have LocalMayPanic=false, got true", sym)
		}
	}
	for _, sym := range atomic64 {
		if fs, _ := sum32.Func(sym); !fs.LocalMayPanic {
			t.Errorf("32-bit: 64-bit atomic %s must retain LocalMayPanic=true for alignment panic safety", sym)
		}
	}
}
