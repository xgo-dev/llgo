package plan9asm

import (
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/internal/lir"
)

// --- Signature Resolution & FP Slot Inference ---

type resolvedSlot struct {
	name   string
	kind   SlotKind
	typeID lir.TypeID
	offset int64
	size   int64
	isOut  bool
	index  int
}

type resolvedSig struct {
	params     []resolvedSlot
	results    []resolvedSlot
	byOffset   map[int64]resolvedSlot
	abi        ABI
	fromConfig bool
}

func resolveFuncSig(cfg Config, tf *TextFunc, canonicalSym string, tc *typeCache, arch string) resolvedSig {
	for _, key := range []string{canonicalSym, tf.Sym, tf.RawSym, strings.TrimPrefix(tf.Sym, cfg.PkgPath+".")} {
		if key == "" {
			continue
		}
		if sig, ok := cfg.Sigs[key]; ok {
			return buildResolvedSig(sig, tf.ABI, tc)
		}
	}
	return inferFuncSig(tf, tc, arch)
}

func buildResolvedSig(sig FuncSig, textABI ABI, tc *typeCache) resolvedSig {
	abi := textABI
	if abi == ABIDefault {
		abi = sig.ABI
	}
	if abi == ABIDefault {
		abi = ABI0
	}
	rs := resolvedSig{
		byOffset:   make(map[int64]resolvedSlot, len(sig.Params)+len(sig.Results)),
		abi:        abi,
		fromConfig: true,
	}
	var curOff int64
	layout := func(slots []Slot, isOut bool) []resolvedSlot {
		out := make([]resolvedSlot, len(slots))
		for i, s := range slots {
			sz := s.Kind.Size(tc.ptrSize)
			if s.HasOffset || s.Offset > 0 {
				curOff = s.Offset
			} else {
				curOff = alignUp(curOff, min(sz, tc.ptrSize))
			}
			rsSlot := resolvedSlot{
				name: s.Name, kind: s.Kind, typeID: tc.forSlot(s.Kind),
				offset: curOff, size: sz, isOut: isOut, index: i,
			}
			out[i] = rsSlot
			rs.byOffset[curOff] = rsSlot
			curOff += sz
		}
		return out
	}
	rs.params = layout(sig.Params, false)
	curOff = alignUp(curOff, tc.ptrSize)
	rs.results = layout(sig.Results, true)
	return rs
}

type fpSlotInfo struct {
	offset   int64
	name     string
	kind     SlotKind
	read     bool
	written  bool
	addrTake bool
}

func inferFuncSig(tf *TextFunc, tc *typeCache, arch string) resolvedSig {
	abi := tf.ABI
	if abi == ABIDefault {
		abi = ABI0
	}
	rs := resolvedSig{byOffset: make(map[int64]resolvedSlot), abi: abi}
	slots := make(map[int64]*fpSlotInfo)

	for _, st := range tf.Stmts {
		if st.Kind != StmtInstr {
			continue
		}
		ins := st.Instr
		kind := inferSlotKindFromOp(ins.Op, arch, tc.ptrSize)
		isAddr := ins.Op == "LEAQ" || ins.Op == "LEAL" || ins.Op == "ADR"
		for idx, op := range ins.Operands {
			if op.MemBase != MemFP || (op.Kind != OpMem && op.Kind != OpSymAddr) {
				continue
			}
			k := kind
			if isLikelyPtrName(op.Sym) && k == SlotI64 {
				k = SlotPtr
			}
			info, ok := slots[op.Offset]
			if !ok {
				info = &fpSlotInfo{offset: op.Offset, name: op.Sym, kind: k}
				slots[op.Offset] = info
			}
			if info.name == "" {
				info.name = op.Sym
			}
			if k.Size(tc.ptrSize) > info.kind.Size(tc.ptrSize) || (info.kind == SlotI64 && k == SlotPtr) {
				info.kind = k
			}
			switch {
			case isAddr || op.Kind == OpSymAddr:
				info.addrTake = true
			case len(ins.Operands) == 1 && isSingleOpFPStore(ins.Op, arch):
				info.written = true
			case len(ins.Operands) >= 2 && idx == len(ins.Operands)-1 && isStoreToLastOp(ins.Op, arch):
				info.written = true
			default:
				info.read = true
			}
		}
	}
	if len(slots) == 0 {
		return rs
	}

	offsets := make([]int64, 0, len(slots))
	var maxReadOff int64 = -1
	for off, info := range slots {
		offsets = append(offsets, off)
		if info.read && off > maxReadOff {
			maxReadOff = off
		}
	}
	slices.Sort(offsets)

	for _, off := range offsets {
		info := slots[off]
		isOut := (info.written && !info.read) ||
			(info.addrTake && !info.read && (isLikelyResultName(info.name) || off > maxReadOff))
		slot := resolvedSlot{
			name: info.name, kind: info.kind, typeID: tc.forSlot(info.kind),
			offset: off, size: info.kind.Size(tc.ptrSize), isOut: isOut,
		}
		if isOut {
			slot.index = len(rs.results)
			rs.results = append(rs.results, slot)
		} else {
			slot.index = len(rs.params)
			rs.params = append(rs.params, slot)
		}
		rs.byOffset[off] = slot
	}
	return rs
}

