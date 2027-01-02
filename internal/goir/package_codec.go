package goir

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"math"

	"github.com/xgo-dev/llgo/internal/bincodec"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/types"
)

// The last byte versions the complete format, including the shared IR tables.
// A change to the shared encoding must update both package and export versions.
var packageIRMagic = [8]byte{'L', 'L', 'G', 'O', 'P', 'K', 'G', 4}

// EncodePackage serializes a frozen Stage 2 package for independent code
// generation. It preserves arena IDs and all definitions, including bodyless
// declarations. IPA decisions and mutable pass state belong to later stages.
func EncodePackage(p *Package) ([]byte, error) {
	if !p.IsFrozen() || len(p.types) == 0 || p.exportOnly || p.parent != nil || len(p.coroFrames) != 0 || len(p.derivedFacts) != 0 {
		return nil, errors.New("goir: expected a frozen, complete Stage 2 package")
	}
	if p.summary != nil && p.summary.PkgPath != p.pkgPath {
		return nil, errors.New("goir: summary package path mismatch")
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
	// This view has already been remapped. Keep its IDs and omit the
	// implicit empty symbol at zero just like EncodeExportedBodies.
	t.symbols = t.symbols[1:]
	for i, f := range p.funcs {
		t.funcs[i].withBody = len(f.blocks) > 0
	}
	enc := bincodec.NewEncoder(4096)
	enc.WriteRaw(exportIRMagic[:])
	encodeIR(enc, p, t)
	return enc.Bytes()
}

// maxCachedImportBytes bounds the size of serialized import bytes retained on
// a frozen Package so long-lived driver caches do not pin multi-megabyte
// duplicate byte slices alongside decoded GoIR.
const maxCachedImportBytes = 256 << 10

// EncodedImport returns read-only bytes for this frozen package. Compact
// snapshots (<= maxCachedImportBytes) are shared across concurrent consumers;
// larger packages are encoded on demand to avoid permanent cache bloat.
// A nil package represents an unavailable body and has an empty encoding.
func (p *Package) EncodedImport() ([]byte, error) {
	if p == nil {
		return nil, nil
	}
	if !p.IsFrozen() {
		return nil, errors.New("goir: cannot encode mutable import")
	}
	p.importMu.Lock()
	if p.importCached {
		data, err := p.importBytes, p.importErr
		p.importMu.Unlock()
		return data, err
	}
	if p.importUncacheable {
		p.importMu.Unlock()
		return EncodeImport(p)
	}
	data, err := EncodeImport(p)
	if err == nil {
		if len(data) <= maxCachedImportBytes {
			p.importBytes = data
			p.importCached = true
		} else {
			p.importUncacheable = true
		}
	}
	p.importMu.Unlock()
	return data, err
}

// ClearEncodedImport releases any cached EncodedImport bytes retained on p so
// long-lived package caches drop serialized copies once a build finishes.
func (p *Package) ClearEncodedImport() {
	if p == nil {
		return
	}
	p.importMu.Lock()
	p.importBytes = nil
	p.importCached = false
	p.importErr = nil
	p.importMu.Unlock()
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
	enc := bincodec.NewEncoder(4096)
	enc.WriteRaw(packageIRMagic[:])
	encodeIR(enc, p, t)

	// One record per function in table order. An empty value arena is
	// distinguishable from an arena with a single NoValue sentinel.
	for _, f := range p.funcs {
		enc.WriteString(f.wasmImportMod)
		enc.WriteString(f.wasmImportName)
		enc.WriteString(f.wasmExportName)
		enc.WriteBool(len(f.values) == 0)
		enc.WriteUvarint(uint64(len(f.retSlots)))
		for _, id := range f.retSlots {
			enc.WriteUvarint(uint64(id))
		}
	}
	enc.WriteUvarint(uint64(len(p.globals)))
	for _, g := range p.globals {
		if !p.validGlobalType(uint64(g.TypeID)) {
			return nil, fmt.Errorf("goir: invalid global type %d for %q", g.TypeID, g.Sym)
		}
		enc.WriteString(g.Sym)
		enc.WriteUvarint(uint64(g.TypeID))
		enc.WriteVarint(g.ElemCount)
		enc.WriteUint8(byte(g.Storage))
		enc.WriteUint8(bincodec.PackBits8(g.Const, g.External, g.Internal, g.Weak))
		enc.WriteVarint(int64(g.Align))
		enc.WriteBytes(g.data)
		enc.WriteUvarint(uint64(len(g.relocs)))
		for _, r := range g.relocs {
			enc.WriteVarint(r.Offset)
			enc.WriteString(r.Sym)
			enc.WriteVarint(r.Addend)
			enc.WriteUint8(byte(r.Kind))
			if r.Kind == GlobalRelocTypeDesc || r.Kind == GlobalRelocITab {
				enc.WriteUvarint(uint64(r.TypeID))
			}
			if r.Kind == GlobalRelocITab {
				enc.WriteUvarint(uint64(r.IfaceTypeID))
			}
		}
	}
	enc.WriteUvarint(uint64(len(p.initSyms)))
	for _, id := range p.initSyms {
		enc.WriteUvarint(uint64(id))
	}
	enc.WriteUvarint(uint64(len(p.embeds)))
	for _, e := range p.embeds {
		enc.WriteString(e.Sym)
		enc.WriteString(e.Name)
		enc.WriteString(e.VarSym)
		enc.WriteBytes(e.data)
	}
	var summary []byte
	if p.summary != nil {
		var err error
		summary, err = EncodeRawSummary(p.summary)
		if err != nil {
			return nil, err
		}
	}
	enc.WriteBytes(summary)
	buf, err := enc.Bytes()
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(buf)
	return append(buf, digest[:]...), nil
}

// DecodePackage restores and verifies an entire frozen Stage 2 package. No
// returned string, global initializer or embed payload aliases data.
func DecodePackage(data []byte) (*Package, error) {
	return decodePackage(data, true)
}

// DecodePackageFromCompiler is only for replies from the driver's own executable.
// Keep the full structural checks but follow the in-process verification
// policy for dominance checks. Use DecodePackage for all other inputs.
func DecodePackageFromCompiler(data []byte) (*Package, error) {
	return decodePackage(data, VerifyEnabled())
}

func decodePackage(data []byte, checkDominance bool) (*Package, error) {
	if len(data) < len(packageIRMagic)+sha256.Size || !bytes.HasPrefix(data, packageIRMagic[:]) {
		return nil, errors.New("goir: invalid package snapshot header or version")
	}
	body := data[:len(data)-sha256.Size]
	digest := sha256.Sum256(body)
	if !bytes.Equal(digest[:], data[len(body):]) {
		return nil, errors.New("goir: package snapshot checksum mismatch")
	}
	d := bincodec.NewDecoder(body[len(packageIRMagic):], errors.New("goir: corrupt package snapshot"))
	// Large field tables and embedded files may exceed the default caps.
	// Each table specifies its own count and minimum record size limits.
	d.SetLimits(len(body), len(body))
	p, err := decodeIR(d, true)
	if err != nil {
		return nil, fmt.Errorf("goir: package snapshot: %w", err)
	}
	if err := decodePackageMetadata(d, p); err != nil {
		return nil, fmt.Errorf("goir: package snapshot: %w", err)
	}
	if err := d.ExpectEOF(); err != nil {
		return nil, err
	}
	if err := p.verify(checkDominance); err != nil {
		return nil, fmt.Errorf("goir: package snapshot: %w", err)
	}
	p.frozen.Store(true)
	return p, nil
}

func decodePackageMetadata(d *bincodec.Decoder, p *Package) error {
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
		f.wasmImportMod = d.ReadString(0)
		f.wasmImportName = d.ReadString(0)
		f.wasmExportName = d.ReadString(0)
		if d.ReadBool() {
			if len(f.values) != 1 {
				return errors.New("invalid empty value arena")
			}
			f.values = nil
		}
		if n := d.ReadCount(1<<20, 1); n > 0 {
			f.retSlots = make([]ssa.ValueID, n)
			for i := range f.retSlots {
				slot := d.ReadUvarint()
				if slot != 0 && slot >= uint64(len(f.values)) {
					return errors.New("invalid result slot")
				}
				f.retSlots[i] = ssa.ValueID(slot)
			}
		}
		if d.Err() != nil {
			return d.Err()
		}
	}
	if n := d.ReadCount(1<<20, 8); n > 0 {
		p.globals = make([]Global, n)
		for i := range p.globals {
			if err := p.decodeGlobal(d, &p.globals[i]); err != nil {
				return err
			}
		}
	}
	if n := d.ReadCount(1<<20, 1); n > 0 {
		if len(p.symbols) == 0 {
			return errors.New("missing initializer symbols")
		}
		p.initSyms = make([]SymID, n)
		for i := range p.initSyms {
			id := d.ReadUvarint()
			if id >= uint64(len(p.symbols)) {
				return errors.New("invalid initializer symbol")
			}
			p.initSyms[i] = SymID(id)
		}
	}
	if n := d.ReadCount(1<<20, 4); n > 0 {
		p.embeds = make([]EmbedBlob, n)
		for i := range p.embeds {
			e := &p.embeds[i]
			e.Sym = d.ReadString(0)
			e.Name = d.ReadString(0)
			e.VarSym = d.ReadString(0)
			e.SetData(d.ReadBytes(0))
			if d.Err() != nil {
				return d.Err()
			}
		}
	}
	summary := d.ReadBytes(0)
	if d.Err() != nil {
		return d.Err()
	}
	if len(summary) > 0 {
		decoded, err := DecodeRawSummary(summary)
		if err != nil {
			return err
		}
		if decoded.PkgPath != p.pkgPath {
			return errors.New("summary package path mismatch")
		}
		p.setOwnedSummary(decoded)
	}
	return nil
}

