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
	gobuild "go/build"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/env"
)

func TestConfigureHybridGC(t *testing.T) {
	tests := []struct {
		name        string
		conf        Config
		extraTags   []string
		wantEnabled bool
		wantErr     string
	}{
		{
			name:        "default_without_tag_darwin_arm64",
			conf:        Config{Goos: "darwin", Goarch: "arm64"},
			wantEnabled: false,
		},
		{
			name:        "default_without_tag_windows_amd64",
			conf:        Config{Goos: "windows", Goarch: "amd64"},
			wantEnabled: false,
		},
		{
			name:        "supported_darwin_arm64",
			conf:        Config{Goos: "darwin", Goarch: "arm64", Tags: "hybridgc"},
			wantEnabled: true,
		},
		{
			name:        "supported_darwin_amd64",
			conf:        Config{Goos: "darwin", Goarch: "amd64", Tags: "hybridgc"},
			wantEnabled: true,
		},
		{
			name:        "supported_linux_amd64",
			conf:        Config{Goos: "linux", Goarch: "amd64", Tags: "hybridgc"},
			wantEnabled: true,
		},
		{
			name:        "supported_linux_arm64",
			conf:        Config{Goos: "linux", Goarch: "arm64", Tags: "hybridgc"},
			wantEnabled: true,
		},
		{
			name:        "supported_via_gobuildflags",
			conf:        Config{Goos: "linux", Goarch: "amd64", GoBuildFlags: []string{"-tags=hybridgc"}},
			wantEnabled: true,
		},
		{
			name:    "reject_windows_amd64",
			conf:    Config{Goos: "windows", Goarch: "amd64", Tags: "hybridgc"},
			wantErr: "only supported on darwin/linux amd64/arm64",
		},
		{
			name:    "reject_windows_386",
			conf:    Config{Goos: "windows", Goarch: "386", Tags: "hybridgc"},
			wantErr: "only supported on darwin/linux amd64/arm64",
		},
		{
			name:    "reject_linux_386",
			conf:    Config{Goos: "linux", Goarch: "386", Tags: "hybridgc"},
			wantErr: "only supported on darwin/linux amd64/arm64",
		},
		{
			name:    "reject_linux_arm",
			conf:    Config{Goos: "linux", Goarch: "arm", Tags: "hybridgc"},
			wantErr: "only supported on darwin/linux amd64/arm64",
		},
		{
			name:    "reject_wasip1_wasm",
			conf:    Config{Goos: "wasip1", Goarch: "wasm", Tags: "hybridgc"},
			wantErr: "only supported on darwin/linux amd64/arm64",
		},
		{
			name:    "reject_freebsd_amd64",
			conf:    Config{Goos: "freebsd", Goarch: "amd64", Tags: "hybridgc"},
			wantErr: "only supported on darwin/linux amd64/arm64",
		},
		{
			name:    "reject_nogc_conflict",
			conf:    Config{Goos: "linux", Goarch: "amd64", Tags: "hybridgc,nogc"},
			wantErr: "cannot be combined with nogc",
		},
		{
			name:    "reject_baremetal_conflict",
			conf:    Config{Goos: "linux", Goarch: "arm64", Tags: "hybridgc,baremetal"},
			wantErr: "cannot be combined with baremetal",
		},
		{
			name:      "reject_target_baremetal_conflict",
			conf:      Config{Goos: "linux", Goarch: "arm64", Tags: "hybridgc"},
			extraTags: []string{"baremetal"},
			wantErr:   "cannot be combined with baremetal",
		},
	}

	if got, err := configureHybridGC(nil); got || err != nil {
		t.Fatalf("configureHybridGC(nil) = (%v, %v), want (false, nil)", got, err)
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := configureHybridGC(&tc.conf, tc.extraTags)
			if tc.wantErr != "" {
				if err == nil {
					t.Fatalf("configureHybridGC() error = nil, want substring %q", tc.wantErr)
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("configureHybridGC() error = %q, want substring %q", err.Error(), tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("configureHybridGC() unexpected error: %v", err)
			}
			if got != tc.wantEnabled {
				t.Fatalf("configureHybridGC() = %v, want %v", got, tc.wantEnabled)
			}
		})
	}
}

