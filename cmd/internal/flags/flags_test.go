package flags

import (
	"bytes"
	"flag"
	"reflect"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/cmd/internal/base"
	"github.com/xgo-dev/llgo/internal/build"
	"github.com/xgo-dev/llgo/internal/buildenv"
	"github.com/xgo-dev/llgo/internal/lto"
	"github.com/xgo-dev/llgo/internal/optlevel"
)

func TestApplyGoBuildFlags(t *testing.T) {
	cmd := new(base.Command)
	captured := CaptureGoBuildFlags(cmd)
	if err := cmd.Flag.Parse([]string{"-ldflags=-s -w", "-gcflags=all=-N", "-modfile=test.mod", "."}); err != nil {
		t.Fatal(err)
	}

	conf := &build.Config{GoBuildFlags: []string{"-tags=existing"}}
	if err := ApplyGoBuildFlags(conf, captured.Args); err != nil {
		t.Fatal(err)
	}
	want := []string{"-tags=existing", "-ldflags=-s -w", "-gcflags=all=-N", "-modfile=test.mod"}
	if !reflect.DeepEqual(conf.GoBuildFlags, want) {
		t.Fatalf("GoBuildFlags = %v, want %v", conf.GoBuildFlags, want)
	}
	if !conf.LinkOptions.OmitSymbolTable || !conf.LinkOptions.EffectiveOmitDWARF() {
		t.Fatalf("LinkOptions = %+v, want -s with effective -w", conf.LinkOptions)
	}
}

func TestApplyGoBuildFlagsIsAtomicOnParseError(t *testing.T) {
	conf := &build.Config{
		GoBuildFlags: []string{"-tags=existing"},
		LinkOptions:  build.LinkOptions{OmitSymbolTable: true},
		GoVersion:    "go1.22",
		OptLevel:     optlevel.O2,
	}
	want := *conf
	want.GoBuildFlags = append([]string(nil), conf.GoBuildFlags...)
	if err := ApplyGoBuildFlags(conf, []string{"-gcflags=all=-lang=go1.17 -N", "-ldflags=-w=invalid"}); err == nil {
		t.Fatal("ApplyGoBuildFlags succeeded, want error")
	}
	if !reflect.DeepEqual(*conf, want) {
		t.Fatalf("configuration changed on error:\n got %+v\nwant %+v", *conf, want)
	}
}

func TestApplyGoBuildFlagsMapsFrontendGCFlags(t *testing.T) {
	conf := &build.Config{GoBuildFlags: []string{
		"-tags=integration",
		"-gcflags=",
		"-gcflags=-l",
		"-gcflags=all=-lang=go1.17 -N -l=0",
	}}
	if err := ApplyGoBuildFlags(conf, nil); err != nil {
		t.Fatal(err)
	}
	if conf.GoVersion != "go1.17" {
		t.Fatalf("GoVersion=%q, want go1.17", conf.GoVersion)
	}
	if conf.OptLevel != optlevel.O0 {
		t.Fatalf("OptLevel=%v, want O0", conf.OptLevel)
	}
}

func TestBuildOptimizationFlags(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want optlevel.Level
	}{
		{name: "O0 bool flag", args: []string{"-O0"}, want: optlevel.O0},
		{name: "O3 bool flag", args: []string{"-O3"}, want: optlevel.O3},
		{name: "Oz bool flag", args: []string{"-Oz"}, want: optlevel.Oz},
		{name: "O equals value", args: []string{"-O=s"}, want: optlevel.Os},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			OptLevel = optlevel.Unset
			fs := flag.NewFlagSet(tt.name, flag.ContinueOnError)
			fs.SetOutput(new(bytes.Buffer))
			AddBuildFlags(fs)
			if err := fs.Parse(tt.args); err != nil {
				t.Fatalf("Parse(%v) unexpected error: %v", tt.args, err)
			}
			if OptLevel != tt.want {
				t.Fatalf("OptLevel = %v, want %v", OptLevel, tt.want)
			}
		})
	}
}

func TestBuildOptimizationFlagInvalid(t *testing.T) {
	OptLevel = optlevel.Unset
	fs := flag.NewFlagSet("invalid", flag.ContinueOnError)
	fs.SetOutput(new(bytes.Buffer))
	AddBuildFlags(fs)
	if err := fs.Parse([]string{"-O=fast"}); err == nil {
		t.Fatal("Parse(-O=fast) expected error")
	}
}

