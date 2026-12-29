package embedbase

import "fmt"

type Point struct {
	X, Y int
}

func (p Point) String() string       { return fmt.Sprintf("(%d,%d)", p.X, p.Y) }
func (p Point) Add(dx, dy int) Point { return Point{p.X + dx, p.Y + dy} }
func (p *Point) Scale(k int)         { p.X *= k; p.Y *= k }
func (p *Point) Sum() int            { return p.X + p.Y }

type List struct {
	Tag int
}

func (l List) underlying() int { return l.Tag * 10 }

type Pointer interface {
	underlying() int
}

func ExtractUnderlying(p Pointer) int {
	return p.underlying()
}
