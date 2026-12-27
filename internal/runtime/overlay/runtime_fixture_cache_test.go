package overlay_test

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/runtime/overlay"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

type onceEntry[V any] struct {
	once  sync.Once
	ready atomic.Bool
	val   V
	err   error
}

// onceCache deduplicates read-only test fixtures per exact config key.
// Distinct keys build concurrently up to the optional sem concurrency cap;
// identical keys build once and share the resulting immutable artifact.
// Panics (with full debug.Stack) and abnormal runtime.Goexit exits inside
// build() are captured as errors so concurrent waiters never observe a zero
// value with a nil error.
type onceCache[K comparable, V any] struct {
	mu      sync.Mutex
	entries map[K]*onceEntry[V]
	sem     chan struct{} // optional leaf-level concurrency limiter
}

func (c *onceCache[K, V]) peek(key K) (V, error, bool) {
	c.mu.Lock()
	ent := c.entries[key]
	c.mu.Unlock()
	if ent != nil && ent.ready.Load() {
		return ent.val, ent.err, true
	}
	var zero V
	return zero, nil, false
}

func (c *onceCache[K, V]) get(key K, build func() (V, error)) (V, error) {
	c.mu.Lock()
	if c.entries == nil {
		c.entries = make(map[K]*onceEntry[V])
	}
	ent, ok := c.entries[key]
	if !ok {
		ent = &onceEntry[V]{}
		c.entries[key] = ent
	}
	c.mu.Unlock()
	ent.once.Do(func() {
		if c.sem != nil {
			c.sem <- struct{}{}
			defer func() { <-c.sem }()
		}
		completed := false
		defer func() {
			if r := recover(); r != nil {
				var zero V
				ent.val = zero
				ent.err = fmt.Errorf("fixture build panic: %v\n%s", r, debug.Stack())
			} else if !completed {
				var zero V
				ent.val = zero
				ent.err = fmt.Errorf("fixture build exited abnormally via runtime.Goexit (build closures must not call t.Fatal/t.Skip)")
			}
			ent.ready.Store(true)
		}()
		ent.val, ent.err = build()
		completed = true
	})
	return ent.val, ent.err
}

type singleflightCall[V any] struct {
	done chan struct{}
	val  V
	err  error
}

// retryableSingleflight deduplicates in-flight builds and caches successful
// results by key while never caching errors. Each build runs under an
// independent bounded context and optional semaphore, while callers wait on
// callerCtx so a tight deadline on one caller never poisons other subtests.
type retryableSingleflight[K comparable, V any] struct {
	mu           sync.Mutex
	done         map[K]V
	inflight     map[K]*singleflightCall[V]
	sem          chan struct{}
	buildTimeout time.Duration
	baseCtx      context.Context
	cancelBase   context.CancelFunc
	wg           sync.WaitGroup
}

func newRetryableSingleflight[K comparable, V any](maxConcurrent int, buildTimeout time.Duration) *retryableSingleflight[K, V] {
	ctx, cancel := context.WithCancel(context.Background())
	var sem chan struct{}
	if maxConcurrent > 0 {
		sem = make(chan struct{}, maxConcurrent)
	}
	return &retryableSingleflight[K, V]{
		done: make(map[K]V), inflight: make(map[K]*singleflightCall[V]),
		sem: sem, buildTimeout: buildTimeout, baseCtx: ctx, cancelBase: cancel,
	}
}

func (s *retryableSingleflight[K, V]) close() {
	s.cancelBase()
	s.wg.Wait()
}

func (s *retryableSingleflight[K, V]) peek(key K) (V, bool) {
	s.mu.Lock()
	v, ok := s.done[key]
	s.mu.Unlock()
	return v, ok
}

func (s *retryableSingleflight[K, V]) get(callerCtx context.Context, key K, build func(buildCtx context.Context) (V, error)) (V, error) {
	s.mu.Lock()
	if v, ok := s.done[key]; ok {
		s.mu.Unlock()
		return v, nil
	}
	call, ok := s.inflight[key]
	if !ok {
		call = &singleflightCall[V]{done: make(chan struct{})}
		s.inflight[key] = call
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			var (
				val       V
				err       error
				completed bool
			)
			defer func() {
				if r := recover(); r != nil {
					var zero V
					val = zero
					err = fmt.Errorf("fixture build panic: %v\n%s", r, debug.Stack())
				} else if !completed {
					var zero V
					val = zero
					err = fmt.Errorf("fixture build exited abnormally via runtime.Goexit")
				}
				call.val = val
				call.err = err
				s.mu.Lock()
				delete(s.inflight, key)
				if err == nil {
					s.done[key] = val
				}
				s.mu.Unlock()
				close(call.done)
			}()
			if s.sem != nil {
				select {
				case s.sem <- struct{}{}:
					defer func() { <-s.sem }()
				case <-s.baseCtx.Done():
					err = s.baseCtx.Err()
					completed = true
					return
				}
			}
			buildCtx, buildCancel := context.WithTimeout(s.baseCtx, s.buildTimeout)
			defer buildCancel()
			val, err = build(buildCtx)
			completed = true
		}()
	}
	s.mu.Unlock()

	select {
	case <-call.done:
		return call.val, call.err
	case <-callerCtx.Done():
		var zero V
		return zero, callerCtx.Err()
	}
}

