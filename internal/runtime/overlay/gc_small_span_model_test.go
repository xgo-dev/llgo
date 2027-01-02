package overlay_test

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/runtime/overlay"
	"github.com/xgo-dev/llgo/target"
)

func overlayRuntimeSources(t *testing.T, cfg overlay.Config) map[string]string {
	t.Helper()
	ps, err := overlay.Resolve("runtime", cfg)
	if err != nil {
		t.Fatalf("overlay.Resolve: %v", err)
	}
	src := make(map[string]string, len(ps.Sources))
	for _, sf := range ps.Sources {
		src[sf.Name] = string(sf.Src)
	}
	return src
}

func runtimeConst(t *testing.T, src, name string) int {
	t.Helper()
	re := regexp.MustCompile(`(?m)^\s*` + regexp.QuoteMeta(name) + `(?:\s+uintptr)?\s*=\s*(\d+)`)
	m := re.FindStringSubmatch(src)
	if len(m) != 2 {
		t.Fatalf("missing constant %s", name)
	}
	v, err := strconv.Atoi(m[1])
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return v
}

func runtimeClassSizes(t *testing.T, heapSrc string) []int {
	t.Helper()
	start := strings.Index(heapSrc, "var gcClassSizeTab = [gcNumSizeClasses]uint16{")
	if start < 0 {
		t.Fatal("missing gcClassSizeTab")
	}
	start += strings.Index(heapSrc[start:], "{") + 1
	end := strings.Index(heapSrc[start:], "}")
	if end < 0 {
		t.Fatal("unterminated gcClassSizeTab")
	}
	var out []int
	for _, tok := range regexp.MustCompile(`\d+`).FindAllString(heapSrc[start:start+end], -1) {
		v, err := strconv.Atoi(tok)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, v)
	}
	if len(out) != 24 {
		t.Fatalf("gcClassSizeTab got %d entries, want 24", len(out))
	}
	return out
}

