package cgo

import (
	"context"
	"os/exec"
	"runtime"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/target"
)

func TestClangHeaderProbeRespectsIfndefGuards(t *testing.T) {
	t.Run("BuildProbeSourcePreservesGuards", func(t *testing.T) {
		preamble := strings.TrimSpace(`
#include <stdint.h>
#ifndef _WIN32
#include <pthread.h>
#endif

typedef struct {
	int x;
} box_t;

static int box_add(box_t *b, int y) {
	return b->x + y;
}
`)
		// Even if a caller supplies guarded headers in req.Includes alongside
		// req.Preamble, buildProbeSource must not hoist them above #ifndef _WIN32.
		out := buildProbeSource(HeaderProbeRequest{
			Includes: []string{"<stdint.h>", "<pthread.h>"},
			Preamble: preamble,
		})
		winGuardIdx := strings.Index(out, "#ifndef _WIN32")
		pthreadIdx := strings.Index(out, "#include <pthread.h>")
		sentinelIdx := strings.Index(out, preambleProbeSentinel)
		typedefIdx := strings.Index(out, "typedef struct")
		if winGuardIdx < 0 || pthreadIdx < 0 || sentinelIdx < 0 || typedefIdx < 0 {
			t.Fatalf("missing expected probe markers in:\n%s", out)
		}
		if pthreadIdx < winGuardIdx {
			t.Fatalf("#include <pthread.h> was hoisted before #ifndef _WIN32:\n%s", out)
		}
		if strings.Count(out, "#include <pthread.h>") != 1 {
			t.Fatalf("expected single guarded #include <pthread.h>, got:\n%s", out)
		}
		if !(pthreadIdx < sentinelIdx && sentinelIdx < typedefIdx) {
			t.Fatalf("sentinel misplaced relative to leading includes and user C code:\n%s", out)
		}
	})

	t.Run("BuildProbeSourceKeepsConditionalCodeAfterSentinel", func(t *testing.T) {
		preamble := strings.TrimSpace(`
#include <stdint.h>
#ifdef FOO
static int add(int a, int b) { while (1) {} return a + b; }
#else
static int add(int a, int b) { return a + b; }
#endif
`)
		out := buildProbeSource(HeaderProbeRequest{
			Includes: []string{"<stdint.h>"},
			Preamble: preamble,
		})
		ifdefIdx := strings.Index(out, "#ifdef FOO")
		sentinelIdx := strings.Index(out, preambleProbeSentinel)
		if ifdefIdx < 0 || sentinelIdx < 0 || sentinelIdx > ifdefIdx {
			t.Fatalf("sentinel must precede conditional C declaration block:\n%s", out)
		}
	})

	t.Run("ParseCPreambleExcludesGuardedIncludes", func(t *testing.T) {
		src := `package guardexp

/*
#include <stdint.h>
#ifndef _WIN32
#include <pthread.h>
#endif
#ifndef __LLGO_NONEXISTENT_GUARD__
#else
#include <definitely_missing_header_xyz.h>
#endif

static int helper_add(int a, int b) { return a + b; }
*/
import "C"

//export GuardedExport
func GuardedExport(a, b C.int) C.int {
	return C.helper_add(a, b)
}
`
		spec, err := target.Resolve("windows", "amd64", "")
		if err != nil {
			t.Fatalf("target.Resolve: %v", err)
		}
		fset, files, sources := parsePackageForTest(t, spec, map[string]string{"guard.go": src})
		res, err := Process(context.Background(), files, Options{
			PkgPath: "example.com/guardexp",
			Target:  spec,
			Fset:    fset,
			Sources: sources,
		})
		if err != nil {
			t.Fatalf("Process failed: %v", err)
		}
		assertNoErrors(t, res.Diagnostics)
		for _, bad := range []string{"<pthread.h>", "<definitely_missing_header_xyz.h>"} {
			for _, inc := range res.Analysis.Preamble.Includes {
				if inc == bad {
					t.Fatalf("guarded include %s leaked into top-level Preamble.Includes: %v", bad, res.Analysis.Preamble.Includes)
				}
			}
			if res.ExportHeader != nil && strings.Contains(string(res.ExportHeader.Content), bad) {
				t.Fatalf("guarded include %s leaked into _cgo_export.h:\n%s", bad, string(res.ExportHeader.Content))
			}
		}
	})

	t.Run("ClangExecRespectsIfndefGuards", func(t *testing.T) {
		if _, err := exec.LookPath("clang"); err != nil {
			t.Skip("clang not found in PATH")
		}
		spec, err := target.Resolve(runtime.GOOS, runtime.GOARCH, "")
		if err != nil {
			t.Fatalf("target.Resolve: %v", err)
		}
		src := `package guardprobe

/*
#cgo CPPFLAGS: -D_WIN32
#include <stdint.h>
#ifndef _WIN32
#include <pthread.h>
#endif
#ifndef __LLGO_NONEXISTENT_GUARD__
#else
#include <definitely_missing_header_xyz.h>
#endif

typedef struct {
	int32_t x;
} guard_box_t;

static int32_t guard_add(guard_box_t *b, int32_t y) {
	return b->x + y;
}
*/
import "C"

func Use(b *C.guard_box_t, y C.int32_t) C.int32_t {
	return C.guard_add(b, y)
}
`
		res := processCgoSnippet(t, spec, src, &ClangHeaderProbe{})
		assertNonBlockingState(t, res, "guard_add", true, true)
	})
}
