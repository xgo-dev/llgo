package objpcln

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// ErrNoPCLNTable reports that an executable contains no embedded .llgo_pcln section.
var ErrNoPCLNTable = errors.New("objpcln: no embedded .llgo_pcln section found")

// DecodedPayload is the decoded representation of one function's ULEB128 payload.
type DecodedPayload struct {
	GoName    string
	Files     []string
	Lines     []LineEntry
	InlNames  []string
	InlRanges []InlinedSite
}

// SymbolEntry describes one linked function record in a SymbolTable.
type SymbolEntry struct {
	LinkedPC uint64
	FnSize   uint32
	Flags    uint32
	Payload  *DecodedPayload
}

// SymbolFrame is one logical stack frame resolved from a program counter.
type SymbolFrame struct {
	Func    string
	File    string
	Line    int
	Entry   uint64
	Inlined bool
	Skip    bool
}

// SymbolTable holds sorted function PCLN records loaded from either an
// executable's embedded .llgo_pcln section or an external .pclntab file.
type SymbolTable struct {
	Entries  []SymbolEntry
	AnchorPC uint64
	Source   string
}

// DecodePayload decodes a single self-delimiting ULEB128 payload produced by
// EncodePayload and returns the decoded payload and number of bytes consumed.
func DecodePayload(raw []byte) (*DecodedPayload, int, error) {
	p := 0
	readU := func() (uint64, error) {
		v, n := binary.Uvarint(raw[p:])
		if n <= 0 {
			return 0, errors.New("objpcln: truncated or invalid ULEB128")
		}
		p += n
		return v, nil
	}
	readStr := func() (string, error) {
		n, err := readU()
		if err != nil {
			return "", err
		}
		if n > uint64(len(raw)-p) {
			return "", errors.New("objpcln: string exceeds payload bounds")
		}
		s := string(raw[p : p+int(n)])
		p += int(n)
		return s, nil
	}

	goName, err := readStr()
	if err != nil {
		return nil, 0, err
	}
	numFiles, err := readU()
	if err != nil {
		return nil, 0, err
	}
	if numFiles > uint64(len(raw)-p) {
		return nil, 0, errors.New("objpcln: file count exceeds payload bounds")
	}
	files := make([]string, int(numFiles))
	for i := range files {
		s, err := readStr()
		if err != nil {
			return nil, 0, err
		}
		files[i] = s
	}

	numLines, err := readU()
	if err != nil {
		return nil, 0, err
	}
	if numLines > uint64(len(raw)-p)/3 {
		return nil, 0, errors.New("objpcln: line count exceeds payload bounds")
	}
	lines := make([]LineEntry, int(numLines))
	var curPC uint32
	for i := range lines {
		delta, err := readU()
		if err != nil {
			return nil, 0, err
		}
		fIdx, err := readU()
		if err != nil {
			return nil, 0, err
		}
		line, err := readU()
		if err != nil {
			return nil, 0, err
		}
		if i == 0 {
			curPC = uint32(delta)
		} else {
			curPC += uint32(delta)
		}
		lines[i] = LineEntry{
			PCOff:   curPC,
			FileIdx: uint32(fIdx),
			Line:    uint32(line),
		}
	}

	numInlNames, err := readU()
	if err != nil {
		return nil, 0, err
	}
	if numInlNames > uint64(len(raw)-p) {
		return nil, 0, errors.New("objpcln: inline name count exceeds payload bounds")
	}
	inlNames := make([]string, int(numInlNames))
	for i := range inlNames {
		s, err := readStr()
		if err != nil {
			return nil, 0, err
		}
		inlNames[i] = s
	}

	numInlRanges, err := readU()
	if err != nil {
		return nil, 0, err
	}
	if numInlRanges > uint64(len(raw)-p)/6 {
		return nil, 0, errors.New("objpcln: inline range count exceeds payload bounds")
	}
	inlRanges := make([]InlinedSite, int(numInlRanges))
	for i := range inlRanges {
		startOff, err := readU()
		if err != nil {
			return nil, 0, err
		}
		endOff, err := readU()
		if err != nil {
			return nil, 0, err
		}
		nameIdx, err := readU()
		if err != nil {
			return nil, 0, err
		}
		callFileIdx, err := readU()
		if err != nil {
			return nil, 0, err
		}
		callLine, err := readU()
		if err != nil {
			return nil, 0, err
		}
		parentPlus1, err := readU()
		if err != nil {
			return nil, 0, err
		}
		parentIdx := int32(-1)
		if parentPlus1 > 0 {
			parentIdx = int32(parentPlus1 - 1)
		}
		inlRanges[i] = InlinedSite{
			StartOff:    uint32(startOff),
			EndOff:      uint32(endOff),
			NameIdx:     uint32(nameIdx),
			CallFileIdx: uint32(callFileIdx),
			CallLine:    uint32(callLine),
			ParentIdx:   parentIdx,
		}
	}

	return &DecodedPayload{
		GoName:    goName,
		Files:     files,
		Lines:     lines,
		InlNames:  inlNames,
		InlRanges: inlRanges,
	}, p, nil
}