func TestGCCompactSmallSpanPolicyModel(t *testing.T) {
	base, err := target.Resolve("", "", "riscv32-none")
	if err != nil {
		t.Fatal(err)
	}
	bare := *base
	bare.GC = "compact"
	bare.Scheduler = "cooperative"
	bare.Finalize()
	src := overlayRuntimeSources(t, overlay.Config{Target: &bare, GoMinor: 27, GCProfile: "compact"})
	heap := src["gc_heap.go"]

	tuning := src["gc_span_tuning_baremetal.go"]
	compactBytes := runtimeConst(t, tuning, "gcCompactSmallSpanBytes")
	maxClass := runtimeConst(t, tuning, "gcCompactSmallSpanMaxClass")
	bitmapWords := runtimeConst(t, tuning, "gcBitmapWords")
	spanBootLen := runtimeConst(t, tuning, "gcSpanBootLen")
	hdrSlabBytes := runtimeConst(t, tuning, "gcSpanHdrSlabBytes")
	idxBootLen := runtimeConst(t, tuning, "gcSpanIdxBootLen")
	pageShift := runtimeConst(t, tuning, "gcPageCacheShift")
	largeBucketShift := runtimeConst(t, heap, "gcIdleLargeBucketShift")
	// The model reads gcIdleLargeBucketShift from the shared heap file; the
	// tuning file owns the compact-only constants above.
	if largeBucketShift != 14 {
		t.Fatalf("gcIdleLargeBucketShift = %d, want 14", largeBucketShift)
	}
	if !strings.Contains(heap, "gcSmallHeapBitsBytes(gcCompactSmallSpanBytes)") {
		t.Fatal("gcSmallSpanBytes must check the inline heapBits before using a 4 KiB scan span")
	}
	if compactBytes != 4096 || maxClass != 17 || bitmapWords != 8 ||
		spanBootLen != 16 || hdrSlabBytes != 4096 || idxBootLen != 128 || pageShift != 12 {
		t.Fatalf("unexpected compact constants: compact=%d maxClass=%d words=%d boot=%d hdrSlab=%d idxBoot=%d pageShift=%d",
			compactBytes, maxClass, bitmapWords, spanBootLen, hdrSlabBytes, idxBootLen, pageShift)
	}

	classes := runtimeClassSizes(t, heap)
	spanByClass := make([]int, len(classes))
	for cls, size := range classes {
		var span int
		switch {
		case cls <= maxClass && compactBytes != 0:
			// Scan spans reserve an inline bit per Go word at the tail of
			// the span; on 32-bit that is span>>5 bytes. A compact class
			// whose scan object does not fit after the heapBits falls back
			// to a 16 KiB span (class 17 is 4096 B).
			if size <= compactBytes-(compactBytes>>5) {
				span = compactBytes
			} else {
				span = 16384
			}
		case cls <= 17:
			span = 16384
		default:
			span = 65536
		}
		spanByClass[cls] = span
		slots := (span - (span >> 5)) / size
		// Classes 0..12 keep at least four scan slots per compact span;
		// class 13 has three, classes 14..16 are allowed single-slot spans
		// on bare metal, and class 17 scan uses the 16 KiB fallback (3 slots).
		minSlots := 1
		if cls <= 12 {
			minSlots = 4
		}
		if slots < minSlots {
			t.Fatalf("class %d (%d B) has only %d scan slots in %d B span", cls, size, slots, span)
		}
		if cls <= maxClass && span == 0 {
			t.Fatalf("compact class %d has no span", cls)
		}
		if cls == 17 && maxClass >= 17 && span != 16384 {
			t.Fatalf("class 17 scan span = %d, want 16 KiB fallback", span)
		}
		if spanByClass[cls] > 4096 && slots > 16 {
			t.Fatalf("class %d unexpectedly has %d slots in %d B span", cls, slots, span)
		}
	}
	if spanBootLen*compactBytes < 64<<10 {
		t.Fatalf("boot headers cover %d B of 4K span data, want >= 64 KiB", spanBootLen*compactBytes)
	}
	if bitmapWords < (compactBytes/classes[0]+63)/64 {
		t.Fatalf("bitmapWords=%d too small for %d slots", bitmapWords, compactBytes/classes[0])
	}
	if idxBootLen*compactBytes < 512<<10 {
		t.Fatalf("span index boot covers %d B of 4K spans, want >= 512 KiB", idxBootLen*compactBytes)
	}
	if pageShift != 12 {
		t.Fatalf("baremetal page cache shift=%d, want 12", pageShift)
	}
	// Model the header-slab accounting: 17 fresh 4K spans need one header slab
	// after the 16-entry boot pool; the slab bytes are part of gcOSHeapBytes.
	headerFree := 0
	headerSlabs := 0
	headerBytes := 0
	for i := 0; i < 17; i++ {
		if headerFree > 0 {
			headerFree--
			continue
		}
		if i >= spanBootLen {
			headerSlabs++
			headerFree = hdrSlabBytes/208 - 1 // conservative RV32 gcSpan stride ~208 B with 8-word bitmaps
			headerBytes += hdrSlabBytes
		}
	}
	if headerSlabs != 1 || headerBytes != hdrSlabBytes {
		t.Fatalf("header model got slabs=%d bytes=%d, want one %d B slab", headerSlabs, headerBytes, hdrSlabBytes)
	}
	if !strings.Contains(heap, "gcOSHeapBytes += uint64(slabBytes)") {
		t.Fatal("header slab refill must account bytes in gcOSHeapBytes")
	}
}

// --- Host simulation of bare-metal idle trim + coalescing page free list ---

type modelRange struct{ addr, size int }

type modelPages struct {
	next, limit int
	free        []modelRange
	bump        int
}

func newModelPages(limit int) *modelPages {
	return &modelPages{next: 0x100000, limit: 0x100000 + limit}
}

func (p *modelPages) alloc(size int) (int, bool) {
	size = (size + 7) &^ 7
	const minHdr = 8
	for i, r := range p.free {
		if r.size < size {
			continue
		}
		addr := r.addr
		if r.size >= size+minHdr {
			p.free[i] = modelRange{addr: addr + size, size: r.size - size}
		} else {
			p.free = append(p.free[:i], p.free[i+1:]...)
		}
		return addr, true
	}
	if p.next+size > p.limit {
		return 0, false
	}
	addr := p.next
	p.next += size
	p.bump += size
	return addr, true
}

