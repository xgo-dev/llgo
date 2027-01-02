package llvm

import (
	"fmt"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/internal/lir"
)

// noRaceMemInlineLimit caps straight-line llvm.memset.inline / llvm.memcpy.inline
// expansion inside //go:norace functions under -race so stack struct/array
// zeroing stays inline without bloating huge constant transfers.
const noRaceMemInlineLimit = 4096

type noRaceMemHelper struct {
	kind     string // "memset", "memcpy", "memmove"
	lenTy    string // e.g. "i64", "i32"
	lenSuf   string // e.g. "i64", "i32"
	volatile bool
}

func (e *emitter) emitMemTransfer(fs *funcState, v *lir.Value, name string) error {
	fn := fs.fn
	nArgs := fn.NumValueArgs(v.ID)
	if nArgs < 3 || nArgs > 4 {
		return fmt.Errorf("llvm: %s %s %s requires 3 or 4 args, got %d", fn.Spec.Sym, v, name, nArgs)
	}
	dstID := fn.ValueArg(v.ID, 0)
	srcID := fn.ValueArg(v.ID, 1)
	nID := fn.ValueArg(v.ID, 2)
	nTyID := fn.ValTypeID(nID)
	lenTy, err := e.llvmType(nTyID)
	if err != nil {
		return err
	}
	lenSuf, err := e.intrinsicTypeSuffix(nTyID)
	if err != nil {
		return err
	}
	volStr := "false"
	if nArgs == 4 {
		volStr = e.valExprString(fs, fn.ValueArg(v.ID, 3))
	} else if v.Flags&FlagVolatile != 0 {
		volStr = "true"
	}

	align := validOptionalAlign(v.AuxInt, DecodeAlignFlag(v.Flags))
	if e.isNoRaceMemSafe(fs) {
		e.emitNoRaceMemTransfer(fs, name, dstID, srcID, nID, lenTy, lenSuf, volStr, align)
		return nil
	}
	sym := "llvm." + name + ".p0.p0." + lenSuf
	e.registerIntrinsic(sym, "void", []string{"ptr", "ptr", lenTy, "i1"}, []bool{false, false, false, true})
	e.out.WriteString("  call void ")
	e.writeQuoteSym(sym)
	e.out.WriteString("(ptr ")
	if align > 0 {
		e.out.WriteString("align ")
		e.out.WriteInt(align)
		e.out.WriteByte(' ')
	}
	e.writeVal(fs, dstID)
	e.out.WriteString(", ptr ")
	if align > 0 {
		e.out.WriteString("align ")
		e.out.WriteInt(align)
		e.out.WriteByte(' ')
	}
	e.writeVal(fs, srcID)
	e.out.WriteString(", ")
	e.out.WriteString(lenTy)
	e.out.WriteByte(' ')
	e.writeVal(fs, nID)
	e.out.WriteString(", i1 ")
	e.out.WriteString(volStr)
	e.out.WriteString(")\n")
	return nil
}

func (e *emitter) emitMemset(fs *funcState, v *lir.Value) error {
	fn := fs.fn
	nArgs := fn.NumValueArgs(v.ID)
	if nArgs < 3 || nArgs > 4 {
		return fmt.Errorf("llvm: %s %s OpMemset requires 3 or 4 args, got %d", fn.Spec.Sym, v, nArgs)
	}
	dstID := fn.ValueArg(v.ID, 0)
	valID := fn.ValueArg(v.ID, 1)
	nID := fn.ValueArg(v.ID, 2)
	valTy, err := e.llvmType(fn.ValTypeID(valID))
	if err != nil {
		return err
	}
	nTyID := fn.ValTypeID(nID)
	lenTy, err := e.llvmType(nTyID)
	if err != nil {
		return err
	}
	lenSuf, err := e.intrinsicTypeSuffix(nTyID)
	if err != nil {
		return err
	}
	volStr := "false"
	if nArgs == 4 {
		volStr = e.valExprString(fs, fn.ValueArg(v.ID, 3))
	} else if v.Flags&FlagVolatile != 0 {
		volStr = "true"
	}

	align := validOptionalAlign(v.AuxInt, DecodeAlignFlag(v.Flags))
	if e.isNoRaceMemSafe(fs) {
		e.emitNoRaceMemset(fs, dstID, valID, nID, valTy, lenTy, lenSuf, volStr, align)
		return nil
	}
	sym := "llvm.memset.p0." + lenSuf
	e.registerIntrinsic(sym, "void", []string{"ptr", valTy, lenTy, "i1"}, []bool{false, false, false, true})
	e.out.WriteString("  call void ")
	e.writeQuoteSym(sym)
	e.out.WriteString("(ptr ")
	if align > 0 {
		e.out.WriteString("align ")
		e.out.WriteInt(align)
		e.out.WriteByte(' ')
	}
	e.writeVal(fs, dstID)
	e.out.WriteString(", ")
	e.out.WriteString(valTy)
	e.out.WriteByte(' ')
	e.writeVal(fs, valID)
	e.out.WriteString(", ")
	e.out.WriteString(lenTy)
	e.out.WriteByte(' ')
	e.writeVal(fs, nID)
	e.out.WriteString(", i1 ")
	e.out.WriteString(volStr)
	e.out.WriteString(")\n")
	return nil
}

