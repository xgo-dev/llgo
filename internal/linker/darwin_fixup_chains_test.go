package linker

import (
	"slices"
	"testing"

	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

func TestDarwinDirectLDFixupChainsPolicy(t *testing.T) {
	t.Parallel()
	in := []Input{{Path: "main.o", Kind: InputObject}}
	tools := &toolchain.NativeToolchain{Linker: "ld64", SDKPath: "/sdk"}

	countFlag := func(args []string, flag string) int {
		n := 0
		for _, a := range args {
			if a == flag {
				n++
			}
		}
		return n
	}

	cases := []struct {
		name      string
		cfg       Config
		wantCount int
	}{
		{
			name: "darwin_arm64_default_enables_fixup_chains",
			cfg: Config{
				Target: &target.Spec{GOOS: "darwin", GOARCH: "arm64", Triple: "arm64-apple-macosx11.0.0"},
				Tools:  tools,
				Output: "app",
				Inputs: in,
			},
			wantCount: 1,
		},
		{
			name: "darwin_amd64_macos11_omits_fixup_chains",
			cfg: Config{
				Target: &target.Spec{GOOS: "darwin", GOARCH: "amd64", Triple: "x86_64-apple-macosx11.0.0"},
				Tools:  tools,
				Output: "app",
				Inputs: in,
			},
			wantCount: 0,
		},
		{
			name: "explicit_no_fixup_chains_respected",
			cfg: Config{
				Target:     &target.Spec{GOOS: "darwin", GOARCH: "arm64", Triple: "arm64-apple-macosx14.0.0"},
				Tools:      tools,
				Output:     "app",
				Inputs:     in,
				ExtraFlags: []string{"-no_fixup_chains"},
			},
			wantCount: 0,
		},
		{
			name: "explicit_fixup_chains_not_duplicated",
			cfg: Config{
				Target:     &target.Spec{GOOS: "darwin", GOARCH: "arm64", Triple: "arm64-apple-macosx14.0.0"},
				Tools:      tools,
				Output:     "app",
				Inputs:     in,
				ExtraFlags: []string{"-fixup_chains"},
			},
			wantCount: 1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := PlanLink(tc.cfg)
			if err != nil {
				t.Fatalf("PlanLink: %v", err)
			}
			got := countFlag(plan.Args, "-fixup_chains")
			if got != tc.wantCount {
				t.Fatalf("-fixup_chains count = %d, want %d; args=%v", got, tc.wantCount, plan.Args)
			}
			if slices.Contains(tc.cfg.ExtraFlags, "-no_fixup_chains") && !slices.Contains(plan.Args, "-no_fixup_chains") {
				t.Fatalf("expected user -no_fixup_chains to be preserved in %v", plan.Args)
			}
		})
	}
}
