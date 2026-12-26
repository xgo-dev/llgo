package goir

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/types"
)

// The last byte versions the complete format, including the shared IR tables.
// A change to the shared encoding must update both package and export versions.
var packageIRMagic = [8]byte{'L', 'L', 'G', 'O', 'P', 'K', 'G', 1}

// EncodePackage serializes a frozen Stage 2 package for independent code
// generation. It preserves arena IDs and all definitions, including bodyless
// declarations. IPA decisions and mutable pass state belong to later stages.
func EncodePackage(p *Package) ([]byte, error) {
	if !p.IsFrozen() || len(p.types) == 0 || p.exportOnly || p.parent != nil || len(p.coroFrames) != 0 || len(p.derivedFacts) != 0 {
		return nil, errors.New("goir: expected a frozen, complete Stage 2 package")
	}
	return encodePackage(p)
}

// EncodeImport transports the actual view held by the loader. On a warm build
// this may be a selective exported snapshot. Re-encoding just its definitions
// would drop signature-only declarations used for devirtualization.
func EncodeImport(p *Package) ([]byte, error) {
	if !p.IsFrozen() || !p.exportOnly {
		return EncodePackage(p)
	}
	t := identityTables(p)
	t.symbols = t.symbols[1:]
	t.symMap = make(map[string]SymID, len(p.symbols))
	for id, name := range p.symbols {
		t.symMap[name] = SymID(id)
	}
	for i, f := range p.funcs {
		t.funcs[i].withBody = len(f.blocks) > 0
	}
	return encodeIR(p, t, exportIRMagic), nil
}

func DecodeImport(data []byte) (*Package, error) {
	if bytes.HasPrefix(data, exportIRMagic[:]) {
		return DecodeExportedBodies(data)
	}
	return DecodePackage(data)
}

func identityTables(p *Package) irTables {
	ids := make([]TypeID, len(p.types))
	for i := range ids {
		ids[i] = TypeID(i)
	}
	t := irTables{
		types:     ids[1:],
		typeRemap: ids,
		symbols:   p.symbols,
		files:     p.srcFiles,
		funcs:     make([]encodedFunc, len(p.funcs)),
		remapLoc:  func(loc SrcLoc) SrcLoc { return loc },
	}
	// Encode the SSA section even for declarations. Their debug
	// descriptors and those of defined functions use the same section.
	for i, rec := range p.funcs {
		t.funcs[i] = encodedFunc{rec: rec, withBody: true}
	}
	return t
}

func encodePackage(p *Package) ([]byte, error) {
	t := identityTables(p)
	buf := encodeIR(p, t, packageIRMagic)
	putUvar := func(n uint64) { buf = binary.AppendUvarint(buf, n) }
	putVar := func(n int64) { buf = binary.AppendVarint(buf, n) }
	putStr := func(s string) { putUvar(uint64(len(s))); buf = append(buf, s...) }
	putBlob := func(b []byte) { putUvar(uint64(len(b))); buf = append(buf, b...) }

	// One record per function in table order. An empty value arena is
	// distinguishable from an arena with a single NoValue sentinel.
	for _, f := range p.funcs {
		putStr(f.wasmImportMod)
		putStr(f.wasmImportName)
		putStr(f.wasmExportName)
		putStr(f.section)
		putStr(f.interrupt)
		buf = append(buf, byte(packBits(len(f.values) == 0)))
		putUvar(uint64(len(f.retSlots)))
		for _, id := range f.retSlots {
			putUvar(uint64(id))
		}
	}
	putUvar(uint64(len(p.globals)))
	for _, g := range p.globals {
		putStr(g.Sym)
		putUvar(uint64(g.TypeID))
		putVar(g.ElemCount)
		buf = append(buf, byte(g.Storage), byte(packBits(g.Const, g.External, g.Internal, g.Weak, g.Volatile)))
		putVar(int64(g.Align))
		putStr(g.Section)
		putBlob(g.data)
		putUvar(uint64(len(g.relocs)))
		for _, r := range g.relocs {
			putVar(r.Offset)
			putStr(r.Sym)
			putVar(r.Addend)
			buf = append(buf, byte(r.Kind))
		}
	}
	putUvar(uint64(len(p.initSyms)))
	for _, id := range p.initSyms {
		putUvar(uint64(id))
	}
	putUvar(uint64(len(p.embeds)))
	for _, e := range p.embeds {
		putStr(e.Sym)
		putStr(e.Name)
		putStr(e.VarSym)
		putBlob(e.data)
	}
	var summary []byte
	if p.summary != nil {
		var err error
		summary, err = EncodeRawSummary(p.summary)
		if err != nil {
			return nil, err
		}
	}
	putBlob(summary)
	digest := sha256.Sum256(buf)
	return append(buf, digest[:]...), nil
}

// DecodePackage restores and verifies an entire frozen Stage 2 package. No
// returned string, global initializer or embed payload aliases data.
func DecodePackage(data []byte) (*Package, error) {
	if len(data) < len(packageIRMagic)+sha256.Size || !bytes.HasPrefix(data, packageIRMagic[:]) {
		return nil, errors.New("goir: invalid package snapshot header or version")
	}
	body := data[:len(data)-sha256.Size]
	digest := sha256.Sum256(body)
	if !bytes.Equal(digest[:], data[len(body):]) {
		return nil, errors.New("goir: package snapshot checksum mismatch")
	}
	r := packageReader{exportReader: exportReader{b: body[len(packageIRMagic):]}}
	p, err := decodeIR(&r.exportReader, true)
	if err != nil {
		return nil, fmt.Errorf("goir: package snapshot: %w", err)
	}
	if err := r.metadata(p); err != nil {
		return nil, fmt.Errorf("goir: package snapshot: %w", err)
	}
	if r.remaining() != 0 {
		return nil, errors.New("goir: trailing bytes in package snapshot")
	}
	if err := p.VerifyAndFreeze(); err != nil {
		return nil, fmt.Errorf("goir: package snapshot: %w", err)
	}
	return p, nil
}

