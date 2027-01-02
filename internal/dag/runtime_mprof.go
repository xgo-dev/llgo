package dag

import (
	"bytes"
	"compress/flate"
	"io"
	"os"
	"path/filepath"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/target"
)

var diskL2FullPkgMagic = [4]byte{'L', 'L', '2', 'P'}

func shouldPruneRuntimeMemProfile(cfg build.Config, spec *target.Spec, facts *ipa.ProgramFacts) bool {
	if cfg.Mode != build.ModeExe || spec == nil || spec.IsFreestanding() || facts == nil {
		return false
	}
	return !facts.UsesMemProfile()
}

func userOverlayTouchesDir(user map[string][]byte, dirs ...string) bool {
	if len(user) == 0 {
		return false
	}
	for k := range user {
		kDir := filepath.Clean(filepath.Dir(k))
		for _, dir := range dirs {
			if dir != "" && kDir == filepath.Clean(dir) {
				return true
			}
		}
	}
	return false
}

// computeRuntimeMemProfilePruned reports whether closed-world IPA proved memory
// profiling is unreachable for this executable build and no user -overlay
// overrides package "runtime". Package "runtime" is always compiled once in
// the frontend with full pprof_sampling.go into ONE shared L2 GoIR cache entry;
// when this returns true, midend/lowering prunes gcMProf* hooks/funcs/globals and
// elides the inline TLAB MemProfileRate guard without mutating the frozen L2 GoIR.
func computeRuntimeMemProfilePruned(cfg build.Config, spec *target.Spec, prep *preparedBuild) bool {
	if prep == nil || !shouldPruneRuntimeMemProfile(cfg, spec, prep.facts) {
		return false
	}
	origRTNode := prep.nodeByPkg["runtime"]
	if origRTNode == nil {
		// Freestanding synthetic runtime units (pprof_mprof_stub.go) always
		// disable MemProfile sampling.
		return true
	}
	if prep.goTC == nil || prep.goTC.GOROOT == "" {
		return false
	}
	rtOverlayDir := filepath.Clean(filepath.Join(prep.goTC.GOROOT, "src", "runtime"))
	userOv := prep.userOverlay
	if userOv == nil {
		userOv = cfg.Overlay
	}
	return !userOverlayTouchesDir(userOv, rtOverlayDir, origRTNode.Dir)
}

// encodeDiskL2FullPkg serializes a frozen frontend *goir.Package for on-disk L2
// caching when not already present in dc. Used for package "runtime" so
// alternating builds with different midend/lowering configs (such as plain vs pprof)
// share ONE single frontend compilation and load the frozen GoIR
// directly from disk without reparsing or re-typechecking runtime.
func encodeDiskL2FullPkg(dc *DiskCache, l2Key [32]byte, pkg *goir.Package) []byte {
	if dc == nil || pkg == nil {
		return nil
	}
	key := deriveDiskKey("llgo-disk-l2pkg-v1", l2Key)
	if dc.Has(key) {
		return nil
	}
	raw, err := goir.EncodePackage(pkg)
	if err != nil || len(raw) == 0 {
		return nil
	}
	return raw
}

func saveDiskL2FullPkgBytes(dc *DiskCache, l2Key [32]byte, raw []byte) bool {
	if dc == nil || len(raw) == 0 {
		return false
	}
	key := deriveDiskKey("llgo-disk-l2pkg-v1", l2Key)
	if dc.Has(key) {
		return true
	}
	var buf bytes.Buffer
	buf.Grow(len(diskL2FullPkgMagic) + len(raw)/3)
	buf.Write(diskL2FullPkgMagic[:])
	zw, err := flate.NewWriter(&buf, flate.DefaultCompression)
	if err != nil {
		return false
	}
	if _, err := zw.Write(raw); err != nil {
		_ = zw.Close()
		return false
	}
	if err := zw.Close(); err != nil {
		return false
	}
	_, err = dc.PutBytes(key, buf.Bytes())
	return err == nil
}

func loadDiskL2FullPkg(dc *DiskCache, l2Key [32]byte) (*goir.Package, bool) {
	if dc == nil {
		return nil, false
	}
	ref, hit, err := dc.Get(deriveDiskKey("llgo-disk-l2pkg-v1", l2Key))
	if err != nil || !hit {
		return nil, false
	}
	data, err := os.ReadFile(ref.Path)
	if err != nil || len(data) <= len(diskL2FullPkgMagic) || !bytes.HasPrefix(data, diskL2FullPkgMagic[:]) {
		return nil, false
	}
	zr := flate.NewReader(bytes.NewReader(data[len(diskL2FullPkgMagic):]))
	raw, err := io.ReadAll(zr)
	_ = zr.Close()
	if err != nil || len(raw) == 0 {
		return nil, false
	}
	pkg, err := goir.DecodePackage(raw)
	if err != nil {
		return nil, false
	}
	return pkg, true
}
