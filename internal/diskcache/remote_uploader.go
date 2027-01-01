package diskcache

import (
	"context"
	"os"
	"sync"
	"time"
)

const (
	// remoteCircuitBreakerThreshold trips the per-DiskCache session breaker
	// after this many consecutive remote transport or server errors.
	remoteCircuitBreakerThreshold = 4

	defaultRemoteUploadWorkers  = 4
	defaultRemoteUploadQueueCap = 256
	defaultRemoteFlushTimeout   = 10 * time.Second
)

type remoteUploadTask struct {
	actionID [32]byte
	outputID [32]byte
	size     int64
	dPath    string
}

type remoteUploader struct {
	cache      *DiskCache
	ch         chan remoteUploadTask
	mu         sync.Mutex
	closed     bool
	pending    int
	drainedCh  chan struct{}
	workersWG  sync.WaitGroup
	closeOnce  sync.Once
	closedDone chan struct{}
	stopCtx    context.Context
	stopFn     context.CancelFunc
}

func newRemoteUploader(c *DiskCache, workers, queueCap int) *remoteUploader {
	if workers < 1 {
		workers = 1
	}
	if queueCap < 1 {
		queueCap = 1
	}
	stopCtx, stopFn := context.WithCancel(context.Background())
	u := &remoteUploader{
		cache:      c,
		ch:         make(chan remoteUploadTask, queueCap),
		closedDone: make(chan struct{}),
		stopCtx:    stopCtx,
		stopFn:     stopFn,
	}
	u.workersWG.Add(workers)
	for range workers {
		go u.run()
	}
	return u
}

func (u *remoteUploader) taskDone() {
	u.mu.Lock()
	u.pending--
	if u.pending == 0 && u.drainedCh != nil {
		close(u.drainedCh)
		u.drainedCh = nil
	}
	u.mu.Unlock()
}

func (u *remoteUploader) run() {
	defer u.workersWG.Done()
	for task := range u.ch {
		func(t remoteUploadTask) {
			defer u.taskDone()
			if !u.cache.remoteDisabled.Load() && u.stopCtx.Err() == nil {
				u.cache.uploadRemoteTask(u.stopCtx, t)
			}
		}(task)
	}
}

func (u *remoteUploader) enqueue(task remoteUploadTask) {
	if u == nil || u.cache.remoteDisabled.Load() {
		return
	}
	u.mu.Lock()
	if u.closed {
		u.mu.Unlock()
		return
	}
	select {
	case u.ch <- task:
		if u.pending == 0 {
			u.drainedCh = make(chan struct{})
		}
		u.pending++
	default:
		// Queue is full: drop upload cleanly instead of blocking build workers.
	}
	u.mu.Unlock()
}

func (u *remoteUploader) flush(timeout time.Duration) bool {
	if u == nil {
		return true
	}
	u.mu.Lock()
	ch := u.drainedCh
	u.mu.Unlock()
	if ch == nil {
		return true
	}
	if timeout <= 0 {
		<-ch
		return true
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-ch:
		return true
	case <-timer.C:
		return false
	}
}

func (u *remoteUploader) closeWithTimeout(timeout time.Duration) {
	if u == nil {
		return
	}
	u.closeOnce.Do(func() {
		defer close(u.closedDone)
		u.mu.Lock()
		u.closed = true
		close(u.ch)
		u.mu.Unlock()

		done := make(chan struct{})
		go func() {
			u.workersWG.Wait()
			close(done)
		}()
		if timeout <= 0 {
			<-done
			u.stopFn()
			return
		}
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		select {
		case <-done:
			u.stopFn()
		case <-timer.C:
			u.stopFn()
			<-done
		}
	})
	<-u.closedDone
}

func (c *DiskCache) recordRemoteSuccess() {
	c.remoteConsecErrs.Store(0)
}

func (c *DiskCache) recordRemoteError(tripBreaker bool) {
	c.stats.remoteErrors.Add(1)
	if tripBreaker && c.remoteConsecErrs.Add(1) >= remoteCircuitBreakerThreshold {
		c.remoteDisabled.Store(true)
	}
}

// FlushRemote waits up to a bounded grace timeout for queued background remote
// CAS uploads to finish without closing the uploader.
func (c *DiskCache) FlushRemote() {
	if c == nil || c.uploader == nil {
		return
	}
	c.uploader.flush(defaultRemoteFlushTimeout)
}

// FlushRemoteTimeout waits up to timeout for queued background remote CAS
// uploads to complete and reports whether all queued uploads drained in time.
func (c *DiskCache) FlushRemoteTimeout(timeout time.Duration) bool {
	if c == nil || c.uploader == nil {
		return true
	}
	return c.uploader.flush(timeout)
}

