package objpcln

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"slices"
	"strings"
)

// compactPool is a single front-coded, dict-compressed string pool shared by
// all functions in a CGU (embedded mode) or across an external .pclntab image.
//
// Binary layout:
//
//	+0: int32   rootRel   (PC-rel from pool+0 to NUL-terminated root C-string, or 0)
//	+4: byte    poolFlags (bit 0 = wideOff: uint32 block offsets instead of uint16)
//	+5: ULEB128 count     (number of entries)
//	    if count > 32: (numBlocks-1) little-endian uint16/uint32 offsets from blocksBase
//	    blocksBase: count entries in sorted order (32 entries per restart block):
//	      i%32 == 0: [ULEB128(encLen)][dict-encoded bytes]
//	      i%32 != 0: [byte lcp][ULEB128(encLen)][dict-encoded bytes]
//
// Entries starting with 0x01 represent root-relative file paths: decoding
// replaces the leading 0x01 with (root + "/"), or "/" when root == "/".
type compactPool struct {
	Root    string
	Entries []string
	Index   map[string]uint32
	Bytes   []byte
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

func splitDirSrcRoot(path string) (root, rel string, ok bool) {
	if idx := strings.Index(path, "/src/"); idx >= 6 && idx+5 < len(path) {
		return path[:idx+4], path[idx+5:], true
	}
	return "", "", false
}

// pickCompactRoot chooses a canonical multi-CGU directory root (/src, /pkg/mod,
// or workspace root preceding /internal/, /cmd/, /pkg/, /vendor/, etc.) that
// maximizes byte savings across unique file paths while keeping __llgo_pcln_str
// small and linker-mergeable across CGUs.
func pickCompactRoot(seenFiles map[string]struct{}) string {
	cands := make(map[string]struct{})
	for fp := range seenFiles {
		if !strings.HasPrefix(fp, "/") {
			continue
		}
		if root, _, ok := splitDirSrcRoot(fp); ok {
			cands[root] = struct{}{}
			continue
		}
		if idx := strings.Index(fp, "/pkg/mod/"); idx >= 1 && idx+9 < len(fp) {
			cands[fp[:idx+8]] = struct{}{}
			continue
		}
		for _, mark := range []string{"/internal/", "/cmd/", "/pkg/", "/vendor/", "/arena/", "/test/", "/runtime/"} {
			if idx := strings.Index(fp, mark); idx >= 6 {
				cands[fp[:idx]] = struct{}{}
			}
		}
	}
	var best string
	bestScore := 0
	for cand := range cands {
		cnt := 0
		pfx := cand + "/"
		for fp := range seenFiles {
			if strings.HasPrefix(fp, pfx) {
				cnt++
			}
		}
		if cnt == 0 {
			continue
		}
		score := cnt * len(cand)
		if strings.HasSuffix(cand, "/src") || strings.HasSuffix(cand, "/pkg/mod") {
			score += cnt * 8
		}
		if score > bestScore || (score == bestScore && cand < best) {
			best = cand
			bestScore = score
		}
	}
	return best
}

// splitSymPrefix splits a formatted Go symbol into its tightest reusable prefix
// and suffix joined by '.':
//   - "pkg/path.(*Type).Method" -> ("pkg/path.(*Type)", "Method")
//   - "rtti.eq.Foo"             -> ("rtti.eq", "Foo")
//   - "rtti.thunk.Foo"          -> ("rtti.thunk", "Foo")
//   - "pkg/path.Func"           -> ("pkg/path", "Func")
func splitSymPrefix(sym string) (string, string) {
	if idx := strings.LastIndex(sym, ")."); idx > 0 && idx+2 < len(sym) {
		return sym[:idx+1], sym[idx+2:]
	}
	return splitPkgPrefix(sym)
}

// splitPkgPrefix splits a formatted Go symbol at the package-path boundary
// (ignoring method receivers), providing a shared fallback prefix when a
// receiver type has only one method in the CGU.
func splitPkgPrefix(sym string) (string, string) {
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

func (p *compactPool) fileKey(fp string) string {
	if p != nil && p.Root != "" && strings.HasPrefix(fp, p.Root+"/") {
		return "\x01" + fp[len(p.Root)+1:]
	}
	return fp
}

func (p *compactPool) lookup(s string) (uint32, bool) {
	if p == nil || p.Index == nil {
		return 0, false
	}
	idx, ok := p.Index[s]
	return idx, ok
}

// lookupSymPrefix looks up sym in p as a full shared name, then by receiver
// prefix, then by package prefix.
func (p *compactPool) lookupSymPrefix(sym string) (idx uint32, rest string, isShared, inPool bool) {
	if sym == "" {
		return 0, "", false, false
	}
	if i, ok := p.lookup(sym); ok {
		return i, "", true, true
	}
	if rp, rr := splitSymPrefix(sym); len(rp) >= 5 && rr != "" {
		if i, ok := p.lookup(rp); ok {
			return i, rr, false, true
		}
	}
	if pp, pr := splitPkgPrefix(sym); len(pp) >= 5 && pr != "" {
		if i, ok := p.lookup(pp); ok {
			return i, pr, false, true
		}
	}
	return 0, sym, false, false
}

// buildCompactPool constructs a sorted front-coded + dict-compressed string
// pool for funcs. When shareAllInl is false (embedded per-CGU objects), only
// multi-use names and multi-use prefixes (count >= 2) enter the pool so
// single-use names and single-method receiver prefixes stay inside their
// owning function payload and dead-strip cleanly with it.
func buildCompactPool(funcs []*FuncRecord, shareAllInl bool) *compactPool {
	if len(funcs) == 0 {
		return &compactPool{}
	}

	seenFiles := make(map[string]struct{})
	nameCounts := make(map[string]int, len(funcs))
	recvCounts := make(map[string]int, len(funcs))
	pkgCounts := make(map[string]int, len(funcs))
	countSym := func(sym string) {
		if sym == "" {
			return
		}
		nameCounts[sym]++
		if rp, rr := splitSymPrefix(sym); len(rp) >= 5 && rr != "" {
			recvCounts[rp]++
		}
		if pp, pr := splitPkgPrefix(sym); len(pp) >= 5 && pr != "" {
			pkgCounts[pp]++
		}
	}
	for _, f := range funcs {
		countSym(f.GoName)
		for _, fp := range f.Files {
			seenFiles[fp] = struct{}{}
		}
		for _, nm := range f.InlNames {
			countSym(nm)
		}
	}

	p := &compactPool{Root: pickCompactRoot(seenFiles)}
	strSet := make(map[string]struct{}, len(seenFiles)+len(funcs))
	addStr := func(s string) {
		strSet[s] = struct{}{}
	}
	addSymOrPfx := func(sym string, forceFull bool) {
		if sym == "" {
			return
		}
		if forceFull || nameCounts[sym] >= 2 {
			addStr(sym)
			return
		}
		if rp, rr := splitSymPrefix(sym); len(rp) >= 5 && rr != "" && recvCounts[rp] >= 2 {
			addStr(rp)
			return
		}
		if pp, pr := splitPkgPrefix(sym); len(pp) >= 5 && pr != "" && pkgCounts[pp] >= 2 {
			addStr(pp)
		}
	}

	for _, f := range funcs {
		addSymOrPfx(f.GoName, false)
		for _, fp := range f.Files {
			// Guard against any synthetic path starting with 0x01.
			if strings.HasPrefix(fp, "\x01") {
				continue
			}
			addStr(p.fileKey(fp))
		}
		for _, nm := range f.InlNames {
			if nm == "" {
				addStr("")
				continue
			}
			addSymOrPfx(nm, shareAllInl)
		}
	}

	if len(strSet) == 0 {
		p.Root = ""
		return p
	}

	entries := make([]string, 0, len(strSet))
	for s := range strSet {
		entries = append(entries, s)
	}
	slices.Sort(entries)
	p.Entries = entries
	p.Index = make(map[string]uint32, len(entries))
	for i, s := range entries {
		p.Index[s] = uint32(i)
	}

	// Only keep Root if at least one pool entry actually uses it.
	usesRoot := false
	for _, s := range entries {
		if strings.HasPrefix(s, "\x01") {
			usesRoot = true
			break
		}
	}
	if !usesRoot {
		p.Root = ""
	}

	numBlocks := (len(entries) + compactPoolBlockSz - 1) / compactPoolBlockSz
	blockOffs := make([]uint32, numBlocks)
	var dataBuf []byte
	var encTmp []byte
	var prev string
	for i, s := range entries {
		if i%compactPoolBlockSz == 0 {
			blockOffs[i/compactPoolBlockSz] = uint32(len(dataBuf))
			encTmp = encodeCompactDict(encTmp[:0], s)
			dataBuf = appendULEB128(dataBuf, uint64(len(encTmp)))
			dataBuf = append(dataBuf, encTmp...)
		} else {
			lcp := 0
			lim := min(len(prev), len(s), 255)
			for lcp < lim && prev[lcp] == s[lcp] {
				lcp++
			}
			encTmp = encodeCompactDict(encTmp[:0], s[lcp:])
			dataBuf = append(dataBuf, byte(lcp))
			dataBuf = appendULEB128(dataBuf, uint64(len(encTmp)))
			dataBuf = append(dataBuf, encTmp...)
		}
		prev = s
	}

	var flags byte
	wideOff := numBlocks > 1 && blockOffs[numBlocks-1] > 0xffff
	if wideOff {
		flags |= compactPoolFlagWide
	}

	var buf []byte
	buf = append(buf, 0, 0, 0, 0) // int32 rootRel placeholder
	buf = append(buf, flags)
	buf = appendULEB128(buf, uint64(len(entries)))
	if numBlocks > 1 {
		if wideOff {
			var u32 [4]byte
			for b := 1; b < numBlocks; b++ {
				binary.LittleEndian.PutUint32(u32[:], blockOffs[b])
				buf = append(buf, u32[:]...)
			}
		} else {
			var u16 [2]byte
			for b := 1; b < numBlocks; b++ {
				binary.LittleEndian.PutUint16(u16[:], uint16(blockOffs[b]))
				buf = append(buf, u16[:]...)
			}
		}
	}
	buf = append(buf, dataBuf...)
	p.Bytes = buf
	return p
}