func makeRuntimeTargetKey(spec *target.Spec) runtimeTargetKey {
	h := sha256.New()
	var nbuf [8]byte
	writeU64 := func(v uint64) {
		binary.LittleEndian.PutUint64(nbuf[:], v)
		h.Write(nbuf[:])
	}
	writeBool := func(b bool) {
		if b {
			writeU64(1)
		} else {
			writeU64(0)
		}
	}
	writeStr := func(s string) {
		writeU64(uint64(len(s)))
		h.Write([]byte(s))
	}
	writeSlice := func(xs []string) {
		writeU64(uint64(len(xs)))
		for _, x := range xs {
			writeStr(x)
		}
	}

	tags := slices.Clone(spec.BuildTags)
	slices.Sort(tags)

	writeStr(spec.Name)
	writeStr(spec.GOOS)
	writeStr(spec.GOARCH)
	writeStr(spec.Triple)
	writeStr(spec.EffectiveTriple())
	writeStr(spec.CPU)
	writeStr(spec.Features)
	writeSlice(tags)
	writeStr(spec.GC)
	writeStr(spec.Scheduler)
	writeStr(spec.Libc)
	writeStr(spec.CRTMode)
	writeStr(spec.WindowsCRT)
	writeStr(spec.RTLib)
	writeStr(spec.Linker)
	writeStr(spec.LinkerScript)
	writeSlice(spec.CFlags)
	writeSlice(spec.LDFlags)
	writeSlice(spec.ExtraFiles)
	writeStr(spec.CodeModel)
	writeStr(spec.TargetABI)
	writeStr(spec.RelocationModel)
	writeStr(spec.WasmProfile)
	writeStr(spec.WasmProvider)
	writeU64(spec.WasmInitialMemory)
	writeU64(spec.WasmMaxMemory)
	writeU64(spec.WasmStackSize)
	writeStr(spec.BinaryFormat)
	writeU64(uint64(spec.DefaultStackSize))
	writeBool(spec.AutomaticStackSize)
	writeU64(uint64(spec.Caps()))
	writeU64(uint64(spec.WordSize()))
	writeU64(uint64(spec.PtrSize()))
	writeBool(spec.IsBareMetal())
	writeBool(spec.IsFreestanding())
	writeBool(spec.UsesDwarfEH())
	return runtimeTargetKey(h.Sum(nil))
}

func isSharedFreestandingTarget(spec *target.Spec) bool {
	if spec == nil || spec.IsBareMetal() || spec.WasmProfile == "emscripten-memory64" || spec.Name == "emscripten-memory64" {
		return false
	}
	switch spec.GOOS + "/" + spec.GOARCH {
	case "darwin/arm64", "linux/amd64", "linux/arm64", "linux/386", "windows/amd64", "wasip1/wasm":
		return true
	}
	return spec.GOOS == runtime.GOOS && spec.GOARCH == runtime.GOARCH
}

func isSharedFullRuntimeTarget(spec *target.Spec) bool {
	if spec == nil {
		return false
	}
	return spec.GOOS+"/"+spec.GOARCH == "darwin/arm64" ||
		spec.GOOS+"/"+spec.GOARCH == "windows/amd64" ||
		(spec.GOOS == runtime.GOOS && spec.GOARCH == runtime.GOARCH)
}

type runtimeASTKey struct {
	target                  runtimeTargetKey
	freestanding, sanitizer bool
	goMinor                 int
	goVersion, goroot       string
	gcProfile, scheduler    string
}

