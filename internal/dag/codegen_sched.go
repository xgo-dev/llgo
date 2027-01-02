package dag

import (
	"cmp"
	"container/heap"
	"context"
	"maps"
	"math"
	"os"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/plan9asm"
	"github.com/xgo-dev/llgo/packages"
)

type semWaiter struct {
	weight int64
	slots  int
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

func (s *prioritySem) Cap() int {
	if s == nil {
		return 1
	}
	return s.cap
}

func (s *prioritySem) InUse() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	n := s.inUse
	s.mu.Unlock()
	return n
}

func (s *prioritySem) Acquire(ctx context.Context, weight int64) (func(), error) {
	return s.AcquireSlots(ctx, weight, 1)
}

func (s *prioritySem) AcquireSlots(ctx context.Context, weight int64, slots int) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if slots < 1 {
		slots = 1
	}
	if slots > s.cap {
		slots = s.cap
	}
	s.mu.Lock()
	if len(s.waiters) == 0 && s.inUse+slots <= s.cap {
		s.inUse += slots
		s.mu.Unlock()
		return func() { s.releaseSlots(slots) }, nil
	}
	s.nextSeq++
	w := &semWaiter{
		weight: weight,
		slots:  slots,
		seq:    s.nextSeq,
		ch:     make(chan struct{}),
		index:  -1,
	}
	heap.Push(&s.waiters, w)
	s.mu.Unlock()

	select {
	case <-w.ch:
		return func() { s.releaseSlots(slots) }, nil
	case <-ctx.Done():
		var wake []*semWaiter
		s.mu.Lock()
		if w.index >= 0 {
			heap.Remove(&s.waiters, w.index)
			for len(s.waiters) > 0 && s.inUse+s.waiters[0].slots <= s.cap {
				nxt := heap.Pop(&s.waiters).(*semWaiter)
				s.inUse += nxt.slots
				wake = append(wake, nxt)
			}
			s.mu.Unlock()
			for _, nxt := range wake {
				close(nxt.ch)
			}
			return nil, ctx.Err()
		}
		s.mu.Unlock()
		// A reservation was concurrently handed to w right as ctx cancelled; release it.
		<-w.ch
		s.releaseSlots(slots)
		return nil, ctx.Err()
	}
}

func (s *prioritySem) releaseSlots(slots int) {
	var wake []*semWaiter
	s.mu.Lock()
	s.inUse -= slots
	for len(s.waiters) > 0 && s.inUse+s.waiters[0].slots <= s.cap {
		w := heap.Pop(&s.waiters).(*semWaiter)
		s.inUse += w.slots
		wake = append(wake, w)
	}
	s.mu.Unlock()
	for _, w := range wake {
		close(w.ch)
	}
}

