package linker

import (
	"context"
	"debug/pe"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

func TestPlanWindowsStackReserve(t *testing.T) {
	in := []Input{{Path: "main.obj"}}
	winAMD64 := &target.Spec{GOOS: "windows", GOARCH: "amd64"}
	winARM64 := &target.Spec{GOOS: "windows", GOARCH: "arm64"}

	hasAnyStackFlag := func(args []string) bool {
		for _, a := range args {
			low := strings.ToLower(strings.TrimSpace(a))
			if low == "/stack" || low == "-stack" ||
				strings.HasPrefix(low, "/stack:") || strings.HasPrefix(low, "-stack:") {
				return true
			}
		}
		return false
	}

	t.Run("default_exe_emits_8mib_reserve", func(t *testing.T) {
		for _, spec := range []*target.Spec{winAMD64, winARM64} {
			p, err := PlanLink(Config{
				Target: spec,
				Output: "app.exe",
				Inputs: in,
			})
			if err != nil {
				t.Fatalf("PlanLink(%s): %v", spec.GOARCH, err)
			}
			if countOccurrences(p.DirectArgs, "/STACK:8388608") != 1 {
				t.Fatalf("%s exe missing single /STACK:8388608: %v", spec.GOARCH, p.DirectArgs)
			}
			if !slices.Contains(p.Args, "/STACK:8388608") {
				t.Fatalf("%s exe Args missing /STACK:8388608: %v", spec.GOARCH, p.Args)
			}
			// Verify /STACK precedes input object files.
			stackIdx := slices.Index(p.DirectArgs, "/STACK:8388608")
			inputIdx := slices.Index(p.DirectArgs, "main.obj")
			if stackIdx < 0 || inputIdx < 0 || stackIdx >= inputIdx {
				t.Fatalf("%s exe expected /STACK before inputs: %v", spec.GOARCH, p.DirectArgs)
			}
		}

		// CRTNone and NoDefaultLibs Windows executables also receive the PE header reserve.
		crtNonePlan, err := PlanLink(Config{
			Target:        winAMD64,
			Output:        "bare.exe",
			Inputs:        in,
			CRTMode:       CRTNone,
			NoDefaultLibs: true,
		})
		if err != nil {
			t.Fatalf("PlanLink(CRTNone): %v", err)
		}
		if !slices.Contains(crtNonePlan.DirectArgs, "/STACK:8388608") {
			t.Fatalf("CRTNone exe missing /STACK:8388608: %v", crtNonePlan.DirectArgs)
		}
	})

	t.Run("shared_and_plugin_dll_omit_stack", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			mode BuildMode
			out  string
		}{
			{"c_shared", BuildModeCShared, "app.dll"},
			{"plugin", BuildModePlugin, "plug.dll"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				p, err := PlanLink(Config{
					Target:           winAMD64,
					Output:           tc.out,
					BuildMode:        tc.mode,
					Inputs:           in,
					PthreadStackSize: 16 << 20,
				})
				if err != nil {
					t.Fatalf("PlanLink(%s): %v", tc.name, err)
				}
				if hasAnyStackFlag(p.DirectArgs) {
					t.Fatalf("%s DLL must not emit /STACK: %v", tc.name, p.DirectArgs)
				}
			})
		}
	})

	t.Run("custom_pthread_stack_size_overrides_default", func(t *testing.T) {
		p, err := PlanLink(Config{
			Target:           winAMD64,
			Output:           "app.exe",
			Inputs:           in,
			PthreadStackSize: 16 << 20,
		})
		if err != nil {
			t.Fatalf("PlanLink(custom stack): %v", err)
		}
		if !slices.Contains(p.DirectArgs, "/STACK:16777216") {
			t.Fatalf("expected /STACK:16777216 in %v", p.DirectArgs)
		}
		if slices.Contains(p.DirectArgs, "/STACK:8388608") {
			t.Fatalf("unexpected default /STACK:8388608 alongside custom stack: %v", p.DirectArgs)
		}
	})

	t.Run("explicit_user_stack_flag_suppresses_default", func(t *testing.T) {
		cases := []struct {
			name     string
			cfg      Config
			wantFlag string
		}{
			{
				name: "target_ldflags_upper_slash",
				cfg: Config{
					Target: &target.Spec{GOOS: "windows", GOARCH: "amd64", LDFlags: []string{"/STACK:4194304"}},
					Output: "app.exe",
					Inputs: in,
				},
				wantFlag: "/STACK:4194304",
			},
			{
				name: "target_ldflags_lower_dash_with_commit",
				cfg: Config{
					Target: &target.Spec{GOOS: "windows", GOARCH: "amd64", LDFlags: []string{"-stack:2097152,65536"}},
					Output: "app.exe",
					Inputs: in,
				},
				wantFlag: "-stack:2097152,65536",
			},
			{
				name: "extra_flags_lower_slash",
				cfg: Config{
					Target:           winAMD64,
					Output:           "app.exe",
					Inputs:           in,
					PthreadStackSize: 16 << 20,
					ExtraFlags:       []string{"/stack:4194304"},
				},
				wantFlag: "/stack:4194304",
			},
			{
				name: "extra_flags_bare_dash_stack",
				cfg: Config{
					Target:     winAMD64,
					Output:     "app.exe",
					Inputs:     in,
					ExtraFlags: []string{"-stack"},
				},
				wantFlag: "-stack",
			},
			{
				name: "extldflags_upper_slash",
				cfg: Config{
					Target:     winAMD64,
					Output:     "app.exe",
					Inputs:     in,
					ExtLDFlags: []string{"/STACK:1048576"},
				},
				wantFlag: "/STACK:1048576",
			},
			{
				name: "extldflags_lower_dash",
				cfg: Config{
					Target:     winAMD64,
					Output:     "app.exe",
					Inputs:     in,
					ExtLDFlags: []string{"-stack:3145728"},
				},
				wantFlag: "-stack:3145728",
			},
			{
				name: "extldflags_bare_slash_stack",
				cfg: Config{
					Target:     winAMD64,
					Output:     "app.exe",
					Inputs:     in,
					ExtLDFlags: []string{"/STACK"},
				},
				wantFlag: "/STACK",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				p, err := PlanLink(tc.cfg)
				if err != nil {
					t.Fatalf("PlanLink(%s): %v", tc.name, err)
				}
				if slices.Contains(p.DirectArgs, "/STACK:8388608") {
					t.Fatalf("%s must not emit default /STACK:8388608: %v", tc.name, p.DirectArgs)
				}
				if slices.Contains(p.DirectArgs, "/STACK:16777216") {
					t.Fatalf("%s must not emit PthreadStackSize /STACK when explicit flag exists: %v", tc.name, p.DirectArgs)
				}
				if !slices.Contains(p.DirectArgs, tc.wantFlag) {
					t.Fatalf("%s missing explicit flag %q: %v", tc.name, tc.wantFlag, p.DirectArgs)
				}
			})
		}

		// Non-stack flags containing "stack" as a substring must NOT suppress default /STACK.
		nonStackPlan, err := PlanLink(Config{
			Target:     winAMD64,
			Output:     "app.exe",
			Inputs:     in,
			ExtraFlags: []string{`/LIBPATH:C:\stack\lib`, `/COMMENT:stackobj`},
		})
		if err != nil {
			t.Fatalf("PlanLink(non-stack flags): %v", err)
		}
		if !slices.Contains(nonStackPlan.DirectArgs, "/STACK:8388608") {
			t.Fatalf("unrelated flags suppressed default /STACK:8388608: %v", nonStackPlan.DirectArgs)
		}
	})

	t.Run("config_digest_tracks_windows_stack_size", func(t *testing.T) {
		pDefault, err := PlanLink(Config{
			Target: winAMD64,
			Output: "app.exe",
			Inputs: in,
		})
		if err != nil {
			t.Fatalf("PlanLink(default): %v", err)
		}
		pExplicitDefault, err := PlanLink(Config{
			Target:           winAMD64,
			Output:           "app.exe",
			Inputs:           in,
			PthreadStackSize: 8 << 20,
		})
		if err != nil {
			t.Fatalf("PlanLink(explicit 8MiB): %v", err)
		}
		pCustom, err := PlanLink(Config{
			Target:           winAMD64,
			Output:           "app.exe",
			Inputs:           in,
			PthreadStackSize: 16 << 20,
		})
		if err != nil {
			t.Fatalf("PlanLink(custom 16MiB): %v", err)
		}
		pSmall, err := PlanLink(Config{
			Target:           winAMD64,
			Output:           "app.exe",
			Inputs:           in,
			PthreadStackSize: 2 << 20,
		})
		if err != nil {
			t.Fatalf("PlanLink(custom 2MiB): %v", err)
		}

		if ConfigDigest(pDefault) != ConfigDigest(pExplicitDefault) {
			t.Fatal("ConfigDigest should match when PthreadStackSize equals the 8 MiB Windows default")
		}
		if ConfigDigest(pDefault) == ConfigDigest(pCustom) {
			t.Fatal("ConfigDigest must change when Windows exe PthreadStackSize changes from default to 16 MiB")
		}
		if ConfigDigest(pCustom) == ConfigDigest(pSmall) {
			t.Fatal("ConfigDigest must distinguish 16 MiB vs 2 MiB Windows exe PthreadStackSize")
		}
	})
}