func TestResolveBuildConfigRejectsUnsupportedHybridGC(t *testing.T) {
	rejected := []Config{
		{Goos: "windows", Goarch: "amd64", Tags: "hybridgc"},
		{Goos: "linux", Goarch: "386", Tags: "hybridgc"},
		{Goos: "wasip1", Goarch: "wasm", Tags: "hybridgc"},
		{Goos: "darwin", Goarch: "arm64", Tags: "hybridgc,nogc"},
		{Goos: "linux", Goarch: "amd64", Tags: "hybridgc,baremetal"},
	}
	for _, conf := range rejected {
		if _, err := resolveBuildConfig(&conf); err == nil {
			t.Fatalf("resolveBuildConfig(%s/%s tags=%q) unexpectedly succeeded", conf.Goos, conf.Goarch, conf.Tags)
		}
	}

	accepted := []Config{
		{Goos: "darwin", Goarch: "arm64", Tags: "hybridgc"},
		{Goos: "darwin", Goarch: "amd64", Tags: "hybridgc"},
		{Goos: "linux", Goarch: "amd64", Tags: "hybridgc"},
		{Goos: "linux", Goarch: "arm64", Tags: "hybridgc"},
	}
	for _, conf := range accepted {
		if _, err := resolveBuildConfig(&conf); err != nil {
			t.Fatalf("resolveBuildConfig(%s/%s tags=%q) failed: %v", conf.Goos, conf.Goarch, conf.Tags, err)
		}
	}
}

func TestPlan9AsmHybridGCMatchesTargetSupport(t *testing.T) {
	if opt := plan9asmTestOptions(&Config{Goos: "darwin", Goarch: "arm64", Tags: "hybridgc"}, nil); !opt.NativeHybridGC || opt.NativeBDWGC {
		t.Fatalf("darwin/arm64 hybridgc: got %+v, want NativeHybridGC=true NativeBDWGC=false", opt)
	}
	if opt := plan9asmTestOptions(&Config{Goos: "linux", Goarch: "arm64", Tags: "hybridgc"}, nil); !opt.NativeHybridGC || opt.NativeBDWGC {
		t.Fatalf("linux/arm64 hybridgc: got %+v, want NativeHybridGC=true NativeBDWGC=false", opt)
	}
	if opt := plan9asmTestOptions(&Config{Goos: "linux", Goarch: "arm64"}, nil); opt.NativeHybridGC || !opt.NativeBDWGC {
		t.Fatalf("linux/arm64 default: got %+v, want NativeHybridGC=false NativeBDWGC=true", opt)
	}
	if opt := plan9asmTestOptions(&Config{Goos: "linux", Goarch: "386", Tags: "hybridgc"}, nil); opt.NativeHybridGC || opt.NativeBDWGC {
		t.Fatalf("linux/386 hybridgc: got %+v, want both false", opt)
	}
	if opt := plan9asmTestOptions(&Config{Goos: "windows", Goarch: "amd64", Tags: "hybridgc"}, nil); opt.NativeHybridGC || opt.NativeBDWGC {
		t.Fatalf("windows/amd64 hybridgc: got %+v, want both false", opt)
	}
}

func matchRuntimeDirGoFiles(t *testing.T, dir, goos, goarch string, tags []string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir(%s): %v", dir, err)
	}
	ctx := gobuild.Default
	ctx.GOOS = goos
	ctx.GOARCH = goarch
	ctx.BuildTags = slices.Clone(tags)
	ctx.CgoEnabled = false

	var matched []string
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		ok, err := ctx.MatchFile(dir, name)
		if err != nil {
			t.Fatalf("MatchFile(%s/%s): %v", dir, name, err)
		}
		if ok {
			matched = append(matched, name)
		}
	}
	slices.Sort(matched)
	return matched
}

