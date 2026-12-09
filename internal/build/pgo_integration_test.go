package build

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/lto"
	"github.com/xgo-dev/llgo/internal/optlevel"
	llvmenv "github.com/xgo-dev/llgo/xtool/env/llvm"
)

// Exercise the archive writer and the final linked executable, including the
// os.Exit path used by test binaries. Opposite workloads distinguish a profile
// consumed by the optimizer from a binary that merely accepts the flag.
func TestLLVMProfileRoundTrip(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping native compilation in short mode")
	}
	nativePGOConfig(t)
	const dep = "example.org/pgo/workload"
	fixture, err := filepath.Abs("testdata/llvm-pgo")
	if err != nil {
		t.Fatal(err)
	}
	binDir := llvmenv.New("").BinDir()
	profdata := filepath.Join(binDir, "llvm-profdata")
	cacheDir := t.TempDir()
	previousCache := cacheRootFunc
	cacheRootFunc = func() string { return cacheDir }
	t.Cleanup(func() { cacheRootFunc = previousCache })
	t.Setenv(llgoBuildCache, "1")
	for _, mode := range []lto.Mode{lto.Off, lto.Thin, lto.Full} {
		t.Run(mode.String(), func(t *testing.T) {
			dir := t.TempDir()
			app := filepath.Join(dir, "app")
			var cpuProfile string
			if mode != lto.Off {
				cpuProfile = writeFrontendTestProfile(t, dep+".Pick")
			}
			build := func(profile string) Package {
				t.Helper()
				conf := NewDefaultConf(ModeBuild)
				conf.PGOProfile = cpuProfile
				conf.LLVMPGO, conf.LTO, conf.OptLevel, conf.OutFile = profile, mode, optlevel.Os, app
				pkgs, err := Build(Invocation{Config: conf, Dir: fixture, Args: []string{"."}})
				if err != nil {
					t.Fatal(err)
				}
				pkg := findPkg(pkgs, dep)
				if pkg == nil {
					t.Fatal("missing workload package")
				}
				return pkg
			}
			build("generate")
			indexed := filepath.Join(dir, "workload.profdata")
			for _, reverse := range []bool{false, true} {
				raw := filepath.Join(dir, fmt.Sprintf("reverse-%t.profraw", reverse))
				runPGOFixture(t, app, raw, reverse)
			}
			for _, reverse := range []bool{false, true} {
				raw := filepath.Join(dir, fmt.Sprintf("reverse-%t.profraw", reverse))
				if out, err := exec.Command(profdata, "merge", "-o", indexed, raw).CombinedOutput(); err != nil {
					t.Fatalf("merge: %s: %v", out, err)
				}
				hits := 396
				if reverse {
					hits = 4
				}
				for name, want := range map[string]int{"hitHot": hits, "hitCold": 400 - hits} {
					out, err := exec.Command(profdata, "show", "--counts", "--function="+dep+"."+name, indexed).CombinedOutput()
					if err != nil || !strings.Contains(string(out), fmt.Sprintf("Block counts: [%d]", want)) {
						t.Fatalf("unexpected %s profile: %s (%v)", name, out, err)
					}
				}
				pkg := build(indexed)
				if pkg.CacheHit || pkg.pgoMatched == 0 {
					t.Fatalf("profile use: cache hit %v, matched %d", pkg.CacheHit, pkg.pgoMatched)
				}
				unused := filepath.Join(dir, "release.profraw")
				runPGOFixture(t, app, unused, reverse)
				if _, err := os.Stat(unused); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("release executable produced profile %s: %v", unused, err)
				}
			}
			if mode == lto.Thin {
				moved := filepath.Join(dir, "renamed.profdata")
				if err := os.Rename(indexed, moved); err != nil {
					t.Fatal(err)
				}
				if pkg := build(moved); !pkg.CacheHit || pkg.pgoMatched == 0 {
					t.Fatalf("warm profile: cache hit %v, matched %d", pkg.CacheHit, pkg.pgoMatched)
				}
				// Changing only the frontend input must invalidate the archive.
				cpuProfile = "off"
				if pkg := build(moved); pkg.CacheHit {
					t.Fatal("package archive reused after disabling CPU PGO")
				}
			}
		})
	}
}

func runPGOFixture(t *testing.T, app, raw string, reverse bool) {
	t.Helper()
	cmd := exec.Command(app)
	if reverse {
		cmd.Args = append(cmd.Args, "reverse")
	}
	cmd.Env = append(os.Environ(), "LLVM_PROFILE_FILE="+raw)
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if reverse && errors.As(err, &exit) && exit.ExitCode() == 7 {
		return
	}
	if err != nil || reverse {
		t.Fatalf("workload (reverse=%v): %s (%v)", reverse, out, err)
	}
}
