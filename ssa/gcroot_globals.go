package ssa

import (
	"go/types"
)

// WasmGCNoScanSection holds static storage that cannot contain Go heap roots.
// wasm-ld supplies its __start_/__stop_ boundaries to the linear collector.
const WasmGCNoScanSection = "llgo_gc_noscan"

const (
	darwinHGCNoPtrDataSection = "__DATA,__hgc_noptr"
	darwinHGCNoPtrBSSSection  = "__DATA,__hgc_noptrbss,zerofill"
	elfHGCNoPtrDataSection    = ".data.hgc_noptr"
	elfHGCNoPtrBSSSection     = ".bss.hgc_noptr"
)

func (g Global) excludePointerFreeGlobal() {
	prog := g.prog
	if g.impl.IsThreadLocal() || g.impl.IsGlobalConstant() {
		return
	}
	typ := prog.Elem(g.Type).raw.Type
	if typ == nil {
		return
	}
	if _, tuple := typ.(*types.Tuple); tuple {
		return
	}
	if prog.GCRootsEnabled() && prog.Target().GOARCH == "wasm" {
		if g.impl.Section() != "" || g.impl.Initializer().IsNull() {
			return
		}
		// Use the Go type before storage lowering: a Memory32 Go pointer may
		// occupy an i64 slot, so the final LLVM storage type is insufficient.
		if !prog.abi.HasPointers(typ) {
			g.impl.SetSection(WasmGCNoScanSection)
		}
		return
	}
	if !prog.WriteBarrierEnabled() {
		return
	}
	sec := g.impl.Section()
	if sec != "" && sec != darwinHGCNoPtrDataSection && sec != darwinHGCNoPtrBSSSection &&
		sec != elfHGCNoPtrDataSection && sec != elfHGCNoPtrBSSSection {
		return
	}
	if prog.abi.HasPointers(typ) {
		return
	}
	isZero := g.impl.Initializer().IsNull()
	switch prog.Target().effectiveGOOS() {
	case "darwin", "ios":
		if isZero {
			g.impl.SetSection(darwinHGCNoPtrBSSSection)
		} else {
			g.impl.SetSection(darwinHGCNoPtrDataSection)
		}
	case "linux":
		if isZero {
			g.impl.SetSection(elfHGCNoPtrBSSSection)
		} else {
			g.impl.SetSection(elfHGCNoPtrDataSection)
		}
	}
}
