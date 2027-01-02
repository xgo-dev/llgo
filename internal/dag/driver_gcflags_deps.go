package dag

import (
	"crypto/sha256"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/goir"
)

// stripGenericTypeArgs removes balanced [...] generic type argument lists from
// an LLGo symbol while ignoring brackets inside double-quoted or backtick-quoted
// struct tags (e.g. `(*dep.Box[struct{X int "["}]).M`).
func stripGenericTypeArgs(s string) string {
	if strings.IndexByte(s, '[') < 0 {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	depth := 0
	inDoubleQuote := false
	inBacktick := false
	escaped := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inDoubleQuote {
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == '"' {
				inDoubleQuote = false
			}
			if depth == 0 {
				b.WriteByte(c)
			}
			continue
		}
		if inBacktick {
			if c == '`' {
				inBacktick = false
			}
			if depth == 0 {
				b.WriteByte(c)
			}
			continue
		}
		switch c {
		case '"':
			inDoubleQuote = true
			if depth == 0 {
				b.WriteByte(c)
			}
		case '`':
			inBacktick = true
			if depth == 0 {
				b.WriteByte(c)
			}
		case '[':
			depth++
		case ']':
			if depth > 0 {
				depth--
			}
		default:
			if depth == 0 {
				b.WriteByte(c)
			}
		}
	}
	return b.String()
}

// resolveSymOwnerPkg maps an LLGo symbol to its owning package in O(1) expected
// time using the prebuilt symbol table and right-to-left dot prefix probes.
func resolveSymOwnerPkg(sym string, symOwner map[string]string, pkgSet map[string]bool) (string, bool) {
	if sym == "" {
		return "", false
	}
	if symOwner != nil {
		if p, ok := symOwner[sym]; ok {
			return p, true
		}
	}
	s := stripGenericTypeArgs(sym)
	if strings.HasPrefix(s, "(*") {
		if closeIdx := strings.IndexByte(s, ')'); closeIdx > 2 {
			s = s[2:closeIdx]
		}
	} else if strings.HasPrefix(s, "(") {
		if closeIdx := strings.IndexByte(s, ')'); closeIdx > 1 {
			s = s[1:closeIdx]
		}
	}
	slashIdx := strings.LastIndexByte(s, '/')
	for idx := strings.LastIndexByte(s, '.'); idx > slashIdx && idx > 0; idx = strings.LastIndexByte(s[:idx], '.') {
		cand := s[:idx]
		if pkgSet[cand] {
			return cand, true
		}
	}
	return "", false
}

// gcFlagsDepIndex precomputes an immutable O(P+E+S) cross-package inline
// dependency graph once per preparedBuild. Pruned non-codegen intermediate
// packages remain shared traversal nodes in adj (avoiding fan-in/fan-out
// flattening blowup) and are filtered out when yielding reachable candidates.
// Closures are computed on demand without caching O(P^2) transitive lists.
// When any visited reachable package's L2 summary is missing or unreadable on
// disk (warm IPA-plan hit with evicted l2sum sidecar), queries fail closed by
// keying on all reachable packages.
type gcFlagsDepIndex struct {
	allReachable []string
	reachSet     map[string]bool
	adj          map[string][]string
	missingSum   map[string]bool
}

