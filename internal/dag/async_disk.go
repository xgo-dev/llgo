package dag

import (
	"encoding/json"
	"slices"
	"sync"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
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

func saveDiskL2IndexRecord(dc *DiskCache, l2Key [32]byte, rec diskL2Index) {
	if dc == nil {
		return
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return
	}
	_, _ = dc.PutBytes(deriveDiskKey("llgo-disk-l2idx-v2", l2Key), raw)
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
	w.Go(func() {
		if l1 != nil {
			saveDiskL1(dc, l1Key, l1)
		}
		if hasL2 {
			saveDiskL2IndexRecord(dc, l2Key, rec)
		}
		if pkg != nil && saveDiskL2ExportIR(dc, l2Key, pkg) && hasL2 {
			l2.exportSaved.Store(true)
		}
	})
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
	w.Go(func() {
		if saveDiskL2ExportIR(dc, l2Key, pkg) && l2 != nil {
			l2.exportSaved.Store(true)
		}
	})
}

func enqueueSaveDiskPlan(w *asyncDiskWriter, dc *DiskCache, planKey [32]byte, facts *ipa.ProgramFacts) {
	if dc == nil || facts == nil {
		return
	}
	w.Go(func() {
		saveDiskPlan(dc, planKey, facts)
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