func (e *emitter) isNoRaceMemSafe(fs *funcState) bool {
	return e.opts.Race && fs != nil && fs.fn != nil && fs.fn.Spec.HasAttr(lir.AttrNoRace)
}

func (e *emitter) registerNoRaceMemHelper(kind, lenTy, lenSuf string, volatile bool) string {
	sym := "__llgo_norace_" + kind + "_" + lenSuf
	if volatile {
		sym += "_vol"
	}
	if e.noRaceMemHelpers == nil {
		e.noRaceMemHelpers = make(map[string]noRaceMemHelper)
	}
	if _, exists := e.noRaceMemHelpers[sym]; !exists {
		e.noRaceMemHelpers[sym] = noRaceMemHelper{
			kind:     kind,
			lenTy:    lenTy,
			lenSuf:   lenSuf,
			volatile: volatile,
		}
	}
	return sym
}

// emitNoRaceMemset emits a guaranteed-non-libc memset for //go:norace functions
// under -race. Constant-size transfers use llvm.memset.inline with isvolatile=true
// because LLVM's MemCpyOpt merges adjacent non-volatile llvm.memset.inline calls
// (or llvm.memset.inline + store zeroinitializer) into plain llvm.memset, which
// SelectionDAG lowers to a libc memset call (libtsan's __interceptor_memset)
// even with disable_sanitizer_instrumentation and "no-builtin-memset".
func (e *emitter) emitNoRaceMemset(fs *funcState, dstID, valID, nID lir.ValueID, valTy, lenTy, lenSuf, volStr string, align int64) {
	fn := fs.fn
	if fn.ValOp(nID) == lir.OpConstInt && fn.ValAuxInt(nID) >= 0 && fn.ValAuxInt(nID) <= noRaceMemInlineLimit {
		sym := fmt.Sprintf("llvm.memset.inline.p0.%s", lenSuf)
		e.registerIntrinsic(sym, "void", []string{"ptr", valTy, lenTy, "i1"}, []bool{false, false, true, true})
		e.out.WriteString("  call void ")
		e.writeQuoteSym(sym)
		e.out.WriteString("(ptr ")
		if align > 0 {
			e.out.WriteString("align ")
			e.out.WriteInt(align)
			e.out.WriteByte(' ')
		}
		e.writeVal(fs, dstID)
		e.out.WriteString(", ")
		e.out.WriteString(valTy)
		e.out.WriteByte(' ')
		e.writeVal(fs, valID)
		e.out.WriteString(", ")
		e.out.WriteString(lenTy)
		e.out.WriteByte(' ')
		e.out.WriteInt(fn.ValAuxInt(nID))
		e.out.WriteString(", i1 true)\n")
		return
	}
	sym := e.registerNoRaceMemHelper("memset", lenTy, lenSuf, volStr == "true")
	e.out.WriteString("  call void ")
	e.writeQuoteSym(sym)
	e.out.WriteString("(ptr ")
	e.writeVal(fs, dstID)
	e.out.WriteString(", ")
	e.out.WriteString(valTy)
	e.out.WriteByte(' ')
	e.writeVal(fs, valID)
	e.out.WriteString(", ")
	e.out.WriteString(lenTy)
	e.out.WriteByte(' ')
	e.writeVal(fs, nID)
	e.out.WriteString(")\n")
}

