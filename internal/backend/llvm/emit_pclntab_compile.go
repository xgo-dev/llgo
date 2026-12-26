package llvm

import (
	"fmt"
	"strings"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/lir"
)

// compileObjectWithPCLN compiles irText to a native object in a single direct
// clang/-cc1 invocation (identical to the non-PCLN fast path), extracts exact
// post-optimization PC-to-line and inline-frame metadata from the resulting
// object's DWARF sections in memory, strips DWARF sections when !opts.DebugInfo,
// and appends compact dead-strippable .llgo_pcln sections directly in pure Go.
//
// When !opts.DebugInfo, CompileCGU supplies irText emitted with LineTablesOnly
// !dbg metadata so LLVM preserves exact post-optimization line and inline-site
// mappings through codegen; patchObjectWithPCLN harvests those DWARF tables
// from the single-pass object and strips them before returning the final .o.
func (b *Backend) compileObjectWithPCLN(irText string, cgu *lir.CGU, rt resolvedTarget, opts backend.Options) ([]byte, error) {
	obj, _, err := b.compileWithClang(irText, rt, backend.Options{
		Target:     opts.Target,
		OptLevel:   opts.OptLevel,
		EmitObject: true,
		DebugInfo:  opts.DebugInfo,
		Race:       opts.Race,
		ASan:       opts.ASan,
		LLVMPGO:    opts.LLVMPGO,
	})
	if err != nil {
		return nil, err
	}
	return patchObjectWithPCLN(obj, rt, cgu, !opts.DebugInfo)
}

func patchObjectWithPCLN(rawObj []byte, rt resolvedTarget, cgu *lir.CGU, stripDWARF bool) ([]byte, error) {
	funcs, err := extractPCLNFromBytes(rawObj, rt, cgu)
	if err != nil {
		return nil, err
	}
	if len(funcs) == 0 && !stripDWARF {
		return rawObj, nil
	}
	switch {
	case rt.isMachO:
		return patchMachO64PCLN(rawObj, funcs, stripDWARF)
	case rt.isELF:
		writablePCLN := !strings.EqualFold(strings.TrimSpace(rt.relocModel), "static")
		return patchELFPCLN(rawObj, funcs, stripDWARF, writablePCLN)
	case rt.isCOFF:
		return patchCOFFPCLN(rawObj, funcs, stripDWARF)
	default:
		return rawObj, fmt.Errorf("pclntab: unsupported target object format %q", rt.triple)
	}
}
