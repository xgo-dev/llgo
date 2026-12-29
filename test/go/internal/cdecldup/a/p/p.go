package p

// F is an ordinary Go named function type in package p.
type F func(int) int

func Impl(x int) int { return x + 100 }
