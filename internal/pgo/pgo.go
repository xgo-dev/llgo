package pgo

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const (
	// DefaultProfileFile is the filename discovered automatically by -pgo=auto.
	DefaultProfileFile = "default.pgo"

	// DefaultHotEdgeThreshold is the minimum fraction of total CPU samples on a
	// call edge required to qualify for a PGO inlining budget boost (1%).
	DefaultHotEdgeThreshold = 0.01

	// DefaultHotCDFThreshold captures the hottest call edges accounting for the
	// top 50% of cumulative call-graph edge weight.
	DefaultHotCDFThreshold = 0.50

	// DefaultMinCDFFraction prevents tiny noise edges from receiving a full CDF
	// boost when profiles have flat distributions.
	DefaultMinCDFFraction = 0.002

	// fullBoostFraction is the sample fraction at or above which an edge gets
	// the full hot inline budget (e.g. 4x default).
	fullBoostFraction = 0.05
)

// EdgeKey identifies a directed caller -> callee call-graph edge using
// canonicalized function symbol names.
type EdgeKey struct {
	Caller string
	Callee string
}

// CallSiteKey identifies a line-specific caller:line -> callee call site.
type CallSiteKey struct {
	Caller string
	Line   int64
	Callee string
}

// FuncWeight summarizes self and cumulative CPU sample counts and normalized
// fractions for one function in a profile.
type FuncWeight struct {
	Self         uint64
	Cum          uint64
	SelfFraction float64
	CumFraction  float64
}

// Profile holds aggregated CPU sample weights extracted from a Go pprof file.
type Profile struct {
	SampleType  string
	TotalWeight uint64
	Funcs       map[string]FuncWeight
	Edges       map[EdgeKey]uint64
	CallSites   map[CallSiteKey]uint64

	edgesWithLines map[EdgeKey]bool
	hotCDFEdges    map[EdgeKey]bool
	hotPkgs        map[string]bool
}

// ResolvePath resolves a -pgo flag value ("", "off", "auto", or explicit path)
// relative to workDir and mainPkgDir. When disabled or when -pgo=auto finds no
// default.pgo file, it returns ("", false, nil).
func ResolvePath(mode, workDir, mainPkgDir string) (resolvedPath string, enabled bool, err error) {
	m := strings.TrimSpace(mode)
	if m == "" || strings.EqualFold(m, "off") {
		return "", false, nil
	}
	if strings.EqualFold(m, "auto") {
		dir := strings.TrimSpace(mainPkgDir)
		if dir == "" {
			dir = strings.TrimSpace(workDir)
		}
		if dir == "" {
			return "", false, nil
		}
		cand := filepath.Join(dir, DefaultProfileFile)
		info, serr := os.Stat(cand)
		if serr != nil {
			if errors.Is(serr, os.ErrNotExist) {
				return "", false, nil
			}
			return "", false, fmt.Errorf("pgo: stat %s: %w", cand, serr)
		}
		if info.IsDir() {
			return "", false, fmt.Errorf("pgo: %s is a directory", cand)
		}
		if abs, aerr := filepath.Abs(cand); aerr == nil {
			cand = abs
		}
		return filepath.Clean(cand), true, nil
	}

	p := m
	if !filepath.IsAbs(p) && strings.TrimSpace(workDir) != "" {
		p = filepath.Join(workDir, p)
	}
	if abs, aerr := filepath.Abs(p); aerr == nil {
		p = abs
	}
	p = filepath.Clean(p)
	info, serr := os.Stat(p)
	if serr != nil {
		return "", false, fmt.Errorf("pgo: open %q: %w", mode, serr)
	}
	if info.IsDir() {
		return "", false, fmt.Errorf("pgo: %q is a directory", mode)
	}
	return p, true, nil
}

// LoadFile reads, digests, and parses a pprof CPU profile from disk.
func LoadFile(path string) (*Profile, [32]byte, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, [32]byte{}, fmt.Errorf("pgo: read %s: %w", path, err)
	}
	digest := sha256.Sum256(data)
	prof, err := ParseBytes(data)
	if err != nil {
		return nil, [32]byte{}, fmt.Errorf("pgo: parse %s: %w", path, err)
	}
	return prof, digest, nil
}

// Parse reads and parses a raw or gzipped Go pprof CPU profile from r.
func Parse(r io.Reader) (*Profile, error) {
	if r == nil {
		return nil, errors.New("pgo: nil reader")
	}
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("pgo: read profile: %w", err)
	}
	return ParseBytes(data)
}

