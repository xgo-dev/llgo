// LITTEST
// Scope: common
package main

import "reflect"

// SYMBOL-DAG: main{{.*}}S{{.*}}Changed
// SYMBOL-DAG: main{{.*}}S{{.*}}Second

type S struct{}

//go:noinline
func (S) First() string { return "first" }

//go:noinline
func (S) Second() string { return "second" }

//go:noinline
func (S) Changed() string { return "changed" }

var names = [2]string{"First", "Second"}

//go:noinline
func setName(i int, name string) { names[i] = name }

func main() {
	setName(0, "Changed")
	v := reflect.ValueOf(S{})
	for _, name := range names {
		setName(1, "Changed")
		println(v.MethodByName(name).Call(nil)[0].String())
	}
}
