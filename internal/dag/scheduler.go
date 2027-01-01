package dag

import (
	"container/heap"
	"context"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"sync"
	"time"
)

// isDerivedCancel reports whether err is a context.Canceled error produced by
// an internal derived context while parentCtx is still active.
func isDerivedCancel(parentCtx context.Context, err error) bool {
	return err != nil &&
		(parentCtx == nil || parentCtx.Err() == nil) &&
		errors.Is(err, context.Canceled)
}

// preferNonCancelErr preserves the first root error while preventing an
// internal derived context.Canceled from masking a real diagnostic error.
func preferNonCancelErr(parentCtx context.Context, cur, cand error) error {
	if cand == nil {
		return cur
	}
	if cur == nil {
		return cand
	}
	if isDerivedCancel(parentCtx, cur) && !isDerivedCancel(parentCtx, cand) {
		return cand
	}
	return cur
}

// dagErrLatch is the single-authority error recorder for decoupled DAG runs.
// It triggers derived cancellation on the first error and guarantees that a
// real diagnostic error is never masked by a derived context.Canceled.
type dagErrLatch struct {
	parentCtx context.Context
	cancel    context.CancelFunc
	mu        sync.Mutex
	err       error
}

func newDAGErrLatch(parentCtx context.Context, cancel context.CancelFunc) *dagErrLatch {
	return &dagErrLatch{
		parentCtx: parentCtx,
		cancel:    cancel,
	}
}

func (l *dagErrLatch) Record(err error) {
	if err == nil {
		return
	}
	l.mu.Lock()
	first := l.err == nil
	l.err = preferNonCancelErr(l.parentCtx, l.err, err)
	if first && l.cancel != nil {
		l.cancel()
	}
	l.mu.Unlock()
}

func (l *dagErrLatch) Err() error {
	l.mu.Lock()
	err := l.err
	l.mu.Unlock()
	return err
}

// Standard pipeline action priorities (lower value runs earlier).
const (
	PriorityRunTest = 0
	PriorityLink    = 1
	PriorityCodegen = 2
	PriorityMidEnd  = 3
	PriorityFront   = 4
)

// Action describes one unit of work in the build/test DAG.
type Action struct {
	ID       string
	Stage    string
	Priority int
	EstBytes int64
	WorkCost int64 // Optional LPT scheduling cost (defaults to weighted EstBytes when <= 0)
	Deps     []string
	Run      func(ctx context.Context) error
}

// ActionTiming captures wall-clock execution measurements for one Action.
type ActionTiming struct {
	ID       string
	Stage    string
	Start    time.Time
	End      time.Time
	Duration time.Duration
	Weight   int64
}

// ScheduleReport summarizes critical-path timing, per-stage wall accumulation,
// and peak concurrency / memory-budget utilization for a completed DAG run.
type ScheduleReport struct {
	Actions              []ActionTiming
	StageWall            map[string]time.Duration
	CriticalPath         []string
	CriticalPathDuration time.Duration
	MaxInFlightBytes     int64
	PeakWorkers          int
}

// workBudgetCoordinator shares one WorkBytes admission ceiling across
// concurrent Scheduler.Run sessions (such as parallel `llgo test ./...`
// builds sharing a buildWorkerPool). Oversized/unestimated actions reserve
// solo execution without starvation.
type workBudgetCoordinator struct {
	mu          sync.Mutex
	limit       int64
	inFlight    int64
	soloWaiters int
	notify      chan struct{}
}

func newWorkBudgetCoordinator(limit int64) *workBudgetCoordinator {
	if limit <= 0 {
		panic("dag: nonpositive work budget")
	}
	return &workBudgetCoordinator{
		limit:  limit,
		notify: make(chan struct{}),
	}
}

func (c *workBudgetCoordinator) broadcastLocked() {
	close(c.notify)
	c.notify = make(chan struct{})
}

func (c *workBudgetCoordinator) tryAcquire(weight int64) (acquired bool, curInFlight int64, waitCh <-chan struct{}) {
	c.mu.Lock()
	defer c.mu.Unlock()
	w := min(weight, c.limit)
	if w >= c.limit {
		if c.inFlight == 0 {
			c.inFlight += w
			return true, c.inFlight, nil
		}
		return false, 0, c.notify
	}
	if c.soloWaiters == 0 && c.inFlight+w <= c.limit {
		c.inFlight += w
		return true, c.inFlight, nil
	}
	return false, 0, c.notify
}