func buildGCFlagsDepIndex(prep *preparedBuild, diskCache *DiskCache) *gcFlagsDepIndex {
	idx := &gcFlagsDepIndex{
		reachSet:   make(map[string]bool),
		adj:        make(map[string][]string),
		missingSum: make(map[string]bool),
	}
	if prep == nil {
		return idx
	}
	idx.reachSet = make(map[string]bool, len(prep.reachableOrder))
	idx.adj = make(map[string][]string, len(prep.reachableOrder))
	for _, rp := range prep.reachableOrder {
		if !idx.reachSet[rp] {
			idx.reachSet[rp] = true
			idx.allReachable = append(idx.allReachable, rp)
		}
	}
	slices.Sort(idx.allReachable)

	// Pass 1: load each reachable package's summary once and index defined syms.
	sums := make(map[string]*goir.RawSummary, len(idx.allReachable))
	symOwner := make(map[string]string, len(idx.allReachable)*16)
	for _, rp := range idx.allReachable {
		sum := loadL2RawSummary(prep.l2ByPkg[rp], diskCache)
		if sum == nil {
			idx.missingSum[rp] = true
			continue
		}
		sums[rp] = sum
		for i := range sum.Funcs {
			if sum.Funcs[i].IsDecl {
				continue
			}
			if sym := sum.Funcs[i].Sym; sym != "" {
				symOwner[sym] = rp
			}
		}
	}

	// Queue pruned non-codegen intermediates so each shared intermediate node is
	// added to idx.adj at most once (keeping total graph edges O(P+E+S)).
	prunedQueued := make(map[string]bool)
	var prunedQueue []string
	enqueuePruned := func(pkg string) {
		if pkg == "" || idx.reachSet[pkg] || prunedQueued[pkg] {
			return
		}
		if prep.nodeByPkg[pkg] == nil {
			return
		}
		prunedQueued[pkg] = true
		prunedQueue = append(prunedQueue, pkg)
	}

	// Pass 2: build direct package adjacency using O(1) owner lookup and
	// package-scoped IfaceSlotForPkg (preventing shared stdlib cache pollution).
	for _, rp := range idx.allReachable {
		edgeSet := make(map[string]bool)
		var edges []string
		addEdge := func(dep string) {
			if dep == "" || dep == rp || edgeSet[dep] {
				return
			}
			if !idx.reachSet[dep] {
				if prep.nodeByPkg[dep] == nil {
					return
				}
				enqueuePruned(dep)
			}
			edgeSet[dep] = true
			edges = append(edges, dep)
		}
		if node := prep.nodeByPkg[rp]; node != nil {
			for _, dep := range node.Imports {
				addEdge(dep)
			}
		} else if len(prep.nodeByPkg) == 0 {
			for _, dep := range prep.transDepsByPkg[rp] {
				if idx.reachSet[dep] {
					addEdge(dep)
				}
			}
		}
		if pkgUsesRuntimeInlineHelpers(prep, rp) && idx.reachSet["runtime"] {
			addEdge("runtime")
		}
		sum := sums[rp]
		if sum != nil {
			for i := range sum.Funcs {
				fs := &sum.Funcs[i]
				for _, sym := range fs.DirectCalls {
					if dep, ok := resolveSymOwnerPkg(sym, symOwner, idx.reachSet); ok {
						addEdge(dep)
					}
				}
				for _, sym := range fs.DataRefs {
					if dep, ok := resolveSymOwnerPkg(sym, symOwner, idx.reachSet); ok {
						addEdge(dep)
					}
				}
				if prep.facts != nil {
					for _, slot := range fs.IfaceCallSlots {
						sf := prep.facts.IfaceSlotForPkg(rp, slot)
						if mono, ok := sf.MonomorphicTarget(); ok {
							if dep, ok := resolveSymOwnerPkg(mono, symOwner, idx.reachSet); ok {
								addEdge(dep)
							}
						}
						if bi, ok := sf.BimorphicTargets(); ok {
							if dep, ok := resolveSymOwnerPkg(bi[0], symOwner, idx.reachSet); ok {
								addEdge(dep)
							}
							if dep, ok := resolveSymOwnerPkg(bi[1], symOwner, idx.reachSet); ok {
								addEdge(dep)
							}
						}
					}
				}
			}
		}
		idx.adj[rp] = edges
	}

	// Populate direct import edges for shared pruned intermediate nodes once.
	for len(prunedQueue) > 0 {
		cur := prunedQueue[0]
		prunedQueue = prunedQueue[1:]
		node := prep.nodeByPkg[cur]
		if node == nil {
			continue
		}
		edgeSet := make(map[string]bool, len(node.Imports))
		var edges []string
		for _, dep := range node.Imports {
			if dep == "" || dep == cur || edgeSet[dep] {
				continue
			}
			if !idx.reachSet[dep] {
				if prep.nodeByPkg[dep] == nil {
					continue
				}
				enqueuePruned(dep)
			}
			edgeSet[dep] = true
			edges = append(edges, dep)
		}
		idx.adj[cur] = edges
	}
	return idx
}

func (idx *gcFlagsDepIndex) candidatesFor(pPath string) []string {
	seen := map[string]bool{pPath: true}
	var out []string
	queue := []string{pPath}
	failClosed := false
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if idx.missingSum[cur] {
			failClosed = true
			break
		}
		for _, dep := range idx.adj[cur] {
			if !seen[dep] {
				seen[dep] = true
				if idx.reachSet[dep] {
					out = append(out, dep)
				}
				queue = append(queue, dep)
			}
		}
	}
	if failClosed {
		out = make([]string, 0, len(idx.allReachable))
		for _, rp := range idx.allReachable {
			if rp != pPath {
				out = append(out, rp)
			}
		}
		return out
	}
	slices.Sort(out)
	return out
}

func (p *preparedBuild) getGCFlagsDepIndex(diskCache *DiskCache) *gcFlagsDepIndex {
	p.gcDepIdxOnce.Do(func() {
		p.gcDepIdx = buildGCFlagsDepIndex(p, diskCache)
	})
	return p.gcDepIdx
}

