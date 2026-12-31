package runtime

import "sort"

type altPkgMode uint8

const (
	altPkgReplace altPkgMode = iota + 1
	altPkgAdditive
)

type altPkgSpec struct {
	mode    altPkgMode
	goarchs map[string]struct{}
}

func (s altPkgSpec) enabledFor(goarch string) bool {
	return len(s.goarchs) == 0 || hasGoarch(s.goarchs, goarch)
}

func hasGoarch(goarchs map[string]struct{}, goarch string) bool {
	if goarchs == nil {
		return false
	}
	_, ok := goarchs[goarch]
	return ok
}

func SkipToBuild(pkgPath string) bool {
	if _, ok := altPkgs[pkgPath]; ok {
		return false
	}
	return pkgPath == "unsafe"
}

func HasAltPkg(path string) (b bool) {
	_, b = altPkgs[path]
	return
}

func HasAltPkgForGOARCH(path, goarch string) bool {
	spec, ok := altPkgs[path]
	return ok && spec.enabledFor(goarch)
}

func HasAdditiveAltPkg(path string) bool {
	return altPkgs[path].mode == altPkgAdditive
}

func HasAdditiveAltPkgForGOARCH(path, goarch string) bool {
	spec, ok := altPkgs[path]
	return ok && spec.mode == altPkgAdditive && spec.enabledFor(goarch)
}

var altPkgs = map[string]altPkgSpec{
	"internal/abi":         {mode: altPkgReplace},
	"internal/reflectlite": {mode: altPkgReplace},
	"reflect":              {mode: altPkgReplace},
	"runtime":              {mode: altPkgReplace},
	"syscall/js":           {mode: altPkgReplace},
}

func HasSourcePatchPkg(path string) bool {
	_, ok := sourcePatchPkgs[path]
	return ok
}

func SourcePatchPkgPaths() []string {
	paths := make([]string, 0, len(sourcePatchPkgs))
	for path := range sourcePatchPkgs {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	return paths
}

func SourcePatchReplacesAsmForGOARCH(path, goarch string) bool {
	goarchs, ok := sourcePatchAsmPkgs[path]
	return ok && (hasGoarch(goarchs, "*") || hasGoarch(goarchs, goarch))
}

// SourcePatchReplacesAsm checks the policy for an active source patch.
func SourcePatchReplacesAsm(path, goarch string, tags []string) bool {
	switch path {
	case "internal/bytealg", "internal/chacha8rand",
		"runtime/internal/syscall", "internal/runtime/syscall", "internal/runtime/syscall/linux":
		for _, tag := range tags {
			if tag == "baremetal" {
				return true
			}
		}
		return false
	default:
		return SourcePatchReplacesAsmForGOARCH(path, goarch)
	}
}

var sourcePatchPkgs = map[string]struct{}{
	"crypto/internal/boring/sig":           {},
	"crypto/internal/entropy/v1.0.0":       {},
	"crypto/des":                           {},
	"compress/flate":                       {},
	"crypto/internal/fips140/aes":          {},
	"crypto/internal/fips140/edwards25519": {},
	"crypto/internal/constanttime":         {},
	"crypto/internal/sysrand":              {},
	"crypto/sha256":                        {},
	"encoding/json":                        {},
	"encoding/json/v2":                     {},
	"fmt":                                  {},
	"go/build":                             {},
	"go/importer":                          {},
	"internal/bytealg":                     {},
	"internal/chacha8rand":                 {},
	"internal/cpu":                         {},
	"internal/poll":                        {},
	"internal/runtime/atomic":              {},
	"internal/runtime/gc/scan":             {},
	"internal/runtime/maps":                {},
	"internal/runtime/sys":                 {},
	"internal/runtime/syscall":             {},
	"internal/runtime/syscall/linux":       {},
	"internal/runtime/syscall/windows":     {},
	"internal/strconv":                     {},
	"internal/sync":                        {},
	"iter":                                 {},
	"math/big":                             {},
	"math/bits":                            {},
	"net":                                  {},
	"net/http":                             {},
	"os":                                   {},
	"reflect":                              {},
	"runtime":                              {},
	"runtime/internal/atomic":              {},
	"runtime/internal/syscall":             {},
	"runtime/metrics":                      {},
	"simd":                                 {},
	"simd/internal/bridge":                 {},
	"strconv":                              {},
	"sync":                                 {},
	"sync/atomic":                          {},
	"syscall":                              {},
	"syscall/js":                           {},
	"unique":                               {},
}

var sourcePatchAsmPkgs = map[string]map[string]struct{}{
	"crypto/internal/boring/sig":     {"*": {}},
	"crypto/internal/fips140/aes":    {"amd64": {}, "386": {}, "arm64": {}, "arm": {}, "ppc64": {}, "ppc64le": {}, "riscv64": {}},
	"internal/bytealg":               {"arm": {}},
	"internal/chacha8rand":           {"arm": {}},
	"internal/runtime/atomic":        {"arm": {}},
	"internal/runtime/syscall/linux": {"arm": {}},
	"runtime/internal/atomic":        {"arm": {}},
	"sync/atomic":                    {"*": {}},
	"syscall":                        {"*": {}},
}