// ParseBytes parses a raw or gzipped Go pprof CPU protobuf payload.
func ParseBytes(data []byte) (*Profile, error) {
	raw, err := decodeRawProfile(data)
	if err != nil {
		return nil, err
	}
	valIdx, sampleType, err := selectCPUSampleIndex(raw)
	if err != nil {
		return nil, err
	}

	funcNames := make(map[uint64]string, len(raw.functions))
	for _, fn := range raw.functions {
		name, err := stringAt(raw.stringTable, fn.nameIdx)
		if err != nil {
			return nil, fmt.Errorf("pgo: function %d name: %w", fn.id, err)
		}
		if name == "" && fn.sysNameIdx != 0 {
			name, err = stringAt(raw.stringTable, fn.sysNameIdx)
			if err != nil {
				return nil, fmt.Errorf("pgo: function %d system_name: %w", fn.id, err)
			}
		}
		funcNames[fn.id] = CanonicalSymbol(name)
	}

	type resolvedFrame struct {
		funcName string
		line     int64
	}
	locFrames := make(map[uint64][]resolvedFrame, len(raw.locations))
	for _, loc := range raw.locations {
		frames := make([]resolvedFrame, 0, len(loc.lines))
		for _, ln := range loc.lines {
			if ln.functionID == 0 {
				continue
			}
			fname, ok := funcNames[ln.functionID]
			if !ok {
				return nil, fmt.Errorf("pgo: location %d references unknown function_id %d", loc.id, ln.functionID)
			}
			if fname == "" {
				continue
			}
			frames = append(frames, resolvedFrame{funcName: fname, line: ln.line})
		}
		locFrames[loc.id] = frames
	}

	prof := &Profile{
		SampleType:     sampleType,
		Funcs:          make(map[string]FuncWeight),
		Edges:          make(map[EdgeKey]uint64),
		CallSites:      make(map[CallSiteKey]uint64),
		edgesWithLines: make(map[EdgeKey]bool),
		hotCDFEdges:    make(map[EdgeKey]bool),
		hotPkgs:        make(map[string]bool),
	}

	var framesBuf []resolvedFrame
	seenFuncs := make(map[string]struct{}, 16)
	seenEdges := make(map[EdgeKey]struct{}, 16)
	seenSites := make(map[CallSiteKey]struct{}, 16)

	for si, s := range raw.samples {
		if valIdx >= len(s.values) {
			return nil, fmt.Errorf("pgo: sample %d missing value index %d (have %d)", si, valIdx, len(s.values))
		}
		v := s.values[valIdx]
		if v <= 0 {
			continue
		}
		w := uint64(v)
		prof.TotalWeight += w

		framesBuf = framesBuf[:0]
		for _, lid := range s.locationIDs {
			frames, ok := locFrames[lid]
			if !ok {
				return nil, fmt.Errorf("pgo: sample %d references unknown location_id %d", si, lid)
			}
			framesBuf = append(framesBuf, frames...)
		}
		if len(framesBuf) == 0 {
			continue
		}

		clear(seenFuncs)
		clear(seenEdges)
		clear(seenSites)

		// Leaf frame receives self weight.
		leaf := framesBuf[0].funcName
		fw := prof.Funcs[leaf]
		fw.Self += w
		prof.Funcs[leaf] = fw

		// Every distinct frame receives cumulative weight once per sample.
		for _, fr := range framesBuf {
			if _, dup := seenFuncs[fr.funcName]; dup {
				continue
			}
			seenFuncs[fr.funcName] = struct{}{}
			cur := prof.Funcs[fr.funcName]
			cur.Cum += w
			prof.Funcs[fr.funcName] = cur
		}

		// Adjacent pairs: framesBuf[i+1] (caller) -> framesBuf[i] (callee).
		for i := 0; i+1 < len(framesBuf); i++ {
			callee := framesBuf[i].funcName
			caller := framesBuf[i+1].funcName
			callLine := framesBuf[i+1].line
			ek := EdgeKey{Caller: caller, Callee: callee}
			if _, dup := seenEdges[ek]; !dup {
				seenEdges[ek] = struct{}{}
				prof.Edges[ek] += w
			}
			if callLine > 0 {
				prof.edgesWithLines[ek] = true
				sk := CallSiteKey{Caller: caller, Line: callLine, Callee: callee}
				if _, dup := seenSites[sk]; !dup {
					seenSites[sk] = struct{}{}
					prof.CallSites[sk] += w
				}
			}
		}
	}

	if prof.TotalWeight > 0 {
		totalF := float64(prof.TotalWeight)
		for name, fw := range prof.Funcs {
			fw.SelfFraction = float64(fw.Self) / totalF
			fw.CumFraction = float64(fw.Cum) / totalF
			prof.Funcs[name] = fw
		}
		prof.computeHotSets()
	}
	return prof, nil
}

