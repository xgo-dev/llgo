package lir

type Reloc struct {
	Offset int64
	Sym    string
	Addend int64
	Kind   uint8 // 1=AbsPtr, 2=Rel32
}

type TLSModel uint8

const (
	TLSNone TLSModel = iota
	TLSGeneralDynamic
	TLSLocalExec
	TLSInitialExec
)

type Global struct {
	Sym      string
	TypeID   TypeID
	Linkage  Linkage
	Vis      Visibility
	TLSModel TLSModel // Non-zero for //llgointernal:tls globals
	Const    bool
	Align    int32
	Section  string
	Data     []byte  // Raw static initializer bytes (nil => zeroinit)
	Relocs   []Reloc // Static pointer/offset relocations inside Data
}

func (g *Global) IsTLS() bool { return g.TLSModel != TLSNone }

// CGU is a deterministic, cache-keyed Codegen Unit handed directly to Stage 7 backends.
type CGU struct {
	ID      string
	Hash    [32]byte
	types   []physTypeRecord
	Globals []Global
	Funcs   []*Func
}

func (c *CGU) Type(id TypeID) PhysType {
	if uint64(id) >= uint64(len(c.types)) {
		panic("lir: CGU.Type TypeID out of range")
	}
	return PhysType{cgu: c, id: id}
}

func (c *CGU) Func(sym string) *Func {
	for _, f := range c.Funcs {
		if f.Spec.Sym == sym {
			return f
		}
	}
	return nil
}

// Verify enforces Stage 6.5 invariants: zero unlowered ops, physical layout validity,
// SSA dominance, valid invoke unwind targets, balanced C-exit state on every invoke
// unwind edge leaving an active in_c_since region, and balanced GC shadow-stack frames
// along every exit path (normal returns as well as landingpad recover/resume exits).
func (c *CGU) Verify() error {
	for _, f := range c.Funcs {
		if err := f.Verify(); err != nil {
			return err
		}
	}
	return nil
}
