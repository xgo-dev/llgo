package objpcln

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// compactAtom describes one compound or data-section string atom referenced by
// 4-byte PC-relative int32 offsets from compact function payloads (or other
// compound atoms). Atoms are emitted in topological order (parents before
// children) inside __TEXT,__llgo_pcln_data (Mach-O) or .rdata (COFF).
type compactAtom struct {
	SymKey       string // deterministic key for weak coalescing ("D\x00..", "F\x00..", "I\x00..")
	Tag          byte   // 0 = plain C-string in data section, 1 = '.' join, 2 = '/' join
	ParentIsAtom bool
	ParentIdx    int
	Text         string
}

type compactRelocTarget struct {
	IsAtom bool
	Idx    int
}

type compactStringGraph struct {
	RawStrings []string
	rawIndex   map[string]int
	Atoms      []compactAtom
	atomIndex  map[string]int
	// Targets[funcIdx][relocIdx] gives the resolved target in RawStrings or Atoms.
	Targets [][]compactRelocTarget
}

func pclnHashTag(prefix, key string) string {
	h := sha256.New()
	h.Write([]byte(prefix))
	h.Write([]byte{0})
	h.Write([]byte(key))
	var sum [32]byte
	h.Sum(sum[:0])
	return prefix + hex.EncodeToString(sum[:12])
}

func splitFileDirBase(path string) (string, string) {
	if i := strings.LastIndexByte(path, '/'); i >= 0 {
		if i == 0 {
			return "/", path[1:]
		}
		return path[:i], path[i+1:]
	}
	return "", path
}

func splitDirSrcRoot(dir string) (root, sub string, ok bool) {
	if idx := strings.Index(dir, "/src/"); idx >= 6 {
		return dir[:idx+4], dir[idx+5:], true
	}
	return "", "", false
}

// splitSymPrefix splits a formatted Go symbol into a reusable prefix and suffix
// joined by '.':
//   - "pkg/path.(*Type).Method" -> ("pkg/path.(*Type)", "Method")
//   - "rtti.eq.Foo"             -> ("rtti.eq", "Foo")
//   - "rtti.thunk.Foo"          -> ("rtti.thunk", "Foo")
//   - "pkg/path.Func"           -> ("pkg/path", "Func")
func splitSymPrefix(sym string) (string, string) {
	if idx := strings.LastIndex(sym, ")."); idx > 0 && idx+2 < len(sym) {
		return sym[:idx+1], sym[idx+2:]
	}
	if strings.HasPrefix(sym, "rtti.eq.") && len(sym) > len("rtti.eq.") {
		return "rtti.eq", sym[len("rtti.eq."):]
	}
	if strings.HasPrefix(sym, "rtti.thunk.") && len(sym) > len("rtti.thunk.") {
		return "rtti.thunk", sym[len("rtti.thunk."):]
	}
	scanEnd := strings.IndexByte(sym, '[')
	if scanEnd < 0 {
		scanEnd = len(sym)
	}
	head := sym[:scanEnd]
	slash := strings.LastIndexByte(head, '/')
	dot := -1
	if slash >= 0 {
		if d := strings.IndexByte(head[slash+1:], '.'); d > 0 {
			dot = slash + 1 + d
		}
	} else if d := strings.IndexByte(head, '.'); d > 0 {
		dot = d
	}
	if dot > 0 && dot+1 < len(sym) {
		return sym[:dot], sym[dot+1:]
	}
	return "", sym
}

func (g *compactStringGraph) internRaw(s string) int {
	if idx, ok := g.rawIndex[s]; ok {
		return idx
	}
	idx := len(g.RawStrings)
	g.RawStrings = append(g.RawStrings, s)
	g.rawIndex[s] = idx
	return idx
}

func (g *compactStringGraph) internAtom(a compactAtom) int {
	if idx, ok := g.atomIndex[a.SymKey]; ok {
		return idx
	}
	idx := len(g.Atoms)
	g.Atoms = append(g.Atoms, a)
	g.atomIndex[a.SymKey] = idx
	return idx
}

func (g *compactStringGraph) internDir(dir string) compactRelocTarget {
	if root, sub, ok := splitDirSrcRoot(dir); ok && sub != "" {
		rawRoot := g.internRaw(root)
		idx := g.internAtom(compactAtom{
			SymKey:       "D\x00" + dir,
			Tag:          compactStrTagSlash,
			ParentIsAtom: false,
			ParentIdx:    rawRoot,
			Text:         sub,
		})
		return compactRelocTarget{IsAtom: true, Idx: idx}
	}
	return compactRelocTarget{IsAtom: false, Idx: g.internRaw(dir)}
}

// buildCompactStringGraph builds deduplicated raw C-strings and (when
// allowNestedAtoms is true) compound dir/file/inlName atoms for batch.
func buildCompactStringGraph(batch CompactBatch, allowNestedAtoms bool) *compactStringGraph {
	g := &compactStringGraph{
		rawIndex:  make(map[string]int),
		atomIndex: make(map[string]int),
		Targets:   make([][]compactRelocTarget, len(batch.Payloads)),
	}
	for fi, cp := range batch.Payloads {
		if len(cp.Relocs) == 0 {
			continue
		}
		tgts := make([]compactRelocTarget, len(cp.Relocs))
		for ri, rel := range cp.Relocs {
			if !allowNestedAtoms {
				tgts[ri] = compactRelocTarget{IsAtom: false, Idx: g.internRaw(rel.Value)}
				continue
			}
			switch rel.Kind {
			case CompactStrRaw:
				tgts[ri] = compactRelocTarget{IsAtom: false, Idx: g.internRaw(rel.Value)}
			case CompactStrFile:
				dir, base := splitFileDirBase(rel.Value)
				if len(dir) >= 6 && base != "" {
					par := g.internDir(dir)
					idx := g.internAtom(compactAtom{
						SymKey:       "F\x00" + rel.Value,
						Tag:          compactStrTagSlash,
						ParentIsAtom: par.IsAtom,
						ParentIdx:    par.Idx,
						Text:         base,
					})
					tgts[ri] = compactRelocTarget{IsAtom: true, Idx: idx}
				} else {
					tgts[ri] = compactRelocTarget{IsAtom: false, Idx: g.internRaw(rel.Value)}
				}
			case CompactStrInl:
				// Only split an inlined name when its prefix appears >= 2 times
				// among unique inlined names in this CGU so single-use names stay
				// verbatim inside __llgo_pcln_data.
				if pfx, rest := splitSymPrefix(rel.Value); len(pfx) >= 6 && rest != "" && batch.InlPfxCounts[pfx] >= 2 {
					rawPfx := g.internRaw(pfx)
					idx := g.internAtom(compactAtom{
						SymKey:       "I\x00" + rel.Value,
						Tag:          compactStrTagDot,
						ParentIsAtom: false,
						ParentIdx:    rawPfx,
						Text:         rest,
					})
					tgts[ri] = compactRelocTarget{IsAtom: true, Idx: idx}
				} else {
					idx := g.internAtom(compactAtom{
						SymKey: "I\x00" + rel.Value,
						Tag:    0,
						Text:   rel.Value,
					})
					tgts[ri] = compactRelocTarget{IsAtom: true, Idx: idx}
				}
			}
		}
		g.Targets[fi] = tgts
	}
	return g
}