func (p *modelPages) release(addr, size int) {
	size = (size + 7) &^ 7
	if size < 8 {
		return
	}
	i := 0
	for i < len(p.free) && p.free[i].addr < addr {
		i++
	}
	p.free = slices.Insert(p.free, i, modelRange{addr: addr, size: size})
	if i+1 < len(p.free) && p.free[i].addr+p.free[i].size == p.free[i+1].addr {
		p.free[i].size += p.free[i+1].size
		p.free = slices.Delete(p.free, i+1, i+2)
	}
	if i > 0 && p.free[i-1].addr+p.free[i-1].size == p.free[i].addr {
		p.free[i-1].size += p.free[i].size
		p.free = slices.Delete(p.free, i, i+1)
	}
}

type modelSpan struct {
	addr, size int
	idleCycles int
	dead       bool
}

type modelIdleHeap struct {
	pages               *modelPages
	idle                [3][]*modelSpan // 4K / 16K / 64K
	caps                [3]int
	dead                []*modelSpan
	osHeapBytes         int
	headerBoot, hdrFree int
	hdrSlabBytes        int
	hdrSlabs            int
}

func newModelIdleHeap(limit int, caps [3]int, boot, hdrSlab int) *modelIdleHeap {
	return &modelIdleHeap{pages: newModelPages(limit), caps: caps, headerBoot: boot, hdrSlabBytes: hdrSlab}
}

func (h *modelIdleHeap) allocHeader() bool {
	if h.hdrFree > 0 {
		h.hdrFree--
		return true
	}
	if h.headerBoot > 0 {
		h.headerBoot--
		return true
	}
	h.hdrSlabs++
	h.osHeapBytes += h.hdrSlabBytes
	h.hdrFree = h.hdrSlabBytes/208 - 1
	return true
}

func (h *modelIdleHeap) idx(size int) int {
	switch size {
	case 4096:
		return 0
	case 16384:
		return 1
	default:
		return 2
	}
}

func (h *modelIdleHeap) acquire(size int) (*modelSpan, bool) {
	i := h.idx(size)
	if n := len(h.idle[i]); n > 0 {
		sp := h.idle[i][n-1]
		h.idle[i] = h.idle[i][:n-1]
		return sp, true
	}
	addr, ok := h.pages.alloc(size)
	if !ok {
		return nil, false
	}
	if !h.allocHeader() {
		return nil, false
	}
	h.osHeapBytes += size
	return &modelSpan{addr: addr, size: size}, true
}

func (h *modelIdleHeap) release(sp *modelSpan) {
	i := h.idx(sp.size)
	if len(h.idle[i]) < h.caps[i] {
		sp.idleCycles = 0
		h.idle[i] = append(h.idle[i], sp)
		return
	}
	// Over the bare-metal idle cap: queue dead so detach returns the pages to
	// the coalescing free list for any future allocation size.
	h.dead = append(h.dead, sp)
}

func trimModelList(list []*modelSpan, warm, aged *uint64, dead *[]*modelSpan) []*modelSpan {
	kept := list[:0]
	for _, sp := range list {
		sz := uint64(sp.size)
		if *warm < sz {
			*dead = append(*dead, sp)
			continue
		}
		if sp.idleCycles >= 2 {
			if *aged < sz {
				*dead = append(*dead, sp)
				continue
			}
			*aged -= sz
			*warm -= sz
		} else if sp.idleCycles == 1 {
			if *aged >= sz {
				*aged -= sz
				*warm -= sz
				sp.idleCycles++
			} else {
				*warm -= sz
				sp.idleCycles++
			}
		} else {
			*warm -= sz
			sp.idleCycles = 1
		}
		kept = append(kept, sp)
	}
	return kept
}

func (h *modelIdleHeap) sweep(warm, aged uint64) {
	// Match gcSweepAll trim order: 64K, 16K, 4K (non-native uses one shared
	// budget and does not emit scavOut).
	for _, i := range []int{2, 1, 0} {
		h.idle[i] = trimModelList(h.idle[i], &warm, &aged, &h.dead)
	}
	for _, sp := range h.dead {
		h.pages.release(sp.addr, sp.size)
		h.osHeapBytes -= sp.size
	}
	h.dead = nil
}

func (h *modelIdleHeap) idleBytes() int {
	n := 0
	for _, list := range h.idle {
		for _, sp := range list {
			n += sp.size
		}
	}
	return n
}

