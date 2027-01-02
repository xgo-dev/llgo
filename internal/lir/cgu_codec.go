package lir

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
)

// This format is private to the compiler tools. Bump the version whenever
// the record layout or an enum changes, including newly added values.
const cguHeader = "LLGOLIR\x0c"

var errInvalidCGU = errors.New("lir: invalid CGU encoding")

// EncodeCGU snapshots an immutable codegen unit for another compiler process.
// The transport checksum covers even fields excluded from ComputeHash, such
// as predecessor order and source locations when DWARF is disabled.
// Unsealed synthetic units may omit Hash. The encoder supplies the canonical
// hash without changing the caller's CGU and rejects stale hashes.
func EncodeCGU(c *CGU) ([]byte, error) {
	if c == nil {
		return nil, errInvalidCGU
	}
	if c.frozen.Load() {
		if _, err := c.FrozenView(); err != nil {
			return nil, err
		}
	} else if err := c.Verify(); err != nil {
		return nil, err
	}
	w := cguCodec{buf: []byte(cguHeader)}
	w.unit(c)
	if w.err != nil {
		return nil, w.err
	}
	sum := sha256.Sum256(w.buf)
	return append(w.buf, sum[:]...), nil
}

// DecodeCGU restores the physical SSA arenas, their owner pointers and all
// metadata needed by ShardCGU and the backend. No data aliases the input.
// Only decode snapshots from trusted compiler processes. The checksum detects
// corruption, and the decoded arenas can be much larger than the wire image.
func DecodeCGU(data []byte) (*CGU, error) {
	return decodeCGU(data, true)
}

// DecodeCGUFromCompiler is only for replies from the driver's own executable.
// Keep the full structural checks but follow the in-process verification
// policy for dominance checks. Use DecodeCGU for all other inputs.
func DecodeCGUFromCompiler(data []byte) (*CGU, error) {
	return decodeCGU(data, VerifyEnabled())
}

func decodeCGU(data []byte, checkDominance bool) (*CGU, error) {
	if !bytes.HasPrefix(data, []byte(cguHeader)) || len(data) < len(cguHeader)+sha256.Size {
		return nil, fmt.Errorf("%w: missing or unsupported header", errInvalidCGU)
	}
	end := len(data) - sha256.Size
	sum := sha256.Sum256(data[:end])
	if !bytes.Equal(sum[:], data[end:]) {
		return nil, fmt.Errorf("%w: checksum mismatch", errInvalidCGU)
	}
	r := cguCodec{reading: true, buf: data[len(cguHeader):end]}
	c := new(CGU)
	r.unit(c)
	if r.err != nil {
		return nil, r.err
	}
	if len(r.buf) != 0 {
		return nil, fmt.Errorf("%w: trailing data", errInvalidCGU)
	}
	if err := c.verify(checkDominance); err != nil {
		return nil, fmt.Errorf("lir: decoded CGU: %w", err)
	}
	if c.ComputeHash() != c.Hash {
		return nil, fmt.Errorf("%w: content hash mismatch", errInvalidCGU)
	}
	c.freezeVerified(c.Hash)
	return c, nil
}

// Use one schema for reading and writing. Only the reader assigns to fields.
// Records contain ordered slices and integer IDs, never process pointers.
type cguCodec struct {
	reading bool
	buf     []byte
	err     error
}

type cguInteger interface {
	~uint8 | ~uint16 | ~uint32 | ~int32 | ~int64
}

func number[T cguInteger](w *cguCodec, field *T) {
	if !w.reading {
		w.buf = binary.AppendVarint(w.buf, int64(*field))
		return
	}
	n, size := binary.Varint(w.buf)
	if size <= 0 || int64(T(n)) != n {
		w.err = errInvalidCGU
		return
	}
	*field = T(n)
	w.buf = w.buf[size:]
}

func (w *cguCodec) flag(field *bool) {
	if w.reading {
		if len(w.buf) == 0 || w.buf[0] > 1 {
			w.err = errInvalidCGU
			return
		}
		*field = w.buf[0] != 0
		w.buf = w.buf[1:]
	} else if *field {
		w.buf = append(w.buf, 1)
	} else {
		w.buf = append(w.buf, 0)
	}
}