func (p *Package) validGlobalType(id uint64) bool {
	return id < uint64(len(p.types)) && !isNonDataKind(p.types[id].kind)
}

func (p *Package) decodeGlobal(d *bincodec.Decoder, g *Global) error {
	g.Sym = d.ReadString(0)
	id := d.ReadUvarint()
	if !p.validGlobalType(id) {
		return fmt.Errorf("invalid global type %d for %q", id, g.Sym)
	}
	g.TypeID = TypeID(id)
	g.ElemCount = d.ReadVarint()
	g.Storage = types.StorageClass(d.ReadUint8())
	flags := d.ReadUint8()
	if g.Storage > types.StorageGLS || flags&^byte(15) != 0 {
		return errors.New("invalid global flags")
	}
	g.Const = flags&1 != 0
	g.External = flags&2 != 0
	g.Internal = flags&4 != 0
	g.Weak = flags&8 != 0
	align := d.ReadVarint()
	if align < math.MinInt32 || align > math.MaxInt32 {
		return errors.New("invalid alignment")
	}
	g.Align = int32(align)
	g.SetData(d.ReadBytes(0))
	if n := d.ReadCount(1<<20, 4); n > 0 {
		g.relocs = make([]GlobalReloc, n)
		for j := range g.relocs {
			r := GlobalReloc{
				Offset: d.ReadVarint(),
				Sym:    d.ReadString(0),
				Addend: d.ReadVarint(),
				Kind:   GlobalRelocKind(d.ReadUint8()),
			}
			if r.Kind > GlobalRelocITab {
				return errors.New("invalid relocation kind")
			}
			if r.Kind == GlobalRelocTypeDesc || r.Kind == GlobalRelocITab {
				tid := d.ReadUvarint()
				if !p.validGlobalType(tid) {
					return fmt.Errorf("invalid relocation type %d for %q", tid, g.Sym)
				}
				r.TypeID = TypeID(tid)
			}
			if r.Kind == GlobalRelocITab {
				itid := d.ReadUvarint()
				if !p.validGlobalType(itid) {
					return fmt.Errorf("invalid relocation iface type %d for %q", itid, g.Sym)
				}
				r.IfaceTypeID = TypeID(itid)
			}
			g.relocs[j] = r
			if d.Err() != nil {
				return d.Err()
			}
		}
	}

	return d.Err()
}