func TestGCBaremetalIdleTrimModel(t *testing.T) {
	base, err := target.Resolve("", "", "riscv32-none")
	if err != nil {
		t.Fatal(err)
	}
	bare := *base
	bare.GC = "compact"
	bare.Scheduler = "cooperative"
	bare.Finalize()
	src := overlayRuntimeSources(t, overlay.Config{Target: &bare, GoMinor: 27, GCProfile: "compact"})
	heap := src["gc_heap.go"]
	caps := [3]int{
		runtimeConst(t, heap, "gcBaremetalIdle4KCap"),
		runtimeConst(t, heap, "gcBaremetalIdle16KCap"),
		runtimeConst(t, heap, "gcBaremetalIdle64KCap"),
	}
	// Source constants use shift expressions; assert the intended values via
	// the model constants as well as the tuning source text.
	if caps != [3]int{8, 2, 1} {
		t.Fatalf("baremetal idle caps = %v, want [8 2 1]", caps)
	}
	if !strings.Contains(src["gc_sweep.go"], "gcIdleWarmMinFreestanding   uint64 = 32 << 10") ||
		!strings.Contains(src["gc_sweep.go"], "gcIdleWarmMaxFreestanding   uint64 = 32 << 10") ||
		!strings.Contains(src["gc_sweep.go"], "gcIdleAgedFloorFreestanding uint64 = 8 << 10") {
		t.Fatal("gc_sweep.go must define compact bare-metal warm/aged idle budgets")
	}
	if !strings.Contains(src["gc_heap.go"], "gcShouldTrimIdleSpans") ||
		!strings.Contains(src["gc_sweep_conc.go"], "gcShouldTrimIdleSpans()") ||
		!strings.Contains(src["gc_memlimit.go"], "gcShouldTrimIdleSpans()") {
		t.Fatal("baremetal trim gate must be reachable from sweep/memlimit")
	}
	if !strings.Contains(src["os_baremetal.go"], "bmFreeBlock") || !strings.Contains(src["os_baremetal.go"], "bmFreeHead") {
		t.Fatal("os_baremetal.go must expose the coalescing free-list path")
	}

	h := newModelIdleHeap(256<<10, caps, 16, 4096)
	const warm, aged = 32 << 10, 8 << 10
	for cycle := 0; cycle < 483; cycle++ {
		var live []*modelSpan
		for i := 0; i < 6; i++ {
			sp, ok := h.acquire(4096)
			if !ok {
				t.Fatalf("cycle %d: 4K acquire OOM", cycle)
			}
			live = append(live, sp)
		}
		for i := 0; i < 2; i++ {
			sp, ok := h.acquire(16384)
			if !ok {
				t.Fatalf("cycle %d: 16K acquire OOM", cycle)
			}
			live = append(live, sp)
		}
		if cycle%2 == 0 {
			sp, ok := h.acquire(65536)
			if !ok {
				t.Fatalf("cycle %d: 64K acquire OOM", cycle)
			}
			live = append(live, sp)
		}
		for _, sp := range live {
			h.release(sp)
		}
		for i, list := range h.idle {
			if len(list) > caps[i] {
				t.Fatalf("cycle %d: idle[%d] count %d exceeds cap %d", cycle, i, len(list), caps[i])
			}
		}
		h.sweep(warm, aged)
		if h.idleBytes() > warm {
			t.Fatalf("cycle %d: idle bytes %d exceed warm budget %d", cycle, h.idleBytes(), warm)
		}
		if cycle%17 == 0 {
			// A later large allocation must reuse coalesced freed pages rather
			// than requiring fresh bump memory.
			addr, ok := h.pages.alloc(49152)
			if !ok {
				t.Fatalf("cycle %d: 48K large allocation failed (bump=%d, free=%v)", cycle, h.pages.bump, h.pages.free)
			}
			h.pages.release(addr, 49152)
		}
	}
	if h.pages.bump >= 256<<10 {
		t.Fatalf("coalescing free list did not reuse pages: bump=%d limit=%d", h.pages.bump, 256<<10)
	}
	if h.osHeapBytes < 4096 {
		t.Fatalf("header slab accounting lost: osHeapBytes=%d", h.osHeapBytes)
	}
}
