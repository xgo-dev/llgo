//go:build llgo && baremetal

// GOROOT's math/big/arith_decl.go declares the multi-precision vector
// helpers addVV, subVV, lshVU, rshVU, mulAddVWW and addMulVVWW without
// bodies: they are implemented in arith_$GOARCH.s, and neither riscv32 nor
// xtensa has an assembly file. This overlay replaces arith_decl.go with the
// pure-Go *_g implementations from arith.go, keeping shlVU and addMulVVW as
// in GOROOT.

package big

func addVV(z, x, y []Word) (c Word) {
	return addVV_g(z, x, y)
}

func subVV(z, x, y []Word) (c Word) {
	return subVV_g(z, x, y)
}

func shlVU(z, x []Word, s uint) (c Word) {
	if s == 0 {
		copy(z, x)
		return 0
	}
	return lshVU(z, x, s)
}

func lshVU(z, x []Word, s uint) (c Word) {
	return lshVU_g(z, x, s)
}

func rshVU(z, x []Word, s uint) (c Word) {
	return rshVU_g(z, x, s)
}

func mulAddVWW(z, x []Word, m, a Word) (c Word) {
	return mulAddVWW_g(z, x, m, a)
}

func addMulVVW(z, x []Word, y Word) (c Word) {
	return addMulVVWW(z, z, x, y, 0)
}

func addMulVVWW(z, x, y []Word, m, a Word) (c Word) {
	return addMulVVWW_g(z, x, y, m, a)
}