func TestBuildOptimizationFlagsMutuallyExclusive(t *testing.T) {
	tests := []struct {
		name string
		args []string
	}{
		{name: "bool flags conflict", args: []string{"-O2", "-O3"}},
		{name: "bool and valued conflict", args: []string{"-O3", "-O=2"}},
		{name: "duplicate bool flag", args: []string{"-O2", "-O2"}},
		{name: "duplicate valued flag", args: []string{"-O=2", "-O=2"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			OptLevel = optlevel.Unset
			fs := flag.NewFlagSet(tt.name, flag.ContinueOnError)
			fs.SetOutput(new(bytes.Buffer))
			AddBuildFlags(fs)
			if err := fs.Parse(tt.args); err == nil {
				t.Fatalf("Parse(%v) expected conflict error", tt.args)
			}
		})
	}
}

func TestBuildLTOFlags(t *testing.T) {
	tests := []struct {
		name      string
		args      []string
		want      lto.Mode
		specified bool
	}{
		{name: "default off", args: nil, want: lto.Off, specified: false},
		{name: "thin value", args: []string{"-lto=thin"}, want: lto.Thin, specified: true},
		{name: "full value", args: []string{"-lto=full"}, want: lto.Full, specified: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fs := flag.NewFlagSet(tt.name, flag.ContinueOnError)
			fs.SetOutput(new(bytes.Buffer))
			AddBuildFlags(fs)
			if err := fs.Parse(tt.args); err != nil {
				t.Fatalf("Parse(%v) unexpected error: %v", tt.args, err)
			}
			if LTO.Specified != tt.specified {
				t.Fatalf("LTO.Specified = %v, want %v", LTO.Specified, tt.specified)
			}
			if LTO.Mode != tt.want {
				t.Fatalf("LTO.Mode = %v, want %v", LTO.Mode, tt.want)
			}
			conf := &build.Config{}
			if err := UpdateConfig(conf); err != nil {
				t.Fatalf("UpdateConfig error: %v", err)
			}
			if conf.LTO != tt.want {
				t.Fatalf("conf.LTO = %v, want %v", conf.LTO, tt.want)
			}
		})
	}
}

func TestBuildLTOFlagInvalid(t *testing.T) {
	tests := [][]string{
		{"-lto"},
		{"-lto=true"},
		{"-lto=false"},
		{"-lto=off"},
		{"-lto=fat"},
	}
	for _, args := range tests {
		fs := flag.NewFlagSet("invalid-lto", flag.ContinueOnError)
		fs.SetOutput(new(bytes.Buffer))
		AddBuildFlags(fs)
		if err := fs.Parse(args); err == nil {
			t.Fatalf("Parse(%v) expected error", args)
		}
	}
}

func TestBuildPCLNFlags(t *testing.T) {
	tests := []struct {
		name      string
		args      []string
		want      build.PCLNMode
		specified bool
	}{
		{name: "default embedded", want: build.PCLNEmbedded},
		{name: "embedded", args: []string{"-pclntab=embedded"}, want: build.PCLNEmbedded, specified: true},
		{name: "external", args: []string{"-pclntab=external"}, want: build.PCLNExternal, specified: true},
		{name: "none", args: []string{"-pclntab=none"}, want: build.PCLNNone, specified: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fs := flag.NewFlagSet(tt.name, flag.ContinueOnError)
			fs.SetOutput(new(bytes.Buffer))
			AddBuildFlags(fs)
			if err := fs.Parse(tt.args); err != nil {
				t.Fatalf("Parse(%v) unexpected error: %v", tt.args, err)
			}
			if PCLN.Specified != tt.specified {
				t.Fatalf("PCLN.Specified = %v, want %v", PCLN.Specified, tt.specified)
			}
			if PCLN.Mode != tt.want {
				t.Fatalf("PCLN.Mode = %v, want %v", PCLN.Mode, tt.want)
			}
			conf := &build.Config{}
			if err := UpdateConfig(conf); err != nil {
				t.Fatalf("UpdateConfig error: %v", err)
			}
			if conf.PCLNMode != tt.want {
				t.Fatalf("conf.PCLNMode = %v, want %v", conf.PCLNMode, tt.want)
			}
			if conf.PCLNModeSet != tt.specified {
				t.Fatalf("conf.PCLNModeSet = %v, want %v", conf.PCLNModeSet, tt.specified)
			}
		})
	}
}