func (c *workBudgetCoordinator) release(weight int64) {
	c.mu.Lock()
	w := min(weight, c.limit)
	c.inFlight -= w
	c.broadcastLocked()
	c.mu.Unlock()
}

func (c *workBudgetCoordinator) addSoloWaiter() {
	c.mu.Lock()
	c.soloWaiters++
	c.mu.Unlock()
}

func (c *workBudgetCoordinator) removeSoloWaiter() {
	c.mu.Lock()
	c.soloWaiters--
	if c.soloWaiters == 0 {
		c.broadcastLocked()
	}
	c.mu.Unlock()
}

// Scheduler executes a build/test DAG with priority ordering, weighted
// MemoryBudget admission (giving oversized/unestimated actions solo execution
// without starvation), cycle detection, panic/Goexit abort safety, and
// cancellation propagation.
type Scheduler struct {
	budget     MemoryBudget
	maxWorkers int
	coord      *workBudgetCoordinator
}

// NewScheduler constructs a weighted DAG scheduler. maxWorkers <= 0 defaults
// to runtime.GOMAXPROCS(0). Panics if budget.WorkBytes <= 0.
func NewScheduler(budget MemoryBudget, maxWorkers int) *Scheduler {
	return newSchedulerWithCoordinator(budget, maxWorkers, nil)
}

func newSchedulerWithCoordinator(budget MemoryBudget, maxWorkers int, coord *workBudgetCoordinator) *Scheduler {
	if budget.WorkBytes <= 0 {
		panic("dag: nonpositive work budget")
	}
	if maxWorkers <= 0 {
		maxWorkers = max(runtime.GOMAXPROCS(0), 1)
	}
	return &Scheduler{
		budget:     budget,
		maxWorkers: maxWorkers,
		coord:      coord,
	}
}

type readyItem struct {
	idx       int
	priority  int
	critScore int64
	weight    int64
}

type readyHeap []readyItem

func (h readyHeap) Len() int { return len(h) }
func (h readyHeap) Less(i, j int) bool {
	if h[i].priority != h[j].priority {
		return h[i].priority < h[j].priority
	}
	if h[i].critScore != h[j].critScore {
		return h[i].critScore > h[j].critScore // Higher downstream weight first
	}
	return h[i].idx < h[j].idx
}
func (h readyHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *readyHeap) Push(x any)   { *h = append(*h, x.(readyItem)) }
func (h *readyHeap) Pop() any {
	old := *h
	n := len(old)
	item := old[n-1]
	*h = old[:n-1]
	return item
}

type completion struct {
	idx    int
	weight int64
	start  time.Time
	end    time.Time
	err    error
}