// reserve records the slice length, using -1 for nil. Check the minimum
// encoded footprint of every element before allocating any arena. Also
// limit counts to the 32-bit ID space on hosts with larger slices.
func reserve[T any](w *cguCodec, s *[]T, minBytes int) int {
	if !w.reading {
		n := len(*s)
		if *s == nil {
			n = -1
		}
		w.buf = binary.AppendVarint(w.buf, int64(n))
		return len(*s)
	}
	var n int64
	number(w, &n)
	if n == -1 || w.err != nil {
		return 0
	}
	if n < 0 || n > int64(len(w.buf)/minBytes) || n > 1<<32-1 {
		w.err = errInvalidCGU
		return 0
	}
	*s = make([]T, int(n))
	return int(n)
}

func numbers[T cguInteger](w *cguCodec, s *[]T) {
	for i := range reserve(w, s, 1) {
		number(w, &(*s)[i])
	}
}

func (w *cguCodec) string(s *string) {
	if !w.reading {
		w.buf = binary.AppendUvarint(w.buf, uint64(len(*s)))
		w.buf = append(w.buf, *s...)
		return
	}
	n, size := binary.Uvarint(w.buf)
	if size <= 0 || n > uint64(len(w.buf)-size) {
		w.err = errInvalidCGU
		return
	}
	w.buf = w.buf[size:]
	*s = string(w.buf[:n])
	w.buf = w.buf[n:]
}

func (w *cguCodec) raw(b []byte) {
	if !w.reading {
		w.buf = append(w.buf, b...)
	} else if len(w.buf) < len(b) {
		w.err = errInvalidCGU
	} else {
		copy(b, w.buf[:len(b)])
		w.buf = w.buf[len(b):]
	}
}

func present[T any](w *cguCodec, p **T) bool {
	ok := *p != nil
	w.flag(&ok)
	if w.reading && ok {
		*p = new(T)
	}
	return ok
}

func (w *cguCodec) unit(c *CGU) {
	w.string(&c.ID)
	number(w, &c.AddrSize)
	number(w, &c.LLVMI64Align)
	if w.reading {
		w.raw(c.Hash[:])
	} else {
		hash := c.ComputeHash()
		if c.Hash != ([32]byte{}) && c.Hash != hash {
			w.err = fmt.Errorf("lir: CGU %q has a stale content hash", c.ID)
			return
		}
		w.raw(hash[:])
	}
	for i := range reserve(w, &c.types, 8) {
		r := &c.types[i]
		if w.reading {
			r.id = TypeID(i)
		}
		number(w, &r.kind)
		number(w, &r.size)
		number(w, &r.align)
		number(w, &r.elemID)
		number(w, &r.arrayLen)
		numbers(w, &r.fields)
		for j := range reserve(w, &r.padFields, 1) {
			w.flag(&r.padFields[j])
		}
		w.flag(&r.packed)
	}
	for i := range reserve(w, &c.Globals, 12) {
		g := &c.Globals[i]
		w.string(&g.Sym)
		number(w, &g.TypeID)
		number(w, &g.Linkage)
		number(w, &g.Vis)
		number(w, &g.TLSModel)
		w.flag(&g.ExternDecl)
		w.flag(&g.Const)
		w.flag(&g.UnnamedAddr)
		number(w, &g.Align)
		w.string(&g.Section)
		reserve(w, &g.Data, 1)
		w.raw(g.Data)
		for j := range reserve(w, &g.Relocs, 4) {
			r := &g.Relocs[j]
			number(w, &r.Offset)
			w.string(&r.Sym)
			number(w, &r.Addend)
			number(w, &r.Kind)
		}
	}
	for i := range reserve(w, &c.Funcs, 21) {
		if w.err != nil {
			return
		}
		if w.reading {
			c.Funcs[i] = &Func{cgu: c}
		}
		w.function(c.Funcs[i])
	}
	// The mutable source-file interner is not needed after freezing.
	for i := range reserve(w, &c.SrcFiles, 1) {
		w.string(&c.SrcFiles[i])
	}
	w.debugTypes(&c.DebugTypes)
	w.debugGlobals(&c.DebugGlobals)
	if present(w, &c.Debug) {
		w.debugInfo(c.Debug)
	}
}

func (w *cguCodec) signature(s *FuncSig) {
	number(w, &s.CallConv)
	w.flag(&s.Variadic)
	for i := range reserve(w, &s.Params, 6) {
		p := &s.Params[i]
		number(w, &p.TypeID)
		number(w, &p.LogicalType)
		number(w, &p.Attr)
		number(w, &p.Sign)
		number(w, &p.ByValSize)
		number(w, &p.DerefBytes)
	}
	numbers(w, &s.Results)
	for i := range reserve(w, &s.ResultSpecs, 3) {
		r := &s.ResultSpecs[i]
		number(w, &r.TypeID)
		number(w, &r.LogicalType)
		number(w, &r.Sign)
	}
}

