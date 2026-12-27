package overlay_test

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/runtime/overlay"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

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
// post-freeze immutability on both src and the returned CGU.
func cloneFilteredFrozenCGU(src *lir.CGU, skip map[string]bool) (*lir.CGU, error) {
	fc, err := src.VerifyForRead()
	if err != nil {
		return nil, err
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

// TestRuntimeFixtureCacheConcurrencyAndFreezeInvariants verifies onceCache
// deduplication, cross-key parallelism (with bounded timeout), panic recovery
// propagation to concurrent waiters, strict freeze invariants (including
// cloneFilteredFrozenCGU), and full compilation config key isolation.
func TestRuntimeFixtureCacheConcurrencyAndFreezeInvariants(t *testing.T) {
	t.Parallel()

	// 1. Identical key executes build exactly once across concurrent callers.
	var cache onceCache[string, int]
	var sameBuilds atomic.Int32
	var wg sync.WaitGroup
	wg.Add(8)
	for range 8 {
		go func() {
			defer wg.Done()
			v, err := cache.get("same", func() (int, error) {
				sameBuilds.Add(1)
				return 42, nil
			})
			if err != nil || v != 42 {
				t.Errorf("cache.get(same) = (%d, %v), want (42, nil)", v, err)
			}
		}()
	}
	wg.Wait()
	if got := sameBuilds.Load(); got != 1 {
		t.Fatalf("identical key built %d times, want 1", got)
	}
	if v, err, ok := cache.peek("same"); !ok || err != nil || v != 42 {
		t.Fatalf("cache.peek(same) = (%d, %v, %v), want (42, nil, true)", v, err, ok)
	}

	// 2. Distinct keys execute concurrently (bounded timeout prevents hang on regression).
	enteredA, enteredB := make(chan struct{}), make(chan struct{})
	const barrierTimeout = 5 * time.Second
	var pwg sync.WaitGroup
	pwg.Add(2)
	go func() {
		defer pwg.Done()
		_, _ = cache.get("keyA", func() (int, error) {
			close(enteredA)
			select {
			case <-enteredB:
			case <-time.After(barrierTimeout):
				t.Errorf("onceCache.get serialized distinct keys (keyA waited >%v for keyB)", barrierTimeout)
			}
			return 1, nil
		})
	}()
	go func() {
		defer pwg.Done()
		_, _ = cache.get("keyB", func() (int, error) {
			close(enteredB)
			select {
			case <-enteredA:
			case <-time.After(barrierTimeout):
				t.Errorf("onceCache.get serialized distinct keys (keyB waited >%v for keyA)", barrierTimeout)
			}
			return 2, nil
		})
	}()
	pwg.Wait()

	// 3. Panic inside build() is recovered and returned as an error to ALL
	// concurrent callers (never zero value with err == nil).
	var panicCache onceCache[string, *int]
	started := make(chan struct{})
	release := make(chan struct{})
	const panicWaiters = 4
	var panicWG sync.WaitGroup
	panicWG.Add(panicWaiters)
	var builderStarted atomic.Bool
	for range panicWaiters {
		go func() {
			defer panicWG.Done()
			v, err := panicCache.get("boom", func() (*int, error) {
				if builderStarted.CompareAndSwap(false, true) {
					close(started)
				}
				<-release
				panic("synthetic fixture build boom")
			})
			if v != nil {
				t.Errorf("expected nil value on panic, got %v", v)
			}
			if err == nil || !strings.Contains(err.Error(), "synthetic fixture build boom") {
				t.Errorf("expected recovered panic error, got %v", err)
			}
		}()
	}
	select {
	case <-started:
	case <-time.After(barrierTimeout):
		t.Fatal("panic recovery builder did not start in time")
	}
	close(release)
	panicWG.Wait()

	// 4. Cached GoIR/LIR fixtures and filtered CGU clones are strictly frozen.
	spec := hostTarget()
	if fe := getSharedRuntimeFrontend(t, spec, freestandingClosedO2Config()); !fe.goPkg.IsFrozen() {
		t.Fatal("cached frontend *goir.Package must be frozen")
	}
	kClosed, closedPipe, err := loadRuntimePipeline(spec, freestandingClosedO2Config())
	if err != nil || !closedPipe.cgu.IsFrozen() {
		t.Fatalf("closed pipeline invalid/unfrozen: err=%v", err)
	}
	filtered, ferr := cloneFilteredFrozenCGU(closedPipe.cgu, map[string]bool{"runtime.rtInitMainThread": true})
	if ferr != nil {
		t.Fatalf("cloneFilteredFrozenCGU: %v", ferr)
	}
	if !closedPipe.cgu.IsFrozen() || !filtered.IsFrozen() {
		t.Fatal("both source and filtered CGUs must remain frozen")
	}
	if filtered.Func("runtime.rtInitMainThread") != nil || closedPipe.cgu.Func("runtime.rtInitMainThread") == nil {
		t.Fatal("cloneFilteredFrozenCGU did not isolate skipped function without mutating source")
	}

	kOpen, openPipe, err := loadRuntimePipeline(spec, freestandingOpenWorldConfig(backend.OptO2))
	if err != nil || openPipe.coroPkg == nil || !openPipe.coroPkg.IsFrozen() || !openPipe.cgu.IsFrozen() {
		t.Fatalf("open-world pipeline invalid/unfrozen: err=%v", err)
	}

	// 5. Distinct compilation config knobs must produce distinct cache keys.
	baseFE, _, err := frontendKeyForConfig(spec, freestandingClosedO2Config())
	if err != nil {
		t.Fatalf("frontendKeyForConfig(base): %v", err)
	}
	sanCfg := freestandingClosedO2Config()
	sanCfg.sanitizer = true
	sanFE, _, _ := frontendKeyForConfig(spec, sanCfg)
	gcCfg := freestandingClosedO2Config()
	gcCfg.gcProfile = "compact"
	gcFE, _, _ := frontendKeyForConfig(spec, gcCfg)
	schedCfg := freestandingClosedO2Config()
	schedCfg.scheduler = "cooperative"
	schedFE, _, _ := frontendKeyForConfig(spec, schedCfg)
	minorCfg := freestandingClosedO2Config()
	minorCfg.goMinor = 26
	minorFE, _, _ := frontendKeyForConfig(spec, minorCfg)
	otherSpec := resolveSpec(t, "linux", "amd64")
	if otherSpec.GOOS == spec.GOOS && otherSpec.GOARCH == spec.GOARCH {
		otherSpec = resolveSpec(t, "darwin", "arm64")
	}
	otherFE, _, _ := frontendKeyForConfig(otherSpec, freestandingClosedO2Config())
	for name, other := range map[string]runtimeFrontendKey{
		"sanitizer": sanFE,
		"gcProfile": gcFE,
		"scheduler": schedFE,
		"goMinor":   minorFE,
		"target":    otherFE,
	} {
		if other == baseFE {
			t.Fatalf("frontend key failed to distinguish %s", name)
		}
	}

	kO0 := runtimePipelineKey{ipa: kOpen.ipa, optLevel: backend.OptO0, gcCapsProfile: gc.ProfilePrecise}
	kPreempt := runtimePipelineKey{
		ipa: runtimeIPAKey{
			frontend: kOpen.ipa.frontend, openWorld: kOpen.ipa.openWorld,
			includeDepSums: kOpen.ipa.includeDepSums, loopPreempt: true,
		},
		optLevel: backend.OptO2, gcCapsProfile: gc.ProfilePrecise,
	}
	kGC := runtimePipelineKey{ipa: kOpen.ipa, optLevel: backend.OptO2, gcCapsProfile: gc.ProfileLinear}
	if kClosed == kOpen || kO0 == kOpen || kPreempt == kOpen || kGC == kOpen {
		t.Fatal("distinct runtime compilation configs must map to distinct pipeline keys")
	}
}

// TestRuntimeTargetKeyCoversSpecFields uses reflection to verify that EVERY
// exported field of target.Spec either affects makeRuntimeTargetKey or is
// explicitly listed as a non-compilation hardware/flash/debug-only field.
func TestRuntimeTargetKeyCoversSpecFields(t *testing.T) {
	t.Parallel()

	// Hardware flashing, serial monitor, and external debugger fields do not
	// affect runtime compilation, GoIR/LIR lowering, or codegen.
	nonCompilationFields := map[string]bool{
		"Emulator":          true,
		"DebugServer":       true,
		"GDB":               true,
		"OpenOCDInterface":  true,
		"OpenOCDTransport":  true,
		"OpenOCDTarget":     true,
		"OpenOCDCommands":   true,
		"OpenOCDVerify":     true,
		"JLinkDevice":       true,
		"UF2FamilyID":       true,
		"FlashMethod":       true,
		"FlashCommand":      true,
		"Flash1200BpsReset": true,
		"Serial":            true,
		"SerialPort":        true,
		"MSDVolumeName":     true,
		"MSDFirmwareName":   true,
		"RP2040BootPatch":   true,
	}

	base := *resolveSpec(t, "linux", "amd64")
	baseKey := makeRuntimeTargetKey(&base)

	rt := reflect.TypeOf(target.Spec{})
	for i := range rt.NumField() {
		f := rt.Field(i)
		if !f.IsExported() {
			continue
		}
		if nonCompilationFields[f.Name] {
			continue
		}
		mut := base
		fv := reflect.ValueOf(&mut).Elem().Field(i)
		switch fv.Kind() {
		case reflect.String:
			fv.SetString(fv.String() + "_mutated")
		case reflect.Slice:
			if fv.Type().Elem().Kind() == reflect.String {
				cur := slices.Clone(fv.Interface().([]string))
				fv.Set(reflect.ValueOf(append(cur, "mutated_entry")))
			} else {
				t.Fatalf("unhandled slice field type on target.Spec.%s: %v", f.Name, fv.Type())
			}
		case reflect.Int64:
			fv.SetInt(fv.Int() + 4096)
		case reflect.Uint64:
			fv.SetUint(fv.Uint() + 65536)
		case reflect.Bool:
			fv.SetBool(!fv.Bool())
		default:
			t.Fatalf("unhandled exported field kind on target.Spec.%s: %v", f.Name, fv.Kind())
		}
		if makeRuntimeTargetKey(&mut) == baseKey {
			t.Errorf("makeRuntimeTargetKey did not change when target.Spec.%s was mutated (update makeRuntimeTargetKey or nonCompilationFields)", f.Name)
		}
	}

	// Derived capability difference (e.g. Finalize() setting CapDwarfEH / widths).
	unfinalized := &target.Spec{GOOS: "linux", GOARCH: "amd64"}
	finalized := &target.Spec{GOOS: "linux", GOARCH: "amd64"}
	finalized.Finalize()
	if makeRuntimeTargetKey(unfinalized) == makeRuntimeTargetKey(finalized) {
		t.Fatal("makeRuntimeTargetKey must distinguish derived Spec.Caps()/WordSize()/PtrSize()")
	}
}
