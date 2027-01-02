package overlay_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/runtime/overlay"
)

// TestReflectCallWideAndSRetCrossTargetCompile compiles the full
// non-freestanding runtime overlay all the way to LLVM IR across all primary
// native targets (windows/amd64, linux/amd64, linux/386, linux/arm,
// darwin/arm64) plus wasip1/wasm and verifies:
//   - Single unified runtime.rtReflectCallDispatchWide entrypoint + $resume
//     helper on every native target (passing Gate 5 resume allowlist).
//   - Expected sret([4352 x i8]) and sret([16896 x i8]) tiers in LLVM IR.
//   - Expected wide stack parameter lowering (byval on SysV/ARM64/386/ARM,
//     contiguous [8 x i64] blocks on Win64 without a single-slot byval pointer).
func TestReflectCallWideAndSRetCrossTargetCompile(t *testing.T) {
	t.Parallel()
	nativeTargets := []struct {
		goos      string
		goarch    string
		wantInIR  []string
		forbidInF []string
	}{
		{
			goos:   "windows",
			goarch: "amd64",
			wantInIR: []string{
				`@"runtime.rtReflectCallDispatchWide"(`,
				`sret([4352 x i8])`,
				`sret([16896 x i8])`,
				`[8 x i64]`,
			},
			forbidInF: []string{
				`byval([1024 x i8])`,
			},
		},
		{
			goos:   "linux",
			goarch: "amd64",
			wantInIR: []string{
				`@"runtime.rtReflectCallDispatchWide"(`,
				`sret([4352 x i8])`,
				`sret([16896 x i8])`,
				`byval([8704 x i8])`,
				`byval([16896 x i8])`,
			},
		},
		{
			goos:   "darwin",
			goarch: "arm64",
			wantInIR: []string{
				`@"runtime.rtReflectCallDispatchWide"(`,
				`sret([4352 x i8])`,
				`sret([16896 x i8])`,
				`byval([8704 x i8])`,
				`byval([16896 x i8])`,
			},
		},
		{
			goos:   "linux",
			goarch: "386",
			wantInIR: []string{
				`@"runtime.rtReflectCallDispatchWide"(`,
				`sret([4352 x i8])`,
				`sret([16896 x i8])`,
				`byval([4352 x i8])`,
				`byval([16896 x i8])`,
			},
		},
		{
			goos:   "linux",
			goarch: "arm",
			wantInIR: []string{
				`@"runtime.rtReflectCallDispatchWide"(`,
				`sret([4352 x i8])`,
				`sret([16896 x i8])`,
				`byval([4352 x i8])`,
				`byval([16896 x i8])`,
			},
		},
	}

	for _, tc := range nativeTargets {
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			t.Parallel()
			spec := resolveSpec(t, tc.goos, tc.goarch)
			ps, err := overlay.Resolve("runtime", overlay.Config{Target: spec, GoMinor: 27})
			if err != nil {
				t.Fatalf("%s/%s: overlay.Resolve: %v", tc.goos, tc.goarch, err)
			}
			for _, sf := range ps.Sources {
				if sf.Name == "reflectcall_token.go" {
					t.Errorf("%s/%s: legacy reflectcall_token.go must be removed from runtime overlay", tc.goos, tc.goarch)
				}
			}
			art := getSharedRuntimeIR(t, spec, fullOpenWorldConfig(backend.OptO2), backend.OptO2)
			cgu := art.pipe.cgu

			if cgu.Func("runtime.rtReflectCallDispatch") == nil {
				t.Fatalf("%s/%s: missing runtime.rtReflectCallDispatch", tc.goos, tc.goarch)
			}
			if cgu.Func("runtime.rtPackReflectCallArgs") == nil {
				t.Fatalf("%s/%s: missing runtime.rtPackReflectCallArgs", tc.goos, tc.goarch)
			}
			for _, removed := range []string{
				"runtime.rtParseReflectSig",
				"runtime.rtReflectEstimateToken",
				"runtime.rtLookupTypelinkByName",
			} {
				if cgu.Func(removed) != nil {
					t.Errorf("%s/%s: legacy string parser symbol %s must be removed", tc.goos, tc.goarch, removed)
				}
			}
			if cgu.Func("runtime.rtReflectCallDispatchWide") == nil {
				t.Fatalf("%s/%s: missing runtime.rtReflectCallDispatchWide", tc.goos, tc.goarch)
			}
			if cgu.Func("runtime.rtReflectCallDispatchWide$resume") == nil {
				t.Fatalf("%s/%s: missing runtime.rtReflectCallDispatchWide$resume", tc.goos, tc.goarch)
			}
			auditGate5ResumeAllowlistLIR(t, tc.goos+"/"+tc.goarch+"/full", cgu)

			symNeedle := `@"runtime.rtReflectCallDispatchWide"(`
			wideStart := -1
			for off := 0; off < len(art.ir); {
				idx := strings.Index(art.ir[off:], symNeedle)
				if idx < 0 {
					break
				}
				lineStart := strings.LastIndexByte(art.ir[:off+idx], '\n') + 1
				if strings.HasPrefix(art.ir[lineStart:], "define ") {
					wideStart = lineStart
					break
				}
				off += idx + len(symNeedle)
			}
			if wideStart < 0 {
				t.Fatalf("%s/%s: LLVM IR missing runtime.rtReflectCallDispatchWide definition", tc.goos, tc.goarch)
			}
			wideEnd := strings.Index(art.ir[wideStart:], "\n}\n")
			if wideEnd < 0 {
				t.Fatalf("%s/%s: malformed LLVM IR for runtime.rtReflectCallDispatchWide", tc.goos, tc.goarch)
			}
			wideBody := art.ir[wideStart : wideStart+wideEnd]

			for _, needle := range tc.wantInIR {
				if !strings.Contains(wideBody, needle) {
					t.Errorf("%s/%s: rtReflectCallDispatchWide IR missing %q", tc.goos, tc.goarch, needle)
				}
			}
			for _, bad := range tc.forbidInF {
				if strings.Contains(wideBody, bad) {
					t.Errorf("%s/%s: rtReflectCallDispatchWide IR contains forbidden %q", tc.goos, tc.goarch, bad)
				}
			}
		})
	}

	t.Run("wasip1_wasm", func(t *testing.T) {
		t.Parallel()
		spec := resolveSpec(t, "wasip1", "wasm")
		art := getSharedRuntimeIR(t, spec, fullOpenWorldConfig(backend.OptO2), backend.OptO2)
		if art.pipe.cgu.Func("runtime.reflectcall") == nil {
			t.Fatal("wasip1/wasm: missing runtime.reflectcall")
		}
		if art.pipe.cgu.Func("runtime.rtWasmMakeFuncCall") == nil {
			t.Fatal("wasip1/wasm: missing runtime.rtWasmMakeFuncCall")
		}
	})
}
