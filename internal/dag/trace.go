package dag

import (
	"encoding/json"
	"fmt"
	"runtime"
	"sync"
	"time"
)

// TraceEvent matches the Chrome Trace Event / Perfetto JSON schema.
type TraceEvent struct {
	Name string         `json:"name"`
	Cat  string         `json:"cat,omitempty"`
	Ph   string         `json:"ph"`
	TS   int64          `json:"ts"`
	Dur  int64          `json:"dur,omitempty"`
	PID  int            `json:"pid"`
	TID  int            `json:"tid"`
	ID   uint64         `json:"id,omitempty"`
	BP   string         `json:"bp,omitempty"`
	Args map[string]any `json:"args,omitempty"`
}

// TraceDocument is the top-level Chrome Trace JSON object format.
type TraceDocument struct {
	TraceEvents []TraceEvent `json:"traceEvents"`
}

// traceSpanRef captures the timing and lane identity of a recorded span so
// downstream work can emit Chrome Trace flow arrows ("s" -> "f", bp:"e").
type traceSpanRef struct {
	name  string
	tid   int
	start time.Time
	end   time.Time
}

// traceRecorder collects Chrome Trace / Perfetto spans, worker-lane metadata,
// and cross-step dependency flow arrows across concurrent build and test work.
type traceRecorder struct {
	mu              sync.Mutex
	enabled         bool
	origin          time.Time
	maxWorkers      int
	lanes           chan int
	overflowFree    []int
	nextOverflowTID int
	nextFlowID      uint64
	events          []TraceEvent
	linkSpans       map[string]traceSpanRef
}

func newTraceRecorder(enabled bool) *traceRecorder {
	return newTraceRecorderWithLanes(enabled, max(runtime.GOMAXPROCS(0), 1))
}

func newTraceRecorderWithLanes(enabled bool, maxWorkers int) *traceRecorder {
	workers := max(maxWorkers, 1)
	tr := &traceRecorder{
		enabled:         enabled,
		origin:          time.Now(),
		maxWorkers:      workers,
		nextOverflowTID: workers + 1,
	}
	if !enabled {
		return tr
	}
	tr.lanes = make(chan int, workers)
	tr.linkSpans = make(map[string]traceSpanRef)
	for lane := 1; lane <= workers; lane++ {
		tr.lanes <- lane
	}
	tr.events = make([]TraceEvent, 0, workers+32)
	tr.events = append(tr.events,
		TraceEvent{
			Name: "process_name",
			Ph:   "M",
			PID:  1,
			TID:  0,
			Args: map[string]any{
				"name":    "llgo",
				"workers": workers,
			},
		},
		TraceEvent{
			Name: "thread_name",
			Ph:   "M",
			PID:  1,
			TID:  0,
			Args: map[string]any{"name": "coordinator"},
		},
	)
	for lane := 1; lane <= workers; lane++ {
		tr.events = append(tr.events, TraceEvent{
			Name: "thread_name",
			Ph:   "M",
			PID:  1,
			TID:  lane,
			Args: map[string]any{"name": fmt.Sprintf("worker %d", lane)},
		})
	}
	return tr
}

// acquireLane assigns a fixed worker lane TID in 1..maxWorkers from the bounded
// lane channel. If all fixed lanes are momentarily occupied (e.g., concurrent
// midend, codegen, and test_exec activity), it assigns a recycled auxiliary
// lane TID > maxWorkers without blocking so tracing never stalls or deadlocks
// real build execution.
func (tr *traceRecorder) acquireLane() int {
	if tr == nil || !tr.enabled {
		return 0
	}
	select {
	case lane := <-tr.lanes:
		return lane
	default:
	}
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if n := len(tr.overflowFree); n > 0 {
		lane := tr.overflowFree[n-1]
		tr.overflowFree = tr.overflowFree[:n-1]
		return lane
	}
	lane := tr.nextOverflowTID
	tr.nextOverflowTID++
	tr.events = append(tr.events, TraceEvent{
		Name: "thread_name",
		Ph:   "M",
		PID:  1,
		TID:  lane,
		Args: map[string]any{"name": fmt.Sprintf("worker aux %d", lane-tr.maxWorkers)},
	})
	return lane
}

