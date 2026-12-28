package dag

import (
	"crypto/sha256"
	"slices"
	"strings"
	"sync"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/goir"
)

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
	s := sym
	if strings.IndexByte(s, '[') >= 0 {
		var b strings.Builder
		b.Grow(len(s))
		depth := 0
		for i := 0; i < len(s); i++ {
			switch s[i] {
			case '[':
				depth++
			case ']':
				if depth > 0 {
					depth--
				}
			default:
				if depth == 0 {
					b.WriteByte(s[i])
				}
			}
		}
		s = b.String()
	}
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

// gcFlagsDepIndex precomputes O(P+E+S) cross-package inline dependency
// adjacency once per preparedBuild so computePkgCodegenConfig never rescans all
// packages per caller. When any reachable package's L2 summary is missing or
// unreadable on disk (warm IPA-plan hit with evicted l2sum sidecar), queries
// fail closed by keying on all reachable packages.
type gcFlagsDepIndex struct {
	allReachable []string
	adj          map[string][]string
	missingSum   map[string]bool
	mu           sync.Mutex
	closureCache map[string][]string
}

func buildGCFlagsDepIndex(prep *preparedBuild, diskCache *DiskCache) *gcFlagsDepIndex {
	idx := &gcFlagsDepIndex{
		adj:          make(map[string][]string, len(prep.reachableOrder)),
		missingSum:   make(map[string]bool),
		closureCache: make(map[string][]string, len(prep.reachableOrder)),
	}
	if prep == nil {
		return idx
	}
	reachSet := make(map[string]bool, len(prep.reachableOrder))
	for _, rp := range prep.reachableOrder {
		if !reachSet[rp] {
			reachSet[rp] = true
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

	// Project direct import edges through pruned non-codegen intermediates once
	// so idx.adj stays O(P + E + S) instead of O(P^2).
	prunedCache := make(map[string][]string)
	var directReachableImports func(pkg string, visiting map[string]bool) []string
	directReachableImports = func(pkg string, visiting map[string]bool) []string {
		if cached, ok := prunedCache[pkg]; ok {
			return cached
		}
		if visiting[pkg] {
			return nil
		}
		visiting[pkg] = true
		node := prep.nodeByPkg[pkg]
		if node == nil {
			delete(visiting, pkg)
			return nil
		}
		var out []string
		seen := make(map[string]bool)
		for _, imp := range node.Imports {
			if imp == "" || imp == pkg {
				continue
			}
			if reachSet[imp] {
				if !seen[imp] {
					seen[imp] = true
					out = append(out, imp)
				}
				continue
			}
			for _, sub := range directReachableImports(imp, visiting) {
				if !seen[sub] {
					seen[sub] = true
					out = append(out, sub)
				}
			}
		}
		delete(visiting, pkg)
		if !reachSet[pkg] {
			prunedCache[pkg] = out
		}
		return out
	}

	// Pass 2: build direct package adjacency using O(1) owner lookup and
	// package-scoped IfaceSlotForPkg (preventing shared stdlib cache pollution).
	for _, rp := range idx.allReachable {
		edgeSet := make(map[string]bool)
		var edges []string
		addEdge := func(dep string) {
			if dep == "" || dep == rp || !reachSet[dep] || edgeSet[dep] {
				return
			}
			edgeSet[dep] = true
			edges = append(edges, dep)
		}
		if prep.nodeByPkg[rp] != nil {
			for _, dep := range directReachableImports(rp, make(map[string]bool)) {
				addEdge(dep)
			}
		} else if len(prep.nodeByPkg) == 0 {
			for _, dep := range prep.transDepsByPkg[rp] {
				addEdge(dep)
			}
		}
		if pkgUsesRuntimeInlineHelpers(prep, rp) {
			addEdge("runtime")
		}
		sum := sums[rp]
		if sum != nil {
			for i := range sum.Funcs {
				fs := &sum.Funcs[i]
				for _, sym := range fs.DirectCalls {
					if dep, ok := resolveSymOwnerPkg(sym, symOwner, reachSet); ok {
						addEdge(dep)
					}
				}
				for _, sym := range fs.DataRefs {
					if dep, ok := resolveSymOwnerPkg(sym, symOwner, reachSet); ok {
						addEdge(dep)
					}
				}
				if prep.facts != nil {
					for _, slot := range fs.IfaceCallSlots {
						sf := prep.facts.IfaceSlotForPkg(rp, slot)
						if mono, ok := sf.MonomorphicTarget(); ok {
							if dep, ok := resolveSymOwnerPkg(mono, symOwner, reachSet); ok {
								addEdge(dep)
							}
						}
						if bi, ok := sf.BimorphicTargets(); ok {
							if dep, ok := resolveSymOwnerPkg(bi[0], symOwner, reachSet); ok {
								addEdge(dep)
							}
							if dep, ok := resolveSymOwnerPkg(bi[1], symOwner, reachSet); ok {
								addEdge(dep)
							}
						}
					}
				}
			}
		}
		idx.adj[rp] = edges
	}
	return idx
}

func (idx *gcFlagsDepIndex) candidatesFor(pPath string) []string {
	idx.mu.Lock()
	if cached, ok := idx.closureCache[pPath]; ok {
		idx.mu.Unlock()
		return cached
	}
	idx.mu.Unlock()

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
				out = append(out, dep)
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
	} else {
		slices.Sort(out)
	}

	idx.mu.Lock()
	idx.closureCache[pPath] = out
	idx.mu.Unlock()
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
