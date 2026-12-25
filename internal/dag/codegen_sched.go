package dag

import (
	"cmp"
	"container/heap"
	"context"
	"os"
	"slices"
	"sync"

	"github.com/xgo-dev/llgo/packages"
)

type semWaiter struct {
	weight int64
	seq    uint64
	ch     chan struct{}
	index  int
}

type semWaiterHeap []*semWaiter

func (h semWaiterHeap) Len() int { return len(h) }
func (h semWaiterHeap) Less(i, j int) bool {
	if h[i].weight != h[j].weight {
		return h[i].weight > h[j].weight
	}
	return h[i].seq < h[j].seq
}
func (h semWaiterHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].index = i
	h[j].index = j
}
func (h *semWaiterHeap) Push(x any) {
	w := x.(*semWaiter)
	w.index = len(*h)
	*h = append(*h, w)
}
func (h *semWaiterHeap) Pop() any {
	old := *h
	n := len(old)
	w := old[n-1]
	old[n-1] = nil
	w.index = -1
	*h = old[:n-1]
	return w
}

// prioritySem is a bounded concurrency semaphore that wakes the highest-weight
// waiting task first (global LPT scheduling across all active packages' shards
// and Plan 9 assembly files so heavy critical-path tails start immediately).
type prioritySem struct {
	mu      sync.Mutex
	cap     int
	inUse   int
	nextSeq uint64
	waiters semWaiterHeap
}

func newPrioritySem(capacity int) *prioritySem {
	if capacity < 1 {
		capacity = 1
	}
	return &prioritySem{cap: capacity}
}

func (s *prioritySem) Acquire(ctx context.Context, weight int64) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	if s.inUse < s.cap {
		s.inUse++
		s.mu.Unlock()
		return s.release, nil
	}
	s.nextSeq++
	w := &semWaiter{
		weight: weight,
		seq:    s.nextSeq,
		ch:     make(chan struct{}),
		index:  -1,
	}
	heap.Push(&s.waiters, w)
	s.mu.Unlock()

	select {
	case <-w.ch:
		return s.release, nil
	case <-ctx.Done():
		s.mu.Lock()
		if w.index >= 0 {
			heap.Remove(&s.waiters, w.index)
			s.mu.Unlock()
			return nil, ctx.Err()
		}
		s.mu.Unlock()
		// A slot was concurrently handed to w right as ctx cancelled; release it.
		<-w.ch
		s.release()
		return nil, ctx.Err()
	}
}

func (s *prioritySem) release() {
	s.mu.Lock()
	if len(s.waiters) > 0 {
		w := heap.Pop(&s.waiters).(*semWaiter)
		s.mu.Unlock()
		close(w.ch)
		return
	}
	s.inUse--
	s.mu.Unlock()
}

type weightedCodegenTask struct {
	weight int64
	run    func(context.Context) error
}

func sortWeightedTasks(tasks []weightedCodegenTask) []func(context.Context) error {
	if len(tasks) > 1 {
		slices.SortStableFunc(tasks, func(a, b weightedCodegenTask) int {
			return cmp.Compare(b.weight, a.weight)
		})
	}
	out := make([]func(context.Context) error, len(tasks))
	for i := range tasks {
		out[i] = tasks[i].run
	}
	return out
}

func fileByteSize(path string, node *packages.GraphNode, overlay map[string][]byte) int64 {
	if data, ok := lookupOverlay(path, node, overlay); ok {
		return int64(len(data))
	}
	if info, err := os.Stat(path); err == nil {
		return info.Size()
	}
	return 0
}

// estimateSourceWorkBytes estimates Stage 1-2 work weight from actual Go and
// Plan 9 assembly source sizes so heavy packages start earliest in LPT order.
func estimateSourceWorkBytes(node *packages.GraphNode, overlay map[string][]byte) int64 {
	if node == nil {
		return 16 << 10
	}
	var total int64
	for _, gf := range node.GoFiles {
		total += fileByteSize(gf, node, overlay) * 8
	}
	for _, af := range node.AsmFiles {
		total += fileByteSize(af, node, overlay) * 64
	}
	return max(total, 16<<10)
}

// estimatePkgCodegenWorkBytes computes an unclamped LPT priority weight for
// Stage 4-7 midend+codegen combining GoIR size and Plan 9 assembly weight.
func estimatePkgCodegenWorkBytes(node *packages.GraphNode, l2 *l2Entry, overlay map[string][]byte) int64 {
	var total int64
	if l2 != nil {
		if pkg := l2.pkgSnapshot(); pkg != nil {
			total = estimateGoIRBytes(pkg)
		}
	}
	if total == 0 && node != nil {
		for _, gf := range node.GoFiles {
			total += fileByteSize(gf, node, overlay) * 16
		}
	}
	if node != nil {
		for _, af := range node.AsmFiles {
			// Plan 9 assembly expands into dense LLVM IR that dominates clang -O2
			// time (e.g. p256_asm_arm64.s); weight it heavily so it starts at t=0.
			total += fileByteSize(af, node, overlay) * 64
		}
	}
	return max(total, 4096)
}
