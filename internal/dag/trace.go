package dag

import (
	"encoding/json"
	"fmt"
	"sync"
	"time"
)

// traceEvent matches the Chrome Trace Event / Perfetto JSON schema.
type traceEvent struct {
	Name string         `json:"name"`
	Cat  string         `json:"cat,omitempty"`
	Ph   string         `json:"ph"`
	TS   int64          `json:"ts"`
	Dur  int64          `json:"dur,omitempty"`
	PID  int            `json:"pid"`
	TID  int            `json:"tid"`
	Args map[string]any `json:"args,omitempty"`
}

type traceDocument struct {
	TraceEvents []traceEvent `json:"traceEvents"`
}

// traceRecorder collects Chrome Trace / Perfetto spans across pipeline stages.
type traceRecorder struct {
	mu      sync.Mutex
	enabled bool
	origin  time.Time
	events  []traceEvent
}

func newTraceRecorder(enabled bool) *traceRecorder {
	return &traceRecorder{
		enabled: enabled,
		origin:  time.Now(),
	}
}

func (tr *traceRecorder) recordSpan(name, cat string, tid int, start, end time.Time, args map[string]any) {
	if tr == nil || !tr.enabled {
		return
	}
	ts := max(start.Sub(tr.origin).Microseconds(), 0)
	dur := max(end.Sub(start).Microseconds(), 0)
	tr.mu.Lock()
	tr.events = append(tr.events, traceEvent{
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
}

func (tr *traceRecorder) writeFile(path string) error {
	if tr == nil || !tr.enabled || path == "" {
		return nil
	}
	tr.mu.Lock()
	doc := traceDocument{
		TraceEvents: append([]traceEvent(nil), tr.events...),
	}
	tr.mu.Unlock()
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
