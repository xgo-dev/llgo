package goir

import (
	"go/token"
	stdpath "path"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/internal/ssa"
)

// SrcLoc is a compact, cache-serializable source location resolved at Stage 2
// from token.FileSet. Zero token.FileSet dependency survives Stage 2 or crosses
// the L2 disk cache boundary.
// FileIdx is 1-based into Package.srcFiles (0 means unknown/synthetic).
// Line and Col are 1-based (0 means unknown or compiler-generated glue).
type SrcLoc struct {
	FileIdx uint32
	Line    uint32
	Col     uint32
}

// IsValid reports whether l carries both a file reference and a non-zero line.
func (l SrcLoc) IsValid() bool { return l.FileIdx != 0 && l.Line != 0 }

// InlSite records one inlined call site inside a function, forming a chain of
// call-site source locations across nested inlining.
type InlSite struct {
	CalleeSym string
	CalleeLoc SrcLoc // Declaration location of the inlined callee
	CallLoc   SrcLoc // Call-site location in caller (or parent inlined frame)
	Parent    int32  // -1 for direct call in enclosing func, else 0-based index into funcData.inlSites
	CallScope int32  // 0 = function body (or non-root); >0 = 1-based caller lexical scope when Parent < 0
}

// LexicalScope records one nested lexical block inside a function, forming a
// parent chain up to the enclosing function body (Parent == 0 => DISubprogram).
type LexicalScope struct {
	Parent int32  // 0 = function body; >0 = 1-based index into funcData.scopes
	Loc    SrcLoc // Opening source location of this lexical block
}

// VarUpdate records a promoted variable reassignment or Phi merge point after
// Stage 2 Mem2Reg so Stage 7 can update -O0 debug homes or emit -O2
// llvm.dbg.value without disabling Mem2Reg or keeping dead stores.
type VarUpdate struct {
	ValueID    ssa.ValueID // Assigned or merged SSA ValueID
	AnchorID   ssa.ValueID // Instruction where update takes effect (ssa.NoValue when AtBlockEnd)
	AnchorBlk  ssa.BlockID // Block where update takes effect before terminator when AtBlockEnd
	Before     bool        // True to emit before AnchorID, false to emit after AnchorID
	AtBlockEnd bool        // True to emit right before AnchorBlk's terminator
	Loc        SrcLoc      // Source location of the assignment/merge (zero for synthetic merges)
	Scope      int32       // 0 = function body; >0 = 1-based index into funcData.scopes
}

// VarDebug preserves logical Go parameter and local variable identities across
// Stage 2 Mem2Reg, L2 export serialization, Stage 4 opt, Stage 5 coro, and
// Stage 6 lowering.
type VarDebug struct {
	Name    string
	TypeID  TypeID
	ArgIdx  int32       // 1-based logical user source parameter index (0 for locals)
	Loc     SrcLoc      // Declaration source location
	Scope   int32       // 0 = function body; >0 = 1-based index into funcData.scopes
	ValueID ssa.ValueID // Bound GoIR SSA value (OpParam/SSA value, or ptr when IsAddr)
	IsAddr  bool        // True when ValueID holds the memory address of the variable
	Updates []VarUpdate // Optional promoted reassignments / Phi merges
}

func cloneVarDebugs(vars []VarDebug) []VarDebug {
	if len(vars) == 0 {
		return nil
	}
	out := make([]VarDebug, len(vars))
	for i, vd := range vars {
		vd.Updates = slices.Clone(vd.Updates)
		out[i] = vd
	}
	return out
}

// NumSrcFiles returns the number of source filenames interned in p.
func (p *Package) NumSrcFiles() int {
	if p == nil {
		return 0
	}
	return len(p.srcFiles)
}

// SrcFile returns the 1-based interned source filename for idx, or "" if 0 or out of range.
func (p *Package) SrcFile(idx uint32) string {
	if p == nil || idx == 0 || uint64(idx) > uint64(len(p.srcFiles)) {
		return ""
	}
	return p.srcFiles[idx-1]
}

// InternSrcFile deduplicates path into p's source file table and returns its
// 1-based FileIdx (or 0 for an empty path).
func (p *Package) InternSrcFile(path string) uint32 {
	p.requireMutable()
	if path == "" {
		return 0
	}
	clean := stdpath.Clean(strings.ReplaceAll(path, "\\", "/"))
	if p.srcFileIndex == nil {
		p.srcFileIndex = make(map[string]uint32, len(p.srcFiles)+8)
		for i, existing := range p.srcFiles {
			if _, ok := p.srcFileIndex[existing]; !ok {
				p.srcFileIndex[existing] = uint32(i + 1)
			}
		}
	}
	if id, ok := p.srcFileIndex[clean]; ok {
		return id
	}
	id := uint32(len(p.srcFiles) + 1)
	p.srcFiles = append(p.srcFiles, clean)
	p.srcFileIndex[clean] = id
	return id
}

