package llvm

import (
	"github.com/xgo-dev/llgo/internal/lir"
)

const tlsAddrIntrinsic = "llvm.threadlocal.address.p0"

// emitTLSSymAddr materializes the address of a thread-local global uniformly
// across all platforms via @llvm.threadlocal.address.p0 so LLVM CSEs and keeps
// the TLS base pointer in a register across calls. On 64-bit native targets,
// Stage 6 pins &runtime.gTLS in ptr swiftself %tls (ARM64 x20 / AMD64 r13)
// across all Go/runtime functions so OS-TLS materialization runs strictly at
// C-to-Go entry boundaries, retiring the legacy Darwin cold-TLS helper path.
func (e *emitter) emitTLSSymAddr(fs *funcState, v *lir.Value) error {
	e.registerIntrinsic(tlsAddrIntrinsic, "ptr", []string{"ptr"}, nil)
	if v.AuxInt != 0 {
		base := fs.nextTmp("tls")
		e.out.WriteString("  ")
		e.out.WriteString(base)
		e.out.WriteString(" = call ptr ")
		e.writeQuoteSym(tlsAddrIntrinsic)
		e.out.WriteString("(ptr ")
		e.writeQuoteSym(v.AuxSym)
		e.out.WriteString(")\n")
		e.out.WriteString("  ")
		e.writeValDef(fs, v.ID)
		e.out.WriteString(" = getelementptr i8, ptr ")
		e.out.WriteString(base)
		e.out.WriteString(", ")
		e.out.WriteString(e.rt.addrIntType)
		e.out.WriteByte(' ')
		e.out.WriteInt(v.AuxInt)
		e.out.WriteByte('\n')
		return nil
	}
	e.out.WriteString("  ")
	e.writeValDef(fs, v.ID)
	e.out.WriteString(" = call ptr ")
	e.writeQuoteSym(tlsAddrIntrinsic)
	e.out.WriteString("(ptr ")
	e.writeQuoteSym(v.AuxSym)
	e.out.WriteString(")\n")
	return nil
}
