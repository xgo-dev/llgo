package llvm

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/internal/lir"
)

// emitModuleRetainedSymbols emits target metadata tables (Wasm coro owners,
// native debugger ABI record) and a single unified @llvm.used table retaining
// them alongside AttrUsed exported definitions across --gc-sections / -dead_strip.
func (e *emitter) emitModuleRetainedSymbols() {
	var used []string
	if sym := e.emitWasmCoroOwners(); sym != "" {
		used = append(used, sym)
	}
	if sym := e.emitNativeDebuggerABIRecord(); sym != "" {
		used = append(used, sym)
	}
	for _, fn := range e.cgu.Funcs {
		if fn != nil && fn.NumBlocks() > 0 && fn.Spec.HasAttr(lir.AttrUsed) {
			used = append(used, e.symDataPtrExpr(fn.Spec.Sym))
		}
	}
	if len(used) == 0 {
		return
	}
	e.out.WriteString("\n@llvm.used = appending global [")
	e.out.WriteString(strconv.Itoa(len(used)))
	e.out.WriteString(" x ptr] [")
	for i, expr := range used {
		if i > 0 {
			e.out.WriteString(", ")
		}
		e.out.WriteString("ptr ")
		e.out.WriteString(expr)
	}
	e.out.WriteString("], section \"llvm.metadata\"\n")
}

// emitWasmCoroOwners emits a link-concatenable Wasm custom section
// ("llgo.coro_owners") mapping renamed/companion resume symbols (e.g.
// main.F$c1$resume, main.F$c1$sb$resume, main.F$sb$resume) to their exact
// recorded OwnerSym so DWARF-free name-only Wasm PCLN extraction preserves
// authoritative Go function names without suffix guessing.
func (e *emitter) emitWasmCoroOwners() string {
	if !e.rt.isWasm {
		return ""
	}
	type pair struct{ sym, owner string }
	var pairs []pair
	for _, fn := range e.cgu.Funcs {
		if fn == nil || fn.NumBlocks() == 0 {
			continue
		}
		if fn.Spec.OwnerSym != "" && fn.Spec.OwnerSym != fn.Spec.Sym {
			pairs = append(pairs, pair{sym: fn.Spec.Sym, owner: fn.Spec.OwnerSym})
		}
	}
	if len(pairs) == 0 {
		return ""
	}
	slices.SortFunc(pairs, func(a, b pair) int {
		if a.sym < b.sym {
			return -1
		}
		if a.sym > b.sym {
			return 1
		}
		return strings.Compare(a.owner, b.owner)
	})
	var payload []byte
	for _, p := range pairs {
		payload = append(payload, p.sym...)
		payload = append(payload, 0)
		payload = append(payload, p.owner...)
		payload = append(payload, 0)
	}
	e.out.WriteByte('\n')
	fmt.Fprintf(&e.out, "@__llgo_coro_owners = private constant [%d x i8] c\"", len(payload))
	for _, b := range payload {
		if b >= 0x20 && b <= 0x7e && b != '"' && b != '\\' {
			e.out.WriteByte(b)
		} else {
			fmt.Fprintf(&e.out, "\\%02X", b)
		}
	}
	e.out.WriteString("\", section \"llgo.coro_owners\", align 1\n")
	return "@__llgo_coro_owners"
}