func TestHybridGCRuntimeBuildTagSelection(t *testing.T) {
	rtRoot := env.LLGoRuntimeDir()
	pkgs := []string{
		"internal/clite/hybridgc",
		"internal/clite/tls",
		"internal/lib/runtime",
		"internal/runtime",
		"internal/sync",
		"internal/thread",
	}

	// Unsupported targets and nogc/baremetal builds MUST select the exact same
	// runtime file set with -tags hybridgc as without it, and MUST never select
	// any *_hybrid* file or clite/hybridgc.
	unchangedCases := []struct {
		goos, goarch string
		baseTags     []string
	}{
		{"windows", "amd64", []string{"llgo"}},
		{"windows", "386", []string{"llgo"}},
		{"windows", "arm64", []string{"llgo"}},
		{"linux", "386", []string{"llgo"}},
		{"linux", "arm", []string{"llgo"}},
		{"wasip1", "wasm", []string{"llgo"}},
		{"freebsd", "amd64", []string{"llgo"}},
		{"darwin", "arm64", []string{"llgo", "nogc"}},
		{"linux", "amd64", []string{"llgo", "nogc"}},
		{"linux", "arm64", []string{"llgo", "baremetal"}},
	}

	for _, tc := range unchangedCases {
		for _, pkg := range pkgs {
			dir := filepath.Join(rtRoot, pkg)
			baseFiles := matchRuntimeDirGoFiles(t, dir, tc.goos, tc.goarch, tc.baseTags)
			withHybrid := matchRuntimeDirGoFiles(t, dir, tc.goos, tc.goarch, append(slices.Clone(tc.baseTags), "hybridgc"))
			if !slices.Equal(baseFiles, withHybrid) {
				t.Fatalf("%s/%s tags=%v pkg=%s: file selection diverged with hybridgc:\nwithout=%v\nwith   =%v",
					tc.goos, tc.goarch, tc.baseTags, pkg, baseFiles, withHybrid)
			}
			for _, f := range withHybrid {
				if strings.Contains(f, "hybrid") {
					t.Fatalf("%s/%s tags=%v pkg=%s: unexpectedly selected hybrid file %s",
						tc.goos, tc.goarch, tc.baseTags, pkg, f)
				}
			}
		}
	}

	// Supported 64-bit Darwin/Linux targets MUST switch every collector pair
	// cleanly from default/BDWGC to HybridGC with no duplicates or omissions.
	supportedTargets := []struct {
		goos, goarch string
	}{
		{"darwin", "arm64"},
		{"darwin", "amd64"},
		{"linux", "amd64"},
		{"linux", "arm64"},
	}

	type filePair struct {
		pkg     string
		hybrid  string
		counter string // default/BDWGC counterpart on that OS
		onlyOS  string // optional GOOS filter
	}
	pairs := []filePair{
		{pkg: "internal/clite/hybridgc", hybrid: "hybridgc.go"},
		{pkg: "internal/clite/tls", hybrid: "tls_hybrid.go", counter: "tls_gc.go"},
		{pkg: "internal/lib/runtime", hybrid: "atomic_pointer_hybrid_llgo.go", counter: "atomic_pointer_llgo.go"},
		{pkg: "internal/lib/runtime", hybrid: "debug_gc_hybrid.go", counter: "debug_gc_bdwgc.go"},
		{pkg: "internal/lib/runtime", hybrid: "mfinal_hybrid.go", counter: "mfinal.go"},
		{pkg: "internal/lib/runtime", hybrid: "runtime_gc_hybrid.go", counter: "runtime_gc.go"},
		{pkg: "internal/lib/runtime", hybrid: "time_wait_unix_hybrid_llgo.go", counter: "time_wait_unix_llgo.go"},
		{pkg: "internal/lib/runtime", hybrid: "weak_hybrid_llgo.go", counter: "weak_llgo.go"},
		{pkg: "internal/runtime", hybrid: "alloc_cache_stub.go", counter: "alloc_cache_bdwgc.go"},
		{pkg: "internal/runtime", hybrid: "chan_sync_darwin_hybrid.go", counter: "chan_sync_darwin_default.go", onlyOS: "darwin"},
		{pkg: "internal/runtime", hybrid: "foreign_thread_hybrid.go", counter: "foreign_thread_gc.go"},
		{pkg: "internal/runtime", hybrid: "gc_init_hybrid.go", counter: "gc_init_bdwgc.go"},
		{pkg: "internal/runtime", hybrid: "mbarrier_hybrid.go", counter: "mbarrier_nop.go"},
		{pkg: "internal/runtime", hybrid: "proc_pool_gc_hybrid.go", counter: "proc_pool_gc_bdwgc.go"},
		{pkg: "internal/runtime", hybrid: "slice_roundup_hybrid.go", counter: "slice_roundup_bdwgc.go"},
		{pkg: "internal/runtime", hybrid: "z_defer_hybrid.go", counter: "z_defer_gc.go"},
		{pkg: "internal/runtime", hybrid: "z_gc_hybrid.go", counter: "z_gc.go"},
		{pkg: "internal/runtime", hybrid: "z_gc_zero_hybrid.go", counter: "z_gc_zero_darwin.go", onlyOS: "darwin"},
		{pkg: "internal/runtime", hybrid: "z_gc_zero_hybrid.go", counter: "z_gc_zero_linux.go", onlyOS: "linux"},
		{pkg: "internal/sync", hybrid: "sync_cond_hybrid.go", counter: "sync_cond_default.go", onlyOS: "darwin"},
		{pkg: "internal/sync", hybrid: "sync_cond_hybrid.go", counter: "sync_cond_gc.go", onlyOS: "linux"},
		{pkg: "internal/thread", hybrid: "thread_unix_hybrid.go", counter: "thread_unix_gc.go"},
	}

	for _, target := range supportedTargets {
		for _, pair := range pairs {
			if pair.onlyOS != "" && pair.onlyOS != target.goos {
				continue
			}
			dir := filepath.Join(rtRoot, pair.pkg)
			baseFiles := matchRuntimeDirGoFiles(t, dir, target.goos, target.goarch, []string{"llgo"})
			hybridFiles := matchRuntimeDirGoFiles(t, dir, target.goos, target.goarch, []string{"llgo", "hybridgc"})

			if slices.Contains(baseFiles, pair.hybrid) {
				t.Fatalf("%s/%s default pkg=%s unexpectedly selected %s", target.goos, target.goarch, pair.pkg, pair.hybrid)
			}
			if !slices.Contains(hybridFiles, pair.hybrid) {
				t.Fatalf("%s/%s hybridgc pkg=%s did not select %s", target.goos, target.goarch, pair.pkg, pair.hybrid)
			}
			if pair.counter != "" {
				if !slices.Contains(baseFiles, pair.counter) {
					t.Fatalf("%s/%s default pkg=%s did not select %s", target.goos, target.goarch, pair.pkg, pair.counter)
				}
				if slices.Contains(hybridFiles, pair.counter) {
					t.Fatalf("%s/%s hybridgc pkg=%s selected both %s and %s", target.goos, target.goarch, pair.pkg, pair.hybrid, pair.counter)
				}
			}
		}
	}
}

