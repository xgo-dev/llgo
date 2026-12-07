package coro

import "github.com/xgo-dev/llvm"

type parkPass struct {
	mod   llvm.Module
	exits []bodyExit
}

func (p parkPass) runPass() {
	park := p.mod.NamedFunction("llgo.park")
	if park.IsNil() || len(p.exits) == 0 {
		return
	}

	ctx := p.mod.Context()
	b := ctx.NewBuilder()
	defer b.Dispose()
	suspend := p.mod.IntrinsicDeclaration(llvm.LookupIntrinsicID("llvm.coro.suspend"), nil)
	none := llvm.ConstNull(ctx.TokenType())
	no := llvm.ConstNull(ctx.Int1Type())
	resumed := llvm.ConstNull(ctx.Int8Type())

	for _, exit := range p.exits {
		var sites []llvm.Value
		for block := exit.block.Parent().FirstBasicBlock(); !block.IsNil(); block = llvm.NextBasicBlock(block) {
			for inst := block.FirstInstruction(); !inst.IsNil(); inst = llvm.NextInstruction(inst) {
				if inst.InstructionOpcode() == llvm.Call && inst.CalledValue() == park {
					sites = append(sites, inst)
				}
			}
		}
		// Before: L: prepare → llgo.park → use(%v)
		// After:  coro.park: prepare → coro.suspend ─┬─ 0       → L: use(%v)
		//                                           └─ default → coro.end
		for _, site := range sites {
			resume := site.InstructionParent()
			block := splitBeforePark(b, site)
			b.SetInsertPointAtEnd(block)
			state := b.CreateCall(suspend.GlobalValueType(), suspend, []llvm.Value{none, no}, "")
			sw := b.CreateSwitch(state, exit.block, 1)
			sw.AddCase(resumed, resume)
			site.EraseFromParentAsInstruction()
			if !exit.result.IsNil() {
				exit.result.AddIncoming([]llvm.Value{llvm.ConstNull(exit.result.Type())}, []llvm.BasicBlock{block})
			}
		}
	}
}

// splitBeforePark keeps the original terminator in L so H's PHI still
// reads %next from L when execution resumes:
//
//	before: H → L: prepare, park, %next = step() → H
//	after:  H → coro.park: prepare, suspend → (resume) L: %next = step() → H
//	both:   H: %i = phi [0, entry], [%next, L]
func splitBeforePark(b llvm.Builder, park llvm.Value) llvm.BasicBlock {
	resume := park.InstructionParent()
	before := park.Type().Context().InsertBasicBlock(resume, "coro.park")
	b.SetInsertPointAtEnd(before)
	for inst := resume.FirstInstruction(); inst != park; inst = resume.FirstInstruction() {
		name := inst.Name()
		inst.RemoveFromParentAsInstruction()
		b.InsertWithName(inst, name)
	}
	// Redirect entries (including blockaddress) to the prefix. Detaching the
	// terminator keeps RAUW from also renaming its successors' PHI inputs.
	term := resume.LastInstruction()
	name := term.Name()
	term.RemoveFromParentAsInstruction()
	resume.AsValue().ReplaceAllUsesWith(before.AsValue())
	b.SetInsertPointAtEnd(resume)
	b.InsertWithName(term, name)
	return before
}