func inferSlotKindFromOp(op, arch string, ptrSize int64) SlotKind {
	if arch == "amd64" && strings.HasPrefix(op, "SET") {
		return SlotI8
	}
	switch op {
	case "MOVB", "MOVBU", "MOVBZX", "MOVBLZX", "MOVBQZX", "MOVBLSX", "MOVBQSX", "CMPB", "INCB", "DECB", "NEGB", "NOTB":
		return SlotI8
	case "MOVW":
		if arch == "arm64" {
			return SlotI32
		}
		return SlotI16
	case "MOVH", "MOVHU", "MOVWLZX", "MOVWQZX", "INCW", "DECW", "NEGW", "NOTW":
		return SlotI16
	case "MOVL", "MOVWU", "ADDL", "SUBL", "CMPL", "INCL", "DECL", "NEGL", "NOTL":
		return SlotI32
	case "MOVSS", "FMOVS":
		return SlotF32
	case "MOVSD", "FMOVD":
		return SlotF64
	default:
		if ptrSize == 4 {
			return SlotI32
		}
		return SlotI64
	}
}

func isSingleOpFPStore(op, arch string) bool {
	if arch != "amd64" {
		return false
	}
	if strings.HasPrefix(op, "SET") {
		return true
	}
	switch op {
	case "INCB", "INCW", "INCL", "INCQ",
		"DECB", "DECW", "DECL", "DECQ",
		"NEGB", "NEGW", "NEGL", "NEGQ",
		"NOTB", "NOTW", "NOTL", "NOTQ",
		"POPW", "POPL", "POPQ",
		"BSWAPL", "BSWAPQ":
		return true
	}
	return false
}

func isStoreToLastOp(op, arch string) bool {
	if arch == "arm64" {
		switch op {
		case "MOVD", "MOVW", "MOVWU", "MOVH", "MOVHU", "MOVB", "MOVBU", "FMOVS", "FMOVD":
			return true
		}
		return false
	}
	return !strings.HasPrefix(op, "CMP") && !strings.HasPrefix(op, "TEST")
}

func isLikelyPtrName(name string) bool {
	return strings.HasSuffix(name, "_base") || strings.HasSuffix(name, "_ptr") ||
		name == "ptr" || name == "dst" || name == "src" || name == "dig" || name == "p"
}

func isLikelyResultName(name string) bool {
	return strings.HasPrefix(name, "ret") || strings.HasPrefix(name, "res") || name == "out" || name == "c"
}

func alignUp(v, align int64) int64 {
	if align <= 1 {
		return v
	}
	return (v + align - 1) &^ (align - 1)
}
