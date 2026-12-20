package dep

import _ "unsafe"

type g struct{ id int }

var gp g
var Result int32

//go:linkname park llgo.park
func park(gp *g)

func F()                { park(&gp) }
func Add(x int32) int32 { return x + 1 }

func Read() { Result = 1 }

//llgo:coro Read
func readCoro() { park(&gp); Result = 2 }

//llgo:nocoro
func Pinned() { park(&gp) }

func Apply(fn func()) { fn() }
