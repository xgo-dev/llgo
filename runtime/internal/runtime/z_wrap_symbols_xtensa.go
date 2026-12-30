//go:build xtensa

// Copyright 2025 The llgo Authors. All rights reserved.
// Use of this source code is governed by an Apache-style license that can be
// found in the LICENSE file.

package runtime

// On Xtensa newlib ships a fast assembly memcpy/memset but only the generic
// byte-loop memmove, and LLVM's loop-idiom pass folds Go copy loops into
// memmove calls all over the program IR (beyond the explicit llgoMemmove
// call sites). Wrapping the memmove name redirects every such reference to
// the word-block implementation in _wrap/memmove_riscv32.c. memcpy and memset
// are left alone: newlib's assembly versions are faster than the C word-
// block helpers.
//
// The wrap symbols live in this package's archive: programs that link the
// runtime get both the flags and their providers.
const LLGoPackage = "link: --wrap=memmove"
