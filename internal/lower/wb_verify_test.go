package lower_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/target"
)

func TestNoWriteBarrierDefaultOnVerification(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	opts := lower.Options{
		Target:             spec,
		GCCaps:             gc.ProfilePrecise.Caps(),
		InlineRuntimeHooks: true,
	}

	t.Run("user_direct_nowritebarrier_violation", func(t *testing.T) {
		const src = `package p
type Box struct { P *int }
//go:nowritebarrier
func badStore(b *Box, p *int) { b.P = p }
`
		pkg := buildGoIRFromSource(t, "example.com/p", src, spec, directive.ScopeUser)
		_, err := lower.Run(pkg, nil, opts)
		if err == nil {
			t.Fatal("expected compile-time error for heap pointer store in //go:nowritebarrier function")
		}
		if !strings.Contains(err.Error(), "LLGO0174") {
			t.Fatalf("expected LLGO0174 diagnostic, got: %v", err)
		}
	})

	t.Run("user_transitive_nowritebarrierrec_violation", func(t *testing.T) {
		const src = `package p
type Box struct { P *int }
//go:noinline
func leafMutate(b *Box, p *int) { b.P = p }
//go:noinline
func midHelper(b *Box, p *int) { leafMutate(b, p) }
//go:nowritebarrierrec
func entry(b *Box, p *int) { midHelper(b, p) }
`
		pkg := buildGoIRFromSource(t, "example.com/p", src, spec, directive.ScopeUser)
		_, err := lower.Run(pkg, nil, opts)
		if err == nil {
			t.Fatal("expected compile-time error for transitive WB in //go:nowritebarrierrec function")
		}
		if !strings.Contains(err.Error(), "LLGO0175") ||
			!strings.Contains(err.Error(), "example.com/p.entry -> example.com/p.midHelper -> example.com/p.leafMutate") {
			t.Fatalf("expected LLGO0175 with call chain, got: %v", err)
		}
	})

	t.Run("user_yeswritebarrierrec_stops_recursion", func(t *testing.T) {
		const src = `package p
type Box struct { P *int }
//go:yeswritebarrierrec
//go:noinline
func allowedMutate(b *Box, p *int) { b.P = p }
//go:nowritebarrierrec
func entry(b *Box, p *int) { allowedMutate(b, p) }
`
		pkg := buildGoIRFromSource(t, "example.com/p", src, spec, directive.ScopeUser)
		if _, err := lower.Run(pkg, nil, opts); err != nil {
			t.Fatalf("//go:yeswritebarrierrec boundary should be permitted: %v", err)
		}
	})

	t.Run("user_scalar_store_in_nowritebarrier_allowed", func(t *testing.T) {
		const src = `package p
type Counter struct { N int64 }
//go:nowritebarrierrec
func inc(c *Counter) { c.N++ }
`
		pkg := buildGoIRFromSource(t, "example.com/p", src, spec, directive.ScopeUser)
		if _, err := lower.Run(pkg, nil, opts); err != nil {
			t.Fatalf("scalar-only //go:nowritebarrierrec should succeed: %v", err)
		}
	})

	t.Run("runtime_explicit_wb_in_nowritebarrierrec_rejected", func(t *testing.T) {
		const src = `package runtime
import "unsafe"
func rtAtomicStorePtrWB(dst *unsafe.Pointer, val unsafe.Pointer)
//go:noinline
func mutatorStep(dst *unsafe.Pointer, val unsafe.Pointer) {
	rtAtomicStorePtrWB(dst, val)
}
//go:nowritebarrierrec
func stwRoot(dst *unsafe.Pointer, val unsafe.Pointer) {
	mutatorStep(dst, val)
}
`
		pkg := buildGoIRFromSource(t, "runtime", src, spec, directive.ScopeRuntime)
		_, err := lower.Run(pkg, nil, opts)
		if err == nil {
			t.Fatal("expected compile-time error for runtime //go:nowritebarrierrec reaching rtAtomicStorePtrWB")
		}
		if !strings.Contains(err.Error(), "LLGO0175") || !strings.Contains(err.Error(), "runtime.rtAtomicStorePtrWB") {
			t.Fatalf("expected LLGO0175 naming runtime.rtAtomicStorePtrWB, got: %v", err)
		}
	})
}
