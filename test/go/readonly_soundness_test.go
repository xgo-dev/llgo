/*
 * Copyright (c) 2026 The XGo Authors (xgo.dev). All rights reserved.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package gotest

import (
	"testing"

	"github.com/xgo-dev/llgo/test/go/internal/rohelper"
)

type roLocalBox struct {
	P *int
}

type roBigBox struct {
	Pad [320]byte
	P   *int
}

var roGlobalIntPtr *int

//go:noinline
func roMutateDeferClosure(dstStr *string, dstInt *int) {
	defer func() {
		*dstStr = "deferred-ok"
		*dstInt = 104
	}()
}

//go:noinline
func roMutateDeferMixedUnbox(dst *int, src *int) {
	defer func(ro *int) {
		*dst = *ro + 7
	}(src)
}

//go:noinline
func roMutateImmediateClosure(dst *int) {
	func() {
		*dst = 88
	}()
}

//go:noinline
func roMutateLocalBoxSamePkg(b *roLocalBox, v int) {
	*b.P = v
}

//go:noinline
func roViaLocalBoxSamePkg(dst *int) {
	b := roLocalBox{P: dst}
	roMutateLocalBoxSamePkg(&b, 31)
}

//go:noinline
func roViaLocalBoxCrossPkg(dst *int, dstStr *string) {
	b := rohelper.Box{P: dst, S: dstStr}
	rohelper.MutateBox(&b, 57, "cross-box")
}

//go:noinline
func roViaDoublePtrCrossPkg(pp **int) {
	rohelper.SetInt(*pp, 73)
}

//go:noinline
func roMutateGlobalPtr() {
	*roGlobalIntPtr = 91
}

//go:noinline
func roViaGlobalEscape(dst *int) {
	roGlobalIntPtr = dst
	roMutateGlobalPtr()
}

//go:noinline
func roViaLargeHeapBox(dst *int) {
	b := &roBigBox{P: dst}
	*b.P = 64
}

//go:noinline
func roViaCrossPkgReturnField(dst *int) {
	b := rohelper.Box{P: dst}
	q := rohelper.ReturnField(&b)
	*q = 49
}

//go:noinline
func roIdentitySamePkg(x *int) *int {
	return x
}

//go:noinline
func roDrainOne(ch chan int) int {
	return <-ch
}

//go:noinline
func roReadOnlyPositive(src *int) int {
	b := rohelper.Box{P: src}
	return rohelper.ReadBox(&b) + rohelper.ReadInt(src)
}

func TestReadOnlyParamSoundness(t *testing.T) {
	t.Run("DeferClosure", func(t *testing.T) {
		var s string
		var n int
		roMutateDeferClosure(&s, &n)
		if s != "deferred-ok" || n != 104 {
			t.Fatalf("got (%q, %d), want (\"deferred-ok\", 104)", s, n)
		}
	})

	t.Run("DeferMixedUnbox", func(t *testing.T) {
		src := 35
		dst := 0
		roMutateDeferMixedUnbox(&dst, &src)
		if dst != 42 || src != 35 {
			t.Fatalf("got dst=%d src=%d, want dst=42 src=35", dst, src)
		}
	})

	t.Run("ImmediateClosure", func(t *testing.T) {
		n := 0
		roMutateImmediateClosure(&n)
		if n != 88 {
			t.Fatalf("got %d, want 88", n)
		}
	})

	t.Run("LocalStructSamePkg", func(t *testing.T) {
		n := 0
		roViaLocalBoxSamePkg(&n)
		if n != 31 {
			t.Fatalf("got %d, want 31", n)
		}
	})

	t.Run("LocalStructCrossPkg", func(t *testing.T) {
		n := 0
		s := ""
		roViaLocalBoxCrossPkg(&n, &s)
		if n != 57 || s != "cross-box" {
			t.Fatalf("got (%d, %q), want (57, \"cross-box\")", n, s)
		}
	})

	t.Run("DoublePtrCrossPkg", func(t *testing.T) {
		n := 0
		ptr := &n
		roViaDoublePtrCrossPkg(&ptr)
		if n != 73 {
			t.Fatalf("got %d, want 73", n)
		}
	})

	t.Run("GlobalEscapeAndMutate", func(t *testing.T) {
		n := 0
		roViaGlobalEscape(&n)
		roGlobalIntPtr = nil
		if n != 91 {
			t.Fatalf("got %d, want 91", n)
		}
	})

	t.Run("LargeHeapBox", func(t *testing.T) {
		n := 0
		roViaLargeHeapBox(&n)
		if n != 64 {
			t.Fatalf("got %d, want 64", n)
		}
	})

	t.Run("CrossPkgReturnField", func(t *testing.T) {
		n := 0
		roViaCrossPkgReturnField(&n)
		if n != 49 {
			t.Fatalf("got %d, want 49", n)
		}
	})

	t.Run("IdentityReturnedPtr", func(t *testing.T) {
		x := 1
		q := roIdentitySamePkg(&x)
		*q = 42
		if x != 42 {
			t.Fatalf("same-pkg identity: got %d, want 42", x)
		}
		y := 2
		r := rohelper.IdentityPtr(&y)
		*r = 99
		if y != 99 {
			t.Fatalf("cross-pkg identity: got %d, want 99", y)
		}
	})

	t.Run("ChannelRecvMutatesLen", func(t *testing.T) {
		ch := make(chan int, 1)
		ch <- 12
		got := roDrainOne(ch)
		if got != 12 || len(ch) != 0 {
			t.Fatalf("got val=%d len=%d, want val=12 len=0", got, len(ch))
		}
	})

	t.Run("ReadOnlyPositiveControl", func(t *testing.T) {
		v := 21
		if got := roReadOnlyPositive(&v); got != 42 || v != 21 {
			t.Fatalf("got (%d, v=%d), want (42, v=21)", got, v)
		}
	})
}