// emitNoRaceMemTransfer emits a guaranteed-non-libc memcpy/memmove for
// //go:norace functions under -race. Constant-size memcpy uses
// llvm.memcpy.inline with isvolatile=true so MemCpyOpt cannot downgrade it to
// plain llvm.memcpy (which SelectionDAG lowers to libtsan's __interceptor_memcpy).
func (e *emitter) emitNoRaceMemTransfer(fs *funcState, name string, dstID, srcID, nID lir.ValueID, lenTy, lenSuf, volStr string, align int64) {
	fn := fs.fn
	if name == "memcpy" && fn.ValOp(nID) == lir.OpConstInt && fn.ValAuxInt(nID) >= 0 && fn.ValAuxInt(nID) <= noRaceMemInlineLimit {
		sym := fmt.Sprintf("llvm.memcpy.inline.p0.p0.%s", lenSuf)
		e.registerIntrinsic(sym, "void", []string{"ptr", "ptr", lenTy, "i1"}, []bool{false, false, true, true})
		e.out.WriteString("  call void ")
		e.writeQuoteSym(sym)
		e.out.WriteString("(ptr ")
		if align > 0 {
			e.out.WriteString("align ")
			e.out.WriteInt(align)
			e.out.WriteByte(' ')
		}
		e.writeVal(fs, dstID)
		e.out.WriteString(", ptr ")
		if align > 0 {
			e.out.WriteString("align ")
			e.out.WriteInt(align)
			e.out.WriteByte(' ')
		}
		e.writeVal(fs, srcID)
		e.out.WriteString(", ")
		e.out.WriteString(lenTy)
		e.out.WriteByte(' ')
		e.out.WriteInt(fn.ValAuxInt(nID))
		e.out.WriteString(", i1 true)\n")
		return
	}
	sym := e.registerNoRaceMemHelper(name, lenTy, lenSuf, volStr == "true")
	e.out.WriteString("  call void ")
	e.writeQuoteSym(sym)
	e.out.WriteString("(ptr ")
	e.writeVal(fs, dstID)
	e.out.WriteString(", ptr ")
	e.writeVal(fs, srcID)
	e.out.WriteString(", ")
	e.out.WriteString(lenTy)
	e.out.WriteByte(' ')
	e.writeVal(fs, nID)
	e.out.WriteString(")\n")
}