func selectCPUSampleIndex(raw *rawProfile) (int, string, error) {
	if len(raw.sampleTypes) == 0 {
		return 0, "", errors.New("pgo: profile has no sample_type entries")
	}
	cpuIdx := -1
	samplesIdx := -1
	for i, st := range raw.sampleTypes {
		typ, err := stringAt(raw.stringTable, st.typeIdx)
		if err != nil {
			return 0, "", fmt.Errorf("pgo: sample_type[%d].type: %w", i, err)
		}
		unit, err := stringAt(raw.stringTable, st.unitIdx)
		if err != nil {
			return 0, "", fmt.Errorf("pgo: sample_type[%d].unit: %w", i, err)
		}
		if typ == "cpu" && unit == "nanoseconds" && cpuIdx < 0 {
			cpuIdx = i
		}
		if typ == "samples" && unit == "count" && samplesIdx < 0 {
			samplesIdx = i
		}
	}
	if cpuIdx >= 0 {
		return cpuIdx, "cpu/nanoseconds", nil
	}
	if samplesIdx >= 0 {
		return samplesIdx, "samples/count", nil
	}
	return 0, "", errors.New("pgo: profile is not a CPU profile (expected cpu/nanoseconds or samples/count sample_type)")
}

// WithIndexes restores the derived profile indexes omitted when a compiler
// request is serialized. The input may be shared by concurrent actions. Never
// modify it, and reuse a parsed profile when its indexes are already present.
func (p *Profile) WithIndexes() *Profile {
	if p == nil || p.edgesWithLines != nil && p.hotCDFEdges != nil && p.hotPkgs != nil {
		return p
	}
	cp := *p
	cp.edgesWithLines = make(map[EdgeKey]bool)
	for k := range p.CallSites {
		if k.Line > 0 {
			cp.edgesWithLines[EdgeKey{Caller: k.Caller, Callee: k.Callee}] = true
		}
	}
	cp.hotCDFEdges = make(map[EdgeKey]bool)
	cp.hotPkgs = make(map[string]bool)
	cp.computeHotSets()
	return &cp
}

func (p *Profile) computeHotSets() {
	if p == nil || p.TotalWeight == 0 || len(p.Edges) == 0 {
		return
	}
	type rankedEdge struct {
		key    EdgeKey
		weight uint64
	}
	ranked := make([]rankedEdge, 0, len(p.Edges))
	var totalEdgeWeight uint64
	for k, w := range p.Edges {
		if w == 0 {
			continue
		}
		ranked = append(ranked, rankedEdge{key: k, weight: w})
		totalEdgeWeight += w
	}
	slices.SortFunc(ranked, func(a, b rankedEdge) int {
		if a.weight != b.weight {
			if a.weight > b.weight {
				return -1
			}
			return 1
		}
		if a.key.Caller != b.key.Caller {
			return strings.Compare(a.key.Caller, b.key.Caller)
		}
		return strings.Compare(a.key.Callee, b.key.Callee)
	})

	totalF := float64(p.TotalWeight)
	var cum uint64
	for _, re := range ranked {
		frac := float64(re.weight) / totalF
		inCDF := totalEdgeWeight > 0 && float64(cum)/float64(totalEdgeWeight) < DefaultHotCDFThreshold && frac >= DefaultMinCDFFraction
		if inCDF {
			p.hotCDFEdges[re.key] = true
		}
		if inCDF || frac >= DefaultHotEdgeThreshold {
			if pkg := PkgPathFromSymbol(re.key.Callee); pkg != "" {
				p.hotPkgs[pkg] = true
			}
		}
		cum += re.weight
	}
}

