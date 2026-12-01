// Copyright 2026 The XGo Authors (xgo.dev). All rights reserved.
// Use of this source code is governed by the Apache License, Version 2.0.

package build

/*
// LLVM's stable C API exposes direct module alias and IFunc list heads, which
// catches aliases whose aliasee is an absolute constant expression (such as
// inttoptr) as well as IFuncs without relying on global/function use-lists.
extern void *LLVMGetFirstGlobalAlias(void *);
extern void *LLVMGetFirstGlobalIFunc(void *);

static int llgoModuleHasGlobalIndirectSymbol(void *mod) {
	return LLVMGetFirstGlobalAlias(mod) != (void *)0 ||
		LLVMGetFirstGlobalIFunc(mod) != (void *)0;
}
*/
import "C"

import (
	"unsafe"

	gllvm "github.com/xgo-dev/llvm"
)

// moduleHasGlobalIndirectSymbol reports whether mod defines any GlobalAlias or
// GlobalIFunc by directly querying LLVM's module alias and IFunc tables.
func moduleHasGlobalIndirectSymbol(mod gllvm.Module) bool {
	if mod.IsNil() {
		return false
	}
	return C.llgoModuleHasGlobalIndirectSymbol(unsafe.Pointer(mod.C)) != 0
}
