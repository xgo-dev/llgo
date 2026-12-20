package coro

import (
	"github.com/xgo-dev/llgo/internal/coro/coloring"
	"github.com/xgo-dev/llvm"
)

func rewriteHalfColoredBody(paths coloring.Function, needsInit func(llvm.Value) bool) rewrittenBody {
	rewrites, _, hasFastReturn := analyzeMixedBlocks(paths, needsInit)
	body, _ := genMixedPaths(paths, rewrites)
	if !body.handle.IsNil() {
		body.hasFastReturn = hasFastReturn
		return body
	}
	// entry -> ordinary() -> panic.out: no park edge creates a frame,
	// but the exceptional exit still needs one to publish the panic marker.
	body.handle = rewriteBody(paths.Value)
	return body
}

// One logical variable may have a definition in each copy of a block.
type ssaVariable struct {
	typ    llvm.Type
	defs   map[llvm.BasicBlock][]ssaDefinition
	top    map[llvm.BasicBlock]llvm.Value
	placed []llvm.Value
}

type ssaDefinition struct {
	value llvm.Value
	pos   int
}

// rebuildSSA is the reconstruction driver from Algorithm 5.1.
//
//	L: %v = tick()    R: %v.first = tick()
//	              \  /
//	              join → done: use(%v)
//
// copies[%v] holds %v.first and any %v.in created at shared initialization.
func rebuildSSA(fn llvm.Value, copies map[llvm.Value][]llvm.Value) {
	if len(copies) == 0 {
		return
	}
	variables := make(map[llvm.Value]*ssaVariable, 2*len(copies))
	for def, alternatives := range copies {
		v := &ssaVariable{
			typ:  def.Type(),
			defs: make(map[llvm.BasicBlock][]ssaDefinition),
			top:  make(map[llvm.BasicBlock]llvm.Value),
		}
		variables[def] = v
		for _, alternative := range alternatives {
			variables[alternative] = v
		}
	}

	// L → join ← R: phi [%v, L], [%v, R] has two distinct operand positions.
	// Snapshot both before reconstruction inserts any PHIs.
	type operand struct {
		inst  llvm.Value
		index int
		pos   int
		v     *ssaVariable
	}
	var uses []operand
	preds := make(map[llvm.BasicBlock][]llvm.BasicBlock)
	lifetimeStart := llvm.LookupIntrinsicID("llvm.lifetime.start")
	lifetimeEnd := llvm.LookupIntrinsicID("llvm.lifetime.end")
	for _, bb := range fn.BasicBlocks() {
		pos := 0
		for inst := bb.FirstInstruction(); !inst.IsNil(); inst = llvm.NextInstruction(inst) {
			if v := variables[inst]; v != nil {
				v.defs[bb] = append(v.defs[bb], ssaDefinition{inst, pos})
			}
			for i := range inst.OperandsCount() {
				if v := variables[inst.Operand(i)]; v != nil {
					// entry: %x = alloca -> {A, B} -> init: %p = phi [%x, A], [undef, B]
					// memcpy may use %p, but lifetime.start/end must keep the alloca %x.
					if !inst.IsAIntrinsicInst().IsNil() {
						switch inst.CalledValue().IntrinsicID() {
						case lifetimeStart, lifetimeEnd:
							continue
						}
					}
					uses = append(uses, operand{inst, i, pos, v})
				}
			}
			pos++
		}
		term := bb.LastInstruction()
		for i := range term.SuccessorsCount() {
			succ := term.Successor(i)
			preds[succ] = append(preds[succ], bb)
		}
	}

	b := fn.Type().Context().NewBuilder()
	defer b.Dispose()
	for _, use := range uses {
		bb := use.inst.InstructionParent()
		var reaching llvm.Value
		if use.inst.InstructionOpcode() == llvm.PHI {
			// L → join: phi [%v, L] reads Bottom(L).
			bb = use.inst.IncomingBlock(use.index)
			if defs := use.v.defs[bb]; len(defs) != 0 {
				reaching = defs[len(defs)-1].value
			}
		} else {
			// L: def1 → use → def2. The use reads def1 even though Bottom(L) is def2.
			defs := use.v.defs[bb]
			for i := len(defs) - 1; i >= 0; i-- {
				if defs[i].pos < use.pos {
					reaching = defs[i].value
					break
				}
			}
		}
		if reaching.IsNil() {
			reaching = findDefFromTop(b, bb, preds, use.v)
		}
		use.inst.SetOperand(use.index, reaching)
	}

	// Fig. 5.2: C = phi [B, C] folds to B, then B = phi [A, B] folds to A.
	// After all uses are repaired, revisit every PHI placed for each variable.
	for def := range copies {
		placed := variables[def].placed
		for len(placed) > 0 {
			remaining := placed[:0]
			for _, phi := range placed {
				reaching := make([]llvm.Value, phi.IncomingCount())
				for i := range reaching {
					reaching[i] = phi.IncomingValue(i)
				}
				if replacement := phiNecessary(phi, reaching); replacement != phi {
					phi.ReplaceAllUsesWith(replacement)
					phi.EraseFromParentAsInstruction()
				} else {
					remaining = append(remaining, phi)
				}
			}
			if len(remaining) == len(placed) {
				break
			}
			placed = remaining
		}
	}
}

