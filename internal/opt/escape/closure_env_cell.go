package escape

import (
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

type envCellState struct {
	ready      bool
	cellNoEsc  uint64 // bit k: env field k (*T capture cell) is only dereferenced, never escaped as a pointer
	fieldCount int
}

// computeClosureEnvCellNoEscape analyzes a defined closure body fn in pkg to
// identify OpClosureEnv pointer fields (*T capture cells) whose cell address
// itself is never stored, returned, passed to a call, or converted -- only
// dereferenced via OpLoad/OpStore(dst)/OpMemZero/OpNilCheck/FieldAddr/IndexAddr.
func computeClosureEnvCellNoEscape(pkg *goir.Package, fn goir.Func) *envCellState {
	rpo := fn.DomTree().RPO()
	if len(rpo) == 0 {
		return nil
	}
	var envIDs []ssa.ValueID
	var envTID goir.TypeID
	for _, bid := range rpo {
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			vid := b.ValueID(vi)
			v := fn.Value(vid)
			if v.Op() == goir.OpClosureEnv {
				if envTID == 0 {
					envTID = v.TypeID()
				} else if v.TypeID() != envTID {
					return nil
				}
				envIDs = append(envIDs, vid)
			}
		}
	}
	if len(envIDs) == 0 {
		return nil
	}
	envT := pkg.Type(envTID)
	if !envT.Valid() || envT.Kind() != goir.TypePointer || envT.Elem().Kind() != goir.TypeStruct {
		return nil
	}
	stType := envT.Elem()
	nFields := stType.NumFields()
	if nFields <= 0 {
		return nil
	}

	useIdx := goir.BuildUseIndex(fn, rpo)
	users, usedInCtrl := useIdx.Users, useIdx.UsedInCtrl

	fieldAddrs := make([][]ssa.ValueID, nFields)
	for _, eid := range envIDs {
		if usedInCtrl[eid] {
			return nil
		}
		for _, uid := range users[eid] {
			uv := fn.Value(uid)
			if uv.Op() != goir.OpFieldAddr || uv.NumArgs() != 1 || uv.ArgID(0) != eid || usedInCtrl[uid] {
				return nil
			}
			fi := int(uv.AuxInt())
			if fi < 0 || fi >= nFields {
				return nil
			}
			fieldAddrs[fi] = append(fieldAddrs[fi], uid)
		}
	}

	var isDerefOnly func(pid ssa.ValueID, depth int) bool
	isDerefOnly = func(pid ssa.ValueID, depth int) bool {
		if depth > 6 || usedInCtrl[pid] {
			return false
		}
		for _, uid := range users[pid] {
			uv := fn.Value(uid)
			switch uv.Op() {
			case goir.OpLoad:
				if uv.NumArgs() != 1 || uv.ArgID(0) != pid {
					return false
				}
			case goir.OpStore:
				if uv.NumArgs() < 2 || uv.ArgID(0) != pid || uv.ArgID(1) == pid {
					return false
				}
			case goir.OpMemZero, goir.OpNilCheck:
				if uv.NumArgs() != 1 || uv.ArgID(0) != pid {
					return false
				}
			case goir.OpFieldAddr:
				if uv.NumArgs() != 1 || uv.ArgID(0) != pid || !isDerefOnly(uid, depth+1) {
					return false
				}
			case goir.OpIndexAddr:
				if uv.NumArgs() < 2 || uv.ArgID(0) != pid || uv.ArgID(1) == pid || !isDerefOnly(uid, depth+1) {
					return false
				}
			default:
				return false
			}
		}
		return true
	}

	var mask uint64
	limit := min(nFields, 64)
	for fi := range limit {
		ft := stType.FieldType(fi)
		if !ft.Valid() || ft.Kind() != goir.TypePointer {
			continue
		}
		ok := true
		for _, faID := range fieldAddrs[fi] {
			for _, uid := range users[faID] {
				uv := fn.Value(uid)
				if uv.Op() != goir.OpLoad || uv.NumArgs() != 1 || uv.ArgID(0) != faID {
					ok = false
					break
				}
				ptrID := uid
				if uv.Type().IsTuple() {
					lb := fn.Block(uv.BlockID())
					dID, _ := goir.FindTupleProjs(lb, uid)
					if dID == ssa.NoValue {
						ok = false
						break
					}
					ptrID = dID
				}
				if !isDerefOnly(ptrID, 0) {
					ok = false
					break
				}
			}
			if !ok {
				break
			}
		}
		if ok {
			mask |= uint64(1) << uint(fi)
		}
	}
	return &envCellState{
		ready:      true,
		cellNoEsc:  mask,
		fieldCount: limit,
	}
}