func TestBuildPCLNFlagInvalid(t *testing.T) {
	tests := [][]string{
		{"-pclntab"},
		{"-pclntab="},
		{"-pclntab=true"},
		{"-pclntab=off"},
		{"-pclntab=EXTERNAL"},
		{"-pclntab-load=invalid"},
	}
	for _, args := range tests {
		fs := flag.NewFlagSet("invalid-pclntab", flag.ContinueOnError)
		fs.SetOutput(new(bytes.Buffer))
		AddBuildFlags(fs)
		if err := fs.Parse(args); err == nil {
			t.Fatalf("Parse(%v) expected error", args)
		}
	}
}

func TestBuildPCLNLoadPolicy(t *testing.T) {
	for _, input := range []string{"", "lazy", "required", "background", "none"} {
		t.Run(input, func(t *testing.T) {
			fs := flag.NewFlagSet("pclntab-load", flag.ContinueOnError)
			AddBuildFlags(fs)
			conf := &build.Config{PCLNLoad: build.PCLNLoadRequired}
			want := build.PCLNLoadRequired
			if input != "" {
				if err := fs.Parse([]string{"-pclntab-load=" + input}); err != nil {
					t.Fatal(err)
				}
				want = build.PCLNLoadPolicy(input)
				if input == "lazy" {
					want = build.PCLNLoadLazy
				}
			}
			if err := UpdateConfig(conf); err != nil || conf.PCLNLoad != want {
				t.Fatalf("configured %q, want %q: %v", conf.PCLNLoad, want, err)
			}
		})
	}
}

func TestBuildDebugArtifactFlags(t *testing.T) {
	tests := []struct {
		name      string
		args      []string
		want      build.DebugArtifactMode
		specified bool
	}{
		{name: "default", want: build.DebugArtifactDefault},
		{name: "embedded", args: []string{"-debug-artifact=embedded"}, want: build.DebugArtifactEmbedded, specified: true},
		{name: "external", args: []string{"-debug-artifact=external"}, want: build.DebugArtifactExternal, specified: true},
		{name: "host", args: []string{"-debug-artifact=host"}, want: build.DebugArtifactHost, specified: true},
		{name: "none", args: []string{"-debug-artifact=none"}, want: build.DebugArtifactNone, specified: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fs := flag.NewFlagSet(tt.name, flag.ContinueOnError)
			fs.SetOutput(new(bytes.Buffer))
			AddBuildFlags(fs)
			if err := fs.Parse(tt.args); err != nil {
				t.Fatal(err)
			}
			if DebugArtifact.Specified != tt.specified || DebugArtifact.Mode != tt.want {
				t.Fatalf("DebugArtifact = %+v, want mode=%v specified=%v", DebugArtifact, tt.want, tt.specified)
			}
			conf := &build.Config{}
			if err := UpdateConfig(conf); err != nil {
				t.Fatal(err)
			}
			if conf.DebugArtifactMode != tt.want || conf.DebugArtifactModeSet != tt.specified {
				t.Fatalf("Config debug artifact = %v/%v, want %v/%v", conf.DebugArtifactMode, conf.DebugArtifactModeSet, tt.want, tt.specified)
			}
		})
	}
}

func TestBuildDebugArtifactFlagInvalid(t *testing.T) {
	for _, args := range [][]string{{"-debug-artifact"}, {"-debug-artifact="}, {"-debug-artifact=default"}, {"-debug-artifact=EXTERNAL"}} {
		fs := flag.NewFlagSet("invalid-debug-artifact", flag.ContinueOnError)
		fs.SetOutput(new(bytes.Buffer))
		AddBuildFlags(fs)
		if err := fs.Parse(args); err == nil {
			t.Fatalf("Parse(%v) succeeded", args)
		}
	}
}

func TestUpdateConfigPreservesPCLNModeWhenUnspecified(t *testing.T) {
	fs := flag.NewFlagSet("pclntab-unspecified", flag.ContinueOnError)
	fs.SetOutput(new(bytes.Buffer))
	AddBuildFlags(fs)
	if err := fs.Parse(nil); err != nil {
		t.Fatalf("Parse(nil) unexpected error: %v", err)
	}

	conf := &build.Config{PCLNMode: build.PCLNExternal}
	if err := UpdateConfig(conf); err != nil {
		t.Fatalf("UpdateConfig error: %v", err)
	}
	if conf.PCLNMode != build.PCLNExternal {
		t.Fatalf("conf.PCLNMode = %v, want %v", conf.PCLNMode, build.PCLNExternal)
	}
	if conf.PCLNModeSet {
		t.Fatal("conf.PCLNModeSet = true, want unchanged")
	}
}