// Close drains pending background remote CAS uploads up to a bounded grace
// timeout, cancelling any remaining slow uploads on timeout so callers never
// hang or leak worker goroutines on exit.
func (c *DiskCache) Close() error {
	if c == nil || c.uploader == nil {
		return nil
	}
	c.uploader.closeWithTimeout(defaultRemoteFlushTimeout)
	return nil
}

func (c *DiskCache) getFromRemote(actionID [32]byte) (ArtifactRef, bool) {
	if c.remoteDisabled.Load() {
		return ArtifactRef{}, false
	}
	if _, missed := c.remoteMisses.Load(actionID); missed {
		return ArtifactRef{}, false
	}
	ctx := context.Background()
	entry, hit, err := c.remote.GetAction(ctx, actionID)
	if err != nil {
		c.recordRemoteError(true)
		return ArtifactRef{}, false
	}
	c.recordRemoteSuccess()
	if !hit || entry.Size < 0 {
		c.remoteMisses.Store(actionID, struct{}{})
		return ArtifactRef{}, false
	}

	dPath := c.dataPath(entry.OutputID)
	haveLocalBlob := false
	if dInfo, serr := lstatResilient(dPath); serr == nil && dInfo.Mode().IsRegular() && dInfo.Size() == entry.Size {
		haveLocalBlob = true
	} else if len(c.readOnlyLayers) > 0 {
		if promoted, ok := c.promoteBlobFromLayers(entry.OutputID, entry.Size); ok {
			dPath = promoted
			haveLocalBlob = true
		}
	}

	if !haveLocalBlob {
		rc, blobHit, berr := c.remote.GetBlob(ctx, entry.OutputID)
		if berr != nil {
			c.recordRemoteError(true)
			return ArtifactRef{}, false
		}
		c.recordRemoteSuccess()
		if !blobHit {
			c.remoteMisses.Store(actionID, struct{}{})
			return ArtifactRef{}, false
		}
		publishedPath, _, perr := c.publishVerifiedBlob(entry.OutputID, rc, entry.Size)
		_ = rc.Close()
		if perr != nil {
			c.recordRemoteError(false)
			return ArtifactRef{}, false
		}
		dPath = publishedPath
	}

	now := c.now()
	if err := c.publishActionEntry(actionID, entry.OutputID, entry.Size, now); err != nil {
		return ArtifactRef{}, false
	}
	if c.customNow {
		_ = touchFileTime(c.actionPath(actionID), now)
	}
	c.remoteMisses.Delete(actionID)
	c.remoteUploadedBlobs.Store(entry.OutputID, struct{}{})
	c.stats.remoteHits.Add(1)
	return ArtifactRef{
		Path:   dPath,
		Digest: entry.OutputID,
		Size:   entry.Size,
	}, true
}

func (c *DiskCache) outputFileFromRemote(outputID [32]byte) (string, bool) {
	if c.remoteDisabled.Load() {
		return "", false
	}
	rc, hit, err := c.remote.GetBlob(context.Background(), outputID)
	if err != nil {
		c.recordRemoteError(true)
		return "", false
	}
	c.recordRemoteSuccess()
	if !hit {
		return "", false
	}
	dPath, _, perr := c.publishVerifiedBlob(outputID, rc, -1)
	_ = rc.Close()
	if perr != nil {
		c.recordRemoteError(false)
		return "", false
	}
	c.remoteUploadedBlobs.Store(outputID, struct{}{})
	c.stats.remoteHits.Add(1)
	return dPath, true
}

func (c *DiskCache) enqueueRemotePut(actionID, outputID [32]byte, size int64, dPath string) {
	if c == nil || c.uploader == nil || c.remoteReadOnly || c.remoteDisabled.Load() {
		return
	}
	c.uploader.enqueue(remoteUploadTask{
		actionID: actionID,
		outputID: outputID,
		size:     size,
		dPath:    dPath,
	})
}

func (c *DiskCache) uploadRemoteTask(ctx context.Context, task remoteUploadTask) {
	if c == nil || c.remote == nil || c.remoteReadOnly || c.remoteDisabled.Load() {
		return
	}
	if _, uploaded := c.remoteUploadedBlobs.Load(task.outputID); !uploaded {
		f, err := os.Open(task.dPath)
		if err != nil {
			c.recordRemoteError(false)
			return
		}
		err = c.remote.PutBlob(ctx, task.outputID, f, task.size)
		_ = f.Close()
		if err != nil {
			c.recordRemoteError(true)
			return
		}
		c.recordRemoteSuccess()
		c.remoteUploadedBlobs.Store(task.outputID, struct{}{})
	}
	if err := c.remote.PutAction(ctx, task.actionID, RemoteActionEntry{OutputID: task.outputID, Size: task.size}); err != nil {
		c.recordRemoteError(true)
		return
	}
	c.recordRemoteSuccess()
	c.stats.remotePuts.Add(1)
}