func (r *packageReader) metadata(p *Package) error {
	// Rebuild the tuple interner so later AddCall operations on Derive()
	// produce the same IDs as they would with the original package.
	for i := range p.types {
		tr := &p.types[i]
		if tr.kind > TypeVector || (tr.kind == TypeMem && i != 0) {
			return errors.New("invalid type kind")
		}
		if tr.kind == TypeTuple {
			if len(tr.tupleElems) == 0 || tr.tupleElems[len(tr.tupleElems)-1] != 0 {
				return errors.New("invalid call tuple")
			}
			if p.tupleCache == nil {
				p.tupleCache = make(map[string]TypeID)
			}
			var key []byte
			for _, id := range tr.tupleElems {
				key = binary.LittleEndian.AppendUint32(key, uint32(id))
			}
			p.tupleCache[string(key)] = tr.id
		}
	}
	for i, f := range p.funcs {
		if f.sym == "" || p.funcIndex[f.sym] != i || p.types[f.sigID].kind != TypeFunc {
			return errors.New("invalid function table")
		}
		f.wasmImportMod = r.text()
		f.wasmImportName = r.text()
		f.wasmExportName = r.text()
		f.section = r.text()
		f.interrupt = r.text()
		if r.number(1) != 0 {
			if len(f.values) != 1 {
				return errors.New("invalid empty value arena")
			}
			f.values = nil
		}
		if n := r.size(1); n > 0 {
			f.retSlots = make([]ssa.ValueID, n)
			for i := range f.retSlots {
				f.retSlots[i] = ssa.ValueID(r.number(math.MaxUint32))
			}
		}
		if r.err != nil {
			return r.err
		}
	}
	if n := r.size(9); n > 0 {
		p.globals = make([]Global, n)
		for i := range p.globals {
			if err := r.global(&p.globals[i], len(p.types)); err != nil {
				return err
			}
		}
	}
	if n := r.size(1); n > 0 {
		if len(p.symbols) == 0 {
			return errors.New("missing initializer symbols")
		}
		p.initSyms = make([]SymID, n)
		for i := range p.initSyms {
			p.initSyms[i] = SymID(r.number(uint64(len(p.symbols) - 1)))
		}
	}
	if n := r.size(4); n > 0 {
		p.embeds = make([]EmbedBlob, n)
		for i := range p.embeds {
			e := &p.embeds[i]
			e.Sym = r.text()
			e.Name = r.text()
			e.VarSym = r.text()
			e.SetData(r.blob())
			if r.err != nil {
				return r.err
			}
		}
	}
	summary := r.blob()
	if r.err != nil {
		return r.err
	}
	if len(summary) > 0 {
		var err error
		p.summary, err = DecodeRawSummary(summary)
		if err != nil {
			return err
		}
		if p.summary.PkgPath != p.pkgPath {
			return errors.New("summary package path mismatch")
		}
	}
	return nil
}

func (r *packageReader) global(g *Global, numTypes int) error {
	g.Sym = r.text()
	g.TypeID = TypeID(r.number(uint64(numTypes - 1)))
	g.ElemCount = r.integer()
	g.Storage = types.StorageClass(r.octet())
	flags := r.octet()
	if g.Storage > types.StorageGLS || flags&^byte(31) != 0 {
		return errors.New("invalid global flags")
	}
	g.Const = flags&1 != 0
	g.External = flags&2 != 0
	g.Internal = flags&4 != 0
	g.Weak = flags&8 != 0
	g.Volatile = flags&16 != 0
	align := r.integer()
	if align < math.MinInt32 || align > math.MaxInt32 {
		return errors.New("invalid alignment")
	}
	g.Align = int32(align)
	g.Section = r.text()
	g.data = slices.Clone(r.blob())
	if n := r.size(4); n > 0 {
		g.relocs = make([]GlobalReloc, n)
		for j := range g.relocs {
			g.relocs[j] = GlobalReloc{
				Offset: r.integer(),
				Sym:    r.text(),
				Addend: r.integer(),
				Kind:   GlobalRelocKind(r.octet()),
			}
		}
	}

	return r.err
}

// packageReader retains the first error. Every collection length is bounded
// by both the format limit and the remaining bytes before allocating.
type packageReader struct {
	exportReader
	err error
}

func (r *packageReader) size(minBytes int) int {
	if r.err != nil {
		return 0
	}
	var n int
	n, r.err = r.count(1<<20, minBytes)
	return n
}

func (r *packageReader) blob() []byte {
	if r.err != nil {
		return nil
	}
	n, err := r.count(r.remaining(), 1)
	if err != nil {
		r.err = err
		return nil
	}
	out := r.b[r.off : r.off+n]
	r.off += n
	return out
}

func (r *packageReader) text() string { return string(r.blob()) }

func (r *packageReader) octet() byte {
	if r.err != nil {
		return 0
	}
	var v byte
	v, r.err = r.byte()
	return v
}

func (r *packageReader) integer() int64 {
	if r.err != nil {
		return 0
	}
	var v int64
	v, r.err = r.varint()
	return v
}

func (r *packageReader) number(limit uint64) uint64 {
	if r.err != nil {
		return 0
	}
	n, err := r.uvarint()
	if err != nil {
		r.err = err
		return 0
	}
	if n > limit {
		r.err = fmt.Errorf("value %d exceeds limit %d", n, limit)
		return 0
	}
	return n
}