func TestPCLNFlagOverridesLegacyFuncInfo(t *testing.T) {
	t.Setenv("LLGO_FUNCINFO", "0")
	fs := flag.NewFlagSet("pclntab-legacy-precedence", flag.ContinueOnError)
	fs.SetOutput(new(bytes.Buffer))
	AddBuildFlags(fs)
	if err := fs.Parse([]string{"-pclntab=embedded"}); err != nil {
		t.Fatalf("Parse unexpected error: %v", err)
	}

	conf := &build.Config{}
	if err := UpdateConfig(conf); err != nil {
		t.Fatalf("UpdateConfig error: %v", err)
	}
	if conf.PCLNMode != build.PCLNEmbedded || !conf.PCLNModeSet {
		t.Fatalf("explicit -pclntab not preserved: mode=%v set=%v", conf.PCLNMode, conf.PCLNModeSet)
	}
}

func TestDeadcodeDropBuildFlag(t *testing.T) {
	fs := flag.NewFlagSet("deadcodedrop-default", flag.ContinueOnError)
	fs.SetOutput(new(bytes.Buffer))
	AddBuildFlags(fs)
	if got := fs.Lookup("deadcodedrop") != nil; got != buildenv.Dev {
		t.Fatalf("deadcodedrop flag registered = %v, want %v", got, buildenv.Dev)
	}
	if err := fs.Parse(nil); err != nil {
		t.Fatalf("Parse(nil) unexpected error: %v", err)
	}
	conf := &build.Config{}
	if err := UpdateConfig(conf); err != nil {
		t.Fatalf("UpdateConfig error: %v", err)
	}
	if conf.DeadcodeDrop {
		t.Fatal("DeadcodeDrop enabled by default")
	}

	fs = flag.NewFlagSet("deadcodedrop-enabled", flag.ContinueOnError)
	fs.SetOutput(new(bytes.Buffer))
	AddBuildFlags(fs)
	err := fs.Parse([]string{"-deadcodedrop"})
	if !buildenv.Dev {
		if err == nil {
			t.Fatal("Parse(-deadcodedrop) succeeded in a non-development build")
		}
		return
	}
	if err != nil {
		t.Fatalf("Parse(-deadcodedrop) unexpected error: %v", err)
	}
	conf = &build.Config{}
	if err := UpdateConfig(conf); err != nil {
		t.Fatalf("UpdateConfig error: %v", err)
	}
	if !conf.DeadcodeDrop {
		t.Fatal("DeadcodeDrop not enabled by -deadcodedrop")
	}
}

func TestBuildGoroutineStackSizeFlags(t *testing.T) {
	tests := []struct {
		arg  string
		want int64
	}{
		{arg: "33554432", want: 33554432},
		{arg: "32MB", want: 32 * 1024 * 1024},
		{arg: "1024KB", want: 1024 * 1024},
		{arg: "1GiB", want: 1024 * 1024 * 1024},
		{arg: "0", want: 0},
	}

	for _, name := range []string{"goroutine-stack-size", "pthread-stack-size"} {
		for _, tt := range tests {
			t.Run(name+"/"+tt.arg, func(t *testing.T) {
				fs := flag.NewFlagSet(name, flag.ContinueOnError)
				fs.SetOutput(new(bytes.Buffer))
				AddBuildFlags(fs)
				if err := fs.Parse([]string{"-" + name + "=" + tt.arg}); err != nil {
					t.Fatalf("Parse unexpected error: %v", err)
				}
				conf := &build.Config{}
				if err := UpdateConfig(conf); err != nil {
					t.Fatalf("UpdateConfig error: %v", err)
				}
				if conf.PthreadStackSize != tt.want {
					t.Fatalf("conf.PthreadStackSize = %d, want %d", conf.PthreadStackSize, tt.want)
				}
				if !conf.PthreadStackSizeSet {
					t.Fatal("conf.PthreadStackSizeSet = false for an explicit flag")
				}
			})
		}
	}
}

