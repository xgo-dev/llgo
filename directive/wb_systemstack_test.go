package directive

import (
	"fmt"
	"slices"
	"testing"
)

func TestParseGoWriteBarrierAndSystemStackDirectives(t *testing.T) {
	src := `package p

type T struct{}
type G[E any] struct{}

//go:nowritebarrier
func noWB() {}

//go:nowritebarrier // trailing comment accepted by gc
func noWBTrailing() {}

//go:nowritebarrierrec
func noWBRec() {}

//go:nowritebarrierrec // trailing comment accepted by gc
func (T) noWBRecMethod() {}

//go:yeswritebarrierrec
func (*T) yesWBRecMethod() {}

//go:systemstack // trailing comment accepted by gc
func (G[E]) sysStackGenericMethod() {}

//go:nosplit
//go:nowritebarrierrec
//go:systemstack
func stackedRuntimeHelper() {}

//go:nowritebarrier
func protoNoWB()

//go:nowritebarrier

func detachedNoWB() {}

//go:nowritebarrierrec

func detachedNoWBRec() {}

//go:yeswritebarrierrec

func detachedYesWBRec() {}

//go:systemstack

func detachedSysStack() {}
`
	for _, scope := range []PackageScope{ScopeUser, ScopeStdPatch, ScopeRuntime} {
		file, fd := parseTestSource(t, src, "linux", "amd64", scope)
		if ds := fd.Diagnostics(); len(ds) != 0 {
			t.Fatalf("scope %v: unexpected diagnostics: %v", scope, ds)
		}

		checkKinds := func(declName string, want []Kind) {
			t.Helper()
			node := findDeclNode(t, file, declName)
			dirs := fd.ForNode(node)
			var got []Kind
			for _, d := range dirs {
				if d.Prefix() != PrefixGo || d.IsInternalOnly() || !d.AllowedIn(ScopeUser) {
					t.Fatalf("scope %v %s: unexpected directive metadata %+v", scope, declName, d)
				}
				got = append(got, d.Kind)
			}
			if !slices.Equal(got, want) {
				t.Fatalf("scope %v %s: kinds = %v, want %v", scope, declName, got, want)
			}
		}

		checkKinds("noWB", []Kind{KindGoNoWriteBarrier})
		checkKinds("noWBTrailing", []Kind{KindGoNoWriteBarrier})
		checkKinds("noWBRec", []Kind{KindGoNoWriteBarrierRec})
		checkKinds("T.noWBRecMethod", []Kind{KindGoNoWriteBarrierRec})
		checkKinds("(*T).yesWBRecMethod", []Kind{KindGoYesWriteBarrierRec})
		checkKinds("G.sysStackGenericMethod", []Kind{KindGoSystemStack})
		checkKinds("stackedRuntimeHelper", []Kind{KindGoNoSplit, KindGoNoWriteBarrierRec, KindGoSystemStack})
		checkKinds("protoNoWB", []Kind{KindGoNoWriteBarrier})
		checkKinds("detachedNoWB", []Kind{KindGoNoWriteBarrier})
		checkKinds("detachedNoWBRec", []Kind{KindGoNoWriteBarrierRec})
		checkKinds("detachedYesWBRec", []Kind{KindGoYesWriteBarrierRec})
		checkKinds("detachedSysStack", []Kind{KindGoSystemStack})
	}

	// Invalid attachments must emit LLGO0102 for all four directives.
	for _, name := range []string{"nowritebarrier", "nowritebarrierrec", "yeswritebarrierrec", "systemstack"} {
		for _, tc := range []struct {
			label string
			src   string
		}{
			{"on_var", fmt.Sprintf("package p\n//go:%s\nvar x int\n", name)},
			{"on_type", fmt.Sprintf("package p\n//go:%s\ntype T struct{}\n", name)},
			{"on_const", fmt.Sprintf("package p\n//go:%s\nconst c = 1\n", name)},
			{"in_body", fmt.Sprintf("package p\nfunc f() {\n//go:%s\n}\n", name)},
		} {
			t.Run(name+"_"+tc.label, func(t *testing.T) {
				_, badFD := parseTestSource(t, tc.src, "linux", "amd64", ScopeUser)
				ds := badFD.Diagnostics()
				if len(ds) != 1 || ds[0].Code != "LLGO0102" {
					t.Fatalf("%s/%s: expected single LLGO0102 diagnostic, got %v", name, tc.label, ds)
				}
			})
		}
	}
}