// Run validates actions (rejecting empty/duplicate IDs, missing dependencies,
// nil Run callbacks, and cycles) and executes the DAG under ctx.
// Any panic (including panic(nil) under GODEBUG=panicnil=1) or runtime.Goexit
// inside Action.Run is converted into an action error so sibling actions cancel
// cleanly and Scheduler.Run never deadlocks or crashes the build process.
func (s *Scheduler) Run(ctx context.Context, actions []Action) (*ScheduleReport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	n := len(actions)
	if n == 0 {
		return &ScheduleReport{StageWall: make(map[string]time.Duration)}, nil
	}

	idToIdx := make(map[string]int, n)
	for i := range actions {
		a := &actions[i]
		if a.ID == "" {
			return nil, fmt.Errorf("dag: action[%d] has empty ID", i)
		}
		if _, dup := idToIdx[a.ID]; dup {
			return nil, fmt.Errorf("dag: duplicate action ID %q", a.ID)
		}
		if a.Run == nil {
			return nil, fmt.Errorf("dag: action %q has nil Run callback", a.ID)
		}
		idToIdx[a.ID] = i
	}

	depIdx := make([][]int, n)
	dependents := make([][]int, n)
	inDeg := make([]int, n)
	for i := range actions {
		seenDep := make(map[int]bool, len(actions[i].Deps))
		for _, depID := range actions[i].Deps {
			d, ok := idToIdx[depID]
			if !ok {
				return nil, fmt.Errorf("dag: action %q depends on unknown action %q", actions[i].ID, depID)
			}
			if d == i {
				return nil, fmt.Errorf("dag: cycle detected at action %q", actions[i].ID)
			}
			if seenDep[d] {
				continue
			}
			seenDep[d] = true
			depIdx[i] = append(depIdx[i], d)
			dependents[d] = append(dependents[d], i)
			inDeg[i]++
		}
	}

	// Kahn's topological order check: rejects cycles before running any action
	// and computes reverse-topological downstream weight for critical-path priority.
	topo := make([]int, 0, n)
	remDeg := slices.Clone(inDeg)
	for i := range n {
		if remDeg[i] == 0 {
			topo = append(topo, i)
		}
	}
	for head := 0; head < len(topo); head++ {
		u := topo[head]
		for _, v := range dependents[u] {
			remDeg[v]--
			if remDeg[v] == 0 {
				topo = append(topo, v)
			}
		}
	}
	if len(topo) != n {
		for i := range n {
			if remDeg[i] > 0 {
				return nil, fmt.Errorf("dag: cycle detected involving action %q", actions[i].ID)
			}
		}
		return nil, errors.New("dag: cycle detected in action graph")
	}

	coord := s.coord
	if coord == nil {
		coord = newWorkBudgetCoordinator(s.budget.WorkBytes)
	}
	effectiveLimit := min(s.budget.WorkBytes, coord.limit)

	weights := make([]int64, n)
	workCosts := make([]int64, n)
	for i := range n {
		weights[i] = min(s.budget.Weight(actions[i].EstBytes), effectiveLimit)
		if actions[i].WorkCost > 0 {
			workCosts[i] = actions[i].WorkCost
		} else {
			workCosts[i] = weights[i]
		}
	}
	// Downstream critical-path estimate (larger value => more urgent bottleneck).
	critScore := make([]int64, n)
	for ti := n - 1; ti >= 0; ti-- {
		u := topo[ti]
		var maxChild int64
		for _, v := range dependents[u] {
			maxChild = max(maxChild, critScore[v])
		}
		critScore[u] = workCosts[u] + maxChild
	}

	ready := make(readyHeap, 0, n)
	for i := range n {
		if inDeg[i] == 0 {
			ready = append(ready, readyItem{
				idx:       i,
				priority:  actions[i].Priority,
				critScore: critScore[i],
				weight:    weights[i],
			})
		}
	}
	heap.Init(&ready)

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	doneCh := make(chan completion, s.maxWorkers)
	timings := make([]ActionTiming, n)
	stageWall := make(map[string]time.Duration)
	var firstErr error
	var maxInFlight int64
	running, peakWorkers := 0, 0
	remaining := n
	var deferred []readyItem

	soloRegistered := false
	setSoloWait := func(want bool) {
		if want == soloRegistered {
			return
		}
		soloRegistered = want
		if want {
			coord.addSoloWaiter()
		} else {
			coord.removeSoloWaiter()
		}
	}
	defer setSoloWait(false)

	popAdmissible := func() (readyItem, int64, <-chan struct{}, bool) {
		if len(ready) == 0 {
			setSoloWait(false)
			return readyItem{}, 0, nil, false
		}
		// If the highest-priority ready action requires the full work budget
		// (oversized/unestimated solo action), reserve the budget for it so
		// lower-priority small actions cannot starve it indefinitely.
		if ready[0].weight >= effectiveLimit {
			if ok, cur, waitCh := coord.tryAcquire(ready[0].weight); ok {
				setSoloWait(false)
				return heap.Pop(&ready).(readyItem), cur, nil, true
			} else {
				setSoloWait(true)
				return readyItem{}, 0, waitCh, false
			}
		}
		setSoloWait(false)
		deferred = deferred[:0]
		var (
			chosen      readyItem
			curInFlight int64
			waitCh      <-chan struct{}
			found       bool
		)
		for len(ready) > 0 {
			cand := heap.Pop(&ready).(readyItem)
			if ok, cur, ch := coord.tryAcquire(cand.weight); ok {
				chosen = cand
				curInFlight = cur
				found = true
				break
			} else if waitCh == nil {
				waitCh = ch
			}
			deferred = append(deferred, cand)
		}
		for _, item := range deferred {
			heap.Push(&ready, item)
		}
		return chosen, curInFlight, waitCh, found
	}

	drainRunning := func() {
		setSoloWait(false)
		for running > 0 {
			c := <-doneCh
			running--
			coord.release(c.weight)
			firstErr = preferNonCancelErr(ctx, firstErr, c.err)
		}
	}

	for remaining > 0 {
		var budgetWaitCh <-chan struct{}
		if firstErr == nil && runCtx.Err() == nil {
			for running < s.maxWorkers {
				item, curInFlight, waitCh, ok := popAdmissible()
				if !ok {
					budgetWaitCh = waitCh
					break
				}
				maxInFlight = max(maxInFlight, curInFlight)
				running++
				peakWorkers = max(peakWorkers, running)
				go func(actIdx int, weight int64) {
					start := time.Now()
					var runErr error
					completed := false
					defer func() {
						end := time.Now()
						if !completed {
							if r := recover(); r != nil {
								runErr = fmt.Errorf("dag: action %q panicked: %v", actions[actIdx].ID, r)
							} else {
								runErr = fmt.Errorf("dag: action %q aborted (panic(nil) or runtime.Goexit)", actions[actIdx].ID)
							}
						}
						doneCh <- completion{
							idx:    actIdx,
							weight: weight,
							start:  start,
							end:    end,
							err:    runErr,
						}
					}()
					runErr = actions[actIdx].Run(runCtx)
					completed = true
				}(item.idx, item.weight)
			}
		} else {
			setSoloWait(false)
		}

		if running == 0 {
			if firstErr != nil || runCtx.Err() != nil {
				firstErr = preferNonCancelErr(ctx, firstErr, runCtx.Err())
				break
			}
			if budgetWaitCh == nil {
				break
			}
			select {
			case <-budgetWaitCh:
				continue
			case <-runCtx.Done():
				firstErr = preferNonCancelErr(ctx, firstErr, runCtx.Err())
				return nil, firstErr
			}
		}

		select {
		case c := <-doneCh:
			running--
			coord.release(c.weight)
			remaining--
			dur := c.end.Sub(c.start)
			timings[c.idx] = ActionTiming{
				ID:       actions[c.idx].ID,
				Stage:    actions[c.idx].Stage,
				Start:    c.start,
				End:      c.end,
				Duration: dur,
				Weight:   c.weight,
			}
			if actions[c.idx].Stage != "" {
				stageWall[actions[c.idx].Stage] += dur
			}
			if c.err != nil {
				prev := firstErr
				firstErr = preferNonCancelErr(ctx, firstErr, c.err)
				if prev == nil {
					cancel()
				}
				continue
			}
			if firstErr == nil && runCtx.Err() == nil {
				for _, child := range dependents[c.idx] {
					inDeg[child]--
					if inDeg[child] == 0 {
						heap.Push(&ready, readyItem{
							idx:       child,
							priority:  actions[child].Priority,
							critScore: critScore[child],
							weight:    weights[child],
						})
					}
				}
			}

		case <-budgetWaitCh:
			// Shared work budget changed; retry admission on next iteration.

		case <-runCtx.Done():
			firstErr = preferNonCancelErr(ctx, firstErr, runCtx.Err())
			drainRunning()
			return nil, firstErr
		}
	}

	if firstErr != nil {
		return nil, firstErr
	}

	// Reconstruct exact critical path from measured action durations.
	bestDur := make([]time.Duration, n)
	bestPrev := make([]int, n)
	for i := range bestPrev {
		bestPrev[i] = -1
	}
	endIdx := 0
	for _, u := range topo {
		var maxPrev time.Duration
		prev := -1
		for _, d := range depIdx[u] {
			if prev == -1 || bestDur[d] > maxPrev {
				maxPrev = bestDur[d]
				prev = d
			}
		}
		bestDur[u] = maxPrev + timings[u].Duration
		bestPrev[u] = prev
		if bestDur[u] > bestDur[endIdx] {
			endIdx = u
		}
	}
	var critPath []string
	for cur := endIdx; cur >= 0; cur = bestPrev[cur] {
		critPath = append(critPath, actions[cur].ID)
	}
	slices.Reverse(critPath)

	return &ScheduleReport{
		Actions:              timings,
		StageWall:            stageWall,
		CriticalPath:         critPath,
		CriticalPathDuration: bestDur[endIdx],
		MaxInFlightBytes:     maxInFlight,
		PeakWorkers:          peakWorkers,
	}, nil
}