// Resolve maps a linked virtual PC to one or more logical frames (innermost
// inlined frame first, physical frame last). Returns nil if pc is not covered.
func (t *SymbolTable) Resolve(pc uint64) []SymbolFrame {
	if t == nil || len(t.Entries) == 0 || pc == 0 {
		return nil
	}
	lo, hi := 0, len(t.Entries)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if t.Entries[mid].LinkedPC <= pc {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	idx := lo - 1
	if idx < 0 {
		return nil
	}
	ent := &t.Entries[idx]
	if ent.FnSize == 0 {
		if pc != ent.LinkedPC {
			return nil
		}
	} else if pc < ent.LinkedPC || pc >= ent.LinkedPC+uint64(ent.FnSize) {
		return nil
	}
	if ent.Payload == nil {
		return nil
	}
	return resolveEntryPayload(ent, uint32(pc-ent.LinkedPC))
}

func resolveEntryPayload(ent *SymbolEntry, pcOff uint32) []SymbolFrame {
	pl := ent.Payload
	fileAt := func(idx uint32) string {
		if int(idx) < len(pl.Files) {
			return pl.Files[idx]
		}
		return ""
	}
	inlNameAt := func(idx uint32) string {
		if int(idx) < len(pl.InlNames) {
			return pl.InlNames[idx]
		}
		return ""
	}

	leafFile := ""
	leafLine := 0
	if len(pl.Lines) > 0 {
		best := -1
		for i, le := range pl.Lines {
			if le.PCOff <= pcOff {
				best = i
			} else {
				break
			}
		}
		if best < 0 {
			best = 0
		}
		leafFile = fileAt(pl.Lines[best].FileIdx)
		leafLine = int(pl.Lines[best].Line)
	}

	// Find innermost matching inlined site covering pcOff.
	innerIdx := -1
	innerSpan := ^uint32(0)
	innerDepth := -1
	for i, r := range pl.InlRanges {
		if pcOff < r.StartOff || pcOff >= r.EndOff {
			continue
		}
		span := r.EndOff - r.StartOff
		depth := inlineChainDepth(pl.InlRanges, i)
		if depth > innerDepth || (depth == innerDepth && span < innerSpan) {
			innerIdx = i
			innerSpan = span
			innerDepth = depth
		}
	}

	skip := ent.Flags&FlagSkip != 0
	if innerIdx < 0 {
		return []SymbolFrame{{
			Func:  pl.GoName,
			File:  leafFile,
			Line:  leafLine,
			Entry: ent.LinkedPC,
			Skip:  skip,
		}}
	}

	var frames []SymbolFrame
	curFile, curLine := leafFile, leafLine
	seen := make([]bool, len(pl.InlRanges))
	cur := innerIdx
	for cur >= 0 && cur < len(pl.InlRanges) && !seen[cur] {
		seen[cur] = true
		site := pl.InlRanges[cur]
		frames = append(frames, SymbolFrame{
			Func:    inlNameAt(site.NameIdx),
			File:    curFile,
			Line:    curLine,
			Entry:   ent.LinkedPC,
			Inlined: true,
			Skip:    skip,
		})
		curFile = fileAt(site.CallFileIdx)
		curLine = int(site.CallLine)
		cur = int(site.ParentIdx)
	}
	frames = append(frames, SymbolFrame{
		Func:  pl.GoName,
		File:  curFile,
		Line:  curLine,
		Entry: ent.LinkedPC,
		Skip:  skip,
	})
	return frames
}

func inlineChainDepth(ranges []InlinedSite, idx int) int {
	depth := 0
	cur := idx
	for steps := 0; cur >= 0 && cur < len(ranges) && steps < len(ranges); steps++ {
		depth++
		cur = int(ranges[cur].ParentIdx)
	}
	return depth
}

func sortAndDedupEntries(entries []SymbolEntry) []SymbolEntry {
	slices.SortFunc(entries, func(a, b SymbolEntry) int {
		if a.LinkedPC != b.LinkedPC {
			if a.LinkedPC < b.LinkedPC {
				return -1
			}
			return 1
		}
		if a.FnSize != b.FnSize {
			if a.FnSize > b.FnSize {
				return -1
			}
			return 1
		}
		return 0
	})
	out := entries[:0]
	for _, e := range entries {
		if len(out) > 0 && out[len(out)-1].LinkedPC == e.LinkedPC {
			continue
		}
		out = append(out, e)
	}
	return out
}

// LoadSymbolTable loads PCLN symbol metadata from targetPath and/or an explicit
// external .pclntab path. If explicitPCLNTab is empty, it inspects targetPath
// for external .pclntab magic first, then an embedded .llgo_pcln section, and
// finally falls back to an adjacent "<targetPath>.pclntab" sidecar.
func LoadSymbolTable(targetPath, explicitPCLNTab string) (*SymbolTable, error) {
	if explicitPCLNTab != "" {
		binPath := targetPath
		if binPath == explicitPCLNTab {
			binPath = ""
		}
		return LoadExternalSymbolTable(explicitPCLNTab, binPath)
	}
	if targetPath == "" {
		return nil, errors.New("objpcln: missing binary or pclntab path")
	}
	if isExternalPCLNFile(targetPath) {
		return LoadExternalSymbolTable(targetPath, "")
	}
	tbl, err := LoadEmbeddedSymbolTable(targetPath)
	if err == nil {
		return tbl, nil
	}
	if errors.Is(err, ErrNoPCLNTable) {
		sidecar := targetPath + ".pclntab"
		if st, serr := os.Stat(sidecar); serr == nil && !st.IsDir() {
			return LoadExternalSymbolTable(sidecar, targetPath)
		}
	}
	return nil, err
}

func isExternalPCLNFile(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	var magic [8]byte
	if _, err := io.ReadFull(f, magic[:]); err != nil {
		return false
	}
	return string(magic[:]) == ExternalMagic
}

// LoadExternalSymbolTable reads and verifies an external .pclntab sidecar file.
// When binPath is non-empty, the sidecar's binary pairing fingerprint is verified
// against binPath.
func LoadExternalSymbolTable(pclntabPath, binPath string) (*SymbolTable, error) {
	sidecarData, err := os.ReadFile(pclntabPath)
	if err != nil {
		return nil, fmt.Errorf("objpcln: read pclntab %s: %w", pclntabPath, err)
	}
	var binData []byte
	if binPath != "" {
		binData, err = os.ReadFile(binPath)
		if err != nil {
			return nil, fmt.Errorf("objpcln: read binary %s: %w", binPath, err)
		}
	}
	hdr, extEntries, payloads, err := ParseAndVerifyExternalPCLN(sidecarData, binData)
	if err != nil {
		return nil, err
	}
	readAtVM := func(addr uint64) ([]byte, bool) {
		if addr >= uint64(len(payloads)) {
			return nil, false
		}
		return payloads[addr:], true
	}
	entries := make([]SymbolEntry, 0, len(extEntries))
	for _, ee := range extEntries {
		raw := payloads[ee.PayloadOffset : ee.PayloadOffset+ee.PayloadLen]
		var pl *DecodedPayload
		var err error
		if ee.Flags&FlagCompact != 0 {
			pl, err = DecodeCompactPayload(uint64(ee.PayloadOffset), raw, ee.Flags, readAtVM)
		} else {
			pl, _, err = DecodePayload(raw)
		}
		if err != nil {
			return nil, fmt.Errorf("objpcln: decode external payload for 0x%x: %w", ee.LinkedPC, err)
		}
		entries = append(entries, SymbolEntry{
			LinkedPC: ee.LinkedPC,
			FnSize:   ee.FnSize,
			Flags:    ee.Flags,
			Payload:  pl,
		})
	}
	return &SymbolTable{
		Entries:  sortAndDedupEntries(entries),
		AnchorPC: hdr.AnchorPC,
		Source:   pclntabPath,
	}, nil
}

var (
	rawHexLineRe  = regexp.MustCompile(`^(\s*)(0[xX][0-9a-fA-F]+)\s*$`)
	rawPCFrameRe  = regexp.MustCompile(`\?\?\?\s*\[pc=(0[xX][0-9a-fA-F]+)\](?:\s*\[[^\]]+\])?(?:\(\.\.\.\))?$`)
	rawInlinePCRe = regexp.MustCompile(`\bpc=(0[xX][0-9a-fA-F]+)\b`)
	rawPosLineRe  = regexp.MustCompile(`^\s*\?\?\?:0$`)
)

// SymbolizeStream reads stack trace lines or raw hex PCs from r, resolves
// addresses against tbl (after subtracting slide), and writes symbolized output to w.
func SymbolizeStream(r io.Reader, w io.Writer, tbl *SymbolTable, slide uint64) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 4096), 4<<20)
	skipRawPos := false
	for sc.Scan() {
		line := sc.Text()
		if skipRawPos && rawPosLineRe.MatchString(line) {
			skipRawPos = false
			continue
		}
		skipRawPos = false

		if m := rawHexLineRe.FindStringSubmatch(line); m != nil {
			if pc, err := strconv.ParseUint(strings.TrimPrefix(strings.TrimPrefix(m[2], "0x"), "0X"), 16, 64); err == nil {
				if frames := resolveWithSlide(tbl, pc, slide); len(frames) > 0 {
					writeSymbolizedFrames(w, m[1], frames)
					continue
				}
			}
		}

		if m := rawPCFrameRe.FindStringSubmatchIndex(line); m != nil {
			hexStr := line[m[2]:m[3]]
			if pc, err := parseHexUint64(hexStr); err == nil {
				if frames := resolveWithSlide(tbl, pc, slide); len(frames) > 0 {
					prefix := line[:m[0]]
					writeSymbolizedFrames(w, prefix, frames)
					skipRawPos = true
					continue
				}
			}
		}

		if m := rawInlinePCRe.FindStringSubmatchIndex(line); m != nil {
			hexStr := line[m[2]:m[3]]
			if pc, err := parseHexUint64(hexStr); err == nil {
				if frames := resolveWithSlide(tbl, pc, slide); len(frames) > 0 {
					f := frames[0]
					loc := formatFrameLoc(f)
					if _, err := fmt.Fprintf(w, "%s  # %s %s\n", line, f.Func, loc); err != nil {
						return err
					}
					continue
				}
			}
		}

		if _, err := fmt.Fprintln(w, line); err != nil {
			return err
		}
	}
	return sc.Err()
}

func resolveWithSlide(tbl *SymbolTable, pc, slide uint64) []SymbolFrame {
	if tbl == nil || pc < slide {
		return nil
	}
	adj := pc - slide
	if frames := tbl.Resolve(adj); len(frames) > 0 {
		return frames
	}
	if adj > 0 {
		return tbl.Resolve(adj - 1)
	}
	return nil
}

func writeSymbolizedFrames(w io.Writer, prefix string, frames []SymbolFrame) {
	for _, f := range frames {
		fmt.Fprintf(w, "%s%s(...)\n", prefix, f.Func)
		fmt.Fprintf(w, "%s\t%s\n", prefix, formatFrameLoc(f))
	}
}

func formatFrameLoc(f SymbolFrame) string {
	file := f.File
	if file == "" {
		file = "???"
	}
	return fmt.Sprintf("%s:%d", file, f.Line)
}
