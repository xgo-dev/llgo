package dag

import (
	"slices"
	"sync"

	"github.com/xgo-dev/llgo/internal/compiler"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
)

const (
	defaultAsyncDiskWorkers  = 4
	defaultAsyncDiskQueueCap = 16
)

// asyncDiskWriter offloads non-blocking DiskCache and StatIndex writes onto a
// bounded worker pool so serialization and atomic temp-file+rename I/O overlap
// with compilation and linking. Every submitted task is drained via Flush or
// Close before Build returns, ensuring crash-safe atomic publish and zero
// leaked goroutines.
type asyncDiskWriter struct {
	ch        chan func()
	inFlight  sync.WaitGroup
	workersWG sync.WaitGroup
	closeOnce sync.Once
}

func newAsyncDiskWriter(workers, queueCap int) *asyncDiskWriter {
	if workers < 1 {
		workers = 1
	}
	if queueCap < workers {
		queueCap = workers
	}
	w := &asyncDiskWriter{
		ch: make(chan func(), queueCap),
	}
	w.workersWG.Add(workers)
	for range workers {
		go func() {
			defer w.workersWG.Done()
			for fn := range w.ch {
				fn()
				w.inFlight.Done()
			}
		}()
	}
	return w
}

// Go schedules fn on the bounded async writer pool, or runs it inline if w is nil.
func (w *asyncDiskWriter) Go(fn func()) {
	if fn == nil {
		return
	}
	if w == nil {
		fn()
		return
	}
	w.inFlight.Add(1)
	w.ch <- fn
}

// Flush waits until all currently queued disk writes have completed without
// closing the worker pool.
func (w *asyncDiskWriter) Flush() {
	if w == nil {
		return
	}
	w.inFlight.Wait()
}

// Close drains all pending writes and joins every worker goroutine.
func (w *asyncDiskWriter) Close() {
	if w == nil {
		return
	}
	w.closeOnce.Do(func() {
		close(w.ch)
		w.workersWG.Wait()
	})
}

func snapshotDiskL2Index(e *l2Entry) diskL2Index {
	asmSigs, asmGoAsmH, asmSymAliases := e.asmMetaSnapshot()
	return diskL2Index{
		Version:       diskFrontendCacheVersion,
		SummaryDigest: e.summaryDigest,
		SrcBytes:      e.srcBytes,
		HasPkgInit:    e.hasPkgInit,
		DefinesMain:   e.definesMain,
		HasGCRoots:    e.hasGCRoots,
		HasTypelinks:  e.hasTypelinks,
		GoVersion:     e.goVersion,
		CgoMeta:       toDiskCgoMeta(e.cgoMeta),
		HasAsm:        e.hasAsm,
		AsmSigs:       asmSigs,
		AsmGoAsmH:     asmGoAsmH,
		AsmSymAliases: asmSymAliases,
	}
}

func enqueueSaveDiskL1L2(w *asyncDiskWriter, dc *DiskCache, l1Key, l2Key [32]byte, l1 *l1Entry, l2 *l2Entry, pkg *goir.Package) {
	if dc == nil {
		return
	}
	var rec diskL2Index
	hasL2 := l2 != nil
	if hasL2 {
		rec = snapshotDiskL2Index(l2)
	}
	// Encode compact export IR upfront so asyncDiskWriter holds only []byte
	// (never *goir.Package) for general packages and l2.releaseFullPkg() can
	// drop full GoIR immediately after lowering without waiting for disk I/O.
	var exportRaw []byte
	var runtimeFullPkg *goir.Package
	if pkg != nil {
		var already bool
		exportRaw, already = encodeDiskL2ExportIR(dc, l2Key, pkg)
		if hasL2 {
			if already {
				l2.markExportSaved(true)
			} else if len(exportRaw) > 0 {
				l2.setExportRaw(exportRaw)
			}
		}
		if pkg.PkgPath() == "runtime" && pkg.IsFrozen() {
			// Offload full frozen runtime GoIR encoding onto the async disk
			// worker pool so front:runtime unblocks downstream packages without
			// paying full-package serialization on the critical path.
			runtimeFullPkg = pkg
		}
	}
	w.Go(func() {
		if l1 != nil {
			saveDiskL1(dc, l1Key, l1)
		}
		if hasL2 {
			saveDiskL2IndexRecord(dc, l2Key, rec)
		}
		if len(exportRaw) > 0 {
			if saved, readable := saveDiskL2ExportIRBytes(dc, l2Key, exportRaw); saved && hasL2 {
				l2.markExportSaved(readable)
			}
		}
	})
	if runtimeFullPkg != nil {
		enqueueSaveDiskL2FullPkg(w, dc, l2Key, runtimeFullPkg, false)
	}
}

