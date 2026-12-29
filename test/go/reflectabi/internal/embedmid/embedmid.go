package embedmid

import "github.com/xgo-dev/llgo/test/go/reflectabi/internal/embedbase"

type EmbedOnly struct {
	embedbase.Point
}

type EmbedWithDirect struct {
	embedbase.Point
	Tag string
}

func (e EmbedWithDirect) Label() string    { return e.Tag + ":" + e.String() }
func (e *EmbedWithDirect) SetTag(s string) { e.Tag = s }

// DerivedList embeds embedbase.List across a 3-package boundary so the test
// package boxes DerivedList into embedbase.Pointer (whose unexported method
// underlying is promoted from embedbase.List).
type DerivedList struct {
	embedbase.List
}

// PureModel is intentionally unreferenced by any function in embedmid so it
// exercises pure type-declaration TypeChildren propagation to embedbase.Point.
type PureModel struct {
	embedbase.Point
	Label string
}
