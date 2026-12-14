package coro

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/littest"
	"github.com/xgo-dev/llvm"
)

func TestLiveOnEdge(t *testing.T) {
	mod, spec := compileGoFixture(t, "liveness")
	if err := llvm.VerifyModule(mod, llvm.ReturnStatusAction); err != nil {
		t.Fatal(err)
	}
	var dump strings.Builder
	writeEdges := func(fn llvm.Value) {
		fmt.Fprintf(&dump, "@%s\n", fn.Name())
		for _, bb := range fn.BasicBlocks() {
			term := bb.LastInstruction()
			for i := range term.SuccessorsCount() {
				succ := term.Successor(i)
				var names []string
				for _, v := range liveOnEdge(bb, succ) {
					// LLVM prints instructions as "%3 = add ..." and arguments as "i32 %1".
					def, _, instruction := strings.Cut(strings.TrimSpace(v.String()), " = ")
					if !instruction {
						_, def, _ = strings.Cut(def, " ")
					}
					names = append(names, def)
				}
				sort.Strings(names)
				fmt.Fprintf(&dump, "%s -> %s %v\n", bb.AsValue().Name(), succ.AsValue().Name(), names)
			}
		}
	}
	for _, name := range []string{"loop", "paths", "spin"} {
		writeEdges(mod.NamedFunction("main." + name))
	}
	// H --case 1,7--> join: SimplifyCFG folds the frontend's compare chain
	// into two edges from H; each edge must carry x and z into the join.
	opts := llvm.NewPassBuilderOptions()
	defer opts.Dispose()
	if err := mod.RunPasses("function(simplifycfg)", llvm.TargetMachine{}, opts); err != nil {
		t.Fatal(err)
	}
	repeated := mod.NamedFunction("main.repeated")
	if err := os.WriteFile(filepath.Join(t.ArtifactDir(), "repeated.ll"), []byte(repeated.String()), 0644); err != nil {
		t.Fatal(err)
	}
	writeEdges(repeated)
	if err := os.WriteFile(filepath.Join(t.ArtifactDir(), "live.txt"), []byte(dump.String()), 0644); err != nil {
		t.Fatal(err)
	}
	if err := littest.Check(spec, dump.String(), "LIVE"); err != nil {
		t.Fatalf("%v\n%s", err, dump.String())
	}
}
