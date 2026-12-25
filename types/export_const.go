package types

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"go/constant"
	"go/token"
	gotypes "go/types"
	"io"
	"math"
	"slices"

	"github.com/xgo-dev/llgo/directive"
)

type objectMeta struct {
	link           LinkSpec
	hasLink        bool
	storage        StorageClass
	nonBlocking    bool
	noEscape       bool
	noCallback     bool
	uintptrEscapes bool
	section        string
	align          int32
	interrupt      string
	weak           bool
	volatile       bool
}

func (m objectMeta) hasAny() bool {
	return m.hasLink || m.storage != StorageDefault ||
		m.nonBlocking || m.noEscape || m.noCallback || m.uintptrEscapes ||
		m.section != "" || m.align != 0 || m.interrupt != "" || m.weak || m.volatile
}

func (m objectMeta) clone() objectMeta {
	if m.hasLink && m.link.LLVMIntrinsic != nil {
		spec := *m.link.LLVMIntrinsic
		spec.ImmArgIdx = slices.Clone(spec.ImmArgIdx)
		m.link.LLVMIntrinsic = &spec
	}
	return m
}

func (m objectMeta) linkPtr() *LinkSpec {
	if !m.hasLink {
		return nil
	}
	cp := m.clone()
	return &cp.link
}

func (m objectMeta) toObject(raw gotypes.Object) *Object {
	cp := m.clone()
	return &Object{
		raw:            raw,
		link:           cp.link,
		hasLink:        cp.hasLink,
		storage:        cp.storage,
		nonBlocking:    cp.nonBlocking,
		noEscape:       cp.noEscape,
		noCallback:     cp.noCallback,
		uintptrEscapes: cp.uintptrEscapes,
		section:        cp.section,
		align:          cp.align,
		interrupt:      cp.interrupt,
		weak:           cp.weak,
		volatile:       cp.volatile,
	}
}

func makeVarMeta(storage StorageClass, ls *LinkSpec) objectMeta {
	m := objectMeta{storage: storage}
	if ls != nil {
		m.hasLink = true
		m.link = *ls
	}
	return m
}

func pkgPathOf(p *gotypes.Package) string {
	if p == nil {
		return ""
	}
	return p.Path()
}

func pkgNameOf(p *gotypes.Package) string {
	if p == nil {
		return ""
	}
	return p.Name()
}

func writeUvarint(buf *bytes.Buffer, v uint64) {
	var tmp [binary.MaxVarintLen64]byte
	n := binary.PutUvarint(tmp[:], v)
	buf.Write(tmp[:n])
}

func writeVarint(buf *bytes.Buffer, v int64) {
	var tmp [binary.MaxVarintLen64]byte
	n := binary.PutVarint(tmp[:], v)
	buf.Write(tmp[:n])
}

func writeBool(buf *bytes.Buffer, b bool) {
	if b {
		buf.WriteByte(1)
	} else {
		buf.WriteByte(0)
	}
}

func writeString(buf *bytes.Buffer, s string) {
	writeUvarint(buf, uint64(len(s)))
	buf.WriteString(s)
}

func writeLayoutInfo(buf *bytes.Buffer, li LayoutInfo) {
	writeVarint(buf, li.Size)
	writeVarint(buf, li.Align)
	writeBool(buf, li.HostLayout)
	writeUvarint(buf, uint64(len(li.FieldOffsets)))
	for _, off := range li.FieldOffsets {
		writeVarint(buf, off)
	}
}

func writeFuncMeta(buf *bytes.Buffer, oh *Object) {
	if oh == nil {
		writeOptLinkSpec(buf, false, LinkSpec{})
		writeBool(buf, false)
		writeBool(buf, false)
		writeBool(buf, false)
		writeBool(buf, false)
		writeString(buf, "")
		writeString(buf, "")
		writeBool(buf, false)
		writeBool(buf, false)
		return
	}
	writeOptLinkSpec(buf, oh.hasLink, oh.link)
	writeBool(buf, oh.nonBlocking)
	writeBool(buf, oh.noEscape)
	writeBool(buf, oh.noCallback)
	writeBool(buf, oh.uintptrEscapes)
	writeString(buf, oh.section)
	writeString(buf, oh.interrupt)
	writeBool(buf, oh.weak)
	writeBool(buf, oh.volatile)
}