func enqueueSaveDiskL2Summary(w *asyncDiskWriter, dc *DiskCache, l2Key [32]byte, raw []byte, l2 *l2Entry) {
	if dc == nil || len(raw) == 0 {
		return
	}
	w.Go(func() {
		if saveDiskL2Summary(dc, l2Key, raw) && l2 != nil {
			l2.summarySaved.Store(true)
		}
	})
}

func enqueueSaveDiskL2ExportIR(w *asyncDiskWriter, dc *DiskCache, l2Key [32]byte, pkg *goir.Package, l2 *l2Entry) {
	if dc == nil || pkg == nil {
		return
	}
	exportRaw, already := encodeDiskL2ExportIR(dc, l2Key, pkg)
	if already {
		if l2 != nil {
			l2.markExportSaved(true)
		}
		return
	}
	if len(exportRaw) == 0 {
		return
	}
	if l2 != nil {
		l2.setExportRaw(exportRaw)
	}
	w.Go(func() {
		if saved, readable := saveDiskL2ExportIRBytes(dc, l2Key, exportRaw); saved && l2 != nil {
			l2.markExportSaved(readable)
		}
	})
}

func enqueueSaveDiskL2FullPkg(w *asyncDiskWriter, dc *DiskCache, l2Key [32]byte, pkg *goir.Package, overwrite bool) {
	if dc == nil || pkg == nil || !pkg.IsFrozen() {
		return
	}
	w.Go(func() {
		if fullRaw := encodeDiskL2FullPkg(dc, l2Key, pkg, overwrite); len(fullRaw) > 0 {
			saveDiskL2FullPkgBytes(dc, l2Key, fullRaw, overwrite)
		}
	})
}

func enqueueSaveDiskPlan(w *asyncDiskWriter, dc *DiskCache, planKey [32]byte, result *compiler.AnalyzeResult) {
	if dc == nil || result == nil || result.Facts == nil {
		return
	}
	w.Go(func() {
		saveDiskPlan(dc, planKey, result)
	})
}

func enqueueStoreKeyManifest(w *asyncDiskWriter, dc *DiskCache, manifestKey [32]byte, keys [][32]byte) {
	if dc == nil || len(keys) == 0 {
		return
	}
	cp := slices.Clone(keys)
	w.Go(func() {
		storeKeyManifest(dc, manifestKey, cp)
	})
}

func pushBuildVerifyIR(enabled bool) func() {
	if !enabled {
		return func() {}
	}
	goir.PushVerify()
	lir.PushVerify()
	return func() {
		lir.PopVerify()
		goir.PopVerify()
	}
}

// LastMetrics returns a copy of the BuildMetrics recorded by the most recent
// Build or BuildWithMetrics call on d (useful when driving via build.Session).
func (d *Driver) LastMetrics() *BuildMetrics {
	if d == nil {
		return nil
	}
	d.metricsMu.Lock()
	defer d.metricsMu.Unlock()
	if d.lastMetrics == nil {
		return nil
	}
	cp := *d.lastMetrics
	return &cp
}

func (d *Driver) setLastMetrics(m *BuildMetrics) {
	if d == nil || m == nil {
		return
	}
	cp := *m
	d.metricsMu.Lock()
	d.lastMetrics = &cp
	d.metricsMu.Unlock()
}
