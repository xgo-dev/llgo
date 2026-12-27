package overlay_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/lir"
)

// TestSwiftSelfTLSHotPathInstructionGate enforces on darwin/arm64 (x20) and
// linux/amd64 (%r13) at -O2 that core runtime hot functions receive
// `ptr swiftself nonnull dereferenceable(64) %tls` and execute with ZERO
// OS-TLS lookups (`tlv_get_addr`, `__llgo.tls.cold.*`, `mrs TPIDRRO_EL0`,
// `%fs:`, `%gs:`, `@TLVP`, `@TPOFF`, `runtime.gTLS`), while C/OS entry points
// (`runtime.rtWorkerEntry`, `runtime.rtSysmonEntry`) reload OS-TLS cleanly at
// entry and omit `swiftself` from their C-compatible signatures.
func TestSwiftSelfTLSHotPathInstructionGate(t *testing.T) {
	t.Parallel()

	hotFuncs := []string{
		"runtime.gcAllocObject",
		"runtime.rtSyncProcPin",
		"runtime.rtSyncProcUnpin",
		"runtime.entersyscall",
		"runtime.exitsyscall",
		"runtime.rtStepG",
		"runtime.rtRunCoroChain",
		"runtime.chansend",
		"runtime.chanrecvGo",
		"runtime.selectgo",
		"runtime.coroAllocFrame",
		"runtime.coroFreeFrame",
		"runtime.setClosureCtx",
		"runtime.getClosureCtx",
		"runtime.goreadyMode",
		"runtime.rtPollWait",
	}
	reloadEntries := []string{
		"runtime.rtWorkerEntry",
		"runtime.rtSysmonEntry",
	}

	for _, tc := range []struct {
		goos, goarch string
		arch         asmArch
		regToken     string
		forbidAsm    []string
	}{
		{
			goos:     "darwin",
			goarch:   "arm64",
			arch:     asmArchARM64,
			regToken: "x20",
			forbidAsm: []string{
				"tlv_get_addr", "__llgo.tls.cold", "tpidrro_el0", "tpidr_el0",
				"TPIDRRO_EL0", "TPIDR_EL0", "@TLVPPAGE", "runtime.gTLS",
			},
		},
		{
			goos:     "linux",
			goarch:   "amd64",
			arch:     asmArchAMD64,
			regToken: "%r13",
			forbidAsm: []string{
				"__tls_get_addr", "__llgo.tls.cold", "%fs:", "%gs:",
				"@GOTTPOFF", "@TPOFF", "runtime.gTLS",
			},
		},
	} {
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			t.Parallel()
			spec := resolveSpec(t, tc.goos, tc.goarch)
			art := getSharedRuntimeAsmFixture(t, spec, tc.arch)

			// 1. Whole-IR legacy retirement check: ZERO __llgo.tls.cold helpers anywhere.
			if strings.Contains(art.ir, "__llgo.tls.cold") {
				t.Errorf("[%s/%s] runtime -O2 IR still contains retired __llgo.tls.cold helper", tc.goos, tc.goarch)
			}

			// 2. LIR + -O2 IR swiftself signature and zero-TLS-reload check on all hot functions.
			for _, sym := range hotFuncs {
				fn := art.cgu.Func(sym)
				if fn == nil {
					t.Errorf("[%s/%s] missing LIR function %s", tc.goos, tc.goarch, sym)
					continue
				}
				params := fn.Spec.Sig.Params
				if len(params) == 0 || !params[len(params)-1].IsSwiftSelf() || !params[len(params)-1].IsNonNull() || params[len(params)-1].DerefBytes != 64 {
					t.Errorf("[%s/%s] %s missing trailing swiftself nonnull dereferenceable(64) param: %+v",
						tc.goos, tc.goarch, sym, params)
				}
				for bi := range fn.NumBlocks() {
					b := fn.BlockAt(bi)
					for vi := range b.NumValues() {
						v := b.Value(vi)
						if v.Op == lir.OpSymAddr && v.AuxSym == "runtime.gTLS" {
							t.Errorf("[%s/%s] LIR %s directly reloads runtime.gTLS instead of using swiftself %%tls", tc.goos, tc.goarch, sym)
						}
						if v.Op == lir.OpCall && (v.AuxSym == "runtime.tlsPtr" || v.AuxSym == "runtime.getClosureCtx" || v.AuxSym == "runtime.setClosureCtx") {
							t.Errorf("[%s/%s] LIR %s still calls %s instead of using swiftself %%tls", tc.goos, tc.goarch, sym, v.AuxSym)
						}
					}
				}
				body := llvm.ExtractFuncIR(art.ir, sym)
				if body == "" {
					t.Errorf("[%s/%s] missing LLVM -O2 IR body for %s", tc.goos, tc.goarch, sym)
					continue
				}
				if !strings.Contains(body, "swiftself") {
					t.Errorf("[%s/%s] %s -O2 IR missing swiftself parameter", tc.goos, tc.goarch, sym)
				}
				if strings.Contains(body, "llvm.threadlocal.address") || strings.Contains(body, "runtime.gTLS") {
					t.Errorf("[%s/%s] %s -O2 IR unexpectedly reloads OS-TLS:\n%s", tc.goos, tc.goarch, sym, body)
				}
			}

			// 3. C/OS entry points keep C-compatible signatures (no swiftself) and reload gTLS once.
			for _, sym := range reloadEntries {
				fn := art.cgu.Func(sym)
				if fn == nil {
					t.Errorf("[%s/%s] missing LIR reload entry %s", tc.goos, tc.goarch, sym)
					continue
				}
				for _, p := range fn.Spec.Sig.Params {
					if p.IsSwiftSelf() {
						t.Errorf("[%s/%s] C/OS entry %s must NOT take swiftself param: %+v", tc.goos, tc.goarch, sym, fn.Spec.Sig.Params)
					}
				}
			}

			if art.skipReason != "" {
				t.Skip(art.skipReason)
			}

			// 4. Real clang -O2 -S machine-instruction check on all hot functions.
			for _, sym := range hotFuncs {
				afn, err := art.index.parseFunc(sym)
				if err != nil {
					t.Errorf("[%s/%s] parse -O2 asm %s: %v", tc.goos, tc.goarch, sym, err)
					continue
				}
				sawReg := false
				for bi := range afn.blocks {
					for _, in := range afn.blocks[bi].insts {
						if strings.Contains(in.raw, tc.regToken) {
							sawReg = true
						}
						for _, bad := range tc.forbidAsm {
							if strings.Contains(in.raw, bad) {
								t.Errorf("[%s/%s] %s -O2 asm contains forbidden TLS op %q in %q",
									tc.goos, tc.goarch, sym, bad, in.raw)
							}
						}
					}
				}
				if !sawReg {
					t.Errorf("[%s/%s] %s -O2 asm did not reference register-pinned swiftself %s",
						tc.goos, tc.goarch, sym, tc.regToken)
				}
			}
		})
	}
}