func getSharedRuntimeAST(t *testing.T, cfg overlay.Config) *rtASTIndex {
	t.Helper()
	if cfg.Target == nil {
		t.Fatal("parseRuntimeOverlayAST: nil Target")
	}
	if !isSharedFreestandingTarget(cfg.Target) {
		idx, err := buildRuntimeOverlayAST(cfg)
		if err != nil {
			t.Fatalf("%v", err)
		}
		return idx
	}
	key := runtimeASTKey{
		target: makeRuntimeTargetKey(cfg.Target), freestanding: cfg.Freestanding,
		goMinor: cfg.GoMinor, goVersion: cfg.GoVersion, goroot: cfg.GOROOT,
		gcProfile: cfg.GCProfile, scheduler: cfg.Scheduler, sanitizer: cfg.Sanitizer,
	}
	idx, err := sharedRuntimeASTCache.get(key, func() (*rtASTIndex, error) {
		return buildRuntimeOverlayAST(cfg)
	})
	if err != nil {
		t.Fatalf("%v", err)
	}
	return idx
}

func buildRuntimeOverlayAST(cfg overlay.Config) (*rtASTIndex, error) {
	ps, err := overlay.Resolve("runtime", cfg)
	if err != nil {
		return nil, fmt.Errorf("overlay.Resolve(%s/%s fs=%v): %w", cfg.Target.GOOS, cfg.Target.GOARCH, cfg.Freestanding, err)
	}
	idx := &rtASTIndex{
		byName: make(map[string]*rtASTFunc), byLIR: make(map[string]*rtASTFunc),
		sources: make(map[string]string, len(ps.Sources)),
	}
	fset := token.NewFileSet()
	for _, sf := range ps.Sources {
		idx.sources[sf.Name] = string(sf.Src)
		f, perr := parser.ParseFile(fset, sf.Name, sf.Src, parser.ParseComments)
		if perr != nil {
			return nil, fmt.Errorf("parse %s: %w", sf.Name, perr)
		}
		fd := directive.ParseFile(fset, f, cfg.Target.GOOS, cfg.Target.GOARCH, directive.ScopeRuntime)
		if ds := fd.Diagnostics(); len(ds) != 0 {
			return nil, fmt.Errorf("directive errors in %s: %v", sf.Name, ds)
		}
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Name == nil || fn.Name.Name == "_" {
				continue
			}
			info := &rtASTFunc{name: fn.Name.Name, file: sf.Name, decl: fn}
			if fn.Recv != nil && len(fn.Recv.List) > 0 {
				info.name = recvTypeName(fn.Recv.List[0].Type) + "." + fn.Name.Name
				info.lirSym = formatMethodLIRSym(fn.Recv.List[0].Type, fn.Name.Name)
			} else {
				info.lirSym = "runtime." + fn.Name.Name
			}
			for _, d := range fd.ForNode(fn) {
				switch d.Kind {
				case directive.KindGoNoSplit:
					info.noSplit = true
				case directive.KindGoNoInline:
					info.noInline = true
				case directive.KindGoLinkname:
					if d.LinkTarget != "" && d.LinkOrigin == directive.LinkOriginGo {
						info.lirSym = d.LinkTarget
					}
				}
			}
			if fn.Doc != nil {
				for _, c := range fn.Doc.List {
					txt := strings.TrimSpace(c.Text)
					if i := strings.IndexAny(txt, " \t"); i >= 0 {
						txt = txt[:i]
					}
					if txt == "//go:nowritebarrier" || txt == "//go:nowritebarrierrec" {
						info.noWB = true
					}
				}
			}
			idx.all = append(idx.all, info)
			if fn.Body != nil {
				idx.byName[info.name] = info
				idx.byLIR[info.lirSym] = info
			}
		}
	}
	return idx, nil
}

