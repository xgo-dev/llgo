package dag

import (
	"fmt"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/packages"
	"github.com/xgo-dev/llgo/target"
)

func TestGCFlagsDepIndexIsDeclGenericSymAndLinearGraphs(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	baseCfg := computeCodegenConfigDigest(spec, build.Config{OptLevel: build.OptO2}, "precise", coro.ModeStackless)

	// 1. Bodyless IsDecl (//go:linkname) in later-sorting z/bridge must NOT
	// overwrite symOwner of a/dep's defined function a/dep.Conv.
	aDepSum := &goir.RawSummary{
		PkgPath: "a/dep",
		Funcs:   []goir.FuncSummary{{Sym: "a/dep.Conv"}},
	}
	zBridgeSum := &goir.RawSummary{
		PkgPath: "z/bridge",
		Funcs: []goir.FuncSummary{
			{Sym: "a/dep.Conv", IsDecl: true},
			{Sym: "z/bridge.Bridge", DirectCalls: []string{"a/dep.Conv"}},
		},
	}
	factsDecl := ipa.Analyze([]*goir.RawSummary{zBridgeSum, aDepSum}, ipa.PlanOptions{EntryID: "z/bridge"})
	prepDecl := &preparedBuild{
		spec:           spec,
		entryPkgPath:   "z/bridge",
		reachableOrder: []string{"a/dep", "z/bridge"},
		l2ByPkg: map[string]*l2Entry{
			"a/dep":    {pkgPath: "a/dep", rawSummary: aDepSum},
			"z/bridge": {pkgPath: "z/bridge", rawSummary: zBridgeSum},
		},
		facts: factsDecl,
	}
	if cands := inlineCandidateCalleePkgs(prepDecl, nil, "z/bridge"); !containsStr(cands, "a/dep") {
		t.Fatalf("z/bridge with bodyless linkname decl must depend on a/dep, got %v", cands)
	}
	kPlain, err := computePkgCodegenConfig(baseCfg, build.Config{OptLevel: build.OptO2}, prepDecl, nil, "z/bridge")
	if err != nil {
		t.Fatal(err)
	}
	kConv, err := computePkgCodegenConfig(baseCfg, build.Config{
		OptLevel: build.OptO2,
		GCFlags:  []string{"a/dep=-d=converthash=qy"},
	}, prepDecl, nil, "z/bridge")
	if err != nil {
		t.Fatal(err)
	}
	if kPlain == kConv {
		t.Fatal("z/bridge pkgCfg must change when a/dep=-d=converthash=qy")
	}

	// 2. resolveSymOwnerPkg strips generic [...] type arguments including
	// slashes, func(), and quoted/backtick struct tags containing '[' / ']' / '\"'.
	pkgSet := map[string]bool{
		"dep":               true,
		"example.com/a/dep": true,
		"example.com/other": true,
	}
	for _, tc := range []struct {
		sym  string
		want string
	}{
		{"dep.F[example.com/other.T]", "dep"},
		{"(*dep.Box[example.com/other.T]).M", "dep"},
		{"(dep.Box[example.com/other.T]).M", "dep"},
		{"(*example.com/a/dep.Box[func(example.com/other.T)]).M", "example.com/a/dep"},
		{"example.com/a/dep.F[map[string]example.com/other.T].func1", "example.com/a/dep"},
		{`(*dep.Box[struct{X int "["}]).M`, "dep"},
		{`(*dep.Box[struct{X int "\"["}]).M`, "dep"},
		{`(*dep.Box[struct{X int "]"}]).M`, "dep"},
		{"(*dep.Box[struct{X int `json:\"[\"`}]).M", "dep"},
		{"(*example.com/a/dep.Box[struct{X int `a:\"]\" b:\"[\"`}]).M", "example.com/a/dep"},
	} {
		got, ok := resolveSymOwnerPkg(tc.sym, nil, pkgSet)
		if !ok || got != tc.want {
			t.Fatalf("resolveSymOwnerPkg(%q) = (%q, %v), want (%q, true)", tc.sym, got, ok, tc.want)
		}
	}

	// 3. Shared pruned intermediate node stays O(P+E) on 200-package chain.
	const chainLen = 200
	nodes := make(map[string]*packages.GraphNode, chainLen+1)
	l2Map := make(map[string]*l2Entry, chainLen)
	reach := make([]string, chainLen)
	for i := range chainLen {
		p := fmt.Sprintf("example.com/chain/p%03d", i)
		reach[i] = p
		var imps []string
		if i+1 < chainLen {
			if i == 0 {
				imps = []string{"example.com/chain/pruned"}
			} else {
				imps = []string{fmt.Sprintf("example.com/chain/p%03d", i+1)}
			}
		}
		nodes[p] = &packages.GraphNode{PkgPath: p, Imports: imps}
		l2Map[p] = &l2Entry{pkgPath: p, rawSummary: &goir.RawSummary{
			PkgPath: p,
			Funcs:   []goir.FuncSummary{{Sym: p + ".F"}},
		}}
	}
	nodes["example.com/chain/pruned"] = &packages.GraphNode{
		PkgPath: "example.com/chain/pruned",
		Imports: []string{"example.com/chain/p001"},
	}
	prepChain := &preparedBuild{
		spec:           spec,
		entryPkgPath:   reach[0],
		reachableOrder: reach,
		nodeByPkg:      nodes,
		l2ByPkg:        l2Map,
	}
	depIdx := buildGCFlagsDepIndex(prepChain, nil)
	totalEdges := 0
	for _, es := range depIdx.adj {
		totalEdges += len(es)
	}
	if totalEdges != chainLen {
		t.Fatalf("200-package chain (+1 pruned node) total edges = %d, want %d (linear O(P+E))", totalEdges, chainLen)
	}
	cands0 := depIdx.candidatesFor(reach[0])
	if len(cands0) != chainLen-1 || !containsStr(cands0, reach[1]) || containsStr(cands0, "example.com/chain/pruned") {
		t.Fatalf("p000 candidates len=%d hasP1=%v hasPruned=%v", len(cands0), containsStr(cands0, reach[1]), containsStr(cands0, "example.com/chain/pruned"))
	}

	// 4. Fan-in/fan-out through 1 shared pruned node (200 callers -> pruned -> 200 leaves)
	// must store 400 edges (NOT 40,000 flattened edges) while still traversing to all 200 leaves.
	const fanN = 200
	fanNodes := make(map[string]*packages.GraphNode, 2*fanN+1)
	fanL2 := make(map[string]*l2Entry, 2*fanN)
	fanReach := make([]string, 0, 2*fanN)
	leaves := make([]string, fanN)
	for i := range fanN {
		leaf := fmt.Sprintf("example.com/fan/leaf%03d", i)
		leaves[i] = leaf
		fanReach = append(fanReach, leaf)
		fanNodes[leaf] = &packages.GraphNode{PkgPath: leaf}
		fanL2[leaf] = &l2Entry{pkgPath: leaf, rawSummary: &goir.RawSummary{
			PkgPath: leaf,
			Funcs:   []goir.FuncSummary{{Sym: leaf + ".L"}},
		}}
	}
	fanNodes["example.com/fan/pruned"] = &packages.GraphNode{
		PkgPath: "example.com/fan/pruned",
		Imports: leaves,
	}
	for i := range fanN {
		caller := fmt.Sprintf("example.com/fan/caller%03d", i)
		fanReach = append(fanReach, caller)
		fanNodes[caller] = &packages.GraphNode{
			PkgPath: caller,
			Imports: []string{"example.com/fan/pruned"},
		}
		fanL2[caller] = &l2Entry{pkgPath: caller, rawSummary: &goir.RawSummary{
			PkgPath: caller,
			Funcs:   []goir.FuncSummary{{Sym: caller + ".C"}},
		}}
	}
	prepFan := &preparedBuild{
		spec:           spec,
		entryPkgPath:   "example.com/fan/caller000",
		reachableOrder: fanReach,
		nodeByPkg:      fanNodes,
		l2ByPkg:        fanL2,
	}
	fanIdx := buildGCFlagsDepIndex(prepFan, nil)
	fanEdges := 0
	for _, es := range fanIdx.adj {
		fanEdges += len(es)
	}
	if fanEdges != 2*fanN {
		t.Fatalf("200->pruned->200 fan graph stored %d edges, want %d (shared pruned node)", fanEdges, 2*fanN)
	}
	caller0Cands := fanIdx.candidatesFor("example.com/fan/caller000")
	if len(caller0Cands) != fanN || containsStr(caller0Cands, "example.com/fan/pruned") || !containsStr(caller0Cands, leaves[fanN-1]) {
		t.Fatalf("caller000 candidates len=%d hasPruned=%v hasLastLeaf=%v",
			len(caller0Cands), containsStr(caller0Cands, "example.com/fan/pruned"), containsStr(caller0Cands, leaves[fanN-1]))
	}
}
