package roundtrip

type Pair struct {
	Ptr *int
	N   int64
}

var Last Pair

//go:noinline
func Echo(in Pair) Pair {
	copy := in
	Last = copy
	return Last
}
