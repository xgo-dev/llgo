package dag

import (
	"sync/atomic"

	"github.com/xgo-dev/llgo/internal/goir"
)

func (e *l2Entry) setExportRaw(raw []byte) {
	if e == nil || len(raw) == 0 || e.exportSaved.Load() {
		return
	}
	e.pkgMu.Lock()
	if !e.exportSaved.Load() && len(e.exportRaw) == 0 {
		e.exportRaw = raw
	}
	e.pkgMu.Unlock()
}

func (e *l2Entry) markExportSaved(diskReadable bool) {
	if e == nil {
		return
	}
	e.pkgMu.Lock()
	e.exportSaved.Store(true)
	if diskReadable {
		e.exportRaw = nil
	}
	e.pkgMu.Unlock()
}

func (e *l2Entry) hasExportBackup() bool {
	if e == nil {
		return false
	}
	if e.exportSaved.Load() {
		return true
	}
	e.pkgMu.Lock()
	ok := e.exportPkg != nil || len(e.exportRaw) > 0
	e.pkgMu.Unlock()
	return ok
}

func (e *l2Entry) clearExportRawIfSaved() {
	if e == nil || !e.exportSaved.Load() {
		return
	}
	e.pkgMu.Lock()
	e.exportRaw = nil
	e.pkgMu.Unlock()
}

func (e *l2Entry) clearEncodedImport() {
	if e == nil {
		return
	}
	e.pkgMu.Lock()
	p := e.pkg
	exp := e.exportPkg
	e.pkgMu.Unlock()
	p.ClearEncodedImport()
	exp.ClearEncodedImport()
}

func (e *l2Entry) loadExportOrDiskPkg(diskCache *DiskCache) *goir.Package {
	e.pkgMu.Lock()
	p := e.pkg
	if p == nil {
		p = e.exportPkg
	}
	raw := e.exportRaw
	e.pkgMu.Unlock()
	if p != nil {
		return p
	}
	if len(raw) > 0 {
		if exp, err := goir.DecodeExportedBodies(raw); err == nil {
			e.pkgMu.Lock()
			if e.exportPkg == nil {
				e.exportPkg = exp
			}
			p = e.exportPkg
			e.pkgMu.Unlock()
			return p
		}
	}
	if exp, ok := loadDiskL2ExportIR(diskCache, e.l2Key); ok {
		e.pkgMu.Lock()
		if e.exportPkg == nil {
			e.exportPkg = exp
		}
		p = e.exportPkg
		e.pkgMu.Unlock()
		return p
	}
	return nil
}

func releaseL2Entry(prep *preparedBuild, p string, l2 *l2Entry) {
	if l2 == nil {
		return
	}
	if prep != nil && prep.facts != nil && prep.facts.IsSharedStdPkg(p) {
		if l2.hasExportBackup() {
			l2.releaseFullPkg()
		}
		l2.clearEncodedImport()
		return
	}
	l2.releasePkg()
	l2.clearExportRawIfSaved()
}

func releaseUnreachableL2Pkgs(prep *preparedBuild) {
	if prep == nil || len(prep.l2ByPkg) == 0 {
		return
	}
	reachable := make(map[string]struct{}, len(prep.reachableOrder))
	for _, p := range prep.reachableOrder {
		reachable[p] = struct{}{}
	}
	for p, l2 := range prep.l2ByPkg {
		if _, ok := reachable[p]; ok {
			continue
		}
		releaseL2Entry(prep, p, l2)
	}
}

// pkgReleaseTracker reference-counts live GoIR package consumers during Stage
// 4-6 codegen on both normal (!ForceRebuild) and forced builds so each
// package's frozen *goir.Package is released as soon as both its own midend
// and every missed importing midend finish, reusing prep.transDepsByPkg.
// When missedIndices is non-nil (after probeCachedReachableCGUs), L3-cache-hit
// packages are released immediately if no missed importer depends on them, or
// demoted to compact export IR (releaseFullPkg) immediately if only needed as
// exporters.
type pkgReleaseTracker struct {
	prep       *preparedBuild
	remaining  map[string]*atomic.Int32
	hasRuntime bool
}

func newPkgReleaseTracker(prep *preparedBuild, missedIndices []int, plans []pkgCodegenPlan) *pkgReleaseTracker {
	if prep == nil || len(prep.reachableOrder) == 0 {
		return nil
	}
	rem := make(map[string]*atomic.Int32, len(prep.reachableOrder))
	for _, p := range prep.reachableOrder {
		rem[p] = &atomic.Int32{}
	}
	hasRuntime := rem["runtime"] != nil

	active := make(map[string]bool, len(prep.reachableOrder))
	goCached := make(map[string]bool)
	addActive := func(idx int) {
		if idx < 0 || idx >= len(prep.reachableOrder) {
			return
		}
		p := prep.reachableOrder[idx]
		if active[p] {
			return
		}
		active[p] = true
		if idx < len(plans) && len(plans[idx].goReady) > 0 {
			goCached[p] = true
		}
		rem[p].Add(1) // Package's own midend action.
		sawRT := p == "runtime"
		for _, dep := range prep.transDepsByPkg[p] {
			if dep == p {
				continue
			}
			if c := rem[dep]; c != nil {
				c.Add(1)
				if dep == "runtime" {
					sawRT = true
				}
			}
		}
		if hasRuntime && !sawRT {
			rem["runtime"].Add(1)
		}
	}

	if missedIndices != nil {
		for _, idx := range missedIndices {
			addActive(idx)
		}
	} else {
		for i := range prep.reachableOrder {
			addActive(i)
		}
	}

	for _, p := range prep.reachableOrder {
		l2 := prep.l2ByPkg[p]
		if l2 == nil {
			continue
		}
		if rem[p].Load() == 0 {
			releaseL2Entry(prep, p, l2)
			continue
		}
		if (!active[p] || goCached[p]) && l2.hasExportBackup() {
			l2.releaseFullPkg()
		}
	}
	return &pkgReleaseTracker{prep: prep, remaining: rem, hasRuntime: hasRuntime}
}

func (t *pkgReleaseTracker) done(pkgPath string) {
	if t == nil {
		return
	}
	releaseIfZero := func(p string) {
		if c := t.remaining[p]; c != nil && c.Add(-1) == 0 {
			releaseL2Entry(t.prep, p, t.prep.l2ByPkg[p])
		}
	}
	releaseIfZero(pkgPath)
	sawRT := pkgPath == "runtime"
	for _, dep := range t.prep.transDepsByPkg[pkgPath] {
		if dep == pkgPath {
			continue
		}
		releaseIfZero(dep)
		if dep == "runtime" {
			sawRT = true
		}
	}
	if t.hasRuntime && !sawRT {
		releaseIfZero("runtime")
	}
}

func releaseAllL2Pkgs(prep *preparedBuild) {
	if prep == nil {
		return
	}
	for p, l2 := range prep.l2ByPkg {
		releaseL2Entry(prep, p, l2)
	}
}

func releasePreparedForLink(prep *preparedBuild) {
	if prep == nil {
		return
	}
	releaseAllL2Pkgs(prep)
	if prep.factsEncoding != nil {
		_ = prep.factsEncoding.Close()
	}
	prep.l1ByPkg = nil
	prep.l2ByPkg = nil
	prep.facts = nil
	prep.factsEncoding = nil
	prep.nodeByPkg = nil
	prep.transDepsByPkg = nil
	prep.effectiveOverlay = nil
	prep.pkgOverrides = nil
}