func inlineCandidateCalleePkgs(prep *preparedBuild, diskCache *DiskCache, pPath string) []string {
	if prep == nil {
		return nil
	}
	return prep.getGCFlagsDepIndex(diskCache).candidatesFor(pPath)
}

func computePkgCodegenConfig(baseCodegenCfg [32]byte, cfg build.Config, prep *preparedBuild, diskCache *DiskCache, pPath string) ([32]byte, error) {
	pkgCfg := StringOverridesConfig(baseCodegenCfg, prep.pkgOverrides[pPath])
	pkgGC, err := resolvePkgGCFlags(cfg, prep, pPath)
	if err != nil {
		return [32]byte{}, err
	}
	rtHooksDisabled := false
	if len(cfg.GCFlags) > 0 && pPath != "runtime" && cfg.OptLevel != build.OptO0 && !pkgGC.DisableOpt && !pkgGC.DisableInline {
		rtHooksDisabled, err = resolveRuntimeHooksDisabled(cfg, prep)
		if err != nil {
			return [32]byte{}, err
		}
	}
	var depChanges []string
	var depBytes []byte
	if len(cfg.GCFlags) > 0 && prep != nil {
		for _, dep := range inlineCandidateCalleePkgs(prep, diskCache, pPath) {
			depGC, depErr := resolvePkgGCFlags(cfg, prep, dep)
			if depErr != nil {
				return [32]byte{}, depErr
			}
			if depGC.DisableInline || depGC.DisableOpt || depGC.SaturatingFloatToInt != pkgGC.SaturatingFloatToInt {
				depChanges = append(depChanges, dep)
				depBytes = append(depBytes, gcFlagsOptionsByte(depGC))
			}
		}
	}
	if pkgGC.SaturatingFloatToInt || pkgGC.DisableInline || pkgGC.DisableOpt || rtHooksDisabled || len(depChanges) > 0 {
		h := sha256.New()
		h.Write([]byte("llgo-pkg-gcflags-v3\x00"))
		h.Write(pkgCfg[:])
		var extra byte
		if rtHooksDisabled {
			extra = 1
		}
		h.Write([]byte{gcFlagsOptionsByte(pkgGC), extra})
		for i, dep := range depChanges {
			h.Write([]byte(dep))
			h.Write([]byte{0, depBytes[i]})
		}
		h.Sum(pkgCfg[:0])
	}
	if cfg.PCLNMode == build.PCLNExternal && cfg.PCLNLoad == build.PCLNLoadBackground && !prep.facts.IsSharedStdPkg(pPath) {
		pkgCfg = sha256.Sum256(append(pkgCfg[:], 'B'))
	}
	if pPath == prep.entryPkgPath {
		pkgCfg = StartupConfig(pkgCfg, prep.facts.ProgramCaps().RuntimeInitFlags)
	}
	if cfg.OptLevel != build.OptO0 && !pkgGC.DisableOpt && !pkgGC.DisableInline && !rtHooksDisabled && pkgUsesRuntimeInlineHelpers(prep, pPath) {
		pkgCfg = runtimeInlineConfig(pkgCfg, prep.l2ByPkg["runtime"].l2Key)
	}
	if prep != nil && prep.memProfilePruned {
		if pPath == "runtime" {
			pkgCfg = sha256.Sum256(append(pkgCfg[:], 'P'))
		} else if cfg.OptLevel != build.OptO0 && cfg.OptLevel != build.OptOs && cfg.OptLevel != build.OptOz &&
			!pkgGC.DisableOpt && !pkgGC.DisableInline && !rtHooksDisabled && !cfg.SanitizerEnabled() {
			pkgCfg = sha256.Sum256(append(pkgCfg[:], 'M'))
		}
	}
	return pkgCfg, nil
}

func pkgUsesRuntimeInlineHelpers(prep *preparedBuild, pkgPath string) bool {
	if prep == nil || pkgPath == "" || pkgPath == "runtime" || prep.l2ByPkg["runtime"] == nil {
		return false
	}
	switch pkgPath {
	case "sync", "sync/atomic", "reflect", "internal/abi", "crypto/subtle", "internal/runtime/sys":
		return true
	}
	if node := prep.nodeByPkg[pkgPath]; node != nil {
		for _, imp := range node.Imports {
			switch imp {
			case "runtime", "internal/abi", "internal/runtime/sys":
				return true
			}
		}
	}
	return false
}

func runtimeInlineConfig(config [32]byte, rtL2Key [32]byte) [32]byte {
	h := sha256.New()
	h.Write([]byte("llgo-rt-inline-v1\x00"))
	h.Write(config[:])
	h.Write(rtL2Key[:])
	var out [32]byte
	h.Sum(out[:0])
	return out
}
