package compiler

import (
	"bytes"
	"crypto/sha256"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
)

// In each snapshot both branches return a constant defined only in the
// left branch. The shape and checksums are valid but dominance is not.
func TestCompilerReplyVerification(t *testing.T) {
	goir.SetVerifyModeForTest(-1)
	lir.SetVerifyModeForTest(-1)
	defer goir.SetVerifyModeForTest(0)
	defer lir.SetVerifyModeForTest(0)

	pkg := goir.NewPackage("p", 8, 8)
	i := pkg.AddBasicType(goir.TypeInt32)
	flag := pkg.AddBasicType(goir.TypeBool)
	sig := pkg.AddFuncType([]goir.TypeID{flag}, []goir.TypeID{i}, directive.CallConvGo, false)
	fn := pkg.NewFuncBuilder("p.f", sig)
	entry, left, right := fn.NewBlock(), fn.NewBlock(), fn.NewBlock()
	entry.Set(goir.If(fn.Param(0), left.BlockID(), right.BlockID()))
	x := left.AddConstInt(i, 1)
	left.Set(goir.Ret(x.ID()))
	right.Set(goir.Ret(x.ID()))
	pkg.AddFunc(fn)
	pkg.Freeze()
	snapshot, err := goir.EncodePackage(pkg)
	if err != nil {
		t.Fatal(err)
	}

	unit := lir.NewCGU("p", 8)
	i1 := unit.AddType(lir.PhysI1, 1, 1)
	i32 := unit.AddType(lir.PhysI32, 4, 4)
	f := unit.AddFunc(lir.FuncSpec{Sym: "p.f", Sig: lir.FuncSig{Results: []lir.TypeID{i32}}})
	a, b, c := f.AddBlock(), f.AddBlock(), f.AddBlock()
	cond := f.AddValue(a, lir.OpConstInt, i1, 1, "")
	f.SetBlock(a, lir.BlockIf, []lir.ValueID{cond}, []lir.BlockID{b, c})
	v := f.AddValue(b, lir.OpConstInt, i32, 1, "")
	f.SetBlock(b, lir.BlockRet, []lir.ValueID{v}, nil)
	f.SetBlock(c, lir.BlockRet, []lir.ValueID{v}, nil)
	unit.Freeze()
	raw, err := lir.EncodeCGU(unit)
	if err != nil {
		t.Fatal(err)
	}

	self, err := NewSelfExec("-action")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := self.decodePackageReply(snapshot); err != nil || !got.IsFrozen() {
		t.Fatalf("local GoIR reply: %v", err)
	}
	if got, err := self.decodeCGUReply(raw); err != nil || !got.IsFrozen() {
		t.Fatalf("local LIR reply: %v", err)
	}
	wantError := func(err error, fragment string) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), fragment) {
			t.Fatalf("got %v, want %q", err, fragment)
		}
	}
	corrupt := func(data []byte) []byte {
		out := bytes.Clone(data)
		out[len(out)-1] ^= 1
		return out
	}
	_, err = self.decodePackageReply(corrupt(snapshot))
	wantError(err, "checksum")
	_, err = self.decodeCGUReply(corrupt(raw))
	wantError(err, "checksum")

	// A valid transport checksum is insufficient. Verify the CGU's
	// canonical digest even on the production reply path.
	bad := bytes.Clone(raw)
	off := bytes.Index(bad, unit.Hash[:])
	if off < 0 {
		t.Fatal("missing CGU digest")
	}
	bad[off] ^= 1
	end := len(bad) - sha256.Size
	sum := sha256.Sum256(bad[:end])
	copy(bad[end:], sum[:])
	_, err = self.decodeCGUReply(bad)
	wantError(err, "content hash mismatch")

	_, err = goir.DecodeImport(snapshot)
	wantError(err, "does not dominate")
	strict := func(worker *Exec) {
		t.Helper()
		_, err := worker.decodePackageReply(snapshot)
		wantError(err, "does not dominate")
		_, err = worker.decodeCGUReply(raw)
		wantError(err, "does not dominate")
	}
	strict(&Exec{Path: self.Path})
	changed := *self
	changed.Path = t.TempDir()
	strict(&changed)
	goir.PushVerify()
	defer goir.PopVerify()
	lir.PushVerify()
	defer lir.PopVerify()
	strict(self)
}

