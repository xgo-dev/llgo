package overlay_test

import (
	"go/parser"
	"go/token"
	"slices"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/runtime/overlay"
	"github.com/xgo-dev/llgo/target"
)

func TestLinuxSanitizerOverlaySelectsPthreadWorkers(t *testing.T) {
	allowedSanitizerC := map[string]bool{
		"pthread_create":              true,
		"pthread_detach":              true,
		"pthread_attr_init":           true,
		"pthread_attr_setstacksize":   true,
		"pthread_attr_setdetachstate": true,
		"pthread_attr_destroy":        true,
	}

	for _, arch := range []string{"amd64", "arm64"} {
		spec := &target.Spec{GOOS: "linux", GOARCH: arch}
		plain, err := overlay.Resolve("runtime", overlay.Config{
			Target:  spec,
			GoMinor: 27,
		})
		if err != nil {
			t.Fatalf("Resolve(linux/%s plain): %v", arch, err)
		}
		san, err := overlay.Resolve("runtime", overlay.Config{
			Target:    spec,
			GoMinor:   27,
			Sanitizer: true,
		})
		if err != nil {
			t.Fatalf("Resolve(linux/%s sanitizer): %v", arch, err)
		}
		if plain.Hash == san.Hash {
			t.Fatalf("linux/%s: plain and sanitizer runtime overlay hashes must differ", arch)
		}

		plainNames := make([]string, 0, len(plain.Sources))
		for _, sf := range plain.Sources {
			plainNames = append(plainNames, sf.Name)
		}
		if !slices.Contains(plainNames, "os_linux_thread_clone.go") {
			t.Fatalf("linux/%s plain missing os_linux_thread_clone.go", arch)
		}
		if slices.Contains(plainNames, "os_linux_thread_pthread.go") {
			t.Fatalf("linux/%s plain must not include os_linux_thread_pthread.go", arch)
		}

		sanNames := make([]string, 0, len(san.Sources))
		fset := token.NewFileSet()
		var sawPthreadCreate bool
		for _, sf := range san.Sources {
			sanNames = append(sanNames, sf.Name)
			if sf.Name != "os_linux_thread_pthread.go" {
				continue
			}
			file, perr := parser.ParseFile(fset, sf.Name, sf.Src, parser.ParseComments)
			if perr != nil {
				t.Fatalf("parse %s: %v", sf.Name, perr)
			}
			fd := directive.ParseFile(fset, file, "linux", arch, directive.ScopeRuntime)
			if ds := fd.Diagnostics(); len(ds) != 0 {
				t.Fatalf("%s directive diagnostics: %v", sf.Name, ds)
			}
			for _, d := range fd.All() {
				if !d.IsLink() || d.LinkOrigin != directive.LinkOriginC {
					continue
				}
				if !allowedSanitizerC[d.LinkTarget] {
					t.Fatalf("%s used non-allowlisted C symbol %q", sf.Name, d.LinkTarget)
				}
				if d.LinkTarget == "pthread_create" {
					sawPthreadCreate = true
				}
			}
		}
		if !slices.Contains(sanNames, "os_linux_thread_pthread.go") {
			t.Fatalf("linux/%s sanitizer missing os_linux_thread_pthread.go", arch)
		}
		if slices.Contains(sanNames, "os_linux_thread_clone.go") {
			t.Fatalf("linux/%s sanitizer must not include os_linux_thread_clone.go", arch)
		}
		if !sawPthreadCreate {
			t.Fatalf("linux/%s sanitizer os_linux_thread_pthread.go missing C.pthread_create linkname", arch)
		}
	}
}

func TestLinuxArm64CPUInitFileSelection(t *testing.T) {
	spec := &target.Spec{GOOS: "linux", GOARCH: "arm64"}
	full, err := overlay.Resolve("runtime", overlay.Config{Target: spec, GoMinor: 27})
	if err != nil {
		t.Fatalf("Resolve(linux/arm64 full): %v", err)
	}
	fs, err := overlay.Resolve("runtime", overlay.Config{Target: spec, GoMinor: 27, Freestanding: true})
	if err != nil {
		t.Fatalf("Resolve(linux/arm64 freestanding): %v", err)
	}
	hasFull := slices.ContainsFunc(full.Sources, func(sf overlay.SourceFile) bool {
		return sf.Name == "cpu_linux_arm64.go"
	})
	hasFS := slices.ContainsFunc(fs.Sources, func(sf overlay.SourceFile) bool {
		return sf.Name == "cpu_linux_arm64.go"
	})
	if !hasFull {
		t.Fatal("linux/arm64 full runtime overlay missing cpu_linux_arm64.go")
	}
	if hasFS {
		t.Fatal("linux/arm64 freestanding runtime overlay must exclude cpu_linux_arm64.go")
	}
}