// findDefFromTop implements the search in §5.3 for one logical variable.
//
//	entry → H → body → H: cache Top(H) = %h before following the backedge.
//	If Bottom(entry) = %v and Bottom(body) = %h, Top(H) becomes %v.
func findDefFromTop(b llvm.Builder, bb llvm.BasicBlock, preds map[llvm.BasicBlock][]llvm.BasicBlock, variable *ssaVariable) llvm.Value {
	if top, ok := variable.top[bb]; ok {
		return top
	}
	// H → body → H: both Top(H) and Top(body) can cache %h.
	// LLVM rewrites instruction operands; update the Go cache entries as well.
	cachedAt := make(map[llvm.Value][]llvm.BasicBlock)
	replacePhi := func(phi, def llvm.Value) {
		phi.ReplaceAllUsesWith(def)
		for _, block := range cachedAt[phi] {
			variable.top[block] = def
		}
		if _, pending := cachedAt[def]; pending {
			cachedAt[def] = append(cachedAt[def], cachedAt[phi]...)
		}
		delete(cachedAt, phi)
		phi.EraseFromParentAsInstruction()
	}

	var search func(llvm.BasicBlock) llvm.Value
	search = func(block llvm.BasicBlock) llvm.Value {
		if top, ok := variable.top[block]; ok {
			return top
		}
		b.SetInsertPointBeforeInstrAndDbgRecords(block.FirstInstruction())
		phi := b.CreatePHI(variable.typ, "coro.merge")
		variable.top[block] = phi
		cachedAt[phi] = []llvm.BasicBlock{block}

		incoming := preds[block]
		reaching := make([]llvm.Value, len(incoming))
		for i, pred := range incoming {
			if defs := variable.defs[pred]; len(defs) != 0 {
				reaching[i] = defs[len(defs)-1].value
			} else {
				reaching[i] = search(pred)
			}
		}
		def := phiNecessary(phi, reaching)
		if def == phi {
			phi.AddIncoming(reaching, incoming)
			variable.placed = append(variable.placed, phi)
		} else {
			replacePhi(phi, def)
		}
		return def
	}
	return search(bb)
}

// H → body → H: phi [%x, entry], [self, body] reduces to %x.
func phiNecessary(phi llvm.Value, reaching []llvm.Value) llvm.Value {
	var other llvm.Value
	for _, def := range reaching {
		if def == phi {
			continue
		}
		if other.IsNil() {
			other = def
		} else if def != other {
			return phi
		}
	}
	if other.IsNil() {
		panic("SSA reconstruction: no reaching definition")
	}
	return other
}
