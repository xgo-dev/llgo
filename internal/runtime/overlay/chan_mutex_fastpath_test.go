package overlay_test

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/lir"
)

// TestChanMutexAndHashFastPathsAudit verifies on darwin/arm64 and linux/amd64:
//  1. runtime.gcWriteBarrier and runtime.gcWriteBarrierRange stay CCGo so
//     unguarded cold/-Os callers never pay preserve_mostcc register saves.
//  2. panicUncomparable and panicUnhashable keep AttrNoInline.
//  3. (*runtime.rtMutex).unlock uses atomic Xchg(0) unlock on the 3-state futex mutex.
//  4. At -O2 ASM, runtime.nilinterhash has a call-free fast path from entry to ret,
//     and runtime.chansend / runtime.chanrecvGo have a fast path that avoids
//     chansendTryLocked / chanrecvTryLocked and blocking helpers.
func TestChanMutexAndHashFastPathsAudit(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		goos, goarch string
		arch         asmArch
	}{
		{"darwin", "arm64", asmArchARM64},
		{"linux", "amd64", asmArchAMD64},
	} {
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			t.Parallel()
			spec := resolveSpec(t, tc.goos, tc.goarch)
			art := getSharedRuntimeAsmFixture(t, spec, tc.arch)
			cgu := art.cgu

			// 1. Verify runtime.gcWriteBarrier and runtime.gcWriteBarrierRange stay CCGo.
			for _, wbSym := range []string{"runtime.gcWriteBarrier", "runtime.gcWriteBarrierRange"} {
				fn := cgu.Func(wbSym)
				if fn == nil {
					t.Fatalf("missing %s in runtime CGU", wbSym)
				}
				if fn.Spec.Sig.CallConv != lir.CCGo {
					t.Errorf("%s CallConv = %v, want CCGo", wbSym, fn.Spec.Sig.CallConv)
				}
			}

			// 2. Verify panicUncomparable / panicUnhashable stay AttrNoInline.
			for _, pSym := range []string{"runtime.panicUncomparable", "runtime.panicUnhashable"} {
				fn := cgu.Func(pSym)
				if fn != nil && !fn.Spec.HasAttr(lir.AttrNoInline) {
					t.Errorf("%s missing AttrNoInline", pSym)
				}
			}

			// 3. Verify rtMutex.unlock uses atomic Xchg(0) on the 3-state futex mutex.
			if unlockFn := cgu.Func("(*runtime.rtMutex).unlock"); unlockFn != nil {
				sawRMW := false
				for bi := range unlockFn.NumBlocks() {
					b := unlockFn.BlockAt(bi)
					for vi := range b.NumValues() {
						if b.Value(vi).Op == lir.OpAtomicRMW {
							sawRMW = true
						}
					}
				}
				if !sawRMW {
					t.Errorf("(*runtime.rtMutex).unlock missing atomic RMW")
				}
			}

			if art.skipReason != "" {
				t.Skip(art.skipReason)
			}

			// 4. Verify runtime.nilinterhash ASM has a call-free fast path (pointer/chan/unsafePtr).
			nhAsm, err := art.index.parseFunc("runtime.nilinterhash")
			if err != nil {
				t.Fatalf("parseFunc(runtime.nilinterhash): %v", err)
			}
			_, ok := nhAsm.shortestPath(0, nhAsm.blockEndsWithRet, func(id int) bool {
				st := nhAsm.statsForPath([]int{id}, false)
				return len(st.directCalls) == 0 && len(st.tailCalls) == 0 && st.indirCalls == 0
			})
			if !ok {
				t.Errorf("[%s/%s] runtime.nilinterhash has no call-free fast path from entry to ret", tc.goos, tc.goarch)
			}

			// 5. Verify runtime.chansend and runtime.chanrecvGo ASM have inline fast
			//    paths that reach ret without calling TryLocked or blocking helpers.
			for _, tcChan := range []struct {
				sym    string
				forbid []string
			}{
				{"runtime.chansend", []string{"runtime.chansendTryLocked", "runtime.chansendBlock", "runtime.rtMutexLockSlow"}},
				{"runtime.chanrecvGo", []string{"runtime.chanrecvTryLocked", "runtime.chanrecvBlock", "runtime.rtMutexLockSlow"}},
			} {
				fnAsm, err := art.index.parseFunc(tcChan.sym)
				if err != nil {
					t.Fatalf("parseFunc(%s): %v", tcChan.sym, err)
				}
				_, ok := fnAsm.shortestPath(0, fnAsm.blockEndsWithRet, func(id int) bool {
					return !fnAsm.blockHasAnyCall(id, tcChan.forbid...)
				})
				if !ok {
					t.Errorf("[%s/%s] %s lacks inline fast path avoiding %v", tc.goos, tc.goarch, tcChan.sym, tcChan.forbid)
				}
			}
		})
	}
}
