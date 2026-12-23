package directive

import (
	"go/ast"
	"testing"

	"github.com/xgo-dev/llgo/diag"
)

func TestFileDirectivesReadOnlyIsolation(t *testing.T) {
	// Nil receiver safety.
	var nilFD *FileDirectives
	if nilFD.All() != nil || nilFD.ForNode(nil) != nil || nilFD.HasCgo() || nilFD.CgoFlags() != nil || nilFD.Diagnostics() != nil {
		t.Fatal("nil FileDirectives must return empty/nil results safely")
	}

	node := &ast.Ident{Name: "F"}
	fd := &FileDirectives{
		all: []Directive{
			{
				Kind:          KindGoLinkname,
				LinkOrigin:    LinkOriginLLVM,
				LLVMIntrinsic: &LLVMIntrinsicSpec{FullName: "llvm.fshl.i32", BaseName: "llvm.fshl", ImmArgIdx: []int{2}},
				Patterns:      []string{"a.txt"},
			},
		},
		byNode: map[ast.Node][]int{node: {0}},
		cgo: &CgoFlags{
			CFLAGS:          []string{"-O2"},
			LLVMConfigCalls: []LLVMConfigReq{{FlagKind: "CFLAGS", Args: []string{"--cflags"}}},
			noEscape:        map[string]bool{"foo": true},
			noCallback:      map[string]bool{"bar": true},
			DarwinFramework: []string{"Security"},
		},
		diags: []diag.Diagnostic{{Code: "LLGO001", Message: "orig"}},
	}

	// Mutating slices/pointers returned by All(), ForNode(), CgoFlags(), and Diagnostics()
	// must never write back into fd.
	all := fd.All()
	all[0].Patterns[0] = "corrupted"
	all[0].LLVMIntrinsic.FullName = "corrupted"
	all[0].LLVMIntrinsic.ImmArgIdx[0] = 99
	all[0].Kind = KindInvalid

	forNode := fd.ForNode(node)
	forNode[0].Patterns[0] = "corrupted2"
	forNode[0].LLVMIntrinsic.ImmArgIdx[0] = 77

	cgo := fd.CgoFlags()
	cgo.CFLAGS[0] = "-O0"
	cgo.LLVMConfigCalls[0].Args[0] = "--evil"
	cgo.DarwinFramework[0] = "Evil"
	cgo.noEscape["foo"] = false

	ds := fd.Diagnostics()
	ds[0].Message = "corrupted"

	checkAll := fd.All()
	if checkAll[0].Kind != KindGoLinkname || checkAll[0].Patterns[0] != "a.txt" ||
		checkAll[0].LLVMIntrinsic.FullName != "llvm.fshl.i32" || checkAll[0].LLVMIntrinsic.ImmArgIdx[0] != 2 {
		t.Fatalf("FileDirectives.All() leaked mutable internal state: %+v", checkAll[0])
	}
	checkCgo := fd.CgoFlags()
	if checkCgo.CFLAGS[0] != "-O2" || checkCgo.LLVMConfigCalls[0].Args[0] != "--cflags" ||
		checkCgo.DarwinFramework[0] != "Security" || !checkCgo.IsNoEscape("foo") || !checkCgo.IsNoCallback("bar") {
		t.Fatalf("FileDirectives.CgoFlags() leaked mutable internal state: %+v", checkCgo)
	}
	if got := fd.Diagnostics()[0].Message; got != "orig" {
		t.Fatalf("FileDirectives.Diagnostics() leaked mutable internal state: %q", got)
	}
}
