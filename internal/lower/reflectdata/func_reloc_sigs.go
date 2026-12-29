package reflectdata

import "github.com/xgo-dev/llgo/internal/goir"

// FuncRelocSig describes the Go function signature of an external function or
// method symbol placed into an RTTI itab or uncommon method table.
type FuncRelocSig struct {
	Recv goir.Type // Invalid when Sig already includes the receiver (or has none).
	Sig  goir.Type // TypeFunc
}

func (e *emitter) recordFuncRelocSig(sym string, recvT, sigT goir.Type) {
	if e.opts.FuncRelocSigs == nil || sym == "" || !sigT.Valid() || sigT.Kind() != goir.TypeFunc {
		return
	}
	if _, exists := e.opts.FuncRelocSigs[sym]; !exists {
		e.opts.FuncRelocSigs[sym] = FuncRelocSig{Recv: recvT, Sig: sigT}
	}
}

func (e *emitter) recordItabMethodSigs(ifaceT, concreteT goir.Type, methods []string) {
	if e.opts.FuncRelocSigs == nil || !ifaceT.Valid() || !concreteT.Valid() {
		return
	}
	n := min(len(methods), ifaceT.NumMethods())
	for i := range n {
		if mSym := methods[i]; mSym != "" {
			e.recordFuncRelocSig(mSym, concreteT, ifaceT.MethodSig(i))
		}
	}
}

func (e *emitter) recordUncommonMethodSig(concreteT goir.Type, m concreteMethod, sym string) {
	if e.opts.FuncRelocSigs == nil || sym == "" || m.sig == 0 || uint64(m.sig) >= uint64(e.pkg.NumTypes()) {
		return
	}
	sigT := e.pkg.Type(m.sig)
	if !sigT.Valid() || sigT.Kind() != goir.TypeFunc {
		return
	}
	var recvT goir.Type
	if m.sigNoRecv {
		recvT = concreteT
	}
	e.recordFuncRelocSig(sym, recvT, sigT)
}