func (e *emitter) emitNoRaceMemHelpers() {
	if len(e.noRaceMemHelpers) == 0 {
		return
	}
	attrs := []string{"noinline", "nounwind"}
	if e.opts.Target != nil && (e.opts.Target.IsWindows() || e.opts.Target.UsesDwarfEH()) {
		attrs = append(attrs, "uwtable(sync)")
	}
	attrs = append(attrs,
		"disable_sanitizer_instrumentation",
		`"no-builtin-memset"`,
		`"no-builtin-memcpy"`,
		`"no-builtin-memmove"`,
		`"no-builtin-bzero"`,
	)
	attrID := e.internRawAttrGroup(strings.Join(attrs, " "))

	syms := make([]string, 0, len(e.noRaceMemHelpers))
	for sym := range e.noRaceMemHelpers {
		syms = append(syms, sym)
	}
	slices.Sort(syms)

	for _, sym := range syms {
		h := e.noRaceMemHelpers[sym]
		vol := ""
		if h.volatile {
			vol = "volatile "
		}
		e.out.WriteByte('\n')
		switch h.kind {
		case "memset":
			fmt.Fprintf(&e.out, "define internal void %s(ptr %%dst, i8 %%val, %s %%n) #%d {\n", quoteSym(sym), h.lenTy, attrID)
			fmt.Fprintf(&e.out, "entry:\n  %%empty = icmp eq %s %%n, 0\n  br i1 %%empty, label %%done, label %%loop\n", h.lenTy)
			fmt.Fprintf(&e.out, "loop:\n  %%i = phi %s [ 0, %%entry ], [ %%next, %%loop ]\n", h.lenTy)
			fmt.Fprintf(&e.out, "  %%p = getelementptr inbounds i8, ptr %%dst, %s %%i\n", h.lenTy)
			fmt.Fprintf(&e.out, "  store %si8 %%val, ptr %%p, align 1\n", vol)
			fmt.Fprintf(&e.out, "  %%next = add nuw %s %%i, 1\n  %%cond = icmp ult %s %%next, %%n\n  br i1 %%cond, label %%loop, label %%done\n", h.lenTy, h.lenTy)
			e.out.WriteString("done:\n  ret void\n}\n")
		case "memcpy":
			fmt.Fprintf(&e.out, "define internal void %s(ptr %%dst, ptr %%src, %s %%n) #%d {\n", quoteSym(sym), h.lenTy, attrID)
			fmt.Fprintf(&e.out, "entry:\n  %%empty = icmp eq %s %%n, 0\n  br i1 %%empty, label %%done, label %%loop\n", h.lenTy)
			fmt.Fprintf(&e.out, "loop:\n  %%i = phi %s [ 0, %%entry ], [ %%next, %%loop ]\n", h.lenTy)
			fmt.Fprintf(&e.out, "  %%sp = getelementptr inbounds i8, ptr %%src, %s %%i\n", h.lenTy)
			fmt.Fprintf(&e.out, "  %%b = load %si8, ptr %%sp, align 1\n", vol)
			fmt.Fprintf(&e.out, "  %%dp = getelementptr inbounds i8, ptr %%dst, %s %%i\n", h.lenTy)
			fmt.Fprintf(&e.out, "  store %si8 %%b, ptr %%dp, align 1\n", vol)
			fmt.Fprintf(&e.out, "  %%next = add nuw %s %%i, 1\n  %%cond = icmp ult %s %%next, %%n\n  br i1 %%cond, label %%loop, label %%done\n", h.lenTy, h.lenTy)
			e.out.WriteString("done:\n  ret void\n}\n")
		case "memmove":
			fmt.Fprintf(&e.out, "define internal void %s(ptr %%dst, ptr %%src, %s %%n) #%d {\n", quoteSym(sym), h.lenTy, attrID)
			fmt.Fprintf(&e.out, "entry:\n  %%empty = icmp eq %s %%n, 0\n  %%same = icmp eq ptr %%dst, %%src\n  %%skip = or i1 %%empty, %%same\n  br i1 %%skip, label %%done, label %%check\n", h.lenTy)
			e.out.WriteString("check:\n  %fwd = icmp ult ptr %dst, %src\n  br i1 %fwd, label %fwd_loop, label %bwd_loop\n")
			fmt.Fprintf(&e.out, "fwd_loop:\n  %%fi = phi %s [ 0, %%check ], [ %%fnext, %%fwd_loop ]\n", h.lenTy)
			fmt.Fprintf(&e.out, "  %%fsp = getelementptr inbounds i8, ptr %%src, %s %%fi\n", h.lenTy)
			fmt.Fprintf(&e.out, "  %%fb = load %si8, ptr %%fsp, align 1\n", vol)
			fmt.Fprintf(&e.out, "  %%fdp = getelementptr inbounds i8, ptr %%dst, %s %%fi\n", h.lenTy)
			fmt.Fprintf(&e.out, "  store %si8 %%fb, ptr %%fdp, align 1\n", vol)
			fmt.Fprintf(&e.out, "  %%fnext = add nuw %s %%fi, 1\n  %%fcond = icmp ult %s %%fnext, %%n\n  br i1 %%fcond, label %%fwd_loop, label %%done\n", h.lenTy, h.lenTy)
			fmt.Fprintf(&e.out, "bwd_loop:\n  %%bi = phi %s [ %%n, %%check ], [ %%bprev, %%bwd_loop ]\n", h.lenTy)
			fmt.Fprintf(&e.out, "  %%bprev = sub nuw %s %%bi, 1\n", h.lenTy)
			fmt.Fprintf(&e.out, "  %%bsp = getelementptr inbounds i8, ptr %%src, %s %%bprev\n", h.lenTy)
			fmt.Fprintf(&e.out, "  %%bb = load %si8, ptr %%bsp, align 1\n", vol)
			fmt.Fprintf(&e.out, "  %%bdp = getelementptr inbounds i8, ptr %%dst, %s %%bprev\n", h.lenTy)
			fmt.Fprintf(&e.out, "  store %si8 %%bb, ptr %%bdp, align 1\n", vol)
			fmt.Fprintf(&e.out, "  %%bcond = icmp ne %s %%bprev, 0\n  br i1 %%bcond, label %%bwd_loop, label %%done\n", h.lenTy)
			e.out.WriteString("done:\n  ret void\n}\n")
		}
	}
}