func TestLinkWindowsPEStackReserveHeader(t *testing.T) {
	clang, err := exec.LookPath("clang")
	if err != nil {
		t.Skip("clang not available")
	}
	lldLink, err := exec.LookPath("lld-link")
	if err != nil {
		t.Skip("lld-link not available")
	}

	dir := t.TempDir()
	sPath := filepath.Join(dir, "main.s")
	objPath := filepath.Join(dir, "main.obj")
	asm := ".text\n.globl main\nmain:\n\txor %eax, %eax\n\tret\n"
	if err := os.WriteFile(sPath, []byte(asm), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(clang, "--target=x86_64-pc-windows-msvc", "-c", sPath, "-o", objPath).CombinedOutput(); err != nil {
		t.Skipf("clang cannot assemble x86_64-pc-windows-msvc COFF object: %v\n%s", err, out)
	}

	winSpec := &target.Spec{GOOS: "windows", GOARCH: "amd64"}
	tools := &toolchain.NativeToolchain{Linker: lldLink}

	cases := []struct {
		name        string
		stackSize   int64
		extraFlags  []string
		wantReserve uint64
		wantCommit  uint64
	}{
		{
			name:        "default_8mib",
			wantReserve: 8 << 20,
			wantCommit:  4 << 10,
		},
		{
			name:        "custom_16mib",
			stackSize:   16 << 20,
			wantReserve: 16 << 20,
			wantCommit:  4 << 10,
		},
		{
			name:        "explicit_flag_override",
			stackSize:   16 << 20,
			extraFlags:  []string{"/STACK:4194304,65536"},
			wantReserve: 4 << 20,
			wantCommit:  64 << 10,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			exePath := filepath.Join(dir, tc.name+".exe")
			extra := append([]string{"/SUBSYSTEM:CONSOLE"}, tc.extraFlags...)
			_, err := Link(context.Background(), Config{
				Target:           winSpec,
				Tools:            tools,
				Output:           exePath,
				CRTMode:          CRTNone,
				NoDefaultLibs:    true,
				PthreadStackSize: tc.stackSize,
				ExtraFlags:       extra,
				Inputs:           []Input{{Path: objPath}},
			})
			if err != nil {
				t.Fatalf("Link(%s): %v", tc.name, err)
			}
			pf, err := pe.Open(exePath)
			if err != nil {
				t.Fatalf("pe.Open(%s): %v", exePath, err)
			}
			defer pf.Close()
			oh, ok := pf.OptionalHeader.(*pe.OptionalHeader64)
			if !ok {
				t.Fatalf("expected PE32+ OptionalHeader64, got %T", pf.OptionalHeader)
			}
			if oh.SizeOfStackReserve != tc.wantReserve {
				t.Fatalf("SizeOfStackReserve = %d, want %d", oh.SizeOfStackReserve, tc.wantReserve)
			}
			if oh.SizeOfStackCommit != tc.wantCommit {
				t.Fatalf("SizeOfStackCommit = %d, want %d", oh.SizeOfStackCommit, tc.wantCommit)
			}
		})
	}
}
