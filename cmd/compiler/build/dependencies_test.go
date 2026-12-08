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

package build

import (
	"reflect"
	"testing"

	"github.com/xgo-dev/llgo/cmd/compiler/llvmgen"
	"github.com/xgo-dev/llgo/cmd/compiler/packages"
)

func TestEffectiveDependenciesIncludesAlternateImports(t *testing.T) {
	base := &packages.Package{ID: "base"}
	shared := &packages.Package{ID: "shared"}
	altOnly := &packages.Package{ID: "alt-only"}
	alt := &packages.Package{
		ID:      "alt",
		Imports: map[string]*packages.Package{"shared": shared, "alt-only": altOnly},
	}
	pkg := &aPackage{
		Package: &packages.Package{ID: "pkg", Imports: map[string]*packages.Package{"base": base, "shared": shared}},
		AltPkg:  &packages.Cached{Package: alt},
	}
	deps := effectiveDependencies(pkg)
	got := make([]string, len(deps))
	for i, dep := range deps {
		got[i] = dep.ID
	}
	if want := []string{"alt-only", "base", "shared"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("effectiveDependencies = %v, want %v", got, want)
	}
}

func TestEffectiveDependenciesHandlesNilPackage(t *testing.T) {
	if deps := effectiveDependencies(nil); deps != nil {
		t.Fatalf("effectiveDependencies(nil) = %v, want nil", deps)
	}
}

func TestLinkedPackageClosureUsesOnlyRootAndEffectiveDependencies(t *testing.T) {
	root := &packages.Package{ID: "root", ExportFile: "root.a"}
	base := &packages.Package{ID: "base", ExportFile: "base.a"}
	altOnly := &packages.Package{ID: "alt-only", ExportFile: "alt.a"}
	unrelated := &packages.Package{ID: "unrelated", ExportFile: "unrelated.a"}
	runtimePkg := &packages.Package{ID: "runtime", PkgPath: llvmgen.PkgRuntime, ExportFile: "runtime.a"}
	// An alternate package prepared only for another initial must not pull its
	// imports (or their runtime requirements and link arguments) into this link.
	unrelated.PkgPath = "github.com/xgo-dev/llgo/runtime/internal/lib/fmt"
	unrelatedDep := &packages.Package{ID: "fmt-dependency", ExportFile: "fmt-dependency.a"}
	unrelated.Imports = map[string]*packages.Package{unrelatedDep.ID: unrelatedDep}
	root.Imports = map[string]*packages.Package{"base": base}

	wrapped := func(pkg *packages.Package) *aPackage { return &aPackage{Package: pkg} }
	rootPkg := wrapped(root)
	formatRuntime := &packages.Package{ID: "formatter", ExportFile: "formatter.a"}
	rootPkg.formatRuntime = formatRuntime
	rootPkg.AltPkg = &packages.Cached{Package: &packages.Package{
		ID: "alt-root", Imports: map[string]*packages.Package{"alt-only": altOnly},
	}}
	basePkg, altPkg := wrapped(base), wrapped(altOnly)
	unrelatedPkg, runtimeWrapped := wrapped(unrelated), wrapped(runtimePkg)
	runtimeWrapped.ArchiveFile = "runtime.a"
	unrelatedDepPkg := wrapped(unrelatedDep)
	ctx := &context{
		pkgs: map[*packages.Package]Package{
			root: rootPkg, base: basePkg, altOnly: altPkg, unrelated: unrelatedPkg, runtimePkg: runtimeWrapped,
			unrelatedDep: unrelatedDepPkg, formatRuntime: wrapped(formatRuntime),
		},
		pkgByID: map[string]Package{
			"root": rootPkg, "base": basePkg, "alt-only": altPkg, "unrelated": unrelatedPkg, "runtime": runtimeWrapped,
			unrelatedDep.ID: unrelatedDepPkg,
		},
	}
	gotPkgs := linkedPackageClosure(ctx, root, []*aPackage{rootPkg, basePkg, altPkg, unrelatedPkg, runtimeWrapped, unrelatedDepPkg})
	got := make([]string, len(gotPkgs))
	for i, pkg := range gotPkgs {
		got[i] = pkg.ID
	}
	if want := []string{"alt-only", "base", "formatter", "root", "runtime"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("linkedPackageClosure = %v, want %v", got, want)
	}
}

