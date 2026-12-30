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

// TraceSummary reports wall time, worker saturation, oversubscription,
// concurrency peaks, idle gaps, repeat ratios, and top critical spans computed
// from Chrome/Perfetto trace events.
type TraceSummary struct {
	WallTime                 time.Duration      `json:"wall_time"`
	WorkerLanes              int                `json:"worker_lanes"`
	TotalWorkerActiveTime    time.Duration      `json:"total_worker_active_time"`
	CPUUtilizationPct        float64            `json:"cpu_utilization_pct"`
	ClampedCPUUtilizationPct float64            `json:"clamped_cpu_utilization_pct"`
	OversubscribedPct        float64            `json:"oversubscribed_pct"`
	PeakConcurrency          int                `json:"peak_concurrency"`
	LongestIdleGap           time.Duration      `json:"longest_idle_gap"`
	LongestZeroWorkerGap     time.Duration      `json:"longest_zero_worker_gap"`
	Stage45Count             int                `json:"stage45_count"`
	Stage45Unique            int                `json:"stage45_unique"`
	Stage45Repeats           float64            `json:"stage45_repeats"`
	Stage7Count              int                `json:"stage7_count"`
	Stage7Unique             int                `json:"stage7_unique"`
	Stage7Repeats            float64            `json:"stage7_repeats"`
	TopCriticalSpans         []TraceSpanSummary `json:"top_critical_spans"`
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
	tid   int
	delta int
}

// AnalyzeTrace computes concurrency, clamped and unclamped CPU saturation,
// oversubscription, idle gaps, per-step repeat ratios, and top-5 spans from
// Chrome/Perfetto trace events.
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
		s45Unique  = make(map[string]struct{})
		s7Unique   = make(map[string]struct{})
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
		switch ev.Cat {
		case "stage4_5":
			summary.Stage45Count++
			s45Unique[ev.Name] = struct{}{}
		case "stage7":
			summary.Stage7Count++
			s7Unique[ev.Name] = struct{}{}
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
					sweepPoint{ts: ev.TS, tid: ev.TID, delta: 1},
					sweepPoint{ts: end, tid: ev.TID, delta: -1},
				)
			}
		}
	}

	summary.Stage45Unique = len(s45Unique)
	if summary.Stage45Unique > 0 {
		summary.Stage45Repeats = float64(summary.Stage45Count) / float64(summary.Stage45Unique)
	}
	summary.Stage7Unique = len(s7Unique)
	if summary.Stage7Unique > 0 {
		summary.Stage7Repeats = float64(summary.Stage7Count) / float64(summary.Stage7Unique)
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
		tidDepth := make(map[int]int, len(workerTIDs))
		var (
			active        int
			activeMicros  int64
			clampedMicros int64
			oversubMicros int64
			curIdle       int64
			maxIdle       int64
			curZero       int64
			maxZero       int64
			curTS         = minTS
			pi            = 0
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
				clamped := min(active, summary.WorkerLanes)
				clampedMicros += int64(clamped) * dt
			}
			if active > summary.WorkerLanes {
				oversubMicros += dt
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
				pt := points[pi]
				if pt.delta > 0 {
					if tidDepth[pt.tid] == 0 {
						active++
					}
					tidDepth[pt.tid]++
				} else if tidDepth[pt.tid] > 0 {
					tidDepth[pt.tid]--
					if tidDepth[pt.tid] == 0 {
						active--
					}
				}
				pi++
			}
		}
		if maxEnd > curTS {
			advance(maxEnd)
		}

		summary.TotalWorkerActiveTime = time.Duration(activeMicros) * time.Microsecond
		if summary.WorkerLanes > 0 {
			denom := float64(wallMicros * int64(summary.WorkerLanes))
			summary.CPUUtilizationPct = float64(activeMicros) / denom * 100.0
			summary.ClampedCPUUtilizationPct = float64(clampedMicros) / denom * 100.0
		}
		summary.OversubscribedPct = float64(oversubMicros) / float64(wallMicros) * 100.0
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