// ResolveLoc resolves loc against p's interned source file table.
func (p *Package) ResolveLoc(loc SrcLoc) (file string, line, col uint32) {
	if p == nil || !loc.IsValid() {
		return "", 0, 0
	}
	return p.SrcFile(loc.FileIdx), loc.Line, loc.Col
}

func (f Func) Loc() SrcLoc {
	if f.rec == nil {
		return SrcLoc{}
	}
	return f.rec.loc
}

func (f Func) NumVars() int {
	if f.rec == nil {
		return 0
	}
	return len(f.rec.vars)
}

func (f Func) Var(i int) VarDebug {
	vd := f.rec.vars[i]
	if len(vd.Updates) > 0 {
		vd.Updates = slices.Clone(vd.Updates)
	}
	return vd
}

func (f Func) NumInlSites() int {
	if f.rec == nil {
		return 0
	}
	return len(f.rec.inlSites)
}

func (f Func) InlSite(i int) InlSite { return f.rec.inlSites[i] }

func (f Func) NumScopes() int {
	if f.rec == nil {
		return 0
	}
	return len(f.rec.scopes)
}

func (f Func) Scope(i int) LexicalScope { return f.rec.scopes[i] }

func (f Func) ResolveLoc(loc SrcLoc) (file string, line, col uint32) {
	if f.rec == nil || f.rec.pkg == nil {
		return "", 0, 0
	}
	return f.rec.pkg.ResolveLoc(loc)
}

// RemapVarUpdateSimple builds a VarUpdate remapper for CFG passes that have
// simple 1:1 value and block maps without a CFGRewriter.
func RemapVarUpdateSimple(
	lookupVal func(ssa.ValueID) ssa.ValueID,
	lookupBlk func(ssa.BlockID) ssa.BlockID,
) func(VarUpdate) (VarUpdate, bool) {
	return func(u VarUpdate) (VarUpdate, bool) {
		mv := ssa.NoValue
		if u.ValueID != ssa.NoValue {
			mv = lookupVal(u.ValueID)
		}
		if mv == ssa.NoValue {
			return VarUpdate{}, false
		}
		u.ValueID = mv
		if u.AtBlockEnd {
			if lookupBlk == nil {
				return VarUpdate{}, false
			}
			mb := lookupBlk(u.AnchorBlk)
			if mb == ssa.NoBlock {
				return VarUpdate{}, false
			}
			u.AnchorID = ssa.NoValue
			u.AnchorBlk = mb
			u.Before = false
			return u, true
		}
		ma := ssa.NoValue
		if u.AnchorID != ssa.NoValue {
			ma = lookupVal(u.AnchorID)
		}
		if ma == ssa.NoValue {
			return VarUpdate{}, false
		}
		u.AnchorID = ma
		return u, true
	}
}

// RemapVars copies f's logical VarDebug metadata onto dst by translating each
// ValueID through lookup (dropping any local whose ValueID did not survive,
// while preserving parameter entries with ValueID == NoValue if needed).
func (f Func) RemapVars(dst *FuncBuilder, lookup func(ssa.ValueID) ssa.ValueID) {
	f.RemapVarsWith(dst, lookup, nil)
}

// RemapVarsWith copies f's logical VarDebug metadata onto dst, translating
// primary variable ValueIDs through lookupVal and optional VarUpdate entries
// through remapUpdate (nil falls back to RemapVarUpdateSimple(lookupVal, nil)).
func (f Func) RemapVarsWith(
	dst *FuncBuilder,
	lookupVal func(ssa.ValueID) ssa.ValueID,
	remapUpdate func(VarUpdate) (VarUpdate, bool),
) {
	if f.rec == nil || len(f.rec.vars) == 0 {
		return
	}
	if remapUpdate == nil {
		remapUpdate = RemapVarUpdateSimple(lookupVal, nil)
	}
	out := make([]VarDebug, 0, len(f.rec.vars))
	for _, vd := range f.rec.vars {
		mapped := ssa.NoValue
		if vd.ValueID != ssa.NoValue {
			mapped = lookupVal(vd.ValueID)
		}
		if mapped == ssa.NoValue && vd.ArgIdx == 0 {
			continue
		}
		cp := vd
		cp.ValueID = mapped
		if len(vd.Updates) > 0 {
			ups := make([]VarUpdate, 0, len(vd.Updates))
			for _, u := range vd.Updates {
				if nu, ok := remapUpdate(u); ok {
					ups = append(ups, nu)
				}
			}
			cp.Updates = ups
		} else {
			cp.Updates = nil
		}
		out = append(out, cp)
	}
	if len(out) > 0 {
		dst.SetVars(out)
	}
}

