//go:build !llgo

package build

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSIMDMapValues(t *testing.T) {
	const source = `package main
import "simd/archsimd"

type Alias = archsimd.Float32x4
type Defined archsimd.Float32x4
type M[T any] map[int]T
type Unused M[struct { X [0]Alias }]

func lookup[T any](v T) T {
	m := map[int]T{1: v}
	return m[1]
}

type Box[T any] struct{}
func (Box[T]) values() {
	f := func() { m := make(map[int]struct { X [0]T }); println(len(m)) }
	f()
}

func main() {
	lookup(Alias{})
	lookup(Defined{})
	lookup([4]float32{})
	lookup((*Alias)(nil))
	Box[archsimd.Float32x4]{}.values()
}
`
	dir := t.TempDir()
	for name, data := range map[string]string{"go.mod": "module layouttest\n\ngo 1.27\n", "main.go": source} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	conf := NewDefaultConf(ModeGen)
	conf.Goos, conf.Goarch, conf.GOAMD64, conf.GOEXPERIMENT = "linux", "amd64", "v1", "simd"
	if _, err := Build(Invocation{Args: []string{"."}, Config: conf, Dir: dir}); err != nil {
		t.Fatal(err)
	}
}
