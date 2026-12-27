package llvm

import (
	"strconv"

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
	dst := fs.valExpr[int(v.ID)]
	base := dst
	if v.AuxInt != 0 {
		base = fs.nextTmp("tls")
	}
	e.registerIntrinsic(tlsAddrIntrinsic, "ptr", []string{"ptr"}, nil)
	e.out.WriteString("  ")
	e.out.WriteString(base)
	e.out.WriteString(" = call ptr ")
	e.out.WriteString(quoteSym(tlsAddrIntrinsic))
	e.out.WriteString("(ptr ")
	e.out.WriteString(quoteSym(v.AuxSym))
	e.out.WriteString(")\n")
	if v.AuxInt != 0 {
		e.out.WriteString("  ")
		e.out.WriteString(dst)
		e.out.WriteString(" = getelementptr i8, ptr ")
		e.out.WriteString(base)
		e.out.WriteString(", ")
		e.out.WriteString(e.rt.addrIntType)
		e.out.WriteByte(' ')
		e.out.WriteString(strconv.FormatInt(v.AuxInt, 10))
		e.out.WriteByte('\n')
	}
	return nil
}
