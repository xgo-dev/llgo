package llvmfmv

import (
	"fmt"

	"github.com/xgo-dev/llvm"
)

// Width authorizes register use. Only isa bits tested by this entry can fold
// the corresponding Go queries, even when a wider instruction set implies them.
type profile struct {
	width int
	isa   uint64
}

type localVersion struct {
	profile
	witness uint64 // any bit guaranteeing this implementation's register width
}

type functionPlan struct {
	fn       llvm.Value
	versions []localVersion // ascending priority, with the baseline implicit
	outline  bool           // a guarded family outside the common x86 levels
	adapt    bool           // at least one target signature is wider than the baseline body
}

func planVersions(a *wideABI, baseline string) error {
	mod := a.mod
	var functions []llvm.Value
	queries := map[llvm.Value]uint64{}
	candidates := map[llvm.Value]bool{}
	folds := baselineFolds{calls: map[llvm.Value][]llvm.Value{}, queries: map[llvm.Value]bool{}, views: map[llvm.Value]llvm.Value{}}
	defer func() {
		for _, v := range folds.views {
			v.EraseFromParentAsFunction()
		}
	}()
	for fn := mod.FirstFunction(); !fn.IsNil(); fn = llvm.NextFunction(fn) {
		functions = append(functions, fn)
		a.recordGuardedMethod(fn)
		name := checkedQuery(fn)
		bit := predicateBits[name]
		if bit == 0 {
			continue
		}
		guaranteed := guaranteedQuery(name, baseline)
		if guaranteed {
			folds.queries[fn] = true
		} else {
			queries[fn] = bit
		}
		for use := fn.FirstUse(); !use.IsNil(); use = use.NextUse() {
			c := use.User()
			if c.IsACallInst().IsNil() || c.CalledValue() != fn {
				continue
			}
			parent := c.InstructionParent().Parent()
			if guaranteed {
				folds.calls[parent] = append(folds.calls[parent], c)
			} else {
				candidates[parent] = true
			}
		}
	}

	var plans []functionPlan
	for _, fn := range functions {
		if fn.IsDeclaration() {
			continue
		}
		view := folds.view(fn)
		// Functions ineligible for FMV still have to honor a callee's register ABI.
		plan := functionPlan{fn: fn, adapt: true}
		// The caller imports a portable archsimd body for inlining. Only
		// the method's defining package owns its FMV entry and resolver.
		_, guardedMethod := a.guardedMethods[fn]
		inlineBody := guardedMethod && fn.Linkage() == llvm.AvailableExternallyLinkage
		if !inlineBody && supported(fn) {
			var contexts map[llvm.BasicBlock]uint64
			if candidates[fn] {
				contexts = blockGuards(view, queries)
			}
			plan = a.planFunction(fn, view, baseline, contexts)
		}
		if plan.adapt {
			calls := a.mismatchedCalls(view, baseline)
			plan.adapt = len(calls) != 0
			for _, call := range calls {
				if err := validateAdapterCall(call); err != nil {
					return fmt.Errorf("SIMD register call in %s: %w", fn.Name(), err)
				}
			}
		}
		if len(plan.versions) != 0 || plan.outline {
			if err := a.validateOutlines(view, queries, machineFeatures(fn, baseline)); err != nil {
				return err
			}
		} else if !plan.adapt {
			continue
		}
		plans = append(plans, plan)
		if len(plan.versions) == 0 {
			continue
		}
		// Every generated name uses a distinct suffix of this function.
		// Check the entire input before changing any public definition.
		names := []string{symbolPrefix + "guard_base", resolverSuffix, slotSuffix}
		for _, v := range plan.versions {
			names = append(names, v.suffix())
		}
		if err := checkVersionSymbols(mod, fn, names); err != nil {
			return err
		}
	}
	folds.commit()
	for _, fn := range functions {
		if fn.IntrinsicID() == 0 {
			if enabled := machineFeatures(fn, baseline); enabled != 0 && !fn.IsDeclaration() {
				a.lowerGuardedX86(fn, baseline, enabled)
			}
			a.applyRegisterABI(fn, baseline)
		}
	}
	if len(plans) != 0 {
		source := newSourceInfo(mod)
		for _, plan := range plans {
			plan.emit(a, source, queries, baseline)
		}
	}
	return nil
}

func (p functionPlan) emit(a *wideABI, source *sourceInfo, queries map[llvm.Value]uint64, baseline string) {
	finishBody := func(fn llvm.Value, enabled uint64) {
		if len(p.versions) != 0 || p.outline {
			a.outlineBody(fn, baseline, queries, enabled, p.outline)
		}
		if p.adapt {
			a.adaptCalls(fn, baseline)
		}
	}
	if len(p.versions) == 0 {
		finishBody(p.fn, machineFeatures(p.fn, baseline))
		return
	}
	clone := func(suffix string, cap profile) llvm.Value {
		v := cloneBody(p.fn, suffix, source)
		cap.attributes(v)

		if cap.isa != 0 {
			var fold []llvm.Value
			for bb := v.FirstBasicBlock(); !bb.IsNil(); bb = llvm.NextBasicBlock(bb) {
				for i := bb.FirstInstruction(); !i.IsNil(); i = llvm.NextInstruction(i) {
					if !i.IsACallInst().IsNil() && queries[i.CalledValue()]&cap.isa != 0 {
						fold = append(fold, i)
					}
				}
			}
			foldTrue(v, fold)
			a.lowerGuardedX86(v, baseline, cap.isa)
		}
		finishBody(v, machineFeatures(p.fn, baseline)|cap.isa)
		return v
	}
	plan := dispatchPlan{baseline: clone(symbolPrefix+"guard_base", profile{}), forwarding: a.abi.forwardingKind(p.fn)}
	for _, v := range p.versions {
		body := clone(v.suffix(), v.profile)
		bits := v.isa
		if bits&predicateBits[vpclmul512Query] != 0 {
			bits |= featurePCLMULQDQ
		}
		plan.choices = append(plan.choices, dispatchChoice{bits: bits, anyOf: v.witness, fn: body})
	}
	emitDispatch(a.mod, source, p.fn, plan)
}