// cloneFilteredFrozenCGU builds a fresh verified and frozen *lir.CGU copying
// everything from src except functions listed in skip, preserving strict
// post-freeze immutability on both src and the returned CGU. Fails loudly if
// src carries DWARF CGU.Debug or per-function DebugMeta that cannot be copied
// through FrozenCGU without silent degradation.
func cloneFilteredFrozenCGU(src *lir.CGU, skip map[string]bool) (*lir.CGU, error) {
	fc, err := src.VerifyForRead()
	if err != nil {
		return nil, err
	}
	if fc.HasDebug() {
		return nil, fmt.Errorf("cloneFilteredFrozenCGU: CGU %q carries DWARF Debug info which cannot be preserved through FrozenCGU", fc.ID())
	}
	for _, fn := range src.Funcs {
		if fn != nil && !skip[fn.Spec.Sym] && fn.DebugMeta != nil {
			return nil, fmt.Errorf("cloneFilteredFrozenCGU: function %s carries DebugMeta which cannot be preserved", fn.Spec.Sym)
		}
	}
	dst := lir.NewCGU(fc.ID(), fc.AddrSize())
	for ti := range fc.NumTypes() {
		pt := fc.Type(lir.TypeID(ti))
		switch pt.Kind() {
		case lir.PhysArray:
			dst.AddArrayType(pt.Elem().ID(), pt.ArrayLen())
		case lir.PhysVec:
			dst.AddVecType(pt.Elem().ID(), pt.ArrayLen())
		case lir.PhysStruct:
			nf := pt.NumFields()
			fields := make([]lir.TypeID, nf)
			var padFields []bool
			if pt.HasPaddingFields() {
				padFields = make([]bool, nf)
			}
			for fi := range nf {
				fields[fi] = pt.FieldID(fi)
				if padFields != nil {
					padFields[fi] = pt.IsPaddingField(fi)
				}
			}
			dst.AddStructTypeWithPadding(pt.Size(), pt.Align(), pt.IsPacked(), fields, padFields)
		default:
			dst.AddType(pt.Kind(), pt.Size(), pt.Align())
		}
	}
	for i := range fc.NumSrcFiles() {
		dst.InternSrcFile(fc.SrcFile(uint32(i + 1)))
	}
	for i := range fc.NumDebugTypes() {
		if dt, ok := fc.DebugType(lir.DebugTypeID(i + 1)); ok {
			dst.AddDebugType(dt)
		}
	}
	dst.Globals = make([]lir.Global, fc.NumGlobals())
	for i := range fc.NumGlobals() {
		dst.Globals[i] = fc.Global(i).Clone()
	}
	for _, ff := range fc.Funcs() {
		if skip[ff.Sym()] {
			continue
		}
		nf := dst.AddFunc(ff.SpecCopy())
		if ff.NumBlocks() == 0 {
			continue
		}
		nf.Reserve(ff.NumBlocks(), ff.NumValues(), 0)
		for range ff.NumBlocks() {
			nf.AddBlock()
		}
		valMap := make([]ssa.ValueID, ff.NumValues())
		for i := range valMap {
			valMap[i] = ssa.NoValue
		}
		for bid, sb := range ff.Blocks() {
			for vi := range sb.NumValues() {
				sv := sb.Value(vi)
				newID := nf.AddValue(bid, sv.Op(), sv.TypeID(), sv.AuxInt(), sv.AuxSym())
				valMap[sv.ID()] = newID
				nv := nf.Value(newID)
				if fl := sv.Flags(); fl != 0 {
					nv.SetFlags(fl)
				}
				if loc := sv.Loc(); loc != (lir.SrcLoc{}) {
					nv.SetLoc(loc)
				}
				if inl := sv.InlSite(); inl != 0 {
					nv.SetInlSite(inl)
				}
				if cs, ok := ff.CallSig(sv.ID()); ok {
					nf.SetCallSig(newID, cs)
				}
			}
		}
		for bid, sb := range ff.Blocks() {
			controls := make([]ssa.ValueID, sb.NumControls())
			for ci := range controls {
				controls[ci] = valMap[sb.Control(ci)]
			}
			succs := make([]ssa.BlockID, sb.NumSuccs())
			for si := range succs {
				succs[si] = sb.Succ(si)
			}
			var swCases []int64
			if nc := sb.NumSwitchCases(); nc > 0 {
				swCases = make([]int64, nc)
				for ci := range nc {
					swCases[ci] = sb.SwitchCase(ci)
				}
			}
			nf.SetBlock(bid, sb.Kind(), controls, succs, swCases...)
			if loc := sb.TermLoc(); loc != (lir.SrcLoc{}) {
				nf.Block(bid).SetTermLoc(loc)
			}
			if inl := sb.TermInlSite(); inl != 0 {
				nf.Block(bid).SetTermInlSite(inl)
			}
		}
		for bid, sb := range ff.Blocks() {
			db := nf.Block(bid)
			for vi := range sb.NumValues() {
				sv := sb.Value(vi)
				na := sv.NumArgs()
				if na == 0 {
					continue
				}
				args := make([]ssa.ValueID, na)
				if sv.Op() == lir.OpPhi {
					used := make([]bool, sb.NumPreds())
					for k := range db.NumPreds() {
						wantPred := db.Pred(k)
						for p := range sb.NumPreds() {
							if !used[p] && sb.Pred(p) == wantPred {
								used[p] = true
								args[k] = valMap[sv.ArgID(p)]
								break
							}
						}
					}
				} else {
					for ai := range na {
						args[ai] = valMap[sv.ArgID(ai)]
					}
				}
				nf.SetValueArgs(valMap[sv.ID()], args...)
			}
		}
	}
	if err := dst.VerifyAndFreeze(); err != nil {
		return nil, err
	}
	return dst, nil
}
