package overlay

import (
	"fmt"
	"slices"

	"github.com/xgo-dev/llgo/internal/rtcontract"
	"github.com/xgo-dev/llgo/target"
)

// SupportsMinimalIO reports whether spec has a self-contained minimal print/exit
// runtime subset (osWriteFD, osExit, writeStdout, print*) that compiles without
// the full freestanding GC/scheduler runtime.
func SupportsMinimalIO(spec *target.Spec) bool {
	if spec == nil || spec.IsBareMetal() {
		return false
	}
	switch spec.GOOS {
	case "darwin", "windows", "wasip1":
		return true
	case "linux":
		switch spec.GOARCH {
		case "amd64", "arm64", "386", "arm":
			return true
		}
	}
	return false
}

// ResolveMinimalIO materializes ONLY the minimal freestanding print/exit runtime
// subset (osWriteFD, osExit, writeStdout, print*, plus optional print_float.go)
// for programs whose closed-world CGUs require zero GC/scheduler/TLS startup.
func ResolveMinimalIO(cfg Config, includeFloat bool) (*PackageSet, error) {
	if !SupportsMinimalIO(cfg.Target) {
		return nil, fmt.Errorf("overlay: minimal IO runtime unsupported for target %v", cfg.Target)
	}
	if _, err := rtcontract.ResolveRuntimeCapability(cfg.Target, cfg.GCProfile, cfg.Scheduler); err != nil {
		return nil, fmt.Errorf("overlay: %w", err)
	}
	goMinor, goVer, err := resolveGoVersion(cfg)
	if err != nil {
		return nil, err
	}
	var osFile string
	switch cfg.Target.GOOS {
	case "darwin":
		osFile = "os_io_darwin.go"
	case "linux":
		osFile = "os_io_linux.go"
	case "windows":
		osFile = "os_io_windows.go"
	case "wasip1":
		osFile = "os_io_wasip1.go"
	}
	names := []string{osFile, "print_minimal.go"}
	if includeFloat {
		names = append(names, "print_float.go")
	}
	slices.Sort(names)

	ps := &PackageSet{
		ImportPath:   "runtime",
		Dir:          "<llgo/overlay/runtime-minimal-io>",
		GoVersion:    goVer,
		GoMinor:      goMinor,
		Freestanding: true,
		BuildTags:    NormalizeBuildTags(cfg.BuildTags),
	}
	constsSrc := fmt.Sprintf(`package runtime

const (
	GOOS             = %q
	GOARCH           = %q
	defaultGOROOT    = ""
	defaultGoVersion = %q
)

//go:nosplit
//go:norace
func osExit(code int32) { osRawExit(code) }
`, cfg.Target.GOOS, cfg.Target.GOARCH, goVer)
	ps.Sources = append(ps.Sources, SourceFile{
		Name: "target_consts.go",
		Src:  []byte(constsSrc),
	})
	for _, name := range names {
		data, rerr := embeddedFS.ReadFile("_files/runtime/" + name)
		if rerr != nil {
			return nil, fmt.Errorf("overlay: read minimal IO _files/runtime/%s: %w", name, rerr)
		}
		ps.Sources = append(ps.Sources, SourceFile{
			Name: name,
			Src:  data,
		})
	}
	ps.Hash = computePackageHashWithTag(ps, "llgo-runtime-minimal-io-v1\x00")
	return ps, nil
}