type weightedCodegenTask struct {
	weight       int64
	linearWeight int64
	run          func(context.Context) error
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

// estimateSourceWorkBytes estimates frontend work weight from actual Go and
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

// estimateSourceWorkBytesFast computes an LPT scheduling priority estimate
// using in-memory overlay sizes and cached StatIndex metadata without issuing
// filesystem stat syscalls on the coordinator goroutine.
func estimateSourceWorkBytesFast(node *packages.GraphNode, ovIdx *overlayIndex, statIdx *StatIndex) int64 {
	if node == nil {
		return 16 << 10
	}
	lookupSize := func(p string, fallback int64) int64 {
		if data, ok := ovIdx.lookup(p, node); ok {
			return int64(len(data))
		}
		if sz, ok := statIdx.CachedSize(p); ok {
			return sz
		}
		return fallback
	}
	var total int64
	for _, gf := range node.GoFiles {
		total += lookupSize(gf, 8<<10) * 8
	}
	for _, af := range node.AsmFiles {
		total += lookupSize(af, 8<<10) * 64
	}
	return max(total, 16<<10)
}

// estimateGoPkgCodegenWorkCost computes an LPT scheduling cost for Go package
// lowering and codegen, including a superlinear single-function term so
// packages with oversized solo functions start immediately.
func estimateGoPkgCodegenWorkCost(node *packages.GraphNode, l2 *l2Entry, overlay map[string][]byte) int64 {
	if l2 != nil {
		if l2.codegenWorkCost > 0 {
			return max(l2.codegenWorkCost, 4096)
		}
		if pkg := l2.pkgSnapshot(); pkg != nil {
			return max(estimateGoIRCodegenCost(pkg), 4096)
		}
	}
	var total, maxFile int64
	if node != nil {
		for _, gf := range node.GoFiles {
			sz := fileByteSize(gf, node, overlay)
			total += sz * 16
			if sz > maxFile {
				maxFile = sz
			}
		}
	}
	if total == 0 && l2 != nil && l2.srcBytes > 0 {
		total = l2.srcBytes * 16
	}
	if maxFile > 16<<10 {
		v := min(maxFile, 8<<20)
		total += (v * v) / 1024
	}
	return max(total, 4096)
}

// estimatePkgAsmWorkBytes computes an LPT scheduling weight for independent
// Plan 9 assembly compilation so heavy .s files (e.g. p256_asm_arm64.s) start
// immediately without waiting behind Go shards.
func estimatePkgAsmWorkBytes(node *packages.GraphNode, overlay map[string][]byte) int64 {
	if node == nil || len(node.AsmFiles) == 0 {
		return 4096
	}
	var total, maxFile int64
	for _, af := range node.AsmFiles {
		sz := fileByteSize(af, node, overlay)
		total += sz * 64
		if sz > maxFile {
			maxFile = sz
		}
	}
	if maxFile > 8<<10 {
		v := min(maxFile, 8<<20)
		total += (v * v) / 256
	}
	return max(total, 4096)
}

// estimatePkgCodegenWorkBytes computes a linear memory/work estimate for
// midend+codegen combining GoIR size and Plan 9 assembly weight.
func estimatePkgCodegenWorkBytes(node *packages.GraphNode, l2 *l2Entry, overlay map[string][]byte) int64 {
	var total int64
	if l2 != nil {
		if l2.goirEstBytes > 0 {
			total = l2.goirEstBytes
		} else if pkg := l2.pkgSnapshot(); pkg != nil {
			total = estimateGoIRBytes(pkg)
		} else if l2.srcBytes > 0 {
			total = l2.srcBytes * 16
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

const (
	// giantEntrySourceThreshold selects wider adaptive micro-sharding
	// (MaxShards=giantPkgMaxShards, MaxShardWeight=giantPkgMaxShardWeight) for
	// large and generated packages (e.g. internal/goir, go/types, rangegen.go)
	// using a deterministic source-size predicate identical across cold and
	// warm builds. Packages whose ordinary LIR weight stays within
	// MaxShardWeight keep their normal bucket count; oversized packages scale
	// across more buckets to bound single-clang RSS and break straggler tails.
	giantEntrySourceThreshold int64 = 512 << 10
	giantPkgMaxShards               = 96
	giantPkgMaxShardWeight          = lir.DefaultMaxBucketWeight

	// giantGoIRFreeThreshold gates explicit OS page release before native
	// clang codegen invocations so normal builds incur zero overhead while
	// giant single-package inputs (e.g. 242K-line generated torture tests)
	// return freed GoIR/LIR pages before spawning native compiler processes.
	giantGoIRFreeThreshold int64 = 64 << 20

	// Weight thresholds and estimated peak native clang RSS per shard tier.
	heavyShardWeightThreshold      int64 = 65536
	giantShardWeightThreshold      int64 = 262144
	mediumHeavyShardNativeEstBytes int64 = 320 << 20
	heavyShardNativeEstBytes       int64 = 640 << 20
	giantShardNativeEstBytes       int64 = 1280 << 20
	heavyShardMaxParallel                = 4
	giantShardLowMemCap                  = 2
	giantShardLowMemLimit          int64 = 3 << 30
	giantShardTightMemLimit        int64 = 2 << 30
)

func resolvePkgShardOpts(base lir.ShardOptions, pkgPath string, node *packages.GraphNode, overlay map[string][]byte) lir.ShardOptions {
	return resolvePkgShardOptsWithL2(base, pkgPath, node, nil, overlay)
}

func resolvePkgShardOptsWithL2(base lir.ShardOptions, pkgPath string, node *packages.GraphNode, l2 *l2Entry, overlay map[string][]byte) lir.ShardOptions {
	if base != (lir.ShardOptions{}) {
		return base
	}
	if pkgPath == "runtime" {
		// Package "runtime" defines 5 affinity subsystems (chan/sync, sched, GC,
		// poll/timer, containers) plus overflow buckets; allow up to 8 balanced
		// shards matching runtime_unit.go so cold runtime codegen scales across
		// cores without colliding affinity groups.
		return lir.ShardOptions{MaxShards: 8}
	}
	var srcBytes int64
	if l2 != nil && l2.srcBytes > 0 {
		srcBytes = l2.srcBytes
	} else {
		srcBytes = entrySourceBytes(node, overlay)
	}
	if srcBytes >= giantEntrySourceThreshold {
		return lir.ShardOptions{
			MaxShards:      giantPkgMaxShards,
			MaxShardWeight: giantPkgMaxShardWeight,
		}
	}
	return base
}

var (
	hostMemOnce  sync.Once
	hostMemBytes int64
)

func hostMemoryLimitBytes() int64 {
	hostMemOnce.Do(func() {
		hostMemBytes = detectHostMemoryLimitBytes()
	})
	return hostMemBytes
}

// parseLinuxMemoryLimits combines /proc/meminfo MemTotal with any finite
// cgroup v2 or v1 memory ceiling so container limits are respected.
func parseLinuxMemoryLimits(meminfo, cgroupV2, cgroupV1 string) int64 {
	var total int64
	for _, line := range strings.Split(meminfo, "\n") {
		if !strings.HasPrefix(line, "MemTotal:") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) >= 2 {
			if kib, err := strconv.ParseInt(fields[1], 10, 64); err == nil && kib > 0 {
				total = kib << 10
			}
		}
		break
	}
	clampLimit := func(raw string) {
		s := strings.TrimSpace(raw)
		if s == "" || s == "max" {
			return
		}
		val, err := strconv.ParseInt(s, 10, 64)
		if err != nil || val <= 0 || val >= (1<<60) {
			return
		}
		if total <= 0 || val < total {
			total = val
		}
	}
	clampLimit(cgroupV2)
	clampLimit(cgroupV1)
	return total
}

// parseMemBudgetEnv parses an explicit process-group memory budget such as
// "4GiB", "2GiB", "1536MiB", "4G", or raw bytes. Empty, "off", or invalid
// values return 0 (unset).
func parseMemBudgetEnv(raw string) int64 {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0
	}
	lower := strings.ToLower(s)
	if lower == "off" || lower == "none" || lower == "0" {
		return 0
	}
	split := 0
	for split < len(lower) && ((lower[split] >= '0' && lower[split] <= '9') || lower[split] == '.') {
		split++
	}
	if split == 0 {
		return 0
	}
	numStr := lower[:split]
	unit := strings.TrimSpace(lower[split:])
	var mult float64
	switch unit {
	case "", "b":
		mult = 1
	case "k", "kib":
		mult = 1 << 10
	case "kb":
		mult = 1000
	case "m", "mib":
		mult = 1 << 20
	case "mb":
		mult = 1000 * 1000
	case "g", "gib":
		mult = 1 << 30
	case "gb":
		mult = 1000 * 1000 * 1000
	case "t", "tib":
		mult = 1 << 40
	case "tb":
		mult = 1000 * 1000 * 1000 * 1000
	default:
		return 0
	}
	val, err := strconv.ParseFloat(numStr, 64)
	if err != nil || math.IsNaN(val) || math.IsInf(val, 0) || val <= 0 {
		return 0
	}
	bytes := val * mult
	if bytes < 1 || bytes >= float64(math.MaxInt64) {
		return 0
	}
	return int64(bytes)
}

// effectiveNativeCodegenMemLimit returns the OS RAM budget available for
// native clang child processes, honoring explicit LLGO_MEM_BUDGET first, then
// deriving a proportional process-group native budget when GOMEMLIMIT is
// explicitly bounded, and scaling to full host/cgroup RAM on unconstrained
// workstations.
func effectiveNativeCodegenMemLimit() int64 {
	return effectiveNativeCodegenMemLimitForBudget(
		parseMemBudgetEnv(os.Getenv("LLGO_MEM_BUDGET")),
		debug.SetMemoryLimit(-1),
		hostMemoryLimitBytes(),
	)
}

func effectiveNativeCodegenMemLimitFor(goMemLimit, hostRAM int64) int64 {
	return effectiveNativeCodegenMemLimitForBudget(0, goMemLimit, hostRAM)
}

func effectiveNativeCodegenMemLimitForBudget(memBudget, goMemLimit, hostRAM int64) int64 {
	if memBudget > 0 {
		total := memBudget
		if hostRAM > 0 && hostRAM < total {
			total = hostRAM
		}
		var goReserve int64
		if goMemLimit > 0 && goMemLimit < math.MaxInt64 {
			goReserve = min(goMemLimit, total/2)
		} else {
			goReserve = min(total/3, 2<<30)
		}
		avail := total - goReserve
		if avail < 512<<20 {
			avail = 512 << 20
		}
		return avail
	}
	if hostRAM <= 0 {
		return goMemLimit
	}
	usable := (hostRAM * 3) / 4
	if goMemLimit > 0 && goMemLimit < math.MaxInt64 {
		goReserve := min(goMemLimit, hostRAM/2)
		hostAvail := max(usable-goReserve, 512<<20)
		prop := int64(math.MaxInt64)
		if goMemLimit <= math.MaxInt64/2 {
			prop = max(goMemLimit*2, 1<<30)
		}
		return min(hostAvail, prop)
	}
	goReserve := min(hostRAM/4, 4<<30)
	return max(usable-goReserve, 512<<20)
}

func maybeReclaimBoundedShardMemory(weight int64) {
	if weight < giantShardWeightThreshold {
		return
	}
	memLimit := effectiveNativeCodegenMemLimit()
	if memLimit <= 0 || memLimit == math.MaxInt64 || memLimit > giantShardLowMemLimit {
		return
	}
	runtime.GC()
	debug.FreeOSMemory()
}

func maxWeightedTaskWeight(tasks []weightedCodegenTask) int64 {
	var maxWeight int64
	for _, t := range tasks {
		w := t.linearWeight
		if w <= 0 {
			w = t.weight
		}
		if w > maxWeight {
			maxWeight = w
		}
	}
	return maxWeight
}

func shardNativeEstBytes(weight int64) int64 {
	switch {
	case weight < heavyShardWeightThreshold:
		return 0
	case weight < heavyShardWeightThreshold*2:
		return mediumHeavyShardNativeEstBytes
	case weight < giantShardWeightThreshold:
		return heavyShardNativeEstBytes
	default:
		return giantShardNativeEstBytes
	}
}

func boundedShardParallelCap(weight, memLimit int64) int {
	est := shardNativeEstBytes(weight)
	if est == 0 {
		return math.MaxInt
	}
	if memLimit <= 0 || memLimit == math.MaxInt64 {
		scale := max(int(giantShardNativeEstBytes/est), 1)
		return heavyShardMaxParallel * scale
	}
	return max(int(memLimit/est), 1)
}

func entrySourceBytes(node *packages.GraphNode, overlay map[string][]byte) int64 {
	if node == nil {
		return 0
	}
	var total int64
	for _, gf := range node.GoFiles {
		total += fileByteSize(gf, node, overlay)
	}
	return total
}

func (e *l2Entry) releasePkg() {
	if e == nil {
		return
	}
	e.pkgMu.Lock()
	e.pkg = nil
	e.exportPkg = nil
	e.pkgMu.Unlock()
}

// releaseFullPkg drops the full GoIR package snapshot while preserving any
// compact exportPkg (or letting loadExportGoIR reload it lazily from disk).
func (e *l2Entry) releaseFullPkg() {
	if e == nil {
		return
	}
	e.pkgMu.Lock()
	e.pkg = nil
	e.pkgMu.Unlock()
}

func (e *l2Entry) clearRawSummary() {
	if e == nil {
		return
	}
	e.pkgMu.Lock()
	e.rawSummary = nil
	e.pkgMu.Unlock()
}

// codegenSchedulerWorkers bounds how many midend/codegen actions can be active
// simultaneously so large builds keep lookahead for codegenSem without pinning
// dozens of lowered ShardPlans in Go heap under low GOMAXPROCS.
func codegenSchedulerWorkers(maxWorkers int) int {
	w := max(maxWorkers, 1)
	extra := min(max(w/2, 1), 4)
	return max(w+extra, 2)
}

// codegenDAGWorkers sizes the outer codegen DAG dispatcher once lowering is
// decoupled from shard emission and backpressured by pendingPlansSem.
func codegenDAGWorkers(maxWorkers int) int {
	w := max(maxWorkers, 1)
	return max(codegenSchedulerWorkers(w), w*2)
}

// pendingPlanCap bounds how many lowered packages may hold unmaterialized
// ShardPlans concurrently waiting for cpuSem, keeping LPT lookahead deep
// without allowing unbounded lowered LIR to spike Go heap RSS.
func pendingPlanCap(workerCap int) int {
	return pendingPlanCapForLimit(workerCap, effectiveNativeCodegenMemLimit())
}

func pendingPlanCapForLimit(workerCap int, memLimit int64) int {
	w := max(workerCap, 1)
	if memLimit > 0 && memLimit <= giantShardLowMemLimit {
		return max(min(w, 4), 2)
	}
	return max(min(w/2, 8), 4)
}

func pendingPlanSlots(cap int, memEstBytes int64) int {
	if cap <= 1 {
		return 1
	}
	switch {
	case memEstBytes >= 8<<20:
		return min(max(cap/2, 2), cap)
	case memEstBytes >= 2<<20:
		return min(max(cap/3, 2), cap)
	case memEstBytes >= 512<<10:
		return min(max(cap/4, 2), cap)
	default:
		return 1
	}
}

// midendWorkerCap bounds concurrent opt+coro+lower goroutines so parallel
// builds keep codegenSem saturated without a thundering-herd peak working set
// across all heavy packages simultaneously.
func midendWorkerCap(workerCap int) int {
	return max(min(workerCap/2, 6), 1)
}

func (e *l2Entry) asmMetaSnapshot() (map[string]plan9asm.FuncSig, string, map[string]string) {
	if e == nil {
		return nil, "", nil
	}
	e.pkgMu.Lock()
	defer e.pkgMu.Unlock()
	var sigs map[string]plan9asm.FuncSig
	if len(e.asmSigs) > 0 {
		sigs = maps.Clone(e.asmSigs)
	}
	var aliases map[string]string
	if len(e.asmSymAliases) > 0 {
		aliases = maps.Clone(e.asmSymAliases)
	}
	return sigs, e.asmGoAsmH, aliases
}

func maybeReclaimGiantPkgMemory(estBytes int64) {
	if estBytes < giantGoIRFreeThreshold {
		return
	}
	runtime.GC()
	debug.FreeOSMemory()
}

// codegenShardSlots returns the number of global codegenSem slots reserved by
// a single shard compile of the given weight. Normal shards take 1 slot; giant
// heavyweight shards reserve proportionally more slots based on available
// native OS memory so concurrent clang processes stay within RAM limits
// without throttling high-RAM multi-core runners.
func codegenShardSlots(workerCap int, weight int64) int {
	return codegenShardSlotsForLimit(workerCap, weight, effectiveNativeCodegenMemLimit())
}

func codegenShardSlotsForLimit(workerCap int, weight, memLimit int64) int {
	workerCap = max(workerCap, 1)
	if weight < heavyShardWeightThreshold || workerCap <= 1 {
		return 1
	}
	parallelCap := boundedShardParallelCap(weight, memLimit)
	if parallelCap >= workerCap {
		return 1
	}
	slots := (workerCap + parallelCap - 1) / parallelCap
	return max(1, min(slots, workerCap))
}

// codegenTaskParallelCap bounds intra-package shard parallelism for
// medium-heavy, heavy, and giant shards so concurrent native clang subprocesses
// stay below the available OS memory budget, while keeping full workerCap
// parallelism on normal packages and unconstrained high-RAM workstations.
func codegenTaskParallelCap(workerCap int, tasks []weightedCodegenTask) int {
	return codegenTaskParallelCapForLimit(workerCap, tasks, effectiveNativeCodegenMemLimit())
}

func codegenTaskParallelCapForLimit(workerCap int, tasks []weightedCodegenTask, memLimit int64) int {
	workerCap = max(workerCap, 1)
	if len(tasks) <= 1 {
		return workerCap
	}
	maxW := maxWeightedTaskWeight(tasks)
	if maxW < heavyShardWeightThreshold {
		return workerCap
	}
	return max(1, min(workerCap, boundedShardParallelCap(maxW, memLimit)))
}
