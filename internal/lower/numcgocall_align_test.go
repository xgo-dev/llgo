package lower_test

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/target"
)

func TestNumCgoCallAtomicAlign8On32BitTargets(t *testing.T) {
	t.Parallel()
	llcPath, _ := exec.LookPath("llc")

	const rtSrc = `package runtime

var rtNumCgoCalls uint64

//go:noinline
//go:nosplit
func rtAtomicLoadRelaxed64(p *uint64) uint64 { return *p }

func NumCgoCall() int64 {
	return int64(rtAtomicLoadRelaxed64(&rtNumCgoCalls))
}
`
	const userSrc = `package main

//llgo:link extWork C.ext_work
//llgo:nonblocking
func extWork(x int32) int32 { return 0 }

func main() {
	_ = extWork(7)
}
`

	targets := []struct {
		goos, goarch string
	}{
		{"linux", "386"},
		{"linux", "arm"},
		{"windows", "386"},
	}

	for _, tc := range targets {
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			spec, err := target.Resolve(tc.goos, tc.goarch, "")
			if err != nil {
				t.Fatal(err)
			}

			rtPkg := buildGoIRFromSource(t, "runtime", rtSrc, spec, directive.ScopeRuntime)
			userPkg := buildGoIRFromSource(t, "main", userSrc, spec, directive.ScopeUser)

			rtSum := rtPkg.Summary()
			userSum := userPkg.Summary()
			// Mark runtime.NumCgoCall reachable from main.main.
			for i := range userSum.Funcs {
				if userSum.Funcs[i].Sym == "main.main" {
					userSum.Funcs[i].DirectCalls = append(userSum.Funcs[i].DirectCalls, "runtime.NumCgoCall")
				}
			}
			facts := ipa.Analyze([]*goir.RawSummary{rtSum, userSum}, ipa.PlanOptions{EntryID: "main"})
			if !facts.UsesNumCgoCall() {
				t.Fatal("expected UsesNumCgoCall() == true")
			}

			rtCGU, err := lower.Run(rtPkg, facts, lower.Options{Target: spec, GCCaps: gc.ProfilePrecise.Caps()})
			if err != nil {
				t.Fatalf("lower runtime: %v", err)
			}
			rtIR, err := llvm.EmitIR(rtCGU, backend.Options{Target: spec, EmitIR: true})
			if err != nil {
				t.Fatalf("EmitIR runtime: %v", err)
			}
			if !strings.Contains(rtIR, `@"runtime.rtNumCgoCalls" = `) || !strings.Contains(rtIR, ", align 8") {
				t.Fatalf("expected runtime.rtNumCgoCalls global with align 8, got IR:\n%s", rtIR)
			}
			wantLoad := `load atomic i64, ptr @"runtime.rtNumCgoCalls" monotonic, align 8`
			if !strings.Contains(rtIR, wantLoad) {
				t.Fatalf("expected %q in 32-bit runtime IR, got:\n%s", wantLoad, rtIR)
			}

			userCGU, err := lower.Run(userPkg, facts, lower.Options{Target: spec, GCCaps: gc.ProfilePrecise.Caps()})
			if err != nil {
				t.Fatalf("lower user: %v", err)
			}
			userIR, err := llvm.EmitIR(userCGU, backend.Options{Target: spec, EmitIR: true})
			if err != nil {
				t.Fatalf("EmitIR user: %v", err)
			}
			wantRMW := `atomicrmw add ptr @"runtime.rtNumCgoCalls", i64 1 monotonic, align 8`
			if !strings.Contains(userIR, wantRMW) {
				t.Fatalf("expected %q in 32-bit user IR, got:\n%s", wantRMW, userIR)
			}

			// Verify LLVM lowers both the atomicrmw and atomic load with zero __atomic_* libcalls.
			if llcPath != "" {
				for _, irCase := range []struct {
					name string
					ir   string
				}{{"user", userIR}, {"runtime", rtIR}} {
					cmd := exec.Command(llcPath, "-O2", "-o", "-")
					cmd.Stdin = strings.NewReader(irCase.ir)
					asmOut, err := cmd.CombinedOutput()
					if err != nil {
						t.Fatalf("llc (%s/%s %s) failed: %v\n%s", tc.goos, tc.goarch, irCase.name, err, string(asmOut))
					}
					if strings.Contains(string(asmOut), "__atomic_") {
						t.Fatalf("llc (%s/%s %s) emitted external __atomic_ libcall:\n%s", tc.goos, tc.goarch, irCase.name, string(asmOut))
					}
				}
			}
		})
	}
}
