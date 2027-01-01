package dag

import (
	"context"
	"sync"
)

// sharedFlightCall coordinates a ref-counted, cancellation-isolated singleflight
// execution. Cancelling one waiter decrements active waiters without aborting
// the shared work for remaining callers; only when every waiter cancels does
// the underlying call context cancel.
type sharedFlightCall[V any] struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	val     V
	err     error
}

type sharedFlight[K comparable, V any] struct {
	mu       sync.Mutex
	inFlight map[K]*sharedFlightCall[V]
}

type sharedFlightTicket[K comparable, V any] struct {
	f      *sharedFlight[K, V]
	c      *sharedFlightCall[V]
	shared bool
	once   sync.Once
}

func (t *sharedFlightTicket[K, V]) Wait(ctx context.Context) (V, bool, error) {
	var (
		val V
		err error
	)
	t.once.Do(func() {
		val, _, err = t.f.wait(ctx, t.c, t.shared)
	})
	return val, t.shared, err
}

func (t *sharedFlightTicket[K, V]) Abort() {
	t.once.Do(func() {
		t.f.releaseWaiter(t.c)
	})
}

func (f *sharedFlight[K, V]) releaseWaiter(c *sharedFlightCall[V]) {
	f.mu.Lock()
	c.waiters--
	if c.waiters == 0 {
		c.cancel()
	}
	f.mu.Unlock()
}

// Start joins or launches a ref-counted flight call, returning once the
// leader signals onReady (or finishes early) so callers can release outer
// scheduler slots while background work completes.
func (f *sharedFlight[K, V]) Start(
	ctx context.Context,
	key K,
	fn func(callCtx context.Context, onReady func()) (V, error),
) (*sharedFlightTicket[K, V], bool, error) {
	var zero V
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}

	f.mu.Lock()
	if f.inFlight == nil {
		f.inFlight = make(map[K]*sharedFlightCall[V])
	}
	if c, ok := f.inFlight[key]; ok {
		c.waiters++
		f.mu.Unlock()
		return &sharedFlightTicket[K, V]{f: f, c: c, shared: true}, true, nil
	}
	callCtx, callCancel := context.WithCancel(context.WithoutCancel(ctx))
	c := &sharedFlightCall[V]{
		done:    make(chan struct{}),
		cancel:  callCancel,
		waiters: 1,
	}
	f.inFlight[key] = c
	f.mu.Unlock()

	readyCh := make(chan struct{})
	var readyOnce sync.Once
	onReady := func() {
		readyOnce.Do(func() { close(readyCh) })
	}

	go func() {
		completed := false
		defer func() {
			if !completed {
				c.val = zero
				c.err = errInFlightAborted
			}
			callCancel()
			f.mu.Lock()
			if f.inFlight[key] == c {
				delete(f.inFlight, key)
			}
			f.mu.Unlock()
			close(c.done)
		}()
		c.val, c.err = fn(callCtx, onReady)
		completed = true
	}()

	select {
	case <-readyCh:
		return &sharedFlightTicket[K, V]{f: f, c: c, shared: false}, false, nil
	case <-c.done:
		return &sharedFlightTicket[K, V]{f: f, c: c, shared: false}, false, nil
	case <-ctx.Done():
		f.releaseWaiter(c)
		return nil, false, ctx.Err()
	}
}

func (f *sharedFlight[K, V]) Do(ctx context.Context, key K, fn func(context.Context) (V, error)) (V, bool, error) {
	t, shared, err := f.Start(ctx, key, func(callCtx context.Context, _ func()) (V, error) {
		return fn(callCtx)
	})
	if err != nil {
		var zero V
		return zero, shared, err
	}
	return t.Wait(ctx)
}

func (f *sharedFlight[K, V]) wait(ctx context.Context, c *sharedFlightCall[V], shared bool) (V, bool, error) {
	var zero V
	select {
	case <-c.done:
		return c.val, shared, c.err
	case <-ctx.Done():
		f.releaseWaiter(c)
		return zero, shared, ctx.Err()
	}
}
