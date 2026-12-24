package dag_test

import (
	"bytes"
	"context"
	"path/filepath"
	"testing"

	"github.com/xgo-dev/llgo/build"
)

// TestE2E_Stage15_JSONv2_MarshalUnmarshalPruned verifies Stage 1.5 JSON v2
// zero-reflection Marshal + Unmarshal specialization end-to-end on native
// binaries (confirming encoding/json + reflect subgraph pruning and exact
// byte-for-byte parity with stock Go).
func TestE2E_Stage15_JSONv2_MarshalUnmarshalPruned(t *testing.T) {
	spec, be := requireNativeToolchain(t)

	cases := []struct {
		name    string
		mainSrc string
	}{
		{
			name: "flat-marshal-unmarshal",
			mainSrc: `package main

import (
	"encoding/json"
	"fmt"
)

type Msg struct {
	Name  string ` + "`json:\"name\"`" + `
	Count int    ` + "`json:\"count\"`" + `
}

func main() {
	b, err := json.Marshal(Msg{Name: "llgo", Count: 7})
	if err != nil {
		panic(err)
	}
	var out Msg
	if err := json.Unmarshal(b, &out); err != nil {
		panic(err)
	}
	fmt.Printf("%s -> %s:%d\n", string(b), out.Name, out.Count)
}
`,
		},
		{
			name: "rich-float-slice-nested-omitempty",
			mainSrc: `package main

import (
	"encoding/json"
	"fmt"
)

type Meta struct {
	Note string ` + "`json:\"note,omitempty\"`" + `
	Rev  uint32 ` + "`json:\"rev\"`" + `
}

type Item struct {
	ID    int64    ` + "`json:\"id\"`" + `
	Name  string   ` + "`json:\"name\"`" + `
	Score float64  ` + "`json:\"score\"`" + `
	Tags  []string ` + "`json:\"tags\"`" + `
	OK    bool     ` + "`json:\"ok\"`" + `
	Meta  Meta     ` + "`json:\"meta\"`" + `
}

func main() {
	in := Item{
		ID:    42,
		Name:  "a<b>&\"c\"",
		Score: 98.75,
		Tags:  []string{"compiler", "goir", "coro", "gc"},
		OK:    true,
		Meta:  Meta{Rev: 3},
	}
	b, err := json.Marshal(&in)
	if err != nil {
		panic(err)
	}
	var out Item
	if err := json.Unmarshal(b, &out); err != nil {
		panic(err)
	}
	fmt.Printf("%s\nid=%d name=%s score=%.2f tags=%d ok=%t rev=%d note=%q\n",
		string(b), out.ID, out.Name, out.Score, len(out.Tags), out.OK, out.Meta.Rev, out.Meta.Note)
}
`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			modDir := t.TempDir()
			writeTestFile(t, modDir, "go.mod", "module example.com/jsonv2e2e\n\ngo 1.24\n")
			writeTestFile(t, modDir, "main.go", tc.mainSrc)

			want := runStockGoRunRaw(t, modDir)
			drv := newTestDriver(t, be, filepath.Join(t.TempDir(), "cache"))
			binPath := filepath.Join(t.TempDir(), tc.name)
			res, metrics, err := drv.BuildWithMetrics(context.Background(), build.Config{
				Dir:        modDir,
				OutputPath: binPath,
				Target:     spec,
				OptLevel:   build.OptO2,
				GCProfile:  "precise",
				CoroMode:   "stackless",
			}, ".")
			if err != nil {
				t.Fatalf("BuildWithMetrics(%s) failed: %v", tc.name, err)
			}
			if metrics.SpecializeRewrites < 2 {
				t.Fatalf("%s: expected >= 2 Stage 1.5 JSON rewrites, got %d", tc.name, metrics.SpecializeRewrites)
			}
			if metrics.SpecializePackagesPruned == 0 {
				t.Fatalf("%s: expected encoding/json & reflect subgraph pruning, got SpecializePackagesPruned=0", tc.name)
			}
			got := runNativeBinaryRaw(t, res.OutputPath)
			if !bytes.Equal(got, want) {
				t.Fatalf("%s output mismatch vs stock Go:\ngot:\n%s\nwant:\n%s", tc.name, got, want)
			}
		})
	}
}
