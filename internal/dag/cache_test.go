package dag

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
)

type adapter struct {
	backend.Backend
	name    string
	version byte
}

func (a adapter) ID() string            { return a.name }
func (a adapter) Fingerprint() [32]byte { return [32]byte{a.version} }

func TestArtifactKeys(t *testing.T) {
	a, b, c := [32]byte{1}, [32]byte{2}, [32]byte{3}
	be := adapter{name: "llvm", version: 1}
	key := ObjectKey(be, a, b, c)
	for _, other := range [][32]byte{
		ObjectKey(adapter{name: "shim", version: 1}, a, b, c), ObjectKey(adapter{name: "llvm", version: 2}, a, b, c),
		ObjectKey(be, b, b, c), ObjectKey(be, a, c, c), ObjectKey(be, a, b, a),
	} {
		if key == other {
			t.Fatal("object key ignored changed input")
		}
	}
	k := LinkKey(a, [][32]byte{b, c})
	if k == LinkKey(a, [][32]byte{c, b}) || k == LinkKey(b, [][32]byte{b, c}) || k == LinkKey(a, [][32]byte{b, a}) {
		t.Fatal("link key ignored configuration, order or object content")
	}
}

func TestMemoryAdmission(t *testing.T) {
	b := MemoryBudget{WorkBytes: 128}
	if b.Weight(12) != 12 || b.Weight(1024) != 128 || b.Weight(0) != 128 {
		t.Fatal("large or unestimated tasks must run exclusively")
	}
}
