package dag

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
)

// TraceSpanSummary describes one complete span ranked by duration.
type TraceSpanSummary struct {
	Name     string        `json:"name"`
	Category string        `json:"category"`
	TID      int           `json:"tid"`
	Duration time.Duration `json:"duration"`
}

// TraceSummary reports wall time, worker saturation, concurrency peaks, idle
// gaps, and top critical spans computed from Chrome/Perfetto trace events.
type TraceSummary struct {
	WallTime              time.Duration      `json:"wall_time"`
	WorkerLanes           int                `json:"worker_lanes"`
	TotalWorkerActiveTime time.Duration      `json:"total_worker_active_time"`
	CPUUtilizationPct     float64            `json:"cpu_utilization_pct"`
	PeakConcurrency       int                `json:"peak_concurrency"`
	LongestIdleGap        time.Duration      `json:"longest_idle_gap"`
	LongestZeroWorkerGap  time.Duration      `json:"longest_zero_worker_gap"`
	TopCriticalSpans      []TraceSpanSummary `json:"top_critical_spans"`
}

// AnalyzeTraceFile parses a Chrome/Perfetto trace JSON file (either the
// {"traceEvents":[...]} object format or a bare JSON event array) and returns
// its utilization and critical-path summary.
func AnalyzeTraceFile(path string) (TraceSummary, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return TraceSummary{}, fmt.Errorf("dag: read trace file %q: %w", path, err)
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return TraceSummary{}, nil
	}
	var events []TraceEvent
	if trimmed[0] == '[' {
		if err := json.Unmarshal(trimmed, &events); err != nil {
			return TraceSummary{}, fmt.Errorf("dag: decode trace array %q: %w", path, err)
		}
	} else {
		var doc TraceDocument
		if err := json.Unmarshal(trimmed, &doc); err != nil {
			return TraceSummary{}, fmt.Errorf("dag: decode trace document %q: %w", path, err)
		}
		events = doc.TraceEvents
	}
	return AnalyzeTrace(events), nil
}

type sweepPoint struct {
	ts    int64
	delta int
}

// AnalyzeTrace computes concurrency, CPU saturation, idle-gap, and top-5 span
// metrics from Chrome/Perfetto trace events.
func AnalyzeTrace(events []TraceEvent) TraceSummary {
	var summary TraceSummary
	if len(events) == 0 {
		return summary
	}

	summary.WorkerLanes = detectWorkerLanes(events)

	var (
		hasWindow  bool
		minTS      int64
		maxEnd     int64
		points     []sweepPoint
		leafSpans  []TraceSpanSummary
		workerTIDs = make(map[int]struct{})
	)
	for _, ev := range events {
		if ev.Ph != "X" {
			continue
		}
		dur := max(ev.Dur, int64(0))
		end := ev.TS + dur
		if !hasWindow {
			minTS = ev.TS
			maxEnd = end
			hasWindow = true
		} else {
			if ev.TS < minTS {
				minTS = ev.TS
			}
			if end > maxEnd {
				maxEnd = end
			}
		}
		if ev.Cat != "pipeline" {
			leafSpans = append(leafSpans, TraceSpanSummary{
				Name:     ev.Name,
				Category: ev.Cat,
				TID:      ev.TID,
				Duration: time.Duration(dur) * time.Microsecond,
			})
		}
		if ev.TID > 0 {
			workerTIDs[ev.TID] = struct{}{}
			if dur > 0 {
				points = append(points,
					sweepPoint{ts: ev.TS, delta: 1},
					sweepPoint{ts: end, delta: -1},
				)
			}
		}
	}

	if summary.WorkerLanes == 0 {
		if len(workerTIDs) > 0 {
			summary.WorkerLanes = len(workerTIDs)
		} else {
			summary.WorkerLanes = 1
		}
	}

	if hasWindow && maxEnd > minTS {
		wallMicros := maxEnd - minTS
		summary.WallTime = time.Duration(wallMicros) * time.Microsecond

		slices.SortFunc(points, func(a, b sweepPoint) int {
			if a.ts != b.ts {
				return cmp.Compare(a.ts, b.ts)
			}
			return cmp.Compare(a.delta, b.delta)
		})

		idleThreshold := max(1, summary.WorkerLanes/2)
		var (
			active       int
			activeMicros int64
			curIdle      int64
			maxIdle      int64
			curZero      int64
			maxZero      int64
			curTS        = minTS
			pi           = 0
		)

		advance := func(nextTS int64) {
			if nextTS <= curTS {
				return
			}
			dt := nextTS - curTS
			if active > summary.PeakConcurrency {
				summary.PeakConcurrency = active
			}
			if active > 0 {
				activeMicros += int64(active) * dt
			}
			if active < idleThreshold {
				curIdle += dt
				if curIdle > maxIdle {
					maxIdle = curIdle
				}
			} else {
				curIdle = 0
			}
			if active == 0 {
				curZero += dt
				if curZero > maxZero {
					maxZero = curZero
				}
			} else {
				curZero = 0
			}
			curTS = nextTS
		}

		for pi < len(points) {
			ts := points[pi].ts
			if ts > curTS {
				advance(ts)
			}
			for pi < len(points) && points[pi].ts == ts {
				active += points[pi].delta
				pi++
			}
		}
		if maxEnd > curTS {
			advance(maxEnd)
		}

		summary.TotalWorkerActiveTime = time.Duration(activeMicros) * time.Microsecond
		if summary.WorkerLanes > 0 {
			summary.CPUUtilizationPct = float64(activeMicros) / float64(wallMicros*int64(summary.WorkerLanes)) * 100.0
		}
		summary.LongestIdleGap = time.Duration(maxIdle) * time.Microsecond
		summary.LongestZeroWorkerGap = time.Duration(maxZero) * time.Microsecond
	}

	slices.SortFunc(leafSpans, func(a, b TraceSpanSummary) int {
		if a.Duration != b.Duration {
			return cmp.Compare(b.Duration, a.Duration)
		}
		if a.Name != b.Name {
			return strings.Compare(a.Name, b.Name)
		}
		return strings.Compare(a.Category, b.Category)
	})
	if len(leafSpans) > 5 {
		leafSpans = leafSpans[:5]
	}
	summary.TopCriticalSpans = leafSpans
	return summary
}

func detectWorkerLanes(events []TraceEvent) int {
	for _, ev := range events {
		if ev.Ph != "M" || ev.Name != "process_name" || ev.Args == nil {
			continue
		}
		switch v := ev.Args["workers"].(type) {
		case int:
			if v > 0 {
				return v
			}
		case int64:
			if v > 0 {
				return int(v)
			}
		case float64:
			if v >= 1 {
				return int(v)
			}
		}
	}
	var count int
	for _, ev := range events {
		if ev.Ph != "M" || ev.Name != "thread_name" || ev.TID <= 0 || ev.Args == nil {
			continue
		}
		name, ok := ev.Args["name"].(string)
		if !ok {
			continue
		}
		suffix, ok := strings.CutPrefix(name, "worker ")
		if !ok {
			continue
		}
		if n, err := strconv.Atoi(suffix); err == nil && n > 0 {
			count++
		}
	}
	return count
}