func TestHybridGCLargeObjectScanCredit(t *testing.T) {
	runHybridGCRuntimeFixture(t, "scan_credit")
}

func TestHybridGCScavengeRequestBudget(t *testing.T) {
	runHybridGCRuntimeFixture(t, "scavenge_budget")
}

func TestHybridGCInterruptedStackScanLow(t *testing.T) {
	runHybridGCRuntimeFixture(t, "interrupted_stack")
}

func runHybridGCRuntimeFixture(t *testing.T, name string) {
	t.Helper()
	if !isHybridGCSupportedTarget(runtime.GOOS, runtime.GOARCH) {
		t.Skip("requires a supported native HybridGC target")
	}
	binary := filepath.Join(t.TempDir(), name)
	args := []string{"-O2", "-std=c11", "-pthread", "-I../../runtime/internal/clite/hybridgc/_wrap",
		filepath.Join("testdata", "hybridgc", name+".c"), "-o", binary}
	if runtime.GOOS == "linux" {
		args = append(args, "-ldl")
	}
	if output, err := exec.CommandContext(t.Context(), "clang", args...).CombinedOutput(); err != nil {
		t.Fatalf("build %s test: %v\n%s", name, err, output)
	}
	if output, err := exec.CommandContext(t.Context(), binary).CombinedOutput(); err != nil {
		t.Fatalf("run %s test: %v\n%s", name, err, output)
	}
}
