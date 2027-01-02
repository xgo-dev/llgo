//go:build llgo && baremetal

package runtime

// The LLVM IR trampolines for reflect.makeFuncStub and reflect.methodValueCall
// are emitted by internal/plan9asm from reflect/asm_<arch>.s, which has no
// riscv32 or xtensa variant. These link-time stubs keep reflect (and every
// package importing it) linkable; calling a reflect.MakeFunc result or a
// reflect method value fails explicitly instead of jumping to address zero.

//go:linkname reflectMakeFuncStub reflect.makeFuncStub
func reflectMakeFuncStub() {
	gopanic(plainError("reflect.MakeFunc is not supported on bare metal"))
}

//go:linkname reflectMethodValueCall reflect.methodValueCall
func reflectMethodValueCall() {
	gopanic(plainError("reflect method values are not supported on bare metal"))
}
