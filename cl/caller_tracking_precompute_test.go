/*
 * Copyright (c) 2026 The XGo Authors (xgo.dev). All rights reserved.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package cl

import (
	"go/types"
	"reflect"
	"sync"
	"testing"

	gossa "golang.org/x/tools/go/ssa"
)

func TestMemProfileConsumerIgnoresUnusedTestdeps(t *testing.T) {
	pprof := types.NewPackage("runtime/pprof", "pprof")
	testdeps := types.NewPackage("testing/internal/testdeps", "testdeps")
	testdeps.SetImports([]*types.Package{pprof})
	pkgs := []*gossa.Package{{Pkg: pprof}, {Pkg: testdeps}}
	if got := MemProfileConsumer(pkgs, true); got != "" {
		t.Fatalf("unused testdeps enabled profiling: %s", got)
	}
	if got := MemProfileConsumer(pkgs, false); got != "runtime/pprof" {
		t.Fatalf("requested test profile consumer = %q", got)
	}

	user := types.NewPackage("example.com/user", "user")
	user.SetImports([]*types.Package{pprof})
	pkgs = append(pkgs, &gossa.Package{Pkg: user})
	if got := MemProfileConsumer(pkgs, true); got != "runtime/pprof" {
		t.Fatalf("explicit pprof import consumer = %q", got)
	}
}

func TestMemProfileConsumerDistinguishesCPUAndHeapUse(t *testing.T) {
	for _, tc := range []struct {
		name   string
		source string
		want   bool
	}{
		{name: "rate only", source: `package root
import "runtime"
func Use() int { runtime.MemProfileRate = 4096; return runtime.MemProfileRate }
`},
		{name: "CPU only", source: `package root
import (
	"io"
	"runtime/pprof"
)
func Use() { _ = pprof.StartCPUProfile(io.Discard); pprof.StopCPUProfile() }
`},
		{name: "blank pprof import", source: `package root
import _ "runtime/pprof"
func Use() {}
`, want: true},
		{name: "heap lookup", source: `package root
import "runtime/pprof"
func Use() { _ = pprof.Lookup("heap") }
`, want: true},
		{name: "indirect heap lookup", source: `package root
import "runtime/pprof"
func Use() func(string) *pprof.Profile { return pprof.Lookup }
`, want: true},
		{name: "heap writer", source: `package root
import (
	"io"
	"runtime/pprof"
)
func Use() { _ = pprof.WriteHeapProfile(io.Discard) }
`, want: true},
		{name: "runtime reader", source: `package root
import "runtime"
func Use() { runtime.MemProfile(nil, false) }
`, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, root := buildCallerFrameSSAProgram(t,
				"example.com/dep", "package dep\nfunc Dummy() {}",
				"example.com/root", tc.source)
			if got := MemProfileConsumer([]*gossa.Package{root}, false) != ""; got != tc.want {
				t.Errorf("MemProfileConsumer = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestCallerTrackingPrecomputeSupportsConcurrentReads(t *testing.T) {
	var nilTracking *CallerTracking
	nilTracking.Precompute(nil)
	dep, root := buildCallerFrameSSAProgram(t,
		"example.com/dep", `package dep
import "runtime"
func Where() { runtime.Caller(0) }
func Recovering() any { return recover() }
func Inspect() { recover(); runtime.Caller(0) }
func Owner() { defer Inspect(); Leaf() }
func Leaf() {}
func Plain() {}
`,
		"example.com/root", `package root
import "example.com/dep"
func Logs() { dep.Where() }
func CrossOwner() { defer dep.Inspect(); CrossLeaf() }
func CrossLeaf() {}
`)
	lazyCrossPackageSites := recoverPanicSiteFuncSet(NewCallerTracking(), root)
	if !lazyCrossPackageSites[root.Func("CrossOwner")] || !lazyCrossPackageSites[root.Func("CrossLeaf")] {
		t.Fatal("lazy analysis lost the subtree below a cross-package recovering defer")
	}
	tracking := NewCallerTracking()
	tracking.Precompute([]*gossa.Package{dep, root})
	if !runtimeCallerBaseSet(tracking, dep)[dep.Func("Where")] {
		t.Fatal("precomputed base set lost runtime caller function")
	}
	if !runtimeCallerFuncSet(tracking, root)[root.Func("Logs")] {
		t.Fatal("precomputed extended set lost cross-package caller")
	}
	panicSites := recoverPanicSiteFuncSet(tracking, dep)
	if !panicSites[dep.Func("Owner")] || !panicSites[dep.Func("Leaf")] {
		t.Fatal("precomputed recover panic-site set lost synchronous callees")
	}
	if panicSites[dep.Func("Where")] {
		t.Fatal("ordinary caller-tracked function entered recover panic-site set")
	}
	rootPanicSites := recoverPanicSiteFuncSet(tracking, root)
	if !rootPanicSites[root.Func("CrossOwner")] || !rootPanicSites[root.Func("CrossLeaf")] {
		t.Fatal("precomputed analysis lost the subtree below a cross-package recovering defer")
	}
	recovering := dep.Func("Recovering")
	plain := dep.Func("Plain")
	if needs, ok := tracking.recover.scopes[recovering]; !ok || !needs {
		t.Fatal("precompute did not cache the dependency's recover scope")
	}
	if needs, ok := tracking.recover.scopes[plain]; !ok || needs {
		t.Fatal("precompute did not cache the dependency's plain function")
	}

	var wg sync.WaitGroup
	for range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if !runtimeCallerBaseSet(tracking, dep)[dep.Func("Where")] ||
				!runtimeCallerFuncSet(tracking, root)[root.Func("Logs")] ||
				!recoverPanicSiteFuncSet(tracking, dep)[dep.Func("Leaf")] ||
				!recoverPanicSiteFuncSet(tracking, root)[root.Func("CrossLeaf")] ||
				!tracking.recover.needsRecoverScope(recovering) ||
				tracking.recover.needsRecoverScope(plain) {
				t.Error("concurrent read lost precomputed caller tracking data")
			}
		}()
	}
	wg.Wait()
}

func TestCallerTrackingPrecomputeMatchesLazyAnalysis(t *testing.T) {
	dep, root := buildCallerFrameSSAProgram(t,
		"example.com/dep", `package dep
import "runtime"
func Where() { runtime.Caller(0) }
func Quiet() {}
`,
		"example.com/root", `package root
import "example.com/dep"
func Logs() { dep.Where() }
func Plain() { dep.Quiet() }
`)
	pkgs := []*gossa.Package{root, dep}
	lazy := NewCallerTracking()
	for _, pkg := range pkgs {
		runtimeCallerBaseSet(lazy, pkg)
	}
	for _, pkg := range pkgs {
		runtimeCallerFuncSet(lazy, pkg)
	}
	precomputed := NewCallerTracking()
	precomputed.Precompute(pkgs)
	for _, pkg := range pkgs {
		if got, want := precomputed.base[pkg], lazy.base[pkg]; !reflect.DeepEqual(got, want) {
			t.Fatalf("precomputed base set for %s differs from lazy set", pkg.Pkg.Path())
		}
		if got, want := precomputed.extended[pkg], lazy.extended[pkg]; !reflect.DeepEqual(got, want) {
			t.Fatalf("precomputed extended set for %s differs from lazy set", pkg.Pkg.Path())
		}
	}
}

func TestCallerTrackingPrecomputePinsCrossPackageMemoryProfileAllocations(t *testing.T) {
	dep, root := buildCallerFrameSSAProgram(t,
		"example.com/dep", `package dep
func Alloc() *[64]byte { return new([64]byte) }
func Plain() int { return 1 }
`,
		"example.com/root", `package root
import (
	"example.com/dep"
	"runtime"
)
func UseAlloc() *[64]byte { return dep.Alloc() }
func Plain() int { return dep.Plain() }
func Invoke(x interface{ Value() int }) int { return x.Value() }
func WrapInvoke(x interface{ Value() int }) int { return Invoke(x) }
func InvokeFunc(f func() int) int { return f() }
func Report(records []runtime.MemProfileRecord) { runtime.MemProfile(records, false) }
`)
	for _, tc := range []struct {
		name       string
		precompute bool
		configured bool
		enabled    bool
	}{
		{"precomputed", true, true, true},
		{"lazy", false, true, true},
		{"detected in another package", false, false, true},
		{"disabled", false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tracking := NewCallerTracking()
			if tc.configured {
				tracking.SetMemoryProfileAttribution(tc.enabled)
			}
			if tc.precompute {
				tracking.Precompute([]*gossa.Package{dep, root})
			}
			depFrames := runtimeCallerFuncSet(tracking, dep)
			rootFrames := runtimeCallerFuncSet(tracking, root)
			if depFrames[dep.Func("Alloc")] != tc.enabled || rootFrames[root.Func("UseAlloc")] != tc.enabled {
				t.Fatal("incorrect allocation frame retention across packages")
			}
			for _, name := range []string{"Plain", "Invoke", "WrapInvoke", "InvokeFunc"} {
				if rootFrames[root.Func(name)] {
					t.Errorf("unrelated frame %s was pinned", name)
				}
			}
		})
	}
}

func TestMemoryProfileConvertMayAllocate(t *testing.T) {
	stringType := types.Typ[types.String]
	bytesType := types.NewSlice(types.Typ[types.Byte])
	runesType := types.NewSlice(types.Typ[types.Rune])
	intsType := types.NewSlice(types.Typ[types.Int])
	for _, tc := range []struct {
		from, to types.Type
		want     bool
	}{
		{types.Typ[types.Int], stringType, true},
		{bytesType, stringType, true},
		{runesType, stringType, true},
		{intsType, stringType, false},
		{stringType, bytesType, true},
		{stringType, runesType, true},
		{stringType, intsType, false},
		{stringType, stringType, false},
		{types.Typ[types.Float32], stringType, false},
		{types.Typ[types.Int], types.Typ[types.Int64], false},
	} {
		if got := memoryProfileConvertMayAllocate(tc.from, tc.to); got != tc.want {
			t.Errorf("%v to %v may allocate = %t, want %t", tc.from, tc.to, got, tc.want)
		}
	}
}

func TestMemoryProfileAttributionRejectsLateConfiguration(t *testing.T) {
	var unused *CallerTracking
	unused.SetMemoryProfileAttribution(true)
	tracking := NewCallerTracking()
	tracking.Precompute(nil)
	defer func() {
		if recover() == nil {
			t.Fatal("configuring memory profiling after caller tracking was accepted")
		}
	}()
	tracking.SetMemoryProfileAttribution(true)
}

func TestCallerTrackingPrecomputeRejectsLatePackages(t *testing.T) {
	dep, root := buildCallerFrameSSAProgram(t,
		"example.com/dep", `package dep
func Where() {}
`,
		"example.com/root", `package root
import "example.com/dep"
func Logs() { dep.Where() }
`)
	tests := []struct {
		name   string
		lookup func(*CallerTracking, *gossa.Package)
	}{
		{name: "base", lookup: func(c *CallerTracking, pkg *gossa.Package) {
			runtimeCallerBaseSet(c, pkg)
		}},
		{name: "extended", lookup: func(c *CallerTracking, pkg *gossa.Package) {
			runtimeCallerFuncSet(c, pkg)
		}},
		{name: "recover-panic-sites", lookup: func(c *CallerTracking, pkg *gossa.Package) {
			recoverPanicSiteFuncSet(c, pkg)
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			tracking := NewCallerTracking()
			tracking.Precompute([]*gossa.Package{dep})
			defer func() {
				if recover() == nil {
					t.Fatal("late caller-tracking lookup did not panic")
				}
			}()
			test.lookup(tracking, root)
		})
	}
}