// Generate each malformed input through the real encoder so transport
// checksums and the LIR content hash are valid.
func TestCompilerReplyStructure(t *testing.T) {
	goir.SetVerifyModeForTest(-1)
	lir.SetVerifyModeForTest(-1)
	defer goir.SetVerifyModeForTest(0)
	defer lir.SetVerifyModeForTest(0)
	self, err := NewSelfExec("-action")
	if err != nil {
		t.Fatal(err)
	}

	t.Run("GoIR use before definition", func(t *testing.T) {
		p := goir.NewPackage("p", 8, 8)
		i := p.AddBasicType(goir.TypeInt32)
		f := p.NewFuncBuilder("p.f", p.AddFuncType(nil, []goir.TypeID{i}, directive.CallConvGo, false))
		b := f.NewBlock()
		x := b.AddConstInt(i, 1)
		sum := b.AddOp(goir.OpAdd, i, 0, 0, 0, 0, x.ID(), x.ID())
		sum.SetArg(1, b.AddConstInt(i, 2).ID())
		b.Set(goir.Ret(sum.ID()))
		p.AddFunc(f)
		p.Freeze()
		data, err := goir.EncodePackage(p)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := self.decodePackageReply(data); err == nil || !strings.Contains(err.Error(), "before its definition") {
			t.Fatalf("GoIR use before definition: %v", err)
		}
	})

	t.Run("LIR use before definition", func(t *testing.T) {
		u := lir.NewCGU("p", 8)
		i := u.AddType(lir.PhysI32, 4, 4)
		f := u.AddFunc(lir.FuncSpec{Sym: "p.f", Sig: lir.FuncSig{Results: []lir.TypeID{i}}})
		b := f.AddBlock()
		x := f.AddValue(b, lir.OpConstInt, i, 1, "")
		sum := f.AddValue(b, lir.OpIAdd, i, 0, "", x, x)
		f.SetValueArgs(sum, x, f.AddValue(b, lir.OpConstInt, i, 2, ""))
		f.SetBlock(b, lir.BlockRet, []lir.ValueID{sum}, nil)
		u.Freeze()
		data, err := lir.EncodeCGU(u)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := self.decodeCGUReply(data); err == nil || !strings.Contains(err.Error(), "before its definition") {
			t.Fatalf("LIR use before definition: %v", err)
		}
	})

	t.Run("GoIR stale memory after store", func(t *testing.T) {
		p := goir.NewPackage("p", 8, 8)
		i := p.AddBasicType(goir.TypeInt32)
		ptr := p.AddPointerType(i)
		f := p.NewFuncBuilder("p.f", p.AddFuncType([]goir.TypeID{ptr}, []goir.TypeID{i}, directive.CallConvGo, false))
		b := f.NewBlock()
		addr, mem := f.Param(0), f.InitMem()
		b.AddOp(goir.OpStore, p.MemType(), mem, 0, 0, 0, addr, b.AddConstInt(i, 1).ID())
		// The store produced a new memory token. The load uses the old one.
		load := b.AddOp(goir.OpLoad, i, mem, 0, 0, 0, addr)
		b.Set(goir.Ret(load.ID()))
		p.AddFunc(f)
		p.Freeze()
		data, err := goir.EncodePackage(p)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := self.decodePackageReply(data); err == nil || !strings.Contains(err.Error(), "consumes stale memory") {
			t.Fatalf("GoIR load after store: %v", err)
		}
	})
}