// CanonicalSymbol normalizes Go pprof symbol names (such as
// "example.com/pkg.(*T).Method") into LLGo's canonical GoIR symbol form
// ("(*example.com/pkg.T).Method") so both gc and LLGo CPU profiles match.
func CanonicalSymbol(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}
	// Convert "pkg.(*Type).Method" -> "(*pkg.Type).Method".
	if idx := strings.Index(name, ".(*"); idx > 0 {
		pkg := name[:idx]
		rest := name[idx+3:] // "Type).Method"
		if closeIdx := strings.Index(rest, ")."); closeIdx > 0 {
			return "(*" + pkg + "." + rest
		}
	}
	return name
}

// altValueMethodName converts LLGo's value-receiver method symbol
// "(example.com/pkg.T).Method" into gc pprof's "example.com/pkg.T.Method".
func altValueMethodName(sym string) (string, bool) {
	if !strings.HasPrefix(sym, "(") || strings.HasPrefix(sym, "(*") {
		return "", false
	}
	closeIdx := strings.Index(sym, ").")
	if closeIdx <= 1 {
		return "", false
	}
	return sym[1:closeIdx] + "." + sym[closeIdx+2:], true
}

func symbolCandidates(sym string) [2]string {
	c := CanonicalSymbol(sym)
	if alt, ok := altValueMethodName(c); ok {
		return [2]string{c, alt}
	}
	return [2]string{c, ""}
}

// PkgPathFromSymbol extracts the Go package path from a canonical symbol name
// (e.g. "example.com/pkg.Foo" -> "example.com/pkg",
// "(*example.com/pkg.T).M" -> "example.com/pkg").
func PkgPathFromSymbol(sym string) string {
	s := CanonicalSymbol(sym)
	if s == "" {
		return ""
	}
	if strings.HasPrefix(s, "(*") {
		if end := strings.Index(s, ")."); end > 2 {
			s = s[2:end]
		}
	} else if strings.HasPrefix(s, "(") {
		if end := strings.Index(s, ")."); end > 1 {
			s = s[1:end]
		}
	}
	// Package path ends at the first '.' after the last '/'.
	slash := strings.LastIndexByte(s, '/')
	dot := strings.IndexByte(s[slash+1:], '.')
	if dot <= 0 {
		return ""
	}
	return s[:slash+1+dot]
}

// EdgeWeight returns the aggregated CPU sample weight for caller -> callee.
func (p *Profile) EdgeWeight(caller, callee string) uint64 {
	if p == nil {
		return 0
	}
	callers := symbolCandidates(caller)
	callees := symbolCandidates(callee)
	for _, cr := range callers {
		if cr == "" {
			continue
		}
		for _, ce := range callees {
			if ce == "" {
				continue
			}
			if w := p.Edges[EdgeKey{Caller: cr, Callee: ce}]; w > 0 {
				return w
			}
		}
	}
	return 0
}

// EdgeFraction returns the fraction of total CPU samples attributed to
// caller -> callee in [0, 1].
func (p *Profile) EdgeFraction(caller, callee string) float64 {
	if p == nil || p.TotalWeight == 0 {
		return 0
	}
	return float64(p.EdgeWeight(caller, callee)) / float64(p.TotalWeight)
}

// CallSiteWeight returns the CPU sample weight for caller:line -> callee. When
// line > 0 and the profile recorded line numbers for this edge, only exact
// line matches are returned so cold call sites to the same callee are not
// boosted. Otherwise it falls back to EdgeWeight(caller, callee).
func (p *Profile) CallSiteWeight(caller string, line int64, callee string) uint64 {
	if p == nil {
		return 0
	}
	callers := symbolCandidates(caller)
	callees := symbolCandidates(callee)
	if line > 0 {
		hasLineInfo := false
		for _, cr := range callers {
			if cr == "" {
				continue
			}
			for _, ce := range callees {
				if ce == "" {
					continue
				}
				if p.edgesWithLines[EdgeKey{Caller: cr, Callee: ce}] {
					hasLineInfo = true
				}
				if w := p.CallSites[CallSiteKey{Caller: cr, Line: line, Callee: ce}]; w > 0 {
					return w
				}
			}
		}
		if hasLineInfo {
			return 0
		}
	}
	return p.EdgeWeight(caller, callee)
}

// CallSiteFraction returns the normalized CPU sample fraction in [0, 1] for
// caller:line -> callee.
func (p *Profile) CallSiteFraction(caller string, line int64, callee string) float64 {
	if p == nil || p.TotalWeight == 0 {
		return 0
	}
	return float64(p.CallSiteWeight(caller, line, callee)) / float64(p.TotalWeight)
}