func (w *cguCodec) function(f *Func) {
	s := &f.Spec
	w.string(&s.Sym)
	w.string(&s.OwnerSym)
	w.signature(&s.Sig)
	number(w, &s.Linkage)
	number(w, &s.Vis)
	number(w, &s.Attr)
	number(w, &s.Section.Kind)
	number(w, &s.Section.Priority)
	w.string(&s.Section.Name)
	w.string(&s.Platform.WasmImportMod)
	w.string(&s.Platform.WasmImportName)
	w.string(&s.Platform.WasmExportName)
	w.string(&s.Platform.TargetFeatures)

	for i := range reserve(w, &f.syms, 1) {
		w.string(&f.syms[i])
	}

	// A block's predecessor order determines Phi slots. It cannot be
	// reconstructed by visiting successors in block ID order.
	for i := range reserve(w, &f.blocks, 10) {
		b := &f.blocks[i]
		if !w.reading {
			preds := f.blockPredsSlice(b)
			succs := f.blockSuccsSlice(b)
			vals := f.blockValues(b)
			ctrls := f.blockControlsSlice(b)
			cases := f.blockSwCasesSlice(b)
			numbers(w, &preds)
			numbers(w, &succs)
			numbers(w, &vals)
			number(w, &b.kind)
			numbers(w, &ctrls)
			numbers(w, &cases)
		} else {
			var preds, succs []BlockID
			var vals, ctrls []ValueID
			var cases []int64
			numbers(w, &preds)
			numbers(w, &succs)
			numbers(w, &vals)
			number(w, &b.kind)
			numbers(w, &ctrls)
			numbers(w, &cases)
			if len(preds) > 0 {
				b.predOff = uint32(len(f.blockPreds))
				b.predLen = uint32(len(preds))
				b.predCap = uint32(len(preds))
				f.blockPreds = append(f.blockPreds, preds...)
			}
			if len(succs) > 0 {
				b.succOff = uint32(len(f.blockSuccs))
				b.succLen = uint32(len(succs))
				f.blockSuccs = append(f.blockSuccs, succs...)
			}
			if len(vals) > 0 {
				b.valOff = uint32(len(f.blockVals))
				b.valLen = uint32(len(vals))
				b.valCap = uint32(len(vals))
				f.blockVals = append(f.blockVals, vals...)
			}
			if len(ctrls) > 0 {
				b.ctrlOff = uint32(len(f.blockControls))
				b.ctrlLen = uint32(len(ctrls))
				f.blockControls = append(f.blockControls, ctrls...)
			}
			if len(cases) > 0 {
				b.caseOff = uint32(len(f.blockSwCases))
				b.caseLen = uint32(len(cases))
				f.blockSwCases = append(f.blockSwCases, cases...)
			}
		}
		w.loc(&b.termLoc)
		number(w, &b.termInl)
		number(w, &b.termScope)
	}
	numbers(w, &f.args)
	for i := range reserve(w, &f.values, 13) {
		v := &f.values[i]
		number(w, &v.blockID)
		number(w, &v.op)
		number(w, &v.typeID)
		number(w, &v.argOff)
		number(w, &v.argLen)
		number(w, &v.auxInt)
		number(w, &v.auxSymID)
		number(w, &v.flags)
		w.loc(&v.loc)
		number(w, &v.inlSite)
		number(w, &v.scope)
		// Check even forward references before Verify follows operands.
		if w.reading {
			if uint64(v.auxSymID) > uint64(len(f.syms)) {
				w.err = errInvalidCGU
				return
			}
			if i != 0 && !f.cgu.ValidTypeID(v.typeID) {
				w.err = errInvalidCGU
				return
			}
		}
	}
	for i := range reserve(w, &f.callSigPool, 5) {
		w.signature(&f.callSigPool[i])
	}
	var prevCallVal ValueID
	for i := range reserve(w, &f.callSigRefs, 2) {
		ref := &f.callSigRefs[i]
		number(w, &ref.valID)
		number(w, &ref.sigID)
		if w.reading {
			if (i > 0 && ref.valID <= prevCallVal) ||
				ref.valID == NoValue ||
				uint64(ref.valID) >= uint64(len(f.values)) ||
				uint64(ref.sigID) >= uint64(len(f.callSigPool)) {
				w.err = errInvalidCGU
				return
			}
			op := f.values[ref.valID].op
			if op != OpCall && op != OpCallIndirect {
				w.err = errInvalidCGU
				return
			}
			prevCallVal = ref.valID
		}
	}
	if present(w, &f.DebugMeta) {
		m := f.DebugMeta
		w.string(&m.Name)
		w.loc(&m.Loc)
		w.flag(&m.IsGlue)
		number(w, &m.RetDebugType)
		for i := range reserve(w, &m.Vars, 12) {
			w.variable((*DebugVar)(&m.Vars[i]))
		}
		w.inlSites(&m.InlSites)
		w.scopes(&m.Scopes)
	}
}