func writeOptLinkSpec(buf *bytes.Buffer, has bool, ls LinkSpec) {
	writeBool(buf, has)
	if !has {
		return
	}
	buf.WriteByte(byte(ls.Origin))
	writeString(buf, ls.TargetSym)
	writeUvarint(buf, uint64(ls.Builtin))
	writeBool(buf, ls.IsPullOnly)
	writeBool(buf, ls.IsExport)
	writeBool(buf, ls.Variadic)
	writeString(buf, ls.WasmModule)
	writeString(buf, ls.WasmName)
	if ls.LLVMIntrinsic != nil {
		writeBool(buf, true)
		writeString(buf, ls.LLVMIntrinsic.FullName)
		writeString(buf, ls.LLVMIntrinsic.BaseName)
		writeUvarint(buf, uint64(len(ls.LLVMIntrinsic.ImmArgIdx)))
		for _, idx := range ls.LLVMIntrinsic.ImmArgIdx {
			writeVarint(buf, int64(idx))
		}
	} else {
		writeBool(buf, false)
	}
}

func writeConstVal(buf *bytes.Buffer, v constant.Value) {
	if v == nil {
		buf.WriteByte(byte(constant.Unknown))
		return
	}
	buf.WriteByte(byte(v.Kind()))
	switch v.Kind() {
	case constant.Bool:
		writeBool(buf, constant.BoolVal(v))
	case constant.String:
		writeString(buf, constant.StringVal(v))
	case constant.Int:
		writeString(buf, v.ExactString())
	case constant.Float:
		num := constant.Num(v)
		den := constant.Denom(v)
		if num.Kind() == constant.Int && den.Kind() == constant.Int {
			buf.WriteByte(0)
			writeString(buf, num.ExactString())
			writeString(buf, den.ExactString())
		} else {
			buf.WriteByte(1)
			writeString(buf, v.ExactString())
		}
	case constant.Complex:
		writeConstVal(buf, constant.Real(v))
		writeConstVal(buf, constant.Imag(v))
	}
}

type binReader struct {
	data []byte
	pos  int
}

func (r *binReader) remaining() int { return len(r.data) - r.pos }

func (r *binReader) readByte() (byte, error) {
	if r.pos >= len(r.data) {
		return 0, io.ErrUnexpectedEOF
	}
	b := r.data[r.pos]
	r.pos++
	return b, nil
}

func (r *binReader) readBool() (bool, error) {
	b, err := r.readByte()
	if err != nil {
		return false, err
	}
	if b > 1 {
		return false, fmt.Errorf("types: invalid bool byte %d in export data", b)
	}
	return b == 1, nil
}

func (r *binReader) readUvarint() (uint64, error) {
	v, n := binary.Uvarint(r.data[r.pos:])
	if n == 0 {
		return 0, io.ErrUnexpectedEOF
	}
	if n < 0 {
		return 0, errors.New("types: uvarint overflow in export data")
	}
	r.pos += n
	return v, nil
}

func (r *binReader) readVarint() (int64, error) {
	v, n := binary.Varint(r.data[r.pos:])
	if n == 0 {
		return 0, io.ErrUnexpectedEOF
	}
	if n < 0 {
		return 0, errors.New("types: varint overflow in export data")
	}
	r.pos += n
	return v, nil
}

func (r *binReader) readBytes(n uint64) ([]byte, error) {
	if n > uint64(r.remaining()) {
		return nil, io.ErrUnexpectedEOF
	}
	out := r.data[r.pos : r.pos+int(n)]
	r.pos += int(n)
	return out, nil
}

