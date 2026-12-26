package targetlower

import (
	"fmt"
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// LowerLinuxSyscall lowers `//go:linkname ... llgointernal.syscall` calls into direct
// kernel inline-assembly traps (zero libc dependency) for Linux architectures.
func (e *Emitter) LowerLinuxSyscall(v goir.Value) error {
	goos, goarch := "", ""
	if e.Target != nil {
		goos = e.Target.GOOS
		goarch = e.Target.GOARCH
	}
	if goos != "linux" {
		return fmt.Errorf("lower llgointernal.syscall: unsupported GOOS %q (only linux is supported)", goos)
	}
	nArgs := v.NumArgs()
	if nArgs < 1 || nArgs > 7 {
		return fmt.Errorf("lower llgointernal.syscall: expected 1..7 arguments (num + up to 6 args), got %d", nArgs)
	}

	var tmpl, retReg, clobbers string
	var inRegs []string
	switch goarch {
	case "amd64":
		tmpl = "syscall"
		retReg = "={rax}"
		inRegs = []string{"{rax}", "{rdi}", "{rsi}", "{rdx}", "{r10}", "{r8}", "{r9}"}
		clobbers = "~{rcx},~{r11},~{memory},~{dirflag},~{fpsr},~{flags}"
	case "arm64":
		tmpl = "svc #0"
		retReg = "={x0}"
		inRegs = []string{"{x8}", "{x0}", "{x1}", "{x2}", "{x3}", "{x4}", "{x5}"}
		clobbers = "~{memory}"
	case "386":
		if nArgs > 6 {
			return fmt.Errorf("lower llgointernal.syscall: linux/386 inline syscall supports at most 5 data args, got %d", nArgs-1)
		}
		tmpl = "int $$0x80"
		retReg = "={eax}"
		inRegs = []string{"{eax}", "{ebx}", "{ecx}", "{edx}", "{esi}", "{edi}"}
		clobbers = "~{memory},~{dirflag},~{fpsr},~{flags}"
	case "arm":
		tmpl = "svc #0"
		retReg = "={r0}"
		inRegs = []string{"{r7}", "{r0}", "{r1}", "{r2}", "{r3}", "{r4}", "{r5}"}
		clobbers = "~{memory}"
	default:
		return fmt.Errorf("lower llgointernal.syscall: unsupported GOARCH %q", goarch)
	}

	resTypes := e.DataResultType(v)
	if len(resTypes) > 1 {
		return fmt.Errorf("lower llgointernal.syscall: expected 0 or 1 result, got %d", len(resTypes))
	}

	args := make([]ssa.ValueID, nArgs)
	for i := range nArgs {
		args[i] = e.CoerceToWord(v.Arg(i), e.GetVal(v.ArgID(i)))
	}

	// Always capture the kernel return register as an output (discarded when
	// the Go declaration has no return value) so LLVM never assumes the input
	// register (rax/x0/eax/r0) survived the trap unchanged.
	physRet := e.WordT
	if len(resTypes) == 1 {
		var err error
		physRet, err = e.LowerSSAType(resTypes[0].ID())
		if err != nil {
			return err
		}
	}
	constraints := make([]string, 0, nArgs+2)
	constraints = append(constraints, retReg)
	constraints = append(constraints, inRegs[:nArgs]...)
	constraints = append(constraints, clobbers)

	auxSym := tmpl + "\x00" + strings.Join(constraints, ",")
	// AuxInt bit 0 marks inline asm with sideeffect.
	asmID := e.LIRFn.AddValue(e.CurBlk, lir.OpInlineAsm, physRet, 1, auxSym, args...)
	e.LIRFn.Value(asmID).AddFlags(lir.FlagNoUnwind)
	if len(resTypes) == 1 {
		e.Bind(v, asmID)
	}
	return nil
}
