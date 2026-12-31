package concurrency_test

import (
	"fmt"
	"runtime"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const graphCanaryMagic uint64 = 0x7a3c9e51d2b4086f

type graphLeaf struct {
	id     uint64
	gen    uint64
	canary uint64
	tag    string
}

type graphNode struct {
	id       uint64
	gen      uint64
	canary   uint64
	left     *graphNode
	right    *graphNode
	children []*graphNode
	meta     map[uint64]*graphLeaf
}

func newGraphLeaf(id, gen uint64) *graphLeaf {
	return &graphLeaf{
		id:     id,
		gen:    gen,
		canary: graphCanaryMagic ^ (id * 37) ^ (gen * 131),
		tag:    fmt.Sprintf("leaf-%d-%d", id, gen),
	}
}

func verifyGraphLeaf(l *graphLeaf) bool {
	if l == nil {
		return false
	}
	want := graphCanaryMagic ^ (l.id * 37) ^ (l.gen * 131)
	return l.canary == want && len(l.tag) > 5
}

func newGraphNode(id, gen uint64) *graphNode {
	return &graphNode{
		id:     id,
		gen:    gen,
		canary: graphCanaryMagic ^ (id * 17) ^ (gen * 53),
	}
}

func verifyGraphNode(n *graphNode, depth int) bool {
	if n == nil || depth < 0 {
		return false
	}
	want := graphCanaryMagic ^ (n.id * 17) ^ (n.gen * 53)
	if n.canary != want {
		return false
	}
	for k, leaf := range n.meta {
		if !verifyGraphLeaf(leaf) || leaf.id != k {
			return false
		}
	}
	if depth == 0 {
		return true
	}
	if n.left != nil && !verifyGraphNode(n.left, depth-1) {
		return false
	}
	if n.right != nil && !verifyGraphNode(n.right, depth-1) {
		return false
	}
	for _, ch := range n.children {
		if ch == nil || !verifyGraphNode(ch, depth-1) {
			return false
		}
	}
	return true
}

type graphShard struct {
	mu    sync.Mutex
	root  *graphNode
	slice []*graphNode
	index map[uint64]*graphNode
}

type graphCluster struct {
	anchors []*graphLeaf
	shards  []graphShard
	slots   []atomic.Pointer[graphNode]
}

func newGraphCluster(numAnchors, numShards, numSlots int) *graphCluster {
	c := &graphCluster{
		anchors: make([]*graphLeaf, numAnchors),
		shards:  make([]graphShard, numShards),
		slots:   make([]atomic.Pointer[graphNode], numSlots),
	}
	for i := range c.anchors {
		c.anchors[i] = newGraphLeaf(uint64(i+1), 0)
	}
	for s := range c.shards {
		root := newGraphNode(uint64(s+1), 1)
		root.left = newGraphNode(uint64(s*10+2), 1)
		root.right = newGraphNode(uint64(s*10+3), 1)
		root.meta = map[uint64]*graphLeaf{c.anchors[s%len(c.anchors)].id: c.anchors[s%len(c.anchors)]}
		c.shards[s] = graphShard{
			root:  root,
			slice: []*graphNode{root, root.left, root.right},
			index: map[uint64]*graphNode{root.id: root, root.left.id: root.left},
		}
	}
	for i := range c.slots {
		n := newGraphNode(uint64(1000+i), 1)
		n.meta = map[uint64]*graphLeaf{c.anchors[i%len(c.anchors)].id: c.anchors[i%len(c.anchors)]}
		c.slots[i].Store(n)
	}
	return c
}

func (c *graphCluster) verifyStep(rid, step int) (bool, string) {
	slotIdx := (rid*7 + step) % len(c.slots)
	if !verifyGraphNode(c.slots[slotIdx].Load(), 2) {
		return false, fmt.Sprintf("reader %d corrupted atomic slot %d", rid, slotIdx)
	}
	shIdx := (rid + step) % len(c.shards)
	sh := &c.shards[shIdx]
	sh.mu.Lock()
	ok := verifyGraphNode(sh.root, 3)
	for _, nd := range sh.slice {
		if ok && !verifyGraphNode(nd, 1) {
			ok = false
		}
	}
	for k, nd := range sh.index {
		if ok && (nd == nil || nd.id != k || !verifyGraphNode(nd, 1)) {
			ok = false
		}
	}
	sh.mu.Unlock()
	if !ok {
		return false, fmt.Sprintf("reader %d corrupted shard %d", rid, shIdx)
	}
	return true, ""
}

func (c *graphCluster) mutateStep(mid, step int) {
	gen := uint64(mid*100000 + step + 1)
	fresh := newGraphNode(gen, gen)
	childL := newGraphNode(gen+1, gen)
	childR := newGraphNode(gen+2, gen)
	leaf := newGraphLeaf(gen+3, gen)
	anchor := c.anchors[(mid*13+step)%len(c.anchors)]
	fresh.left = childL
	fresh.right = childR
	fresh.children = []*graphNode{childL, childR}
	fresh.meta = map[uint64]*graphLeaf{leaf.id: leaf, anchor.id: anchor}
	c.slots[(mid*5+step)%len(c.slots)].Store(fresh)

	sh := &c.shards[(mid*3+step)%len(c.shards)]
	sh.mu.Lock()
	newNode := newGraphNode(gen+10, gen)
	newNode.left = sh.root.left
	newNode.meta = map[uint64]*graphLeaf{leaf.id: leaf}
	sh.root.right = sh.root.left
	sh.root.left = newNode
	sh.slice = append(sh.slice, newNode)
	if len(sh.slice) > 16 {
		sh.slice = append([]*graphNode(nil), sh.slice[len(sh.slice)-8:]...)
	}
	sh.index[newNode.id] = newNode
	if len(sh.index) > 16 {
		for k := range sh.index {
			if k != sh.root.id && k != newNode.id {
				delete(sh.index, k)
				break
			}
		}
	}
	sh.mu.Unlock()
}

func (c *graphCluster) verifyAllPostGC(t *testing.T, label string) {
	t.Helper()
	runtime.GC()
	for i := range c.slots {
		if !verifyGraphNode(c.slots[i].Load(), 2) {
			t.Fatalf("%s post-GC atomic slot %d corrupted", label, i)
		}
	}
	for s := range c.shards {
		if !verifyGraphNode(c.shards[s].root, 3) {
			t.Fatalf("%s post-GC shard %d corrupted", label, s)
		}
	}
}

// TestL4_PointerGraphMutationUnderExtremeGC hammers concurrent pointer-graph
// rewiring (trees, slices, maps, and lock-free atomic.Pointer subgraphs) under
// aggressive GC pressure (GOGC=1, or GOGC=10 under -race) while readers verify
// zero nil, stale, or corrupted pointers.
func TestL4_PointerGraphMutationUnderExtremeGC(t *testing.T) {
	gcPct := 1
	if isRaceEnabled() {
		gcPct = 10
	}
	origGC := debug.SetGCPercent(gcPct)
	defer debug.SetGCPercent(origGC)

	mutators := stressScale(4, 3, 8)
	readers := stressScale(4, 3, 8)
	mutOps := stressScale(240, 60, 1200)
	cluster := newGraphCluster(64, 8, 32)

	var firstErr atomic.Pointer[string]
	var stopReaders atomic.Bool
	var readChecks, writeSteps atomic.Int64
	var mutWG, rdrWG sync.WaitGroup

	diag := func() string {
		return fmt.Sprintf("writes=%d reads=%d gcPct=%d", writeSteps.Load(), readChecks.Load(), gcPct)
	}

	for r := 0; r < readers; r++ {
		rdrWG.Add(1)
		rid := r
		go func() {
			defer rdrWG.Done()
			for step := 0; !stopReaders.Load(); step++ {
				if ok, msg := cluster.verifyStep(rid, step); !ok {
					recordFirstErr(&firstErr, "%s", msg)
					return
				}
				readChecks.Add(1)
				if step&15 == 15 {
					runtime.Gosched()
				}
			}
		}()
	}

	for m := 0; m < mutators; m++ {
		mutWG.Add(1)
		mid := m
		go func() {
			defer mutWG.Done()
			for step := 1; step <= mutOps; step++ {
				cluster.mutateStep(mid, step)
				writeSteps.Add(1)
				if step&31 == 0 {
					runtime.Gosched()
				}
			}
		}()
	}

	waitWGTimeout(t, &mutWG, deadlineScale(12*time.Second), "L4_graph_mutators", diag)
	stopReaders.Store(true)
	waitWGTimeout(t, &rdrWG, deadlineScale(5*time.Second), "L4_graph_readers", diag)
	checkFirstErr(t, &firstErr)

	cluster.verifyAllPostGC(t, "L4")
	if readChecks.Load() == 0 {
		t.Fatalf("expected non-zero reader checks (%s)", diag())
	}
}

type churnFinItem struct {
	id  int
	buf [48]byte
}

//go:noinline
func allocChurnCleanupAndFin(id int, cleanCnt, finCnt *atomic.Int64) {
	cObj := &churnFinItem{id: id}
	cObj.buf[0] = byte(id)
	runtime.AddCleanup(cObj, func(c *atomic.Int64) {
		c.Add(1)
	}, cleanCnt)

	fObj := &churnFinItem{id: id}
	fObj.buf[0] = byte(id ^ 0x55)
	runtime.SetFinalizer(fObj, func(o *churnFinItem) {
		finCnt.Add(1)
	})
}

// TestL4_GOMAXPROCSChurnLockOSThreadAndFinalizer alternates GOMAXPROCS(1 <-> N)
// while goroutines LockOSThread/UnlockOSThread, exchange channel/select
// messages, allocate AddCleanup/SetFinalizer objects, and trigger runtime.GC().
func TestL4_GOMAXPROCSChurnLockOSThreadAndFinalizer(t *testing.T) {
	origProcs := runtime.GOMAXPROCS(4)
	defer runtime.GOMAXPROCS(origProcs)

	lockWorkers := stressScale(4, 3, 8)
	cycles := stressScale(6, 3, 18)

	var (
		firstErr      atomic.Pointer[string]
		msgSent       atomic.Int64
		msgRecvd      atomic.Int64
		lockRounds    atomic.Int64
		allocObjects  atomic.Int64
		cleanupsFired atomic.Int64
		finsFired     atomic.Int64
		gcCycles      atomic.Int64
		stopWorkers   atomic.Bool
	)

	diag := func() string {
		return fmt.Sprintf("sent=%d recvd=%d lockRounds=%d alloc=%d clean=%d fin=%d gc=%d",
			msgSent.Load(), msgRecvd.Load(), lockRounds.Load(),
			allocObjects.Load(), cleanupsFired.Load(), finsFired.Load(), gcCycles.Load())
	}

	cancelWatchdog := requireDeadline(t, deadlineScale(15*time.Second), "L4_gomaxprocs_churn", diag)
	defer cancelWatchdog()

	var wg sync.WaitGroup

	for w := 0; w < lockWorkers; w++ {
		wg.Add(1)
		wid := w + 1
		go func() {
			defer wg.Done()
			for step := 1; !stopWorkers.Load(); step++ {
				runtime.LockOSThread()
				pinnedTID := osThreadID()

				reqA := make(chan int)
				reqB := make(chan int, 1)
				resp := make(chan int, 1)
				peerDone := make(chan struct{})
				go func() {
					defer close(peerDone)
					select {
					case v := <-reqA:
						msgRecvd.Add(int64(v))
						resp <- v + 11
					case v := <-reqB:
						msgRecvd.Add(int64(v))
						resp <- v + 11
					}
				}()

				val := wid*1000 + step
				msgSent.Add(int64(val))
				if step&1 == 0 {
					reqA <- val
				} else {
					reqB <- val
				}
				got := <-resp
				<-peerDone

				if pinnedTID != 0 {
					if cur := osThreadID(); cur != pinnedTID {
						runtime.UnlockOSThread()
						recordFirstErr(&firstErr, "worker %d step %d migrated OS thread under LockOSThread: %d -> %d",
							wid, step, pinnedTID, cur)
						return
					}
				}
				if got != val+11 {
					runtime.UnlockOSThread()
					recordFirstErr(&firstErr, "worker %d step %d channel reply=%d want=%d", wid, step, got, val+11)
					return
				}

				if step%4 == 0 {
					allocChurnCleanupAndFin(val, &cleanupsFired, &finsFired)
					allocObjects.Add(1)
				}
				runtime.Gosched()
				runtime.UnlockOSThread()
				lockRounds.Add(1)
			}
		}()
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		for !stopWorkers.Load() {
			runtime.GC()
			gcCycles.Add(1)
			runtime.Gosched()
		}
	}()

	seq := []int{1, 4, 2, 1, 3, 4, 1, 2}
	for c := 0; c < cycles; c++ {
		for idx, target := range seq {
			runtime.GOMAXPROCS(target)
			if (c*len(seq)+idx)%3 == 0 {
				runtime.GC()
			}
			runtime.Gosched()
		}
	}

	waitDeadline := time.Now().Add(deadlineScale(5 * time.Second))
	for (lockRounds.Load() < int64(lockWorkers*4) || allocObjects.Load() < int64(lockWorkers)) && time.Now().Before(waitDeadline) {
		runtime.Gosched()
	}

	runtime.GOMAXPROCS(4)
	stopWorkers.Store(true)
	waitWGTimeout(t, &wg, deadlineScale(10*time.Second), "L4_gomaxprocs_churn_join", diag)
	checkFirstErr(t, &firstErr)

	wantAlloc := allocObjects.Load()
	for attempt := 0; attempt < 40; attempt++ {
		if cleanupsFired.Load() >= wantAlloc && finsFired.Load() >= wantAlloc {
			break
		}
		runtime.GC()
		runtime.Gosched()
		tm := time.NewTimer(5 * time.Millisecond)
		<-tm.C
	}

	if msgSent.Load() != msgRecvd.Load() || lockRounds.Load() == 0 || gcCycles.Load() == 0 {
		t.Fatalf("conservation or activity failure (%s)", diag())
	}
	if cleanupsFired.Load() != wantAlloc || finsFired.Load() != wantAlloc {
		t.Fatalf("cleanup/finalizer reclamation mismatch: clean=%d/%d fin=%d/%d (%s)",
			cleanupsFired.Load(), wantAlloc, finsFired.Load(), wantAlloc, diag())
	}
}