func TestLinkedPackageClosureSkipsUnbuiltRuntime(t *testing.T) {
	root := &packages.Package{ID: "root", PkgPath: "root", ExportFile: "root.a"}
	runtimePkg := &packages.Package{ID: llvmgen.PkgRuntime, PkgPath: llvmgen.PkgRuntime, ExportFile: "go-runtime.a"}
	rootBuilt := &aPackage{Package: root, ArchiveFile: "root.a"}
	runtimeLoaded := &aPackage{Package: runtimePkg}
	ctx := &context{pkgs: map[*packages.Package]Package{root: rootBuilt, runtimePkg: runtimeLoaded}}
	got := linkedPackageClosure(ctx, root, []Package{rootBuilt, runtimeLoaded})
	if len(got) != 1 || got[0] != rootBuilt {
		t.Fatalf("C-only link includes unbuilt runtime: %v", got)
	}
}

func TestEmscriptenSchedulerRuntimeFreeLinkPackages(t *testing.T) {
	root := &packages.Package{ID: "root", PkgPath: "root", ExportFile: "root.a"}
	dep := &packages.Package{ID: "dep", PkgPath: "dep", ExportFile: "dep.a"}
	runtimePkg := &packages.Package{ID: llvmgen.PkgRuntime, PkgPath: llvmgen.PkgRuntime, ExportFile: "runtime.a",
		Imports: map[string]*packages.Package{"dep": dep}}
	rootBuilt := &aPackage{Package: root, ArchiveFile: "root.a"}
	depBuilt := &aPackage{Package: dep, ArchiveFile: "dep.a"}
	depBuilt.NeedRt = true
	runtimeBuilt := &aPackage{Package: runtimePkg, ArchiveFile: "runtime.a"}
	ctx := &context{emscriptenDirectMain: true, pkgs: map[*packages.Package]Package{
		root: rootBuilt, dep: depBuilt, runtimePkg: runtimeBuilt,
	}}
	built := []*aPackage{rootBuilt, depBuilt, runtimeBuilt}
	if got := mainLinkPackages(ctx, root, built); !reflect.DeepEqual(got, []Package{rootBuilt}) {
		t.Fatalf("preloaded runtime dependency made a C-only entry require Go: %v", got)
	}
	root.Imports = map[string]*packages.Package{"dep": dep}
	if got := mainLinkPackages(ctx, root, built); !reflect.DeepEqual(got, []Package{depBuilt, rootBuilt, runtimeBuilt}) {
		t.Fatalf("link dropped the Go runtime required by an application import: %v", got)
	}
}

func TestLinkedPackageClosureUsesPreparedOutput(t *testing.T) {
	metadata := &packages.Package{ID: "p"}
	prepared := &aPackage{Package: &packages.Package{ID: "p", ExportFile: "llgo.backend"}}
	ctx := &context{pkgByID: map[string]Package{"p": prepared}}
	got := linkedPackageClosure(ctx, metadata, nil)
	if len(got) != 1 || got[0] != prepared {
		t.Fatalf("metadata-only load dropped the prepared package: %v", got)
	}
}

func TestLinkedPackageClosureSelectsEachRootsTestVariants(t *testing.T) {
	ordinary := &packages.Package{ID: "p", PkgPath: "p", ExportFile: "p.a"}
	extra := &packages.Package{ID: "helper", PkgPath: "helper", ExportFile: "helper.a"}
	augmented := &packages.Package{
		ID: "p [p.test]", PkgPath: "p", ForTest: "p", ExportFile: "augmented.a",
		Imports: map[string]*packages.Package{"helper": extra},
	}
	runtimePkg := &packages.Package{
		ID: llvmgen.PkgRuntime, PkgPath: llvmgen.PkgRuntime, ExportFile: "runtime.a",
		Imports: map[string]*packages.Package{"p": ordinary},
	}
	makeRoot := func(path string, dep *packages.Package) *packages.Package {
		return &packages.Package{
			ID: path, PkgPath: path, ExportFile: path + ".a",
			Imports: map[string]*packages.Package{"p": dep},
		}
	}
	pTest, qTest := makeRoot("p.test", augmented), makeRoot("q.test", ordinary)
	ctx := &context{mode: ModeTest, pkgs: make(map[*packages.Package]Package)}
	for _, pkg := range []*packages.Package{ordinary, extra, augmented, runtimePkg, pTest, qTest} {
		ctx.pkgs[pkg] = &aPackage{Package: pkg, ArchiveFile: pkg.ExportFile}
	}
	for _, tc := range []struct {
		root *packages.Package
		want []string
	}{
		{pTest, []string{extra.ID, augmented.ID, pTest.ID, runtimePkg.ID}},
		{qTest, []string{ordinary.ID, qTest.ID, runtimePkg.ID}},
		{nil, []string{ordinary.ID, runtimePkg.ID}},
	} {
		var got []string
		for _, pkg := range linkedPackageClosure(ctx, tc.root, []Package{ctx.pkgs[runtimePkg]}) {
			got = append(got, pkg.ID)
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("linkedPackageClosure(%v) = %v, want %v", tc.root, got, tc.want)
		}
	}
}
