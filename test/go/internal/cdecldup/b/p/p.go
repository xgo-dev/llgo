package p

// F is a native //llgo:cdecl function pointer type with the exact same
// short package name ("p") and type name ("F") as cdecldup/a/p.F.
//
//llgo:cdecl
type F func(int) int

func Impl(x int) int { return x + 200 }
