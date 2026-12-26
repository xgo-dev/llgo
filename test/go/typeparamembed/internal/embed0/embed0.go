package p

type T int

func (t T) m() {}

type I interface{ m() }
type J interface{ I }

type I2 interface {
	foo(int)
}

type M1 int

func (M1) foo() {}

type M2 int

func (M2) foo(int) {}