// CopyInlSites copies f's existing inlining call-site table onto dst (typically
// after dst.ResetCFG() when rewriting a caller CFG).
func (f Func) CopyInlSites(dst *FuncBuilder) {
	if f.rec == nil || len(f.rec.inlSites) == 0 {
		return
	}
	dst.requireOpen()
	dst.rec.inlSites = slices.Clone(f.rec.inlSites)
}

// CopyScopes copies f's lexical block scope table onto dst.
func (f Func) CopyScopes(dst *FuncBuilder) {
	if f.rec == nil || len(f.rec.scopes) == 0 {
		return
	}
	dst.requireOpen()
	dst.rec.scopes = slices.Clone(f.rec.scopes)
}

func (f *FuncBuilder) SetLoc(loc SrcLoc) {
	f.requireOpen()
	f.rec.loc = loc
}

func (f *FuncBuilder) SetVars(vars []VarDebug) {
	f.requireOpen()
	f.rec.vars = cloneVarDebugs(vars)
}

func (f *FuncBuilder) SetScopes(scopes []LexicalScope) {
	f.requireOpen()
	f.rec.scopes = slices.Clone(scopes)
}

// AddInlSite appends an inlining call-site entry to f and returns its 1-based
// InlSite index suitable for Value.SetInlSite / Block.SetTermInlSite.
func (f *FuncBuilder) AddInlSite(site InlSite) int32 {
	f.requireOpen()
	f.rec.inlSites = append(f.rec.inlSites, site)
	return int32(len(f.rec.inlSites))
}

func (f *FuncBuilder) SetBlockLoc(blk ssa.BlockID, loc SrcLoc, inlSite int32) {
	f.requireOpen()
	if uint64(blk) >= uint64(len(f.rec.blocks)) {
		panic("goir: FuncBuilder.SetBlockLoc BlockID out of range")
	}
	f.rec.blocks[blk].termLoc = loc
	f.rec.blocks[blk].termInl = inlSite
}

func (v Value) Loc() SrcLoc {
	if !v.Valid() {
		return SrcLoc{}
	}
	return v.rec().loc
}

func (v Value) InlSite() int32 {
	if !v.Valid() {
		return 0
	}
	return v.rec().inlSite
}

func (v Value) Scope() int32 {
	if !v.Valid() {
		return 0
	}
	return v.rec().scope
}

func (v Value) SetLoc(loc SrcLoc) {
	v.builder().rec.values[v.id].loc = loc
}

func (v Value) SetInlSite(site int32) {
	v.builder().rec.values[v.id].inlSite = site
}

func (v Value) SetScope(scope int32) {
	v.builder().rec.values[v.id].scope = scope
}

func (b Block) TermLoc() SrcLoc {
	if !b.Valid() {
		return SrcLoc{}
	}
	return b.rec().termLoc
}

func (b Block) TermInlSite() int32 {
	if !b.Valid() {
		return 0
	}
	return b.rec().termInl
}

func (b Block) TermScope() int32 {
	if !b.Valid() {
		return 0
	}
	return b.rec().termScope
}

func (b Block) SetTermLoc(loc SrcLoc) {
	b.builder().rec.blocks[b.id].termLoc = loc
}

func (b Block) SetTermInlSite(site int32) {
	b.builder().rec.blocks[b.id].termInl = site
}

func (b Block) SetTermScope(scope int32) {
	b.builder().rec.blocks[b.id].termScope = scope
}

func (b *pkgBuilder) resolvePos(pos token.Pos) SrcLoc {
	if b == nil || b.fset == nil || !pos.IsValid() {
		return SrcLoc{}
	}
	p := b.fset.Position(pos)
	if p.Line <= 0 {
		return SrcLoc{}
	}
	fname := b.normalizeSourceFile(p.Filename, p.Line)
	fidx := b.pkg.InternSrcFile(fname)
	if fidx == 0 {
		return SrcLoc{}
	}
	col := uint32(0)
	if p.Column > 0 {
		col = uint32(p.Column)
	}
	return SrcLoc{
		FileIdx: fidx,
		Line:    uint32(p.Line),
		Col:     col,
	}
}
