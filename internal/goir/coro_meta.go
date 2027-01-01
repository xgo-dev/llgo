package goir

import (
	"slices"
)

// CoroMaxEncodedRetBytes is the maximum return payload byte size encodable in
// the 16-bit upper half of CoroFrameHeader.Flags (shared by coro and lower).
const CoroMaxEncodedRetBytes int64 = 65535

// CoroFrameMeta captures a summary of coroutine frame metadata attached
// directly onto a lowered Package for self-contained IR inspection and
// caching. Full frame ABI, slot, and promoted-allocation details currently
// remain on coro.FrameLayout until LIR lowering consumes CoroFrameMeta.
type CoroFrameMeta struct {
	OrigSym            string
	ResumeSym          string
	FrameTypeID        TypeID
	HeaderBytes        int64
	Size               int64
	Align              int64
	PtrData            int64
	PtrBitmap          []byte
	ResultSlotOffsets  []int64
	UseCFrame          bool
	IsSingleBody       bool
	ResumeCold         bool
	ResumeMinSize      bool
	HasLoopSuspend     bool
	PostSuspendHasLoop bool
	PostSuspendInsts   int
	NumSites           int
	HasDStackAnchor    bool
	DStackAnchorOffset int64
}

// Clone returns a defensive value copy whose slices do not alias m.
func (m CoroFrameMeta) Clone() CoroFrameMeta {
	m.PtrBitmap = slices.Clone(m.PtrBitmap)
	m.ResultSlotOffsets = slices.Clone(m.ResultSlotOffsets)
	return m
}

// DerivedFuncFacts records opt synthesized-function facts (such as
// higher-order $spec.* clones created by devirtualize) on a Package so
// downstream escape and coro passes do not fall back to conservative
// unknown-function assumptions.
type DerivedFuncFacts struct {
	MaySuspend   bool
	MaySafepoint bool
	IsPureLeaf   bool
	HasEscape    bool
	Escape       LocalEscape
}

// Clone returns a defensive value copy whose Escape.RetSlotParamMasks slice
// does not alias d.
func (d DerivedFuncFacts) Clone() DerivedFuncFacts {
	d.Escape = d.Escape.Clone()
	return d
}

// PkgPath returns the import path of the Package that owns f, or "" if invalid.
func (f Func) PkgPath() string {
	if f.rec == nil || f.rec.pkg == nil {
		return ""
	}
	return f.rec.pkg.PkgPath()
}

// SetCoroFrameMeta attaches coroutine frame metadata for origSym onto
// mutable Package p.
func (p *Package) SetCoroFrameMeta(origSym string, meta CoroFrameMeta) {
	p.requireMutable()
	if origSym == "" {
		panic("goir: SetCoroFrameMeta requires a non-empty symbol name")
	}
	if p.coroFrames == nil {
		p.coroFrames = make(map[string]CoroFrameMeta)
	}
	if prev, ok := p.coroFrames[origSym]; ok && prev.ResumeSym != "" && p.coroByResume != nil {
		delete(p.coroByResume, prev.ResumeSym)
	}
	cp := meta.Clone()
	if cp.OrigSym == "" {
		cp.OrigSym = origSym
	}
	p.coroFrames[origSym] = cp
	if cp.ResumeSym != "" {
		if p.coroByResume == nil {
			p.coroByResume = make(map[string]string)
		}
		p.coroByResume[cp.ResumeSym] = origSym
	}
}

// CoroFrameMeta returns a defensive copy of the attached coroutine frame
// metadata for origSym, if present.
func (p *Package) CoroFrameMeta(origSym string) (CoroFrameMeta, bool) {
	if p == nil || len(p.coroFrames) == 0 {
		return CoroFrameMeta{}, false
	}
	m, ok := p.coroFrames[origSym]
	if !ok {
		return CoroFrameMeta{}, false
	}
	return m.Clone(), true
}

// CoroFrameMetaByResume returns a defensive copy of the attached coroutine
// frame metadata whose synthesized ResumeSym equals resumeSym.
func (p *Package) CoroFrameMetaByResume(resumeSym string) (CoroFrameMeta, bool) {
	if p == nil || resumeSym == "" || len(p.coroByResume) == 0 {
		return CoroFrameMeta{}, false
	}
	origSym, ok := p.coroByResume[resumeSym]
	if !ok {
		return CoroFrameMeta{}, false
	}
	return p.CoroFrameMeta(origSym)
}

// NumCoroFrames reports the number of lowered stackless coroutine frames
// attached to p.
func (p *Package) NumCoroFrames() int {
	if p == nil {
		return 0
	}
	return len(p.coroFrames)
}

// CoroFrameSyms returns the sorted original function symbols that have
// attached coroutine frame metadata in p.
func (p *Package) CoroFrameSyms() []string {
	if p == nil || len(p.coroFrames) == 0 {
		return nil
	}
	out := make([]string, 0, len(p.coroFrames))
	for sym := range p.coroFrames {
		out = append(out, sym)
	}
	slices.Sort(out)
	return out
}

// SetDerivedFuncFacts attaches synthesized-function facts for sym onto
// mutable Package p.
func (p *Package) SetDerivedFuncFacts(sym string, facts DerivedFuncFacts) {
	p.requireMutable()
	if sym == "" {
		panic("goir: SetDerivedFuncFacts requires a non-empty symbol name")
	}
	if p.derivedFacts == nil {
		p.derivedFacts = make(map[string]DerivedFuncFacts)
	}
	p.derivedFacts[sym] = facts.Clone()
}

// DerivedFuncFacts returns a defensive copy of synthesized-function facts
// attached for sym in p, if present.
func (p *Package) DerivedFuncFacts(sym string) (DerivedFuncFacts, bool) {
	if p == nil || len(p.derivedFacts) == 0 {
		return DerivedFuncFacts{}, false
	}
	d, ok := p.derivedFacts[sym]
	if !ok {
		return DerivedFuncFacts{}, false
	}
	return d.Clone(), true
}

// SetPGOHot marks sym as hot in the active PGO profile on mutable Package p.
func (p *Package) SetPGOHot(sym string) {
	p.requireMutable()
	if sym == "" {
		return
	}
	if p.pgoHot == nil {
		p.pgoHot = make(map[string]bool)
	}
	p.pgoHot[sym] = true
}

// IsPGOHot reports whether sym was marked hot in the active PGO profile.
func (p *Package) IsPGOHot(sym string) bool {
	return p != nil && p.pgoHot[sym]
}

func cloneCoroFramesMap(src map[string]CoroFrameMeta) map[string]CoroFrameMeta {
	if len(src) == 0 {
		return nil
	}
	dst := make(map[string]CoroFrameMeta, len(src))
	for k, v := range src {
		dst[k] = v.Clone()
	}
	return dst
}

func cloneDerivedFactsMap(src map[string]DerivedFuncFacts) map[string]DerivedFuncFacts {
	if len(src) == 0 {
		return nil
	}
	dst := make(map[string]DerivedFuncFacts, len(src))
	for k, v := range src {
		dst[k] = v.Clone()
	}
	return dst
}
