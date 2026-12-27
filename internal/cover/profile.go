package cover

import (
	"bufio"
	"cmp"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// ProfileBlock is one basic-block coverage entry from a Go coverage profile.
type ProfileBlock struct {
	File      string
	StartLine uint32
	StartCol  uint32
	EndLine   uint32
	EndCol    uint32
	NumStmt   uint32
	Count     uint64
}

// Profile is a parsed Go text coverage profile (`mode: set|count|atomic`).
type Profile struct {
	Mode   Mode
	Blocks []ProfileBlock
}

type blockKey struct {
	file      string
	startLine uint32
	startCol  uint32
	endLine   uint32
	endCol    uint32
	numStmt   uint32
}

// ParseProfile parses a Go text coverage profile from r.
func ParseProfile(r io.Reader) (*Profile, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	if !sc.Scan() {
		if err := sc.Err(); err != nil {
			return nil, fmt.Errorf("cover: read profile: %w", err)
		}
		return nil, fmt.Errorf("cover: empty coverage profile")
	}
	header := strings.TrimSpace(sc.Text())
	modeStr, ok := strings.CutPrefix(header, "mode: ")
	if !ok {
		return nil, fmt.Errorf("cover: invalid coverage profile header %q", header)
	}
	mode, err := ParseMode(modeStr)
	if err != nil {
		return nil, err
	}

	prof := &Profile{Mode: mode}
	lineNum := 1
	for sc.Scan() {
		lineNum++
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		blk, err := parseProfileLine(line)
		if err != nil {
			return nil, fmt.Errorf("cover: line %d: %w", lineNum, err)
		}
		prof.Blocks = append(prof.Blocks, blk)
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("cover: scan profile: %w", err)
	}
	return prof, nil
}

func parseProfileLine(line string) (ProfileBlock, error) {
	// Format: <file>:<l0>.<c0>,<l1>.<c1> <numStmt> <count>
	fields := strings.Fields(line)
	if len(fields) != 3 {
		return ProfileBlock{}, fmt.Errorf("malformed profile line %q", line)
	}
	fileAndPos := fields[0]
	colon := strings.LastIndexByte(fileAndPos, ':')
	if colon <= 0 {
		return ProfileBlock{}, fmt.Errorf("missing ':' in %q", fileAndPos)
	}
	file := fileAndPos[:colon]
	posRange := fileAndPos[colon+1:]
	startStr, endStr, ok := strings.Cut(posRange, ",")
	if !ok {
		return ProfileBlock{}, fmt.Errorf("missing ',' in range %q", posRange)
	}
	l0, c0, err := parseLineCol(startStr)
	if err != nil {
		return ProfileBlock{}, err
	}
	l1, c1, err := parseLineCol(endStr)
	if err != nil {
		return ProfileBlock{}, err
	}
	numStmt, err := strconv.ParseUint(fields[1], 10, 32)
	if err != nil {
		return ProfileBlock{}, fmt.Errorf("invalid statement count %q: %w", fields[1], err)
	}
	count, err := strconv.ParseUint(fields[2], 10, 64)
	if err != nil {
		return ProfileBlock{}, fmt.Errorf("invalid execution count %q: %w", fields[2], err)
	}
	return ProfileBlock{
		File:      file,
		StartLine: l0,
		StartCol:  c0,
		EndLine:   l1,
		EndCol:    c1,
		NumStmt:   uint32(numStmt),
		Count:     count,
	}, nil
}

func parseLineCol(s string) (uint32, uint32, error) {
	ls, cs, ok := strings.Cut(s, ".")
	if !ok {
		return 0, 0, fmt.Errorf("malformed line.col %q", s)
	}
	l, err := strconv.ParseUint(ls, 10, 32)
	if err != nil {
		return 0, 0, fmt.Errorf("invalid line %q: %w", ls, err)
	}
	c, err := strconv.ParseUint(cs, 10, 32)
	if err != nil {
		return 0, 0, fmt.Errorf("invalid col %q: %w", cs, err)
	}
	return uint32(l), uint32(c), nil
}

// ParseProfileFile reads and parses a Go coverage profile file from disk.
func ParseProfileFile(path string) (*Profile, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return ParseProfile(f)
}

// Summary returns covered statements, total statements, and coverage percentage.
func (p *Profile) Summary() (covered, total uint64, percent float64) {
	if p == nil {
		return 0, 0, 0
	}
	for _, b := range p.Blocks {
		total += uint64(b.NumStmt)
		if b.Count > 0 {
			covered += uint64(b.NumStmt)
		}
	}
	if total > 0 {
		percent = 100.0 * float64(covered) / float64(total)
	}
	return covered, total, percent
}

// WriteProfile writes p in standard Go coverage profile text format to w.
func WriteProfile(w io.Writer, p *Profile) error {
	if p == nil {
		return fmt.Errorf("cover: nil profile")
	}
	if _, err := fmt.Fprintf(w, "mode: %s\n", p.Mode); err != nil {
		return err
	}
	for _, b := range p.Blocks {
		count := b.Count
		if p.Mode == ModeSet && count > 0 {
			count = 1
		}
		if _, err := fmt.Fprintf(w, "%s:%d.%d,%d.%d %d %d\n",
			b.File, b.StartLine, b.StartCol, b.EndLine, b.EndCol, b.NumStmt, count); err != nil {
			return err
		}
	}
	return nil
}

// MergeProfiles reads all coverage profiles in inputPaths, merges block counts
// according to mode, sorts blocks deterministically, and writes the combined
// Go coverage profile to outPath.
func MergeProfiles(mode Mode, inputPaths []string, outPath string) error {
	if _, err := ParseMode(string(mode)); err != nil {
		return err
	}
	merged := make(map[blockKey]uint64)
	for _, inPath := range inputPaths {
		if strings.TrimSpace(inPath) == "" {
			continue
		}
		p, err := ParseProfileFile(inPath)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return fmt.Errorf("cover: merge %s: %w", inPath, err)
		}
		for _, b := range p.Blocks {
			k := blockKey{
				file:      b.File,
				startLine: b.StartLine,
				startCol:  b.StartCol,
				endLine:   b.EndLine,
				endCol:    b.EndCol,
				numStmt:   b.NumStmt,
			}
			if mode == ModeSet {
				if b.Count > 0 {
					merged[k] = 1
				} else if _, exists := merged[k]; !exists {
					merged[k] = 0
				}
				continue
			}
			cur := merged[k]
			if b.Count > math.MaxUint32 || cur > math.MaxUint32-b.Count {
				merged[k] = math.MaxUint32
			} else {
				merged[k] = cur + b.Count
			}
		}
	}

	blocks := make([]ProfileBlock, 0, len(merged))
	for k, c := range merged {
		blocks = append(blocks, ProfileBlock{
			File:      k.file,
			StartLine: k.startLine,
			StartCol:  k.startCol,
			EndLine:   k.endLine,
			EndCol:    k.endCol,
			NumStmt:   k.numStmt,
			Count:     c,
		})
	}
	slices.SortFunc(blocks, func(a, b ProfileBlock) int {
		if a.File != b.File {
			return strings.Compare(a.File, b.File)
		}
		if a.StartLine != b.StartLine {
			return cmp.Compare(a.StartLine, b.StartLine)
		}
		if a.StartCol != b.StartCol {
			return cmp.Compare(a.StartCol, b.StartCol)
		}
		if a.EndLine != b.EndLine {
			return cmp.Compare(a.EndLine, b.EndLine)
		}
		return cmp.Compare(a.EndCol, b.EndCol)
	})

	if dir := filepath.Dir(outPath); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("cover: create profile dir %s: %w", dir, err)
		}
	}
	outFile, err := os.Create(outPath)
	if err != nil {
		return fmt.Errorf("cover: create %s: %w", outPath, err)
	}
	bw := bufio.NewWriter(outFile)
	if err := WriteProfile(bw, &Profile{Mode: mode, Blocks: blocks}); err != nil {
		_ = outFile.Close()
		return fmt.Errorf("cover: write %s: %w", outPath, err)
	}
	if err := bw.Flush(); err != nil {
		_ = outFile.Close()
		return fmt.Errorf("cover: flush %s: %w", outPath, err)
	}
	if err := outFile.Close(); err != nil {
		return fmt.Errorf("cover: close %s: %w", outPath, err)
	}
	return nil
}
