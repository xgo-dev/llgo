package linker

import (
	"slices"
	"testing"

	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

func TestDarwinLTODisableShrinkWrapFlag(t *testing.T) {
	darwinSpec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	linuxSpec, err := target.Resolve("linux", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	darwinTools := &toolchain.NativeToolchain{
		Clang:   "/usr/bin/clang",
		Linker:  "/usr/bin/ld",
		SDKPath: "/Library/Developer/CommandLineTools/SDKs/MacOSX.sdk",
	}
	linuxTools := &toolchain.NativeToolchain{
		Clang:  "/usr/bin/clang",
		Linker: "/usr/bin/ld.lld",
	}
	in := []Input{{Path: "main.bc", Kind: InputBitcode}}

	hasSeq := func(args []string, want ...string) bool {
		for i := 0; i+len(want) <= len(args); i++ {
			if slices.Equal(args[i:i+len(want)], want) {
				return true
			}
		}
		return false
	}

	// 1. Darwin clang driver LTO (e.g. Race=true forcing clang driver, thin &
	//    full) with DisableShrinkWrap=true must forward
	//    -Wl,-mllvm,-enable-shrink-wrap=false.
	for _, mode := range []LTOMode{LTOThin, LTOFull} {
		plan, err := PlanLink(Config{
			Target:            darwinSpec,
			Tools:             darwinTools,
			Output:            "app",
			Inputs:            in,
			Race:              true,
			LTOMode:           mode,
			DisableShrinkWrap: true,
		})
		if err != nil {
			t.Fatalf("Darwin clang %s PlanLink: %v", mode, err)
		}
		if !hasSeq(plan.Args, "-Wl,-mllvm,-enable-shrink-wrap=false") {
			t.Fatalf("Darwin clang %s with DisableShrinkWrap=true missing -Wl,-mllvm,-enable-shrink-wrap=false: %v", mode, plan.Args)
		}
	}

	// 2. Darwin direct ld64 LTO (pure Go, thin & full) with DisableShrinkWrap=true
	//    must pass -mllvm -enable-shrink-wrap=false directly to ld64.
	for _, mode := range []LTOMode{LTOThin, LTOFull} {
		directPlan, err := PlanLink(Config{
			Target:            darwinSpec,
			Tools:             darwinTools,
			Output:            "app",
			Inputs:            in,
			LTOMode:           mode,
			DisableShrinkWrap: true,
		})
		if err != nil {
			t.Fatalf("Darwin direct ld64 %s PlanLink: %v", mode, err)
		}
		if !hasSeq(directPlan.Args, "-mllvm", "-enable-shrink-wrap=false") {
			t.Fatalf("Darwin direct ld64 %s with DisableShrinkWrap=true missing -mllvm -enable-shrink-wrap=false: %v", mode, directPlan.Args)
		}
	}

	// 3. Negative controls: DisableShrinkWrap=false, LTOOff, or Linux must NOT
	//    emit the Darwin LTO shrink-wrap flag.
	for _, tc := range []struct {
		name string
		cfg  Config
	}{
		{"darwin_lto_off", Config{Target: darwinSpec, Tools: darwinTools, Output: "app", Inputs: []Input{{Path: "main.o", Kind: InputObject}}, LTOMode: LTOOff, DisableShrinkWrap: true}},
		{"darwin_disabled_false", Config{Target: darwinSpec, Tools: darwinTools, Output: "app", Inputs: in, LTOMode: LTOThin, DisableShrinkWrap: false}},
		{"linux_thin_lto", Config{Target: linuxSpec, Tools: linuxTools, Output: "app", Inputs: in, LTOMode: LTOThin, DisableShrinkWrap: true}},
	} {
		plan, err := PlanLink(tc.cfg)
		if err != nil {
			t.Fatalf("%s PlanLink: %v", tc.name, err)
		}
		for _, a := range plan.Args {
			if a == "-enable-shrink-wrap=false" || a == "-Wl,-mllvm,-enable-shrink-wrap=false" {
				t.Fatalf("%s unexpectedly emitted shrink-wrap flag in %v", tc.name, plan.Args)
			}
		}
	}
}
