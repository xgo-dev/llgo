// LITTEST: POST-ABI linux/amd64
package main

var out int32

func paths(choose bool, key, left, right, z int32) int32 {
	var p int32
	if choose {
		x := left + 1
		out = x * 2
		switch key {
		case 0, 1:
			p = x
		default:
			return 0
		}
	} else {
		p = right + 1
	}
	return p + z
}

func loop(again bool, start, step int32) int32 {
	i := start
	for again {
		i += step
	}
	return i
}

func spin(seed int32) {
	for i := seed; ; i++ {
		out = seed + i
	}
}

// Two switch cases carry x into the join; the other predecessor carries y.
func repeated(choose bool, key, x, y, z int32) int32 {
	if choose {
		switch key {
		case 1, 7:
			y = x
		case 3:
			out = z
			return key
		default:
			return 0
		}
	}
	out = y
	return y + z
}

func main() {}

// Edges into a join carry their own PHI operand. Loop backedges carry the next iteration.
// LIVE-LABEL: @main.loop
// LIVE-NEXT: _llgo_0 -> _llgo_3 [%0 %1 %2]
// LIVE-NEXT: _llgo_1 -> _llgo_3 [%0 %2 %3]
// LIVE-NEXT: _llgo_3 -> _llgo_1 [%0 %2 %4]
// LIVE-NEXT: _llgo_3 -> _llgo_2 [%4]
// LIVE-LABEL: @main.paths
// LIVE-NEXT: _llgo_0 -> _llgo_1 [%1 %2 %4]
// LIVE-NEXT: _llgo_0 -> _llgo_3 [%3 %4]
// LIVE-NEXT: _llgo_1 -> _llgo_4 [%4 %5]
// LIVE-NEXT: _llgo_1 -> _llgo_5 [%1 %4 %5]
// LIVE-NEXT: _llgo_3 -> _llgo_2 [%10 %4]
// LIVE-NEXT: _llgo_4 -> _llgo_2 [%4 %5]
// LIVE-NEXT: _llgo_5 -> _llgo_4 [%4 %5]
// LIVE-NEXT: _llgo_5 -> _llgo_6 []
// LIVE-LABEL: @main.spin
// LIVE-NEXT: _llgo_0 -> _llgo_1 [%0]
// LIVE-NEXT: _llgo_1 -> _llgo_1 [%0 %3]
// LIVE-LABEL: @main.repeated
// LIVE-NEXT: _llgo_0 -> _llgo_1 [%1 %2 %4]
// LIVE-NEXT: _llgo_0 -> _llgo_2 [%3 %4]
// LIVE-NEXT: _llgo_1 -> common.ret []
// LIVE-NEXT: _llgo_1 -> _llgo_2 [%2 %4]
// LIVE-NEXT: _llgo_1 -> _llgo_2 [%2 %4]
// LIVE-NEXT: _llgo_1 -> _llgo_4 [%1 %4]
// LIVE-NEXT: _llgo_2 -> common.ret [%6]
// LIVE-NEXT: _llgo_4 -> common.ret [%1]
