package goir

import (
	"go/token"
	"testing"

	"github.com/xgo-dev/llgo/directive"
)

func TestApplyTrimPathAndVarBuiltinHelpers(t *testing.T) {
	cases := []struct {
		file, trim, want string
	}{
		{"", "/a=>b", ""},
		{"/a/x.go", "", "/a/x.go"},
		{"/a/b/main.go", " ; =>ignored ; /a/b=>mod/pkg", "mod/pkg/main.go"},
		{"/a/b/main.go", "/a/b=>", "main.go"},
		{"/a/b/main.go", "/a/b", "main.go"},
		{"/a/b", "/a/b=>mod/pkg", "mod/pkg"},
		{"/a/b", "/a/b", ""},
		{"/other/main.go", "/a/b=>mod/pkg", "/other/main.go"},
		{`C:\src\app\main.go`, `C:\src\app=>example.com/app`, "example.com/app/main.go"},
		{`C:\src\app\main.go`, "", "C:/src/app/main.go"},
		{`C:\abs\other.xgo`, `C:\src\app=>example.com/app`, "C:/abs/other.xgo"},
	}
	for _, tc := range cases {
		if got := applyTrimPath(tc.file, tc.trim); got != tc.want {
			t.Errorf("applyTrimPath(%q, %q) = %q, want %q", tc.file, tc.trim, got, tc.want)
		}
	}

	var nilBuilder *pkgBuilder
	if got := nilBuilder.sourceFileAt(token.NoPos); got != "" {
		t.Fatalf("nilBuilder.sourceFileAt = %q, want empty", got)
	}
	if got := nilBuilder.sourceLineAt(token.NoPos); got != 0 {
		t.Fatalf("nilBuilder.sourceLineAt = %d, want 0", got)
	}
	if op := (&pkgBuilder{}).varBuiltin(nil); op != directive.BuiltinNone {
		t.Fatalf("varBuiltin(nil) = %v, want BuiltinNone", op)
	}
	if v, op := (&staticInitEncoder{}).lookupVarBuiltin(nil); v != nil || op != directive.BuiltinNone {
		t.Fatalf("lookupVarBuiltin(nil) = (%v, %v), want (nil, BuiltinNone)", v, op)
	}
}
