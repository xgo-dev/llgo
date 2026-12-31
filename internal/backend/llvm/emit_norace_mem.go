package llvm

import (
	"fmt"
	"slices"
	"strconv"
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

func (e *emitter) emitNoRaceMemset(fs *funcState, dst, val, n *lir.Value, valTy, lenTy, lenSuf, volStr string, align int64) {
	if n.Op == lir.OpConstInt && n.AuxInt >= 0 && n.AuxInt <= noRaceMemInlineLimit {
		sym := fmt.Sprintf("llvm.memset.inline.p0.%s", lenSuf)
		e.registerIntrinsic(sym, "void", []string{"ptr", valTy, lenTy, "i1"}, []bool{false, false, true, true})
		e.out.WriteString("  call void ")
		e.out.WriteString(quoteSym(sym))
		e.out.WriteString("(ptr ")
		if align > 0 {
			e.out.WriteString("align ")
			e.out.WriteString(strconv.FormatInt(align, 10))
			e.out.WriteByte(' ')
		}
		e.out.WriteString(fs.valExpr[int(dst.ID)])
		e.out.WriteString(", ")
		e.out.WriteString(valTy)
		e.out.WriteByte(' ')
		e.out.WriteString(fs.valExpr[int(val.ID)])
		e.out.WriteString(", ")
		e.out.WriteString(lenTy)
		e.out.WriteByte(' ')
		e.out.WriteString(strconv.FormatInt(n.AuxInt, 10))
		e.out.WriteString(", i1 ")
		e.out.WriteString(volStr)
		e.out.WriteString(")\n")
		return
	}
	sym := e.registerNoRaceMemHelper("memset", lenTy, lenSuf, volStr == "true")
	e.out.WriteString("  call void ")
	e.out.WriteString(quoteSym(sym))
	e.out.WriteString("(ptr ")
	e.out.WriteString(fs.valExpr[int(dst.ID)])
	e.out.WriteString(", ")
	e.out.WriteString(valTy)
	e.out.WriteByte(' ')
	e.out.WriteString(fs.valExpr[int(val.ID)])
	e.out.WriteString(", ")
	e.out.WriteString(lenTy)
	e.out.WriteByte(' ')
	e.out.WriteString(fs.valExpr[int(n.ID)])
	e.out.WriteString(")\n")
}

func (e *emitter) emitNoRaceMemTransfer(fs *funcState, name string, dst, src, n *lir.Value, lenTy, lenSuf, volStr string, align int64) {
	if name == "memcpy" && n.Op == lir.OpConstInt && n.AuxInt >= 0 && n.AuxInt <= noRaceMemInlineLimit {
		sym := fmt.Sprintf("llvm.memcpy.inline.p0.p0.%s", lenSuf)
		e.registerIntrinsic(sym, "void", []string{"ptr", "ptr", lenTy, "i1"}, []bool{false, false, true, true})
		e.out.WriteString("  call void ")
		e.out.WriteString(quoteSym(sym))
		e.out.WriteString("(ptr ")
		if align > 0 {
			e.out.WriteString("align ")
			e.out.WriteString(strconv.FormatInt(align, 10))
			e.out.WriteByte(' ')
		}
		e.out.WriteString(fs.valExpr[int(dst.ID)])
		e.out.WriteString(", ptr ")
		if align > 0 {
			e.out.WriteString("align ")
			e.out.WriteString(strconv.FormatInt(align, 10))
			e.out.WriteByte(' ')
		}
		e.out.WriteString(fs.valExpr[int(src.ID)])
		e.out.WriteString(", ")
		e.out.WriteString(lenTy)
		e.out.WriteByte(' ')
		e.out.WriteString(strconv.FormatInt(n.AuxInt, 10))
		e.out.WriteString(", i1 ")
		e.out.WriteString(volStr)
		e.out.WriteString(")\n")
		return
	}
	sym := e.registerNoRaceMemHelper(name, lenTy, lenSuf, volStr == "true")
	e.out.WriteString("  call void ")
	e.out.WriteString(quoteSym(sym))
	e.out.WriteString("(ptr ")
	e.out.WriteString(fs.valExpr[int(dst.ID)])
	e.out.WriteString(", ptr ")
	e.out.WriteString(fs.valExpr[int(src.ID)])
	e.out.WriteString(", ")
	e.out.WriteString(lenTy)
	e.out.WriteByte(' ')
	e.out.WriteString(fs.valExpr[int(n.ID)])
	e.out.WriteString(")\n")
}

func (e *emitter) emitNoRaceMemHelpers() {
	if len(e.noRaceMemHelpers) == 0 {
		return
	}
	attrs := []string{"nounwind"}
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
