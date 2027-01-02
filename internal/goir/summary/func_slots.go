package summary

import "slices"

// FuncStoreKind classifies one closed store into a tracked package-level func
// global/slice/array, global struct func field, or named struct func field.
type FuncStoreKind uint8

const (
	FuncStoreStatic  FuncStoreKind = 0 // Static OpFuncAddr / OpMakeClosure target in TargetSym
	FuncStoreFactory FuncStoreKind = 1 // Closure-factory OpCall target in FactoryEdge
	FuncStoreParam   FuncStoreKind = 2 // Function parameter ParamIdx of the storing function
)

// FuncSlotStore records one closed store into a tracked package-level global
// ("pkg.Var", "pkg.Var#fieldIdx") or named struct func field
// ("N(\"pkg.S\")#fieldIdx").
type FuncSlotStore struct {
	SlotKey     string
	Kind        FuncStoreKind
	TargetSym   string
	ParamIdx    uint8
	FactoryEdge ParamCallEdge
}

// Clone returns a deep copy of s.
func (s FuncSlotStore) Clone() FuncSlotStore {
	s.FactoryEdge = s.FactoryEdge.Clone()
	return s
}

// FieldFuncCall records an OpCallIndirect on a function value loaded from a
// named struct field ("N(\"pkg.S\")#fieldIdx"). When FieldIdxPlus1 > 0, the
// struct receiver comes directly from OpParam(ParamIdx), allowing IPA to
// specialize per-call-site global or local struct arguments before falling back
// to the struct field's closed registry or canonical signature.
type FieldFuncCall struct {
	FieldKey      string
	SigKey        string
	ParamIdx      uint8
	FieldIdxPlus1 uint16
	CallArgs      ParamCallEdge
}

// Clone returns a deep copy of c.
func (c FieldFuncCall) Clone() FieldFuncCall {
	c.CallArgs = c.CallArgs.Clone()
	return c
}

// StructFuncFieldMeta records reflection visibility metadata and static global
// initializers for one function-typed field on a named struct type in a
// package ("N(\"pkg.S\")#fieldIdx").
type StructFuncFieldMeta struct {
	FieldKey string
	Exported bool
	InitSyms []string
}

// Clone returns a deep copy of m.
func (m StructFuncFieldMeta) Clone() StructFuncFieldMeta {
	m.InitSyms = slices.Clone(m.InitSyms)
	return m
}

// GlobalAddrCallEdge records that a function passes OpGlobalAddr(GlobalSym)
// directly as argument ParamIdx to Callee without escaping the address locally,
// enabling IPA to preserve GlobalSym's struct-field immutability whenever
// Callee neither escapes ParamIdx nor transitively writes that struct field.
type GlobalAddrCallEdge struct {
	GlobalSym string
	Callee    string
	ParamIdx  uint8
}