// releaseLane returns a previously acquired worker lane TID back to its pool.
func (tr *traceRecorder) releaseLane(lane int) {
	if tr == nil || !tr.enabled || lane <= 0 {
		return
	}
	if lane <= tr.maxWorkers {
		tr.lanes <- lane
		return
	}
	tr.mu.Lock()
	tr.overflowFree = append(tr.overflowFree, lane)
	tr.mu.Unlock()
}

func (tr *traceRecorder) recordSpan(name, cat string, tid int, start, end time.Time, args map[string]any) traceSpanRef {
	if tr == nil || !tr.enabled {
		return traceSpanRef{}
	}
	ts := max(start.Sub(tr.origin).Microseconds(), 0)
	dur := max(end.Sub(start).Microseconds(), 0)
	tr.mu.Lock()
	tr.events = append(tr.events, TraceEvent{
		Name: name,
		Cat:  cat,
		Ph:   "X",
		TS:   ts,
		Dur:  dur,
		PID:  1,
		TID:  tid,
		Args: args,
	})
	tr.mu.Unlock()
	return traceSpanRef{
		name:  name,
		tid:   tid,
		start: start,
		end:   end,
	}
}

// recordFlow emits a paired Chrome Trace dependency arrow ("s" -> "f", bp:"e")
// connecting a completed upstream span to a downstream consumer span.
func (tr *traceRecorder) recordFlow(from, to traceSpanRef) {
	if tr == nil || !tr.enabled || from.end.IsZero() || to.start.IsZero() {
		return
	}
	fromTS := max(from.end.Sub(tr.origin).Microseconds(), 0)
	toTS := max(to.start.Sub(tr.origin).Microseconds(), 0)
	if toTS < fromTS {
		toTS = fromTS
	}
	name := from.name + " -> " + to.name
	tr.mu.Lock()
	tr.nextFlowID++
	id := tr.nextFlowID
	tr.events = append(tr.events,
		TraceEvent{
			Name: name,
			Cat:  "flow",
			Ph:   "s",
			TS:   fromTS,
			PID:  1,
			TID:  from.tid,
			ID:   id,
		},
		TraceEvent{
			Name: name,
			Cat:  "flow",
			Ph:   "f",
			TS:   toTS,
			PID:  1,
			TID:  to.tid,
			ID:   id,
			BP:   "e",
		},
	)
	tr.mu.Unlock()
}

func (tr *traceRecorder) recordLinkSpan(pkgPath string, ref traceSpanRef) {
	if tr == nil || !tr.enabled || pkgPath == "" || ref.end.IsZero() {
		return
	}
	tr.mu.Lock()
	if tr.linkSpans == nil {
		tr.linkSpans = make(map[string]traceSpanRef)
	}
	tr.linkSpans[pkgPath] = ref
	tr.mu.Unlock()
}

func (tr *traceRecorder) linkSpan(pkgPath string) (traceSpanRef, bool) {
	if tr == nil || !tr.enabled || pkgPath == "" {
		return traceSpanRef{}, false
	}
	tr.mu.Lock()
	ref, ok := tr.linkSpans[pkgPath]
	tr.mu.Unlock()
	return ref, ok
}

func (tr *traceRecorder) snapshotEvents() []TraceEvent {
	if tr == nil || !tr.enabled {
		return nil
	}
	tr.mu.Lock()
	out := append([]TraceEvent(nil), tr.events...)
	tr.mu.Unlock()
	return out
}

func (tr *traceRecorder) writeFile(path string) error {
	if tr == nil || !tr.enabled || path == "" {
		return nil
	}
	doc := TraceDocument{
		TraceEvents: tr.snapshotEvents(),
	}
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return fmt.Errorf("dag: marshal debug trace: %w", err)
	}
	raw = append(raw, '\n')
	if err := PublishFile(path, raw, 0o644); err != nil {
		return fmt.Errorf("dag: write debug trace %q: %w", path, err)
	}
	return nil
}