func (w *cguCodec) loc(l *SrcLoc) {
	number(w, &l.FileIdx)
	number(w, &l.Line)
	number(w, &l.Col)
}

func (w *cguCodec) debugTypes(types *[]DebugType) {
	for i := range reserve(w, types, 8) {
		d := &(*types)[i]
		number(w, &d.Kind)
		w.string(&d.Name)
		number(w, &d.SizeBytes)
		number(w, &d.AlignBytes)
		number(w, &d.Encoding)
		number(w, &d.Elem)
		number(w, &d.Count)
		for j := range reserve(w, &d.Fields, 3) {
			f := &d.Fields[j]
			w.string(&f.Name)
			number(w, &f.Type)
			number(w, &f.OffsetBytes)
		}
	}
}

func (w *cguCodec) variable(v *DebugVar) {
	w.string(&v.Name)
	number(w, &v.TypeID)
	number(w, &v.DebugType)
	number(w, &v.ArgIdx)
	w.loc(&v.Loc)
	number(w, &v.Scope)
	number(w, &v.LocKind)
	number(w, &v.ValueID)
	number(w, &v.Offset)
	for i := range reserve(w, &v.Updates, 9) {
		u := &v.Updates[i]
		number(w, &u.ValueID)
		number(w, &u.AnchorID)
		number(w, &u.AnchorBlk)
		w.flag(&u.Before)
		w.flag(&u.AtBlockEnd)
		w.loc(&u.Loc)
		number(w, &u.Scope)
	}
}

func (w *cguCodec) scopes(scopes *[]DebugLexicalScope) {
	for i := range reserve(w, scopes, 4) {
		sc := &(*scopes)[i]
		number(w, &sc.Parent)
		w.loc(&sc.Loc)
	}
}

func (w *cguCodec) inlSites(sites *[]DebugInlSite) {
	for i := range reserve(w, sites, 11) {
		s := &(*sites)[i]
		w.string(&s.CalleeSym)
		w.loc(&s.CalleeLoc)
		w.loc(&s.CallLoc)
		number(w, &s.Parent)
		number(w, &s.CallVal)
		number(w, &s.Line)
		number(w, &s.CallScope)
	}
}

func (w *cguCodec) debugGlobals(globals *[]DebugGlobal) {
	for i := range reserve(w, globals, 8) {
		g := &(*globals)[i]
		w.string(&g.Sym)
		w.string(&g.Name)
		number(w, &g.TypeID)
		number(w, &g.DebugType)
		w.loc(&g.Loc)
		w.flag(&g.IsLocal)
	}
}

func (w *cguCodec) debugInfo(d *DebugInfo) {
	w.string(&d.Producer)
	w.string(&d.UnitName)
	w.string(&d.Triple)
	w.string(&d.GOOS)
	w.string(&d.GOARCH)
	number(w, &d.AddrSize)
	number(w, &d.DWARFVersion)
	w.flag(&d.SplitDWARF)
	w.flag(&d.UseDWARFEH)
	for i := range reserve(w, &d.Files, 1) {
		w.string(&d.Files[i])
	}
	w.debugTypes(&d.Types)
	w.debugGlobals(&d.Globals)
	for i := range reserve(w, &d.Subprograms, 14) {
		s := &d.Subprograms[i]
		w.string(&s.Sym)
		w.string(&s.Name)
		w.string(&s.LinkageName)
		w.flag(&s.IsDefined)
		w.flag(&s.IsArtificial)
		w.flag(&s.UsesCoroFrame)
		w.loc(&s.Loc)
		number(w, &s.Line)
		number(w, &s.RetDebugType)
		for j := range reserve(w, &s.Vars, 12) {
			w.variable(&s.Vars[j])
		}
		w.inlSites(&s.InlSites)
		w.scopes(&s.Scopes)
	}
}