func TestBuildPthreadStackSizeFlagPreservesDefaultWhenUnset(t *testing.T) {
	fs := flag.NewFlagSet("pthread-stack-size-unset", flag.ContinueOnError)
	fs.SetOutput(new(bytes.Buffer))
	AddBuildFlags(fs)
	if err := fs.Parse(nil); err != nil {
		t.Fatalf("Parse unexpected error: %v", err)
	}
	conf := &build.Config{PthreadStackSize: 32 << 20}
	if err := UpdateConfig(conf); err != nil {
		t.Fatalf("UpdateConfig error: %v", err)
	}
	if conf.PthreadStackSize != 32<<20 {
		t.Fatalf("conf.PthreadStackSize = %d, want %d", conf.PthreadStackSize, 32<<20)
	}
	if conf.PthreadStackSizeSet {
		t.Fatal("conf.PthreadStackSizeSet = true for an unset flag")
	}
}

func TestBuildGoroutineStackSizeFlagsRejectNegative(t *testing.T) {
	for _, name := range []string{"goroutine-stack-size", "pthread-stack-size"} {
		t.Run(name, func(t *testing.T) {
			fs := flag.NewFlagSet(name, flag.ContinueOnError)
			fs.SetOutput(new(bytes.Buffer))
			AddBuildFlags(fs)
			if err := fs.Parse([]string{"-" + name + "=-1"}); err == nil {
				t.Fatal("Parse expected error")
			}
		})
	}
}

func TestBuildLTOPassPluginFlags(t *testing.T) {
	fs := flag.NewFlagSet("lto-pass-plugin", flag.ContinueOnError)
	fs.SetOutput(new(bytes.Buffer))
	AddBuildFlags(fs)
	args := []string{
		"-lto=full",
		"-lto-pass-plugin=/tmp/libLLGOLTOPlugin.so",
	}
	if err := fs.Parse(args); err != nil {
		t.Fatalf("Parse(%v) unexpected error: %v", args, err)
	}

	conf := &build.Config{}
	if err := UpdateConfig(conf); err != nil {
		t.Fatalf("UpdateConfig error: %v", err)
	}
	if conf.LTOPlugin.Path != "/tmp/libLLGOLTOPlugin.so" {
		t.Fatalf("conf.LTOPlugin.Path = %q", conf.LTOPlugin.Path)
	}
}

func TestBuildLTOPassPluginRequiresFullLTO(t *testing.T) {
	tests := [][]string{
		{"-lto-pass-plugin=/tmp/libLLGOLTOPlugin.so"},
		{"-lto=thin", "-lto-pass-plugin=/tmp/libLLGOLTOPlugin.so"},
	}

	for _, args := range tests {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			fs := flag.NewFlagSet("lto-pass-plugin-requires-fulllto", flag.ContinueOnError)
			fs.SetOutput(new(bytes.Buffer))
			AddBuildFlags(fs)
			if err := fs.Parse(args); err != nil {
				t.Fatalf("Parse(%v) unexpected error: %v", args, err)
			}
			if err := UpdateConfig(&build.Config{}); err == nil {
				t.Fatal("UpdateConfig expected error")
			}
		})
	}
}

func TestDevLTOGlobalDCEBuildFlags(t *testing.T) {
	if !buildenv.Dev {
		fs := flag.NewFlagSet("nodev-globaldce", flag.ContinueOnError)
		fs.SetOutput(new(bytes.Buffer))
		AddBuildFlags(fs)
		if flag := fs.Lookup("globaldce"); flag != nil {
			t.Fatalf("non-dev build registered -globaldce flag: %v", flag)
		}
		if err := fs.Parse([]string{"-globaldce"}); err == nil {
			t.Fatal("non-dev build should reject -globaldce")
		}
		return
	}

	tests := []struct {
		name        string
		args        []string
		wantFlag    *bool
		wantDisable bool
	}{
		{name: "default auto", args: nil, wantFlag: nil, wantDisable: false},
		{name: "enabled implicit bool", args: []string{"-globaldce"}, wantFlag: boolPtr(true), wantDisable: false},
		{name: "enabled value", args: []string{"-globaldce=true"}, wantFlag: boolPtr(true), wantDisable: false},
		{name: "disabled value", args: []string{"-globaldce=false"}, wantFlag: boolPtr(false), wantDisable: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fs := flag.NewFlagSet(tt.name, flag.ContinueOnError)
			fs.SetOutput(new(bytes.Buffer))
			AddBuildFlags(fs)
			if err := fs.Parse(tt.args); err != nil {
				t.Fatalf("Parse(%v) unexpected error: %v", tt.args, err)
			}
			if !sameBoolPtr(GoGlobalDCE, tt.wantFlag) {
				t.Fatalf("GoGlobalDCE = %v, want %v", GoGlobalDCE, tt.wantFlag)
			}
			conf := &build.Config{LTO: lto.Full}
			if err := UpdateConfig(conf); err != nil {
				t.Fatalf("UpdateConfig error: %v", err)
			}
			if conf.DisableGoGlobalDCE != tt.wantDisable {
				t.Fatalf("conf.DisableGoGlobalDCE = %v, want %v", conf.DisableGoGlobalDCE, tt.wantDisable)
			}
		})
	}
}

