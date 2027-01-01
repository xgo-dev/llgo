package reduce

import (
	"crypto/sha256"
	"encoding/json"
	"maps"
	"slices"

	"github.com/xgo-dev/llgo/internal/goir"
)

// GoIRMetrics summarizes package-level counts for an "llvm" codegen action.
type GoIRMetrics struct {
	DefinedFuncs int
	TotalFuncs   int
	Globals      int
	Bodies       int
	GoIRBytes    int64
}

// ComputeGoIRMetrics computes summary metrics for a frozen GoIR package and
// manifest body map.
func ComputeGoIRMetrics(pkg *goir.Package, goirBytes []byte, bodies map[string]string) GoIRMetrics {
	var m GoIRMetrics
	if pkg == nil {
		return m
	}
	m.TotalFuncs = pkg.NumFuncs()
	for i := range pkg.NumFuncs() {
		if pkg.FuncAt(i).IsDefined() {
			m.DefinedFuncs++
		}
	}
	m.Globals = pkg.NumGlobals()
	m.GoIRBytes = int64(len(goirBytes))
	emptyID := emptyBlobDigest()
	for _, id := range bodies {
		if id != "" && id != emptyID {
			m.Bodies++
		}
	}
	return m
}

func emptyBlobDigest() string {
	sum := sha256.Sum256(nil)
	const hexChars = "0123456789abcdef"
	var out [64]byte
	for i, b := range sum {
		out[i*2] = hexChars[b>>4]
		out[i*2+1] = hexChars[b&0x0f]
	}
	return string(out[:])
}

type goirReducer struct {
	stage        *stageDir
	tracker      *evalTracker
	curManifest  Manifest
	curPkg       *goir.Package
	curGoIRBytes []byte
}

func (r *goirReducer) testState(m Manifest, goirBytes []byte) (bool, Manifest, error) {
	if goirBytes != nil {
		id, err := r.stage.writeBlob(goirBytes)
		if err != nil {
			return false, m, err
		}
		m.GoIR = id
	}
	rawM, err := json.Marshal(m)
	if err != nil {
		return false, m, err
	}
	key := sha256.Sum256(rawM)
	ok, err := r.tracker.eval(key, func() (string, error) {
		return r.stage.stageManifest(m)
	})
	return ok, m, err
}

func (r *goirReducer) testPruned(basePkg *goir.Package, opts goir.PruneOptions) (bool, *goir.Package, []byte, Manifest, error) {
	pruned, err := basePkg.ClonePruned(opts)
	if err != nil {
		// Invalid IR after pruning is simply not an interesting candidate.
		return false, nil, nil, Manifest{}, nil
	}
	raw, err := goir.EncodePackage(pruned)
	if err != nil {
		return false, nil, nil, Manifest{}, nil
	}
	ok, m, terr := r.testState(r.curManifest, raw)
	if !ok || terr != nil {
		return false, nil, nil, Manifest{}, terr
	}
	return true, pruned, raw, m, nil
}

// reduceGoIR runs coarse-to-fine delta debugging over an "llvm" codegen action:
//  1. Drop unneeded defined functions completely from GoIR.
//  2. Hollow surviving helper functions to bodyless declarations.
//  3. Drop unneeded globals from GoIR.
//  4. Drop or empty unneeded imported Bodies blobs in the manifest.
func (r *goirReducer) reduceGoIR() error {
	// Pass 1: Drop defined functions completely via ddmin.
	if err := r.reduceDefinedFuncs(false); err != nil {
		return err
	}
	// Pass 2: Hollow surviving defined function bodies to declarations.
	if err := r.reduceDefinedFuncs(true); err != nil {
		return err
	}
	// Pass 3: Drop unneeded globals.
	if err := r.reduceGlobals(); err != nil {
		return err
	}
	// Pass 4: Drop or zero out unneeded imported Bodies blobs.
	return r.reduceBodies()
}

