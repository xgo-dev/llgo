package directive

import "testing"

func TestDirectiveCallConvTableExhaustive(t *testing.T) {
	all := AllCallConvs()
	if len(all) != int(callConvCount) {
		t.Fatalf("AllCallConvs() len = %d, want %d", len(all), callConvCount)
	}
	seenNames := make(map[string]CallConv, len(all))
	for _, cc := range all {
		if !cc.Valid() {
			t.Fatalf("CallConv(%d) must be Valid()", cc)
		}
		name := cc.String()
		if name == "" || name == "unknown" {
			t.Fatalf("CallConv(%d) has invalid name %q", cc, name)
		}
		if prev, dup := seenNames[name]; dup {
			t.Fatalf("duplicate CallConv name %q for %d and %d", name, prev, cc)
		}
		seenNames[name] = cc

		if cc.IsNative() {
			gotCC, ok := CallConvFromLinkOrigin(cc.LinkOrigin())
			if !ok || gotCC != cc {
				t.Fatalf("CallConvFromLinkOrigin(%v) = (%v, %v), want (%v, true)", cc.LinkOrigin(), gotCC, ok, cc)
			}
			gotKindCC, ok := CallConvFromDirectiveKind(callConvInfos[cc].directiveKind)
			if !ok || gotKindCC != cc {
				t.Fatalf("CallConvFromDirectiveKind(%v) = (%v, %v), want (%v, true)", callConvInfos[cc].directiveKind, gotKindCC, ok, cc)
			}
		} else if cc.SupportsNativeVariadic() || cc.WindowsOnly() || cc.CAttr() != "" {
			t.Fatalf("non-native CallConv(%v) must not set native-only attributes", cc)
		}
	}

	if CallConvGo.IsNative() || !CallConvGo.AllowsVariadic() || CallConvGo.SupportsNativeVariadic() {
		t.Fatalf("unexpected CallConvGo metadata")
	}
	if !CallConvCdecl.IsNative() || !CallConvCdecl.AllowsVariadic() || !CallConvCdecl.SupportsNativeVariadic() || CallConvCdecl.WindowsOnly() || CallConvCdecl.CAttr() != "" {
		t.Fatalf("unexpected CallConvCdecl metadata")
	}
	if !CallConvStdcall.IsNative() || CallConvStdcall.AllowsVariadic() || CallConvStdcall.SupportsNativeVariadic() || !CallConvStdcall.WindowsOnly() || CallConvStdcall.CAttr() != "__stdcall" {
		t.Fatalf("unexpected CallConvStdcall metadata")
	}

	// Negative / out-of-range checks.
	for _, bad := range []CallConv{callConvCount, CallConv(99), CallConv(255)} {
		if bad.Valid() || bad.IsNative() || bad.AllowsVariadic() || bad.SupportsNativeVariadic() || bad.WindowsOnly() {
			t.Fatalf("invalid CallConv(%d) must report false for all predicates", bad)
		}
		if bad.String() != "unknown" || bad.CAttr() != "" || bad.LinkOrigin() != LinkOriginGo {
			t.Fatalf("invalid CallConv(%d) returned unexpected fallback metadata", bad)
		}
	}
	if _, ok := CallConvFromLinkOrigin(LinkOriginGo); ok {
		t.Fatal("CallConvFromLinkOrigin(LinkOriginGo) must return false")
	}
	if _, ok := CallConvFromLinkOrigin(LinkOriginLLVM); ok {
		t.Fatal("CallConvFromLinkOrigin(LinkOriginLLVM) must return false")
	}
	if _, ok := CallConvFromDirectiveKind(KindInvalid); ok {
		t.Fatal("CallConvFromDirectiveKind(KindInvalid) must return false")
	}
	if _, ok := CallConvFromDirectiveKind(KindLLGoLink); ok {
		t.Fatal("CallConvFromDirectiveKind(KindLLGoLink) must return false")
	}
}