func (r *binReader) readString() (string, error) {
	n, err := r.readUvarint()
	if err != nil {
		return "", err
	}
	b, err := r.readBytes(n)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func (r *binReader) checkCount(n uint64) error {
	if n > uint64(r.remaining()) || n > math.MaxInt {
		return io.ErrUnexpectedEOF
	}
	return nil
}

func (r *binReader) readLayoutInfo() (LayoutInfo, error) {
	sz, err := r.readVarint()
	if err != nil {
		return LayoutInfo{}, err
	}
	al, err := r.readVarint()
	if err != nil {
		return LayoutInfo{}, err
	}
	hl, err := r.readBool()
	if err != nil {
		return LayoutInfo{}, err
	}
	nOff, err := r.readUvarint()
	if err != nil {
		return LayoutInfo{}, err
	}
	if err := r.checkCount(nOff); err != nil {
		return LayoutInfo{}, err
	}
	var offs []int64
	if nOff > 0 {
		offs = make([]int64, nOff)
		for i := range offs {
			v, err := r.readVarint()
			if err != nil {
				return LayoutInfo{}, err
			}
			offs[i] = v
		}
	}
	return LayoutInfo{
		Size:         sz,
		Align:        al,
		HostLayout:   hl,
		FieldOffsets: offs,
	}, nil
}

func (r *binReader) readOptLinkSpec() (*LinkSpec, error) {
	has, err := r.readBool()
	if err != nil || !has {
		return nil, err
	}
	origin, err := r.readByte()
	if err != nil {
		return nil, err
	}
	sym, err := r.readString()
	if err != nil {
		return nil, err
	}
	builtin, err := r.readUvarint()
	if err != nil {
		return nil, err
	}
	pullOnly, err := r.readBool()
	if err != nil {
		return nil, err
	}
	isExport, err := r.readBool()
	if err != nil {
		return nil, err
	}
	variadic, err := r.readBool()
	if err != nil {
		return nil, err
	}
	wMod, err := r.readString()
	if err != nil {
		return nil, err
	}
	wName, err := r.readString()
	if err != nil {
		return nil, err
	}
	hasLLVM, err := r.readBool()
	if err != nil {
		return nil, err
	}
	var llvmSpec *directive.LLVMIntrinsicSpec
	if hasLLVM {
		full, err := r.readString()
		if err != nil {
			return nil, err
		}
		base, err := r.readString()
		if err != nil {
			return nil, err
		}
		nImm, err := r.readUvarint()
		if err != nil {
			return nil, err
		}
		if err := r.checkCount(nImm); err != nil {
			return nil, err
		}
		var imm []int
		if nImm > 0 {
			imm = make([]int, nImm)
			for i := range imm {
				v, err := r.readVarint()
				if err != nil {
					return nil, err
				}
				imm[i] = int(v)
			}
		}
		llvmSpec = &directive.LLVMIntrinsicSpec{
			FullName:  full,
			BaseName:  base,
			ImmArgIdx: imm,
		}
	}
	return &LinkSpec{
		Origin:        directive.LinkOrigin(origin),
		TargetSym:     sym,
		Builtin:       directive.BuiltinOp(builtin),
		LLVMIntrinsic: llvmSpec,
		IsPullOnly:    pullOnly,
		IsExport:      isExport,
		Variadic:      variadic,
		WasmModule:    wMod,
		WasmName:      wName,
	}, nil
}

func (r *binReader) readFuncMeta() (objectMeta, error) {
	ls, err := r.readOptLinkSpec()
	if err != nil {
		return objectMeta{}, err
	}
	nb, err := r.readBool()
	if err != nil {
		return objectMeta{}, err
	}
	ne, err := r.readBool()
	if err != nil {
		return objectMeta{}, err
	}
	nc, err := r.readBool()
	if err != nil {
		return objectMeta{}, err
	}
	ue, err := r.readBool()
	if err != nil {
		return objectMeta{}, err
	}
	sec, err := r.readString()
	if err != nil {
		return objectMeta{}, err
	}
	intr, err := r.readString()
	if err != nil {
		return objectMeta{}, err
	}
	weak, err := r.readBool()
	if err != nil {
		return objectMeta{}, err
	}
	vol, err := r.readBool()
	if err != nil {
		return objectMeta{}, err
	}
	m := objectMeta{
		nonBlocking:    nb,
		noEscape:       ne,
		noCallback:     nc,
		uintptrEscapes: ue,
		section:        sec,
		interrupt:      intr,
		weak:           weak,
		volatile:       vol,
	}
	if ls != nil {
		m.hasLink = true
		m.link = *ls
	}
	return m, nil
}

func (r *binReader) readConstVal() (constant.Value, error) {
	kb, err := r.readByte()
	if err != nil {
		return nil, err
	}
	kind := constant.Kind(kb)
	switch kind {
	case constant.Unknown:
		return constant.MakeUnknown(), nil
	case constant.Bool:
		b, err := r.readBool()
		if err != nil {
			return nil, err
		}
		return constant.MakeBool(b), nil
	case constant.String:
		s, err := r.readString()
		if err != nil {
			return nil, err
		}
		return constant.MakeString(s), nil
	case constant.Int:
		s, err := r.readString()
		if err != nil {
			return nil, err
		}
		return parseExactIntConst(s)
	case constant.Float:
		mode, err := r.readByte()
		if err != nil {
			return nil, err
		}
		switch mode {
		case 0:
			numS, err := r.readString()
			if err != nil {
				return nil, err
			}
			denS, err := r.readString()
			if err != nil {
				return nil, err
			}
			num, err := parseExactIntConst(numS)
			if err != nil {
				return nil, err
			}
			den, err := parseExactIntConst(denS)
			if err != nil {
				return nil, err
			}
			if constant.Sign(den) == 0 {
				return nil, errors.New("types: zero denominator in float constant in export data")
			}
			return constant.BinaryOp(num, token.QUO, den), nil
		case 1:
			lit, err := r.readString()
			if err != nil {
				return nil, err
			}
			return parseExactFloatConst(lit)
		default:
			return nil, fmt.Errorf("types: invalid float encoding mode %d in export data", mode)
		}
	case constant.Complex:
		re, err := r.readConstVal()
		if err != nil {
			return nil, err
		}
		im, err := r.readConstVal()
		if err != nil {
			return nil, err
		}
		if (re.Kind() != constant.Int && re.Kind() != constant.Float) ||
			(im.Kind() != constant.Int && im.Kind() != constant.Float) {
			return nil, errors.New("types: invalid complex constant components in export data")
		}
		return constant.BinaryOp(re, token.ADD, constant.MakeImag(im)), nil
	default:
		return nil, fmt.Errorf("types: invalid constant kind %d in export data", kb)
	}
}

func parseExactIntConst(s string) (constant.Value, error) {
	if s == "" {
		return nil, errors.New("types: empty integer constant in export data")
	}
	neg := false
	raw := s
	if raw[0] == '-' {
		neg = true
		raw = raw[1:]
	}
	v := constant.MakeFromLiteral(raw, token.INT, 0)
	if v.Kind() == constant.Unknown {
		return nil, fmt.Errorf("types: invalid integer constant %q in export data", s)
	}
	if neg {
		v = constant.UnaryOp(token.SUB, v, 0)
	}
	return v, nil
}

func parseExactFloatConst(s string) (constant.Value, error) {
	if s == "" {
		return nil, errors.New("types: empty float constant in export data")
	}
	neg := false
	raw := s
	if raw[0] == '-' {
		neg = true
		raw = raw[1:]
	}
	v := constant.MakeFromLiteral(raw, token.FLOAT, 0)
	if v.Kind() != constant.Float {
		return nil, fmt.Errorf("types: invalid float constant %q in export data", s)
	}
	if neg {
		v = constant.UnaryOp(token.SUB, v, 0)
	}
	return v, nil
}