func boolPtr(v bool) *bool {
	return &v
}

func sameBoolPtr(got, want *bool) bool {
	if got == nil || want == nil {
		return got == want
	}
	return *got == *want
}

func TestDevLTOGlobalDCEBuildFlagInvalid(t *testing.T) {
	fs := flag.NewFlagSet("invalid-globaldce", flag.ContinueOnError)
	fs.SetOutput(new(bytes.Buffer))
	AddBuildFlags(fs)
	if err := fs.Parse([]string{"-globaldce=maybe"}); err == nil {
		t.Fatal("Parse(-globaldce=maybe) expected error")
	}
}

func TestDevLTOGlobalDCEUpdateConfigRejectsWithoutFullLTO(t *testing.T) {
	if !buildenv.Dev {
		t.Skip("-globaldce is only registered in dev builds")
	}

	tests := [][]string{
		{"-globaldce"},
		{"-globaldce=true"},
		{"-lto=thin", "-globaldce"},
	}

	for _, args := range tests {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			fs := flag.NewFlagSet("globaldce-requires-fulllto", flag.ContinueOnError)
			fs.SetOutput(new(bytes.Buffer))
			AddBuildFlags(fs)
			if err := fs.Parse(args); err != nil {
				t.Fatalf("Parse(%v) unexpected error: %v", args, err)
			}
			err := UpdateConfig(&build.Config{})
			if err == nil {
				t.Fatal("UpdateConfig expected error")
			}
			if !strings.Contains(err.Error(), "full LTO") {
				t.Fatalf("UpdateConfig error = %v, want full LTO error", err)
			}
		})
	}
}

func TestDevLTOGlobalDCEUpdateConfigAllowsDisableWithoutFullLTO(t *testing.T) {
	if !buildenv.Dev {
		t.Skip("-globaldce is only registered in dev builds")
	}

	fs := flag.NewFlagSet("globaldce-disabled", flag.ContinueOnError)
	fs.SetOutput(new(bytes.Buffer))
	AddBuildFlags(fs)
	if err := fs.Parse([]string{"-lto=thin", "-globaldce=false"}); err != nil {
		t.Fatalf("Parse unexpected error: %v", err)
	}
	conf := &build.Config{}
	if err := UpdateConfig(conf); err != nil {
		t.Fatalf("UpdateConfig unexpected error: %v", err)
	}
	if conf.LTO != lto.Thin {
		t.Fatalf("conf.LTO = %v, want %v", conf.LTO, lto.Thin)
	}
	if !conf.DisableGoGlobalDCE {
		t.Fatal("globaldce=false should set DisableGoGlobalDCE")
	}
}

func TestUpdateConfigPreservesLTOWhenUnspecified(t *testing.T) {
	fs := flag.NewFlagSet("lto-unspecified", flag.ContinueOnError)
	fs.SetOutput(new(bytes.Buffer))
	AddBuildFlags(fs)
	if err := fs.Parse(nil); err != nil {
		t.Fatalf("Parse(nil) unexpected error: %v", err)
	}

	conf := &build.Config{LTO: lto.Full}
	if err := UpdateConfig(conf); err != nil {
		t.Fatalf("UpdateConfig error: %v", err)
	}
	if conf.LTO != lto.Full {
		t.Fatalf("conf.LTO = %v, want %v", conf.LTO, lto.Full)
	}
}