func (r *goirReducer) reduceDefinedFuncs(hollowOnly bool) error {
	var syms []string
	for i := range r.curPkg.NumFuncs() {
		fn := r.curPkg.FuncAt(i)
		if fn.IsDefined() {
			syms = append(syms, fn.Sym())
		}
	}
	if len(syms) == 0 {
		return nil
	}
	before := len(syms)
	basePkg := r.curPkg
	kept, err := DDMin(syms, 0, func(subset []string) (bool, error) {
		keepSet := make(map[string]bool, len(subset))
		for _, s := range subset {
			keepSet[s] = true
		}
		dropSet := make(map[string]bool, len(syms)-len(subset))
		for _, s := range syms {
			if !keepSet[s] {
				dropSet[s] = true
			}
		}
		if len(dropSet) == 0 {
			return true, nil
		}
		var opts goir.PruneOptions
		if hollowOnly {
			opts.DropFuncBodies = dropSet
		} else {
			opts.DropFuncs = dropSet
		}
		ok, pruned, raw, m, terr := r.testPruned(basePkg, opts)
		if ok {
			r.curPkg = pruned
			r.curGoIRBytes = raw
			r.curManifest = m
		}
		return ok, terr
	})
	if len(kept) < before {
		verb := "dropped"
		if hollowOnly {
			verb = "hollowed"
		}
		r.tracker.logf("reduce: goir funcs %s: defined %d -> %d\n", verb, before, len(kept))
	}
	return err
}

func (r *goirReducer) reduceGlobals() error {
	n := r.curPkg.NumGlobals()
	if n == 0 {
		return nil
	}
	syms := make([]string, 0, n)
	seen := make(map[string]bool, n)
	for i := range n {
		sym := r.curPkg.Global(i).Sym
		if sym != "" && !seen[sym] {
			seen[sym] = true
			syms = append(syms, sym)
		}
	}
	if len(syms) == 0 {
		return nil
	}
	before := len(syms)
	basePkg := r.curPkg
	kept, err := DDMin(syms, 0, func(subset []string) (bool, error) {
		keepSet := make(map[string]bool, len(subset))
		for _, s := range subset {
			keepSet[s] = true
		}
		dropSet := make(map[string]bool, len(syms)-len(subset))
		for _, s := range syms {
			if !keepSet[s] {
				dropSet[s] = true
			}
		}
		if len(dropSet) == 0 {
			return true, nil
		}
		ok, pruned, raw, m, terr := r.testPruned(basePkg, goir.PruneOptions{DropGlobals: dropSet})
		if ok {
			r.curPkg = pruned
			r.curGoIRBytes = raw
			r.curManifest = m
		}
		return ok, terr
	})
	if len(kept) < before {
		r.tracker.logf("reduce: goir globals %d -> %d\n", before, len(kept))
	}
	return err
}

func (r *goirReducer) reduceBodies() error {
	if len(r.curManifest.Bodies) == 0 {
		return nil
	}
	// Step 4a: Delete unqueried body map entries completely via ddmin.
	keys := slices.Sorted(maps.Keys(r.curManifest.Bodies))
	origBodies := maps.Clone(r.curManifest.Bodies)
	before := len(keys)
	kept, err := DDMin(keys, 0, func(subset []string) (bool, error) {
		cand := r.curManifest
		if len(subset) == 0 {
			cand.Bodies = nil
		} else {
			b := make(map[string]string, len(subset))
			for _, k := range subset {
				b[k] = origBodies[k]
			}
			cand.Bodies = b
		}
		ok, m, terr := r.testState(cand, nil)
		if ok {
			r.curManifest = m
		}
		return ok, terr
	})
	if len(kept) < before {
		r.tracker.logf("reduce: llvm body entries %d -> %d\n", before, len(kept))
	}
	if err != nil {
		return err
	}

	// Step 4b: For any remaining queried bodies, try replacing their blob with
	// a 0-byte artifact (supported by dag.Replay as an unavailable body).
	if len(r.curManifest.Bodies) == 0 {
		return nil
	}
	emptyID, err := r.stage.writeBlob(nil)
	if err != nil {
		return err
	}
	var nonEmpty []string
	for _, k := range slices.Sorted(maps.Keys(r.curManifest.Bodies)) {
		if r.curManifest.Bodies[k] != emptyID {
			nonEmpty = append(nonEmpty, k)
		}
	}
	if len(nonEmpty) == 0 {
		return nil
	}
	origRemaining := maps.Clone(r.curManifest.Bodies)
	keptNonEmpty, err := DDMin(nonEmpty, 0, func(subset []string) (bool, error) {
		keepFull := make(map[string]bool, len(subset))
		for _, k := range subset {
			keepFull[k] = true
		}
		cand := r.curManifest
		b := make(map[string]string, len(origRemaining))
		for k, id := range origRemaining {
			if keepFull[k] {
				b[k] = id
			} else {
				b[k] = emptyID
			}
		}
		cand.Bodies = b
		ok, m, terr := r.testState(cand, nil)
		if ok {
			r.curManifest = m
		}
		return ok, terr
	})
	if len(keptNonEmpty) < len(nonEmpty) {
		r.tracker.logf("reduce: llvm non-empty bodies %d -> %d\n", len(nonEmpty), len(keptNonEmpty))
	}
	return err
}
