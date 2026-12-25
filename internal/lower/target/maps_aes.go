package targetlower

import (
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// targetAlwaysHasAES reports whether the target ABI/CPU unconditionally
// supports hardware AES instructions without a runtime feature check.
// On targets where AES is optional (e.g. baseline linux/amd64 or linux/arm64),
// emitting +aes directly on the caller allows LLVM to speculate pure AES
// intrinsics past the runtime UseAeshash guard and fault with SIGILL on
// pre-AES CPUs; those targets isolate the +aes body into a noinline helper.
func (e *Emitter) targetAlwaysHasAES() bool {
	spec := e.Target
	if spec == nil {
		return false
	}
	if spec.GOOS == "darwin" && spec.GOARCH == "arm64" {
		return true
	}
	for _, tok := range strings.Split(spec.Features, ",") {
		if strings.TrimSpace(tok) == "+aes" {
			return true
		}
	}
	return false
}

func (e *Emitter) addTargetFeature(feat string) {
	cur := strings.TrimSpace(e.LIRFn.Spec.Platform.TargetFeatures)
	if cur == "" {
		e.LIRFn.Spec.Platform.TargetFeatures = feat
		return
	}
	for _, tok := range strings.Split(cur, ",") {
		if strings.TrimSpace(tok) == feat {
			return
		}
	}
	e.LIRFn.Spec.Platform.TargetFeatures = cur + "," + feat
}

// tryLowerMapsAESIntrinsic lowers internal/runtime/maps hardware AES hashing
// routines (guarded by the runtime UseAeshash check already present in GOROOT
// internal/runtime/maps). When the target guarantees AES unconditionally
// (darwin/arm64 or explicit +aes), the instructions are emitted inline into the
// caller; otherwise they are isolated in a package-internal noinline +aes
// helper called only from the guarded branch so LLVM cannot speculate AES
// instructions past UseAeshash.
// Every emitted instruction sequence is bit-for-bit identical to GOROOT
// internal/runtime/maps/memhash_{arm64,nosimd_amd64}.s so lookup, assign, grow,
// delete, and hash/maphash always agree on every key and seed.
func (e *Emitter) tryLowerMapsAESIntrinsic(v goir.Value, sym string) bool {
	if e.WordSize != 8 || e.AddrSize != 8 {
		return false
	}
	switch sym {
	case "internal/runtime/maps.memHash64AES":
		if v.NumArgs() != 2 {
			return false
		}
		k := e.GetVal(v.ArgID(0))
		seed := e.GetVal(v.ArgID(1))
		if e.LIRFn.Value(k).TypeID != e.I64T || e.LIRFn.Value(seed).TypeID != e.I64T {
			return false
		}
		if IsARM64(e.Target) {
			if e.targetAlwaysHasAES() {
				e.addTargetFeature("+aes")
				e.Bind(v, e.emitARM64MemHash64AESBody(e.LIRFn, e.CurBlk, k, seed))
			} else {
				e.Bind(v, e.callMapsAES64Helper(k, seed, true))
			}
			return true
		}
		if IsAMD64(e.Target) {
			if e.targetAlwaysHasAES() {
				e.addTargetFeature("+aes")
				e.Bind(v, e.emitAMD64MemHash64AESBody(e.LIRFn, e.CurBlk, k, seed))
			} else {
				e.Bind(v, e.callMapsAES64Helper(k, seed, false))
			}
			return true
		}

	case "internal/runtime/maps.memHash32AES":
		if v.NumArgs() != 2 {
			return false
		}
		k32 := e.GetVal(v.ArgID(0))
		seed := e.GetVal(v.ArgID(1))
		if e.LIRFn.Value(k32).TypeID != e.I32T || e.LIRFn.Value(seed).TypeID != e.I64T {
			return false
		}
		if IsARM64(e.Target) {
			k64 := e.LIRFn.AddValue(e.CurBlk, lir.OpZExt, e.I64T, 0, "", k32)
			if e.targetAlwaysHasAES() {
				e.addTargetFeature("+aes")
				e.Bind(v, e.emitARM64MemHash64AESBody(e.LIRFn, e.CurBlk, k64, seed))
			} else {
				e.Bind(v, e.callMapsAES64Helper(k64, seed, true))
			}
			return true
		}
		if IsAMD64(e.Target) {
			k64 := e.LIRFn.AddValue(e.CurBlk, lir.OpZExt, e.I64T, 0, "", k32)
			if e.targetAlwaysHasAES() {
				e.addTargetFeature("+aes")
				e.Bind(v, e.emitAMD64MemHash64AESBody(e.LIRFn, e.CurBlk, k64, seed))
			} else {
				e.Bind(v, e.callMapsAES64Helper(k64, seed, false))
			}
			return true
		}

	case "internal/runtime/maps.memHashAES":
		if !IsARM64(e.Target) || v.NumArgs() != 3 {
			return false
		}
		switch e.GoFnSym {
		case "runtime.mapaccess1_faststr", "runtime.mapaccess2_faststr",
			"runtime.mapassign_faststr",
			"(*internal/runtime/maps.Map).getWithoutKeySmallFastStr":
		default:
			return false
		}
		p := e.GetVal(v.ArgID(0))
		seed := e.GetVal(v.ArgID(1))
		size := e.GetVal(v.ArgID(2))
		if e.LIRFn.Value(p).TypeID != e.PtrT ||
			e.LIRFn.Value(seed).TypeID != e.I64T ||
			e.LIRFn.Value(size).TypeID != e.I64T {
			return false
		}
		if e.targetAlwaysHasAES() {
			e.addTargetFeature("+aes")
			res, mergeBlk := e.emitARM64MemHashAESFastBody(e.LIRFn, e.CurBlk, p, seed, size)
			e.CurBlk = mergeBlk
			e.Bind(v, res)
		} else {
			e.Bind(v, e.callMapsAESFastHelper(p, seed, size))
		}
		return true
	}
	return false
}

func (e *Emitter) callMapsAES64Helper(k, seed ssa.ValueID, arm64 bool) ssa.ValueID {
	const helperSym = "internal/runtime/maps.$memHash64AES_hw"
	if !e.SeenFuncs[helperSym] {
		e.SeenFuncs[helperSym] = true
		hFn := e.CGU.AddFunc(lir.FuncSpec{
			Sym:     helperSym,
			Linkage: lir.LinkInternal,
			Vis:     lir.VisHidden,
			Attr:    lir.AttrNoInline | lir.AttrReadOnly | lir.AttrNoUnwind,
			Platform: lir.PlatformAttr{
				TargetFeatures: "+aes",
			},
			Sig: lir.FuncSig{
				CallConv: lir.CCGo,
				Params: []lir.ParamSpec{
					{TypeID: e.I64T},
					{TypeID: e.I64T},
				},
				Results: []lir.TypeID{e.I64T},
			},
		})
		b0 := hFn.AddBlock()
		pk := hFn.AddValue(b0, lir.OpParam, e.I64T, 0, "k")
		ps := hFn.AddValue(b0, lir.OpParam, e.I64T, 1, "seed")
		var res ssa.ValueID
		if arm64 {
			res = e.emitARM64MemHash64AESBody(hFn, b0, pk, ps)
		} else {
			res = e.emitAMD64MemHash64AESBody(hFn, b0, pk, ps)
		}
		hFn.SetBlock(b0, lir.BlockRet, []ssa.ValueID{res}, nil)
	}
	call := e.LIRFn.AddValue(e.CurBlk, lir.OpCall, e.I64T, int64(lir.CCGo), helperSym, k, seed)
	e.LIRFn.Value(call).AddFlags(lir.FlagNoUnwind)
	return call
}

func (e *Emitter) callMapsAESFastHelper(p, seed, size ssa.ValueID) ssa.ValueID {
	const helperSym = "internal/runtime/maps.$memHashAES_fast_hw"
	if !e.SeenFuncs[helperSym] {
		e.SeenFuncs[helperSym] = true
		hFn := e.CGU.AddFunc(lir.FuncSpec{
			Sym:     helperSym,
			Linkage: lir.LinkInternal,
			Vis:     lir.VisHidden,
			Attr:    lir.AttrNoInline | lir.AttrReadOnly | lir.AttrNoUnwind,
			Platform: lir.PlatformAttr{
				TargetFeatures: "+aes",
			},
			Sig: lir.FuncSig{
				CallConv: lir.CCGo,
				Params: []lir.ParamSpec{
					{TypeID: e.PtrT},
					{TypeID: e.I64T},
					{TypeID: e.I64T},
				},
				Results: []lir.TypeID{e.I64T},
			},
		})
		b0 := hFn.AddBlock()
		pp := hFn.AddValue(b0, lir.OpParam, e.PtrT, 0, "p")
		ps := hFn.AddValue(b0, lir.OpParam, e.I64T, 1, "seed")
		pz := hFn.AddValue(b0, lir.OpParam, e.I64T, 2, "size")
		res, bMerge := e.emitARM64MemHashAESFastBody(hFn, b0, pp, ps, pz)
		hFn.SetBlock(bMerge, lir.BlockRet, []ssa.ValueID{res}, nil)
	}
	call := e.LIRFn.AddValue(e.CurBlk, lir.OpCall, e.I64T, int64(lir.CCGo), helperSym, p, seed, size)
	e.LIRFn.Value(call).AddFlags(lir.FlagNoUnwind)
	return call
}

// emitARM64MemHash64AESBody matches GOROOT internal/runtime/maps/memhash_arm64.s
// memHash64AES (and memHash32AES with zero-extended key) bit-for-bit.
func (e *Emitter) emitARM64MemHash64AESBody(fn *lir.Func, b ssa.BlockID, k, seed ssa.ValueID) ssa.ValueID {
	v2i64 := e.V2I64()
	v16i8 := e.V16I8()
	c0 := fn.AddValue(b, lir.OpConstInt, e.I32T, 0, "")
	c1 := fn.AddValue(b, lir.OpConstInt, e.I32T, 1, "")

	u := fn.AddValue(b, lir.OpUndef, v2i64, 0, "")
	q0 := fn.AddValue(b, lir.OpSIMD, v2i64, int64(lir.SIMDInsert), "", u, seed, c0)
	q1 := fn.AddValue(b, lir.OpSIMD, v2i64, int64(lir.SIMDInsert), "", q0, k, c1)
	state := fn.AddValue(b, lir.OpBitCast, v16i8, 0, "", q1)

	ksPtr := fn.AddValue(b, lir.OpSymAddr, e.PtrT, 0, "internal/runtime/maps.aeskeysched")
	ks := fn.AddValue(b, lir.OpLoad, v16i8, 1, "", ksPtr)

	state = fn.AddValue(b, lir.OpLLVMIntrinsic, v16i8, 0, "llvm.aarch64.crypto.aese", state, ks)
	state = fn.AddValue(b, lir.OpLLVMIntrinsic, v16i8, 0, "llvm.aarch64.crypto.aesmc", state)
	state = fn.AddValue(b, lir.OpLLVMIntrinsic, v16i8, 0, "llvm.aarch64.crypto.aese", state, ks)
	state = fn.AddValue(b, lir.OpLLVMIntrinsic, v16i8, 0, "llvm.aarch64.crypto.aesmc", state)
	state = fn.AddValue(b, lir.OpLLVMIntrinsic, v16i8, 0, "llvm.aarch64.crypto.aese", state, ks)

	outVec := fn.AddValue(b, lir.OpBitCast, v2i64, 0, "", state)
	return fn.AddValue(b, lir.OpSIMD, e.I64T, int64(lir.SIMDExtract), "", outVec, c0)
}

// emitAMD64MemHash64AESBody matches GOROOT internal/runtime/maps/memhash_nosimd_amd64.s
// memHash64AES (and memHash32AES with zero-extended key) bit-for-bit.
// Offsets +16/+32 off aeskeysched omit FlagInBounds conservatively.
func (e *Emitter) emitAMD64MemHash64AESBody(fn *lir.Func, b ssa.BlockID, k, seed ssa.ValueID) ssa.ValueID {
	v2i64 := e.V2I64()
	c0 := fn.AddValue(b, lir.OpConstInt, e.I32T, 0, "")
	c1 := fn.AddValue(b, lir.OpConstInt, e.I32T, 1, "")

	u := fn.AddValue(b, lir.OpUndef, v2i64, 0, "")
	q0 := fn.AddValue(b, lir.OpSIMD, v2i64, int64(lir.SIMDInsert), "", u, seed, c0)
	state := fn.AddValue(b, lir.OpSIMD, v2i64, int64(lir.SIMDInsert), "", q0, k, c1)

	ksBase := fn.AddValue(b, lir.OpSymAddr, e.PtrT, 0, "internal/runtime/maps.aeskeysched")
	ks0 := fn.AddValue(b, lir.OpLoad, v2i64, 1, "", ksBase)
	ks1Ptr := fn.AddValue(b, lir.OpFieldPtr, e.PtrT, 16, "", ksBase)
	ks1 := fn.AddValue(b, lir.OpLoad, v2i64, 1, "", ks1Ptr)
	ks2Ptr := fn.AddValue(b, lir.OpFieldPtr, e.PtrT, 32, "", ksBase)
	ks2 := fn.AddValue(b, lir.OpLoad, v2i64, 1, "", ks2Ptr)

	state = fn.AddValue(b, lir.OpLLVMIntrinsic, v2i64, 0, "llvm.x86.aesni.aesenc", state, ks0)
	state = fn.AddValue(b, lir.OpLLVMIntrinsic, v2i64, 0, "llvm.x86.aesni.aesenc", state, ks1)
	state = fn.AddValue(b, lir.OpLLVMIntrinsic, v2i64, 0, "llvm.x86.aesni.aesenc", state, ks2)
	return fn.AddValue(b, lir.OpSIMD, e.I64T, int64(lir.SIMDExtract), "", state, c0)
}

// emitARM64MemHashAESFastBody lowers the 0..16 byte fast path of GOROOT
// internal/runtime/maps/memhash_arm64.s memHashAES and delegates size > 16 to
// the out-of-line Plan 9 assembly implementation.
func (e *Emitter) emitARM64MemHashAESFastBody(fn *lir.Func, b0 ssa.BlockID, p, seed, size ssa.ValueID) (ssa.ValueID, ssa.BlockID) {
	v16i8 := e.V16I8()
	v8i16 := e.V8I16()
	v4i32 := e.V4I32()
	v2i64 := e.V2I64()

	c0 := fn.AddValue(b0, lir.OpConstInt, e.I32T, 0, "")
	c1 := fn.AddValue(b0, lir.OpConstInt, e.I32T, 1, "")
	zero64 := fn.AddValue(b0, lir.OpConstInt, e.I64T, 0, "")
	c16 := fn.AddValue(b0, lir.OpConstInt, e.I64T, 16, "")

	isLong := fn.AddValue(b0, lir.OpICmp, e.I1T, lir.ICmpUGT, "", size, c16)
	bSlow := fn.AddBlock()
	bFast := fn.AddBlock()
	bMerge := fn.AddBlock()
	fn.SetBlock(b0, lir.BlockIf, []ssa.ValueID{isLong}, []ssa.BlockID{bSlow, bFast})

	// Slow path (> 16 bytes): call out-of-line memhash_arm64.s memHashAES.
	slowRes := fn.AddValue(bSlow, lir.OpCall, e.I64T, int64(lir.CCGo), "internal/runtime/maps.memHashAES", p, seed, size)
	fn.Value(slowRes).AddFlags(lir.FlagNoUnwind)
	fn.SetBlock(bSlow, lir.BlockPlain, nil, []ssa.BlockID{bMerge})

	// Fast path (0..16 bytes): compute scrambled seed v0 = aesmc(aese(ks0, {seed, size})).
	u := fn.AddValue(bFast, lir.OpUndef, v2i64, 0, "")
	v30a := fn.AddValue(bFast, lir.OpSIMD, v2i64, int64(lir.SIMDInsert), "", u, seed, c0)
	v30b := fn.AddValue(bFast, lir.OpSIMD, v2i64, int64(lir.SIMDInsert), "", v30a, size, c1)
	v30 := fn.AddValue(bFast, lir.OpBitCast, v16i8, 0, "", v30b)
	ksPtr := fn.AddValue(bFast, lir.OpSymAddr, e.PtrT, 0, "internal/runtime/maps.aeskeysched")
	ks0 := fn.AddValue(bFast, lir.OpLoad, v16i8, 1, "", ksPtr)
	v0e := fn.AddValue(bFast, lir.OpLLVMIntrinsic, v16i8, 0, "llvm.aarch64.crypto.aese", ks0, v30)
	v0 := fn.AddValue(bFast, lir.OpLLVMIntrinsic, v16i8, 0, "llvm.aarch64.crypto.aesmc", v0e)

	isZero := fn.AddValue(bFast, lir.OpICmp, e.I1T, lir.ICmpEQ, "", size, zero64)
	bZero := fn.AddBlock()
	bNonZero := fn.AddBlock()
	fn.SetBlock(bFast, lir.BlockIf, []ssa.ValueID{isZero}, []ssa.BlockID{bZero, bNonZero})

	// size == 0: return v0.D[0].
	v0q := fn.AddValue(bZero, lir.OpBitCast, v2i64, 0, "", v0)
	zeroRes := fn.AddValue(bZero, lir.OpSIMD, e.I64T, int64(lir.SIMDExtract), "", v0q, c0)
	fn.SetBlock(bZero, lir.BlockPlain, nil, []ssa.BlockID{bMerge})

	is16 := fn.AddValue(bNonZero, lir.OpICmp, e.I1T, lir.ICmpEQ, "", size, c16)
	b16 := fn.AddBlock()
	bShort := fn.AddBlock()
	bDone := fn.AddBlock()
	fn.SetBlock(bNonZero, lir.BlockIf, []ssa.ValueID{is16}, []ssa.BlockID{b16, bShort})

	// size == 16: single unaligned 16-byte load.
	v16 := fn.AddValue(b16, lir.OpLoad, v16i8, 1, "", p)
	fn.SetBlock(b16, lir.BlockPlain, nil, []ssa.BlockID{bDone})

	// 1..15 bytes: match exact lane placement of memhash_arm64.s aes0to15
	// (D[0] for bit 3, S[2] for bit 2, H[6] for bit 1, B[14] for bit 0).
	zVec := fn.AddValue(bShort, lir.OpConstZero, v16i8, 0, "")

	m8 := fn.AddValue(bShort, lir.OpConstInt, e.I64T, 8, "")
	b8And := fn.AddValue(bShort, lir.OpAnd, e.I64T, 0, "", size, m8)
	has8 := fn.AddValue(bShort, lir.OpICmp, e.I1T, lir.ICmpNE, "", b8And, zero64)
	b8T := fn.AddBlock()
	b8J := fn.AddBlock()
	fn.SetBlock(bShort, lir.BlockIf, []ssa.ValueID{has8}, []ssa.BlockID{b8T, b8J})

	d8 := fn.AddValue(b8T, lir.OpLoad, e.I64T, 1, "", p)
	q8 := fn.AddValue(b8T, lir.OpBitCast, v2i64, 0, "", zVec)
	q8i := fn.AddValue(b8T, lir.OpSIMD, v2i64, int64(lir.SIMDInsert), "", q8, d8, c0)
	v8T := fn.AddValue(b8T, lir.OpBitCast, v16i8, 0, "", q8i)
	p8T := fn.AddValue(b8T, lir.OpFieldPtr, e.PtrT, 8, "", p)
	fn.SetBlock(b8T, lir.BlockPlain, nil, []ssa.BlockID{b8J})

	v8 := fn.AddValue(b8J, lir.OpPhi, v16i8, 0, "", zVec, v8T)
	p8 := fn.AddValue(b8J, lir.OpPhi, e.PtrT, 0, "", p, p8T)

	m4 := fn.AddValue(b8J, lir.OpConstInt, e.I64T, 4, "")
	b4And := fn.AddValue(b8J, lir.OpAnd, e.I64T, 0, "", size, m4)
	has4 := fn.AddValue(b8J, lir.OpICmp, e.I1T, lir.ICmpNE, "", b4And, zero64)
	b4T := fn.AddBlock()
	b4J := fn.AddBlock()
	fn.SetBlock(b8J, lir.BlockIf, []ssa.ValueID{has4}, []ssa.BlockID{b4T, b4J})

	d4 := fn.AddValue(b4T, lir.OpLoad, e.I32T, 1, "", p8)
	s4 := fn.AddValue(b4T, lir.OpBitCast, v4i32, 0, "", v8)
	c2 := fn.AddValue(b4T, lir.OpConstInt, e.I32T, 2, "")
	s4i := fn.AddValue(b4T, lir.OpSIMD, v4i32, int64(lir.SIMDInsert), "", s4, d4, c2)
	v4T := fn.AddValue(b4T, lir.OpBitCast, v16i8, 0, "", s4i)
	p4T := fn.AddValue(b4T, lir.OpFieldPtr, e.PtrT, 4, "", p8)
	fn.SetBlock(b4T, lir.BlockPlain, nil, []ssa.BlockID{b4J})

	v4 := fn.AddValue(b4J, lir.OpPhi, v16i8, 0, "", v8, v4T)
	p4 := fn.AddValue(b4J, lir.OpPhi, e.PtrT, 0, "", p8, p4T)

	m2 := fn.AddValue(b4J, lir.OpConstInt, e.I64T, 2, "")
	b2And := fn.AddValue(b4J, lir.OpAnd, e.I64T, 0, "", size, m2)
	has2 := fn.AddValue(b4J, lir.OpICmp, e.I1T, lir.ICmpNE, "", b2And, zero64)
	b2T := fn.AddBlock()
	b2J := fn.AddBlock()
	fn.SetBlock(b4J, lir.BlockIf, []ssa.ValueID{has2}, []ssa.BlockID{b2T, b2J})

	d2 := fn.AddValue(b2T, lir.OpLoad, e.I16T, 1, "", p4)
	h2 := fn.AddValue(b2T, lir.OpBitCast, v8i16, 0, "", v4)
	c6 := fn.AddValue(b2T, lir.OpConstInt, e.I32T, 6, "")
	h2i := fn.AddValue(b2T, lir.OpSIMD, v8i16, int64(lir.SIMDInsert), "", h2, d2, c6)
	v2T := fn.AddValue(b2T, lir.OpBitCast, v16i8, 0, "", h2i)
	p2T := fn.AddValue(b2T, lir.OpFieldPtr, e.PtrT, 2, "", p4)
	fn.SetBlock(b2T, lir.BlockPlain, nil, []ssa.BlockID{b2J})

	v2 := fn.AddValue(b2J, lir.OpPhi, v16i8, 0, "", v4, v2T)
	p2 := fn.AddValue(b2J, lir.OpPhi, e.PtrT, 0, "", p4, p2T)

	m1 := fn.AddValue(b2J, lir.OpConstInt, e.I64T, 1, "")
	b1And := fn.AddValue(b2J, lir.OpAnd, e.I64T, 0, "", size, m1)
	has1 := fn.AddValue(b2J, lir.OpICmp, e.I1T, lir.ICmpNE, "", b1And, zero64)
	b1T := fn.AddBlock()
	b1J := fn.AddBlock()
	fn.SetBlock(b2J, lir.BlockIf, []ssa.ValueID{has1}, []ssa.BlockID{b1T, b1J})

	d1 := fn.AddValue(b1T, lir.OpLoad, e.I8T, 1, "", p2)
	c14 := fn.AddValue(b1T, lir.OpConstInt, e.I32T, 14, "")
	v1T := fn.AddValue(b1T, lir.OpSIMD, v16i8, int64(lir.SIMDInsert), "", v2, d1, c14)
	fn.SetBlock(b1T, lir.BlockPlain, nil, []ssa.BlockID{b1J})

	vShort := fn.AddValue(b1J, lir.OpPhi, v16i8, 0, "", v2, v1T)
	fn.SetBlock(b1J, lir.BlockPlain, nil, []ssa.BlockID{bDone})

	// 3 full AES rounds (aese + aesmc x3) matching memhash_arm64.s done label.
	st := fn.AddValue(bDone, lir.OpPhi, v16i8, 0, "", v16, vShort)
	st = fn.AddValue(bDone, lir.OpLLVMIntrinsic, v16i8, 0, "llvm.aarch64.crypto.aese", st, v0)
	st = fn.AddValue(bDone, lir.OpLLVMIntrinsic, v16i8, 0, "llvm.aarch64.crypto.aesmc", st)
	st = fn.AddValue(bDone, lir.OpLLVMIntrinsic, v16i8, 0, "llvm.aarch64.crypto.aese", st, v0)
	st = fn.AddValue(bDone, lir.OpLLVMIntrinsic, v16i8, 0, "llvm.aarch64.crypto.aesmc", st)
	st = fn.AddValue(bDone, lir.OpLLVMIntrinsic, v16i8, 0, "llvm.aarch64.crypto.aese", st, v0)
	st = fn.AddValue(bDone, lir.OpLLVMIntrinsic, v16i8, 0, "llvm.aarch64.crypto.aesmc", st)

	qDone := fn.AddValue(bDone, lir.OpBitCast, v2i64, 0, "", st)
	doneRes := fn.AddValue(bDone, lir.OpSIMD, e.I64T, int64(lir.SIMDExtract), "", qDone, c0)
	fn.SetBlock(bDone, lir.BlockPlain, nil, []ssa.BlockID{bMerge})

	res := fn.AddValue(bMerge, lir.OpPhi, e.I64T, 0, "", slowRes, zeroRes, doneRes)
	return res, bMerge
}
