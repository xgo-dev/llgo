package embeddep

type Base struct {
	X int
	Y int
}

func (b Base) M1() int    { return b.X + 1 }
func (b Base) M2() int    { return b.Y + 2 }
func (b Base) M3() string { return "base" }
func (b Base) M4(d int) int {
	return b.X + b.Y + d
}

type PtrBase struct {
	V int
}

func (p *PtrBase) Inc(d int) int {
	p.V += d
	return p.V
}

func (p *PtrBase) Val() int {
	return p.V
}