func TestUpdateConfigVerboseCompatibility(t *testing.T) {
	oldVerbose := Verbose
	oldCompilerVerbose := CompilerVerbose
	t.Cleanup(func() {
		Verbose = oldVerbose
		CompilerVerbose = oldCompilerVerbose
	})

	tests := []struct {
		name              string
		mode              build.Mode
		verbose           bool
		compilerVerbose   bool
		wantVerbose       bool
		wantPrintPackages bool
	}{
		{name: "build v prints packages", mode: build.ModeBuild, verbose: true, wantPrintPackages: true},
		{name: "build verbose prints debug output", mode: build.ModeBuild, compilerVerbose: true, wantVerbose: true},
		{name: "build flags can be combined", mode: build.ModeBuild, verbose: true, compilerVerbose: true, wantVerbose: true, wantPrintPackages: true},
		{name: "test v is reserved for test binary", mode: build.ModeTest, verbose: true},
		{name: "test verbose prints debug output", mode: build.ModeTest, compilerVerbose: true, wantVerbose: true},
		{name: "run v prints packages", mode: build.ModeRun, verbose: true, wantPrintPackages: true},
		{name: "install v prints packages", mode: build.ModeInstall, verbose: true, wantPrintPackages: true},
		{name: "run compiler verbosity", mode: build.ModeRun, compilerVerbose: true, wantVerbose: true},
		{name: "install compiler verbosity", mode: build.ModeInstall, compilerVerbose: true, wantVerbose: true},
		{name: "cmptest keeps v behavior", mode: build.ModeCmpTest, verbose: true, wantVerbose: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			Verbose = tt.verbose
			CompilerVerbose = tt.compilerVerbose
			conf := &build.Config{Mode: tt.mode}
			if err := UpdateConfig(conf); err != nil {
				t.Fatalf("UpdateConfig() error = %v", err)
			}
			if conf.Verbose != tt.wantVerbose {
				t.Errorf("Verbose = %v, want %v", conf.Verbose, tt.wantVerbose)
			}
			if conf.PrintPackages != tt.wantPrintPackages {
				t.Errorf("PrintPackages = %v, want %v", conf.PrintPackages, tt.wantPrintPackages)
			}
		})
	}
}

func TestCompilerVerboseFlag(t *testing.T) {
	oldCompilerVerbose := CompilerVerbose
	t.Cleanup(func() { CompilerVerbose = oldCompilerVerbose })

	for _, arg := range []string{"-compiler-verbose", "-cv"} {
		t.Run(arg, func(t *testing.T) {
			CompilerVerbose = false
			fs := flag.NewFlagSet("compiler-verbose", flag.ContinueOnError)
			fs.SetOutput(new(bytes.Buffer))
			AddCompilerVerboseFlag(fs)
			if err := fs.Parse([]string{arg}); err != nil {
				t.Fatalf("Parse(%s) error = %v", arg, err)
			}
			if !CompilerVerbose {
				t.Fatalf("%s did not enable compiler verbose output", arg)
			}
		})
	}
}

func TestLLVMPGOOverridesAndLoaderFlags(t *testing.T) {
	t.Setenv("GOENV", "off")
	t.Setenv("GOFLAGS", "-pgo=cpu.pprof -llvmpgo=generate")
	t.Cleanup(func() { llvmPGO, PGO = "", "" })
	for _, tc := range []struct {
		args []string
		want string
	}{
		{nil, "generate"},
		{[]string{"-llvmpgo=off"}, "off"},
		{[]string{"-llvmpgo", "training profile.profdata"}, "training profile.profdata"},
	} {
		fs := flag.NewFlagSet("pgo", flag.ContinueOnError)
		AddBuildFlags(fs)
		if err := ParseAfterDirectory(fs, tc.args); err != nil {
			t.Fatal(err)
		}
		conf := &build.Config{}
		if err := UpdateConfig(conf); err != nil {
			t.Fatal(err)
		}
		if conf.PGOProfile != "cpu.pprof" || conf.LLVMPGO != tc.want || len(conf.GoBuildFlags) != 0 {
			t.Fatalf("PGO=%q, loader flags=%v", conf.LLVMPGO, conf.GoBuildFlags)
		}
	}
	fs := flag.NewFlagSet("pgo", flag.ContinueOnError)
	fs.SetOutput(new(bytes.Buffer))
	AddBuildFlags(fs)
	if err := ParseAfterDirectory(fs, []string{"-llvmpgo="}); err == nil {
		t.Fatal("empty -llvmpgo accepted")
	}
}
