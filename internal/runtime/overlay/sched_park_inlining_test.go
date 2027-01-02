package overlay_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
)

// TestRtParkCurrentZeroOverheadInlining verifies that at -O2 on darwin/arm64
// and linux/amd64, inline rtParkCurrent / rtParkCurrentPoll / rtParkPrepare
// helpers are completely inlined into hot blocking primitives (zero out-of-line
// call overhead) while cold direct-thread wait paths stay outlined behind
// rtParkWaitFlagDirect / rtParkPollDirect.
func TestRtParkCurrentZeroOverheadInlining(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		goos, goarch string
	}{
		{"darwin", "arm64"},
		{"linux", "amd64"},
	} {
		tc := tc
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			t.Parallel()
			spec := resolveSpec(t, tc.goos, tc.goarch)
			art := getSharedRuntimeIR(t, spec, fullOpenWorldConfig(backend.OptO2), backend.OptO2)

			flagHotSyms := []string{
				"runtime.chansend",
				"runtime.chanrecv",
				"runtime.chanrecvGo",
				"runtime.selectgoSmall",
				"runtime.rtSemaAcquire",
				"runtime.rtNotifyWait",
				"runtime.rtSleepNs",
			}
			for _, sym := range flagHotSyms {
				body := extractLLVMFuncBody(art.ir, `@"`+sym+`"`)
				if body == "" {
					t.Fatalf("%s/%s: missing %s in -O2 IR", tc.goos, tc.goarch, sym)
				}
				for _, mustInline := range []string{`@"runtime.rtParkCurrent"(`, `@"runtime.rtParkPrepare"(`} {
					if strings.Contains(body, mustInline) {
						t.Errorf("%s/%s: %s failed to inline %s at -O2", tc.goos, tc.goarch, sym, mustInline)
					}
				}
				if !strings.Contains(body, `@"runtime.rtParkWaitFlagDirect"(`) {
					t.Errorf("%s/%s: %s missing out-of-line cold call to runtime.rtParkWaitFlagDirect", tc.goos, tc.goarch, sym)
				}
			}

			pollBody := extractLLVMFuncBody(art.ir, `@"runtime.rtPollWait"`)
			if pollBody == "" {
				t.Fatalf("%s/%s: missing runtime.rtPollWait in -O2 IR", tc.goos, tc.goarch)
			}
			for _, mustInline := range []string{`@"runtime.rtParkCurrentPoll"(`, `@"runtime.rtParkPreparePoll"(`} {
				if strings.Contains(pollBody, mustInline) {
					t.Errorf("%s/%s: runtime.rtPollWait failed to inline %s at -O2", tc.goos, tc.goarch, mustInline)
				}
			}
			if !strings.Contains(pollBody, `@"runtime.rtParkPollDirect"(`) {
				t.Errorf("%s/%s: runtime.rtPollWait missing out-of-line cold call to runtime.rtParkPollDirect", tc.goos, tc.goarch)
			}
		})
	}
}
