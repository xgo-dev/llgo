package dag

import (
	"context"
	"sync"
	"time"

	"github.com/xgo-dev/llgo/internal/testrun"
)

type traceCtxKey struct{}

type traceContextValue struct {
	rec     *traceRecorder
	testPkg string
}

func withSharedTrace(ctx context.Context, rec *traceRecorder, testPkg string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if rec == nil {
		return ctx
	}
	return context.WithValue(ctx, traceCtxKey{}, traceContextValue{
		rec:     rec,
		testPkg: testPkg,
	})
}

func traceFromContext(ctx context.Context) (*traceRecorder, string) {
	if ctx == nil {
		return nil, ""
	}
	v, ok := ctx.Value(traceCtxKey{}).(traceContextValue)
	if !ok || v.rec == nil {
		return nil, ""
	}
	return v.rec, v.testPkg
}

// buildTraceState tracks per-build upstream spans so each build step can emit
// accurate Chrome Trace flow arrows without bloating preparedBuild or driver
// files.
type buildTraceState struct {
	rec          *traceRecorder
	ipaSpan      traceSpanRef
	mu           sync.Mutex
	lowerSpans   map[string]traceSpanRef
	asmSpans     map[string]traceSpanRef
	codegenSpans []traceSpanRef
}

func newBuildTraceState(rec *traceRecorder, ipaSpan traceSpanRef, frontSpans []traceSpanRef) *buildTraceState {
	if rec == nil || !rec.enabled {
		return nil
	}
	for _, fs := range frontSpans {
		if !fs.end.IsZero() {
			rec.recordFlow(fs, ipaSpan)
		}
	}
	return &buildTraceState{
		rec:        rec,
		ipaSpan:    ipaSpan,
		lowerSpans: make(map[string]traceSpanRef),
		asmSpans:   make(map[string]traceSpanRef),
	}
}

func (s *buildTraceState) ipaRef() traceSpanRef {
	if s == nil {
		return traceSpanRef{}
	}
	return s.ipaSpan
}

func (s *buildTraceState) recordLower(pkgPath string, ref traceSpanRef) {
	if s == nil || ref.end.IsZero() {
		return
	}
	s.mu.Lock()
	s.lowerSpans[pkgPath] = ref
	s.mu.Unlock()
}

func (s *buildTraceState) recordAsm(pkgPath string, ref traceSpanRef) {
	if s == nil || ref.end.IsZero() {
		return
	}
	s.mu.Lock()
	s.asmSpans[pkgPath] = ref
	s.mu.Unlock()
}

func (s *buildTraceState) recordCodegen(pkgPath string, isAsm bool, ref traceSpanRef) {
	if s == nil || ref.end.IsZero() {
		return
	}
	s.mu.Lock()
	var upstream traceSpanRef
	if isAsm {
		upstream = s.asmSpans[pkgPath]
	} else {
		upstream = s.lowerSpans[pkgPath]
	}
	if upstream.end.IsZero() {
		upstream = s.ipaSpan
	}
	s.codegenSpans = append(s.codegenSpans, ref)
	s.mu.Unlock()
	s.rec.recordFlow(upstream, ref)
}

func (s *buildTraceState) recordRuntimeUnit(ref traceSpanRef) {
	if s == nil || ref.end.IsZero() {
		return
	}
	s.rec.recordFlow(s.ipaSpan, ref)
	s.mu.Lock()
	s.codegenSpans = append(s.codegenSpans, ref)
	s.mu.Unlock()
}

func (s *buildTraceState) addSharedCodegenSpan(ref traceSpanRef) {
	if s == nil || ref.end.IsZero() {
		return
	}
	s.mu.Lock()
	s.codegenSpans = append(s.codegenSpans, ref)
	s.mu.Unlock()
}

func (s *buildTraceState) recordLinkFlows(linkRef traceSpanRef) {
	if s == nil || linkRef.end.IsZero() {
		return
	}
	s.mu.Lock()
	spans := append([]traceSpanRef(nil), s.codegenSpans...)
	s.mu.Unlock()
	if len(spans) == 0 {
		s.rec.recordFlow(s.ipaSpan, linkRef)
		return
	}
	for _, cg := range spans {
		s.rec.recordFlow(cg, linkRef)
	}
}

type dagTestTraceSession struct {
	rec   *traceRecorder
	start time.Time
}

func (h *testRunHost) StartTestTrace(maxWorkers int) testrun.TestTraceSession {
	return &dagTestTraceSession{
		rec:   newTraceRecorderWithLanes(true, maxWorkers),
		start: time.Now(),
	}
}

func (s *dagTestTraceSession) WithTrace(ctx context.Context, pkgPath string) context.Context {
	return withSharedTrace(ctx, s.rec, pkgPath)
}

func (s *dagTestTraceSession) StartTestExec(pkgPath string) func(passed bool, err error) {
	if s == nil || s.rec == nil {
		return func(bool, error) {}
	}
	lane := s.rec.acquireLane()
	start := time.Now()
	var once sync.Once
	return func(passed bool, err error) {
		once.Do(func() {
			end := time.Now()
			s.rec.releaseLane(lane)
			args := map[string]any{
				"pkg":    pkgPath,
				"passed": passed,
			}
			if err != nil {
				args["error"] = err.Error()
			}
			execRef := s.rec.recordSpan("test_exec:"+pkgPath, "test_exec", lane, start, end, args)
			if linkRef, ok := s.rec.linkSpan(pkgPath); ok {
				s.rec.recordFlow(linkRef, execRef)
			}
		})
	}
}

func (s *dagTestTraceSession) WriteFile(path string) error {
	if s == nil || s.rec == nil || path == "" {
		return nil
	}
	s.rec.recordSpan("test", "pipeline", 0, s.start, time.Now(), nil)
	return s.rec.writeFile(path)
}

func finishBuildTrace(
	trace, sharedTrace *traceRecorder,
	testPkg string,
	tState *buildTraceState,
	linkTID int,
	totalStart, linkStart, linkEnd time.Time,
	outPath string,
	metrics *BuildMetrics,
	debugTracePath string,
) error {
	linkName, buildName := "link", "build"
	if testPkg != "" {
		linkName, buildName = "link:"+testPkg, "build:"+testPkg
	}
	linkRef := trace.recordSpan(linkName, "stage7", linkTID, linkStart, linkEnd, map[string]any{
		"relinked":   metrics.Relinked,
		"size_bytes": metrics.ArtifactSizeBytes,
		"output":     outPath,
	})
	tState.recordLinkFlows(linkRef)
	trace.recordLinkSpan(testPkg, linkRef)
	trace.recordSpan(buildName, "pipeline", 0, totalStart, linkEnd, map[string]any{
		"plan_cache_hit":             metrics.PlanCacheHit,
		"dep_summaries_decoded":      metrics.DepSummariesDecoded,
		"specialize_rewrites":        metrics.SpecializeRewrites,
		"specialize_packages_pruned": metrics.SpecializePackagesPruned,
		"cgus_rebuilt":               metrics.CGUsRebuilt,
		"cgus_cache_hit":             metrics.CGUsCacheHit,
		"relinked":                   metrics.Relinked,
	})
	if sharedTrace == nil {
		return trace.writeFile(debugTracePath)
	}
	return nil
}
