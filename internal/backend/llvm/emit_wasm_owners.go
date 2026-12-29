package llvm

import (
	"fmt"
	"slices"
	"strings"
)

// emitWasmCoroOwners emits a link-concatenable Wasm custom section
// ("llgo.coro_owners") mapping renamed/companion resume symbols (e.g.
// main.F$c1$resume, main.F$c1$sb$resume, main.F$sb$resume) to their exact
// recorded OwnerSym so DWARF-free name-only Wasm PCLN extraction preserves
// authoritative Go function names without suffix guessing.
func (e *emitter) emitWasmCoroOwners() {
	if !e.rt.isWasm {
		return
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
		return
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
	e.out.WriteString("@llvm.used = appending global [1 x ptr] [ptr @__llgo_coro_owners], section \"llvm.metadata\"\n")
}