// FuncSelfFraction returns the normalized self CPU sample fraction for sym.
func (p *Profile) FuncSelfFraction(sym string) float64 {
	if p == nil {
		return 0
	}
	for _, cand := range symbolCandidates(sym) {
		if cand == "" {
			continue
		}
		if fw, ok := p.Funcs[cand]; ok {
			return fw.SelfFraction
		}
	}
	return 0
}

// FuncCumFraction returns the normalized cumulative CPU sample fraction for sym.
func (p *Profile) FuncCumFraction(sym string) float64 {
	if p == nil {
		return 0
	}
	for _, cand := range symbolCandidates(sym) {
		if cand == "" {
			continue
		}
		if fw, ok := p.Funcs[cand]; ok {
			return fw.CumFraction
		}
	}
	return 0
}

func (p *Profile) isInHotCDF(caller, callee string) bool {
	if p == nil {
		return false
	}
	callers := symbolCandidates(caller)
	callees := symbolCandidates(callee)
	for _, cr := range callers {
		if cr == "" {
			continue
		}
		for _, ce := range callees {
			if ce == "" {
				continue
			}
			if p.hotCDFEdges[EdgeKey{Caller: cr, Callee: ce}] {
				return true
			}
		}
	}
	return false
}

// IsHotEdge reports whether caller:line -> callee meets the PGO hotness
// threshold minFraction (or DefaultHotEdgeThreshold when minFraction <= 0) or
// lies in the top-50% cumulative hot-edge CDF.
func (p *Profile) IsHotEdge(caller string, line int64, callee string, minFraction float64) bool {
	if p == nil || p.TotalWeight == 0 {
		return false
	}
	if minFraction <= 0 {
		minFraction = DefaultHotEdgeThreshold
	}
	frac := p.CallSiteFraction(caller, line, callee)
	if frac <= 0 {
		return false
	}
	if frac >= minFraction {
		return true
	}
	return p.isInHotCDF(caller, callee) && frac >= DefaultMinCDFFraction
}

// HotBudget computes the PGO-adjusted inline cost budget for caller:line ->
// callee given baseCost and hotMaxCost. Cold call sites return baseCost
// unchanged. Warm-to-hot edges scale from 2*baseCost up to hotMaxCost.
func (p *Profile) HotBudget(caller string, line int64, callee string, baseCost, hotMaxCost int32) int32 {
	if p == nil || p.TotalWeight == 0 || hotMaxCost <= baseCost {
		return baseCost
	}
	frac := p.CallSiteFraction(caller, line, callee)
	if frac <= 0 {
		return baseCost
	}
	inCDF := p.isInHotCDF(caller, callee) && frac >= DefaultMinCDFFraction
	if !inCDF && frac < DefaultHotEdgeThreshold {
		return baseCost
	}
	if inCDF || frac >= fullBoostFraction {
		return hotMaxCost
	}
	minHot := min(baseCost*2, hotMaxCost)
	span := float64(hotMaxCost - minHot)
	ratio := (frac - DefaultHotEdgeThreshold) / (fullBoostFraction - DefaultHotEdgeThreshold)
	return minHot + int32(span*ratio)
}

// HotEdgesMap returns a flat map keyed by "caller->callee" containing all edges
// at or above minFraction (or DefaultHotEdgeThreshold when <= 0).
func (p *Profile) HotEdgesMap(minFraction float64) map[string]uint64 {
	if p == nil || p.TotalWeight == 0 {
		return nil
	}
	if minFraction <= 0 {
		minFraction = DefaultHotEdgeThreshold
	}
	out := make(map[string]uint64)
	totalF := float64(p.TotalWeight)
	for k, w := range p.Edges {
		frac := float64(w) / totalF
		if frac >= minFraction || (p.hotCDFEdges[k] && frac >= DefaultMinCDFFraction) {
			out[k.Caller+"->"+k.Callee] = w
		}
	}
	return out
}

// HasHotCalleeInPkg reports whether pkgPath contains at least one hot callee
// referenced by a hot edge in the profile.
func (p *Profile) HasHotCalleeInPkg(pkgPath string) bool {
	if p == nil || pkgPath == "" {
		return false
	}
	return p.hotPkgs[pkgPath]
}
