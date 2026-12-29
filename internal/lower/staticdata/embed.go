package staticdata

import (
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
)

func embedFileNameSplit(name string) (dir, elem string, isDir bool) {
	name, isDir = strings.CutSuffix(name, "/")
	i := strings.LastIndexByte(name, '/')
	if i < 0 {
		return ".", name, isDir
	}
	return name[:i], name[i+1:], isDir
}

// embedFileLess implements Go embed.FS's exact (dir, elem) sort order required
// by embed.FS.lookup and embed.FS.ReadDir binary search.
func embedFileLess(x, y string) int {
	xdir, xelem, _ := embedFileNameSplit(x)
	ydir, yelem, _ := embedFileNameSplit(y)
	if xdir != ydir {
		return strings.Compare(xdir, ydir)
	}
	return strings.Compare(xelem, yelem)
}

func isEmbedFSStruct(t goir.Type, wordSize int64) bool {
	if t.Kind() != goir.TypeStruct || t.Size() != wordSize {
		return false
	}
	if t.Name() == "embed.FS" {
		return true
	}
	return t.NumFields() == 1 && t.Field(0).Name == "files"
}

// emitEmbedFSGlobal lowers a //go:embed var of type embed.FS into:
//   - private read-only name and payload byte arrays
//   - private [N]embed.file table sorted in embed.FS (dir, elem) order,
//     including synthesized ancestor directory entries ("dir/")
//   - private []embed.file slice header pointing to the table
//   - external embed.FS global `{ files: &slice }`
func (b *builder) emitEmbedFSGlobal(
	g goir.Global,
	ebs []goir.EmbedBlob,
	tls lir.TLSModel,
	section string,
) error {
	tm := b.ensureTypes()
	physTID, err := tm.LowerMemType(g.TypeID)
	if err != nil {
		return fmt.Errorf("staticdata: global %q: %w", g.Sym, err)
	}
	pt := b.cgu.Type(physTID)
	align := g.Align
	if align == 0 {
		align = int32(pt.Align())
	}

	type fsEntry struct {
		name  string
		isDir bool
		blob  goir.EmbedBlob
	}

	have := make(map[string]bool, len(ebs)*2)
	entries := make([]fsEntry, 0, len(ebs)*2)
	for _, eb := range ebs {
		name := strings.TrimPrefix(path.Clean(eb.Name), "./")
		if name == "" || name == "." {
			continue
		}
		if !have[name] {
			have[name] = true
			entries = append(entries, fsEntry{name: name, blob: eb})
		}
		for dir := path.Dir(name); dir != "." && dir != "" && dir != "/"; dir = path.Dir(dir) {
			dirEntry := dir + "/"
			if !have[dirEntry] {
				have[dirEntry] = true
				entries = append(entries, fsEntry{name: dirEntry, isDir: true})
			}
		}
	}
	slices.SortFunc(entries, func(a, c fsEntry) int {
		return embedFileLess(a.name, c.name)
	})

	ws := b.wordSize
	// embed.file = struct { name string; data string; hash [16]byte }
	const hashSize = 16
	fileEntrySize := 4*ws + hashSize
	hashT := tm.InternArrayType(tm.I8T, hashSize)
	fileEntryT := tm.InternStructType(fileEntrySize, tm.WordAlign, false, tm.StrHdrT, tm.StrHdrT, hashT)

	arrData := make([]byte, int64(len(entries))*fileEntrySize)
	arrRelocs := make([]lir.Reloc, 0, len(entries)*2)
	for i, ent := range entries {
		base := int64(i) * fileEntrySize

		nameSym := fmt.Sprintf("%s$ename$%d", g.Sym, i)
		if err := b.addGlobal(lir.Global{
			Sym:     nameSym,
			TypeID:  tm.InternArrayType(tm.I8T, int64(len(ent.name))),
			Linkage: lir.LinkPrivate,
			Vis:     lir.VisHidden,
			Const:   true,
			Align:   1,
			Data:    []byte(ent.name),
		}); err != nil {
			return err
		}
		arrRelocs = append(arrRelocs, lir.Reloc{Offset: base, Sym: nameSym, Kind: lir.RelocAbsPtr})
		b.putWord(arrData[base+ws:base+2*ws], uint64(len(ent.name)))

		if ent.isDir {
			continue
		}
		payload := ent.blob.DataCopy()
		if len(payload) > 0 {
			dataSym := ent.blob.Sym
			if dataSym == "" {
				dataSym = fmt.Sprintf("%s$edata$%d", g.Sym, i)
			}
			if err := b.addGlobal(lir.Global{
				Sym:     dataSym,
				TypeID:  tm.InternArrayType(tm.I8T, int64(len(payload))),
				Linkage: lir.LinkPrivate,
				Vis:     lir.VisHidden,
				Const:   true,
				Align:   1,
				Data:    payload,
			}); err != nil {
				return err
			}
			arrRelocs = append(arrRelocs, lir.Reloc{Offset: base + 2*ws, Sym: dataSym, Kind: lir.RelocAbsPtr})
			b.putWord(arrData[base+3*ws:base+4*ws], uint64(len(payload)))
		}
		sum := ent.blob.SHA256()
		sum[0] ^= 0xff // Go 1.27 cmd/internal/hash.Sum32 domain separation
		copy(arrData[base+4*ws:base+4*ws+hashSize], sum[:hashSize])
	}

	sliceSym := g.Sym + "$eslice"
	sliceData := make([]byte, 3*ws)
	var sliceRelocs []lir.Reloc
	if len(entries) > 0 {
		arrSym := g.Sym + "$efiles"
		if err := b.addGlobal(lir.Global{
			Sym:     arrSym,
			TypeID:  b.cgu.AddArrayType(fileEntryT, int64(len(entries))),
			Linkage: lir.LinkPrivate,
			Vis:     lir.VisHidden,
			Const:   true,
			Align:   int32(ws),
			Data:    arrData,
			Relocs:  arrRelocs,
		}); err != nil {
			return err
		}
		sliceRelocs = []lir.Reloc{{Offset: 0, Sym: arrSym, Kind: lir.RelocAbsPtr}}
		b.putWord(sliceData[ws:2*ws], uint64(len(entries)))
		b.putWord(sliceData[2*ws:3*ws], uint64(len(entries)))
	}
	if err := b.addGlobal(lir.Global{
		Sym:     sliceSym,
		TypeID:  tm.SliceHdrT,
		Linkage: lir.LinkPrivate,
		Vis:     lir.VisHidden,
		Const:   true,
		Align:   int32(ws),
		Data:    sliceData,
		Relocs:  sliceRelocs,
	}); err != nil {
		return err
	}

	fsData := make([]byte, pt.Size())
	return b.addGlobal(lir.Global{
		Sym:      g.Sym,
		TypeID:   physTID,
		Linkage:  b.globalLinkage(g.Sym, true, g.Const, g.Internal),
		Vis:      b.symVis(),
		TLSModel: tls,
		Const:    g.Const,
		Align:    align,
		Section:  section,
		Data:     fsData,
		Relocs:   []lir.Reloc{{Offset: 0, Sym: sliceSym, Kind: lir.RelocAbsPtr}},
	})
}
