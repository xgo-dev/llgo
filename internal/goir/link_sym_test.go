package goir

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
)

func TestCanonicalLinkTargetSym(t *testing.T) {
	cases := []struct {
		origin    directive.LinkOrigin
		in        string
		curPkg    string
		hasParams bool
		want      string
	}{
		// Cross-package Go value-receiver methods (gc syntax -> LLGo canonical syntax)
		{directive.LinkOriginGo, "reflect.Value.abiType", "example.com/app", true, "(reflect.Value).abiType"},
		{directive.LinkOriginGo, "reflect.Value.abiTypeSlow", "example.com/app", true, "(reflect.Value).abiTypeSlow"},
		{directive.LinkOriginGo, "time.Time.abs", "example.com/app", true, "(time.Time).abs"},
		{directive.LinkOriginGo, "net/http.serverHandler.ServeHTTP", "example.com/app", true, "(net/http.serverHandler).ServeHTTP"},
		{directive.LinkOriginGo, "simd/archsimd.Int32x4.permuteScalars", "example.com/app", true, "(simd/archsimd.Int32x4).permuteScalars"},
		// Cross-package Go pointer-receiver methods (gc syntax -> LLGo canonical syntax)
		{directive.LinkOriginGo, "reflect.(*rtype).Align", "example.com/app", true, "(*reflect.rtype).Align"},
		{directive.LinkOriginGo, "net/http.(*Transport).RoundTrip", "example.com/app", true, "(*net/http.Transport).RoundTrip"},
		{directive.LinkOriginGo, "go/types.(*Checker).infer", "example.com/app", true, "(*go/types.Checker).infer"},
		// Same-package badlinkname push-stubs must remain untouched
		{directive.LinkOriginGo, "reflect.(*Value).pointer", "reflect", true, "reflect.(*Value).pointer"},
		{directive.LinkOriginGo, "reflect.(*rtype).Align", "reflect", true, "reflect.(*rtype).Align"},
		{directive.LinkOriginGo, "reflect.Value.abiType", "reflect", true, "reflect.Value.abiType"},
		// Already canonical LLGo syntax, ordinary functions, versioned pkgs, or 0-param funcs
		{directive.LinkOriginGo, "(*internal/sync.Mutex).lockSlow", "example.com/app", true, "(*internal/sync.Mutex).lockSlow"},
		{directive.LinkOriginGo, "(reflect.Value).abiType", "example.com/app", true, "(reflect.Value).abiType"},
		{directive.LinkOriginGo, "reflect.unsafe_New", "example.com/app", true, "reflect.unsafe_New"},
		{directive.LinkOriginGo, "runtime.nanotime", "example.com/app", false, "runtime.nanotime"},
		{directive.LinkOriginGo, "pkg/sub..inittask", "example.com/app", true, "pkg/sub..inittask"},
		{directive.LinkOriginGo, "gopkg.in/yaml.v3.Unmarshal", "example.com/app", true, "gopkg.in/yaml.v3.Unmarshal"},
		{directive.LinkOriginGo, "reflect.Value.abiType", "example.com/app", false, "reflect.Value.abiType"},
		// Non-Go origins must never be rewritten
		{directive.LinkOriginLLVM, "llvm.abs.i32", "example.com/app", true, "llvm.abs.i32"},
		{directive.LinkOriginC, "foo.bar.baz", "example.com/app", true, "foo.bar.baz"},
		{directive.LinkOriginStdcall, "kernel32.Sleep.Ex", "example.com/app", true, "kernel32.Sleep.Ex"},
	}
	for _, tc := range cases {
		if got := canonicalLinkTargetSym(tc.origin, tc.in, tc.curPkg, tc.hasParams); got != tc.want {
			t.Errorf("canonicalLinkTargetSym(%v, %q, %q, %v) = %q, want %q",
				tc.origin, tc.in, tc.curPkg, tc.hasParams, got, tc.want)
		}
	}
}
