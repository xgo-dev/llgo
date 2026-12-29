//go:build llgo && linux && (amd64 || arm64) && !freestanding

package runtime

import "unsafe"

// Linux ELF64 vDSO loader backed by /proc/self/auxv (AT_SYSINFO_EHDR, zero libc).
// Resolves __vdso_clock_gettime / __kernel_clock_gettime, __vdso_getrandom /
// __kernel_getrandom, and __vdso_gettimeofday into static function-pointer words
// so osNanotime, osWalltimeNs, and vgetrandom execute directly in userspace.

const (
	vdsoAtPagesz      = 6
	vdsoAtSysinfoEhdr = 33

	vdsoPTLoad    = 1
	vdsoPTDynamic = 2

	vdsoDTNull    = 0
	vdsoDTHash    = 4
	vdsoDTStrtab  = 5
	vdsoDTSymtab  = 6
	vdsoDTGnuHash = 0x6ffffef5
	vdsoDTVersym  = 0x6ffffff0
	vdsoDTVerdef  = 0x6ffffffc

	vdsoVerFlgBase = 0x1
	vdsoSHNUndef   = 0
	vdsoSTTNotype  = 0
	vdsoSTTFunc    = 2
	vdsoSTBGlobal  = 1
	vdsoSTBWeak    = 2
)

type vdsoElfEhdr struct {
	ident     [16]byte
	typ       uint16
	machine   uint16
	version   uint32
	entry     uint64
	phoff     uint64
	shoff     uint64
	flags     uint32
	ehsize    uint16
	phentsize uint16
	phnum     uint16
	shentsize uint16
	shnum     uint16
	shstrndx  uint16
}

type vdsoElfPhdr struct {
	typ    uint32
	flags  uint32
	offset uint64
	vaddr  uint64
	paddr  uint64
	filesz uint64
	memsz  uint64
	align  uint64
}

type vdsoElfDyn struct {
	tag int64
	val uint64
}

type vdsoElfSym struct {
	name  uint32
	info  byte
	other byte
	shndx uint16
	value uint64
	size  uint64
}

type vdsoElfVerdef struct {
	version uint16
	flags   uint16
	ndx     uint16
	cnt     uint16
	hash    uint32
	aux     uint32
	next    uint32
}

type vdsoElfVerdaux struct {
	name uint32
	next uint32
}

type vdsoSymbolKey struct {
	name    string
	symHash uint32
	gnuHash uint32
	ptr     *uintptr
}

type vdsoVersionKey struct {
	version string
	verHash uint32
}

type vdsoInfo struct {
	valid      bool
	loadAddr   uintptr
	loadOffset uintptr
	symtab     unsafe.Pointer
	symstrings unsafe.Pointer
	bucket     unsafe.Pointer
	nbucket    uint32
	chain      unsafe.Pointer
	nchain     uint32
	symOff     uint32
	isGNUHash  bool
	versym     unsafe.Pointer
	verdef     *vdsoElfVerdef
}

var (
	vdsoClockgettimeSym uintptr
	vdsoGetrandomSym    uintptr
	vdsoPageSize        uintptr = 4096
	vdsoInitState       uint32  // 0=uninit, 1=loading, 2=done
)

//go:nosplit
func vdsoStrEq(cstr unsafe.Pointer, want string) bool {
	if cstr == nil {
		return false
	}
	for i := 0; i < len(want); i++ {
		if *(*byte)(unsafe.Add(cstr, uintptr(i))) != want[i] {
			return false
		}
	}
	return *(*byte)(unsafe.Add(cstr, uintptr(len(want)))) == 0
}

//go:nosplit
func vdsoU32At(base unsafe.Pointer, idx uint32) uint32 {
	return *(*uint32)(unsafe.Add(base, uintptr(idx)*4))
}

//go:nosplit
func vdsoInitFromEhdr(info *vdsoInfo, hdr *vdsoElfEhdr) {
	info.valid = false
	if hdr == nil {
		return
	}
	if hdr.ident[0] != 0x7f || hdr.ident[1] != 'E' || hdr.ident[2] != 'L' || hdr.ident[3] != 'F' || hdr.ident[4] != 2 {
		return
	}
	info.loadAddr = uintptr(unsafe.Pointer(hdr))
	ptBase := unsafe.Add(unsafe.Pointer(hdr), uintptr(hdr.phoff))

	var foundVaddr bool
	var dyn unsafe.Pointer
	for i := uint16(0); i < hdr.phnum; i++ {
		pt := (*vdsoElfPhdr)(unsafe.Add(ptBase, uintptr(i)*unsafe.Sizeof(vdsoElfPhdr{})))
		switch pt.typ {
		case vdsoPTLoad:
			if !foundVaddr {
				foundVaddr = true
				info.loadOffset = info.loadAddr + uintptr(pt.offset-pt.vaddr)
			}
		case vdsoPTDynamic:
			dyn = unsafe.Add(unsafe.Pointer(hdr), uintptr(pt.offset))
		}
	}
	if !foundVaddr || dyn == nil {
		return
	}

	var hash, gnuhash unsafe.Pointer
	for i := uintptr(0); ; i++ {
		dt := (*vdsoElfDyn)(unsafe.Add(dyn, i*unsafe.Sizeof(vdsoElfDyn{})))
		if dt.tag == vdsoDTNull {
			break
		}
		p := unsafe.Pointer(info.loadOffset + uintptr(dt.val))
		switch dt.tag {
		case vdsoDTStrtab:
			info.symstrings = p
		case vdsoDTSymtab:
			info.symtab = p
		case vdsoDTHash:
			hash = p
		case vdsoDTGnuHash:
			gnuhash = p
		case vdsoDTVersym:
			info.versym = p
		case vdsoDTVerdef:
			info.verdef = (*vdsoElfVerdef)(p)
		}
	}
	if info.symstrings == nil || info.symtab == nil || (hash == nil && gnuhash == nil) {
		return
	}
	if info.verdef == nil {
		info.versym = nil
	}
	if gnuhash != nil {
		nbucket := vdsoU32At(gnuhash, 0)
		symOff := vdsoU32At(gnuhash, 1)
		bloomSize := vdsoU32At(gnuhash, 2)
		if nbucket == 0 {
			return
		}
		// ELF64 GNU hash bloom words are 64-bit (2 uint32s each).
		bucketOff := uintptr(4+bloomSize*2) * 4
		info.nbucket = nbucket
		info.symOff = symOff
		info.bucket = unsafe.Add(gnuhash, bucketOff)
		info.chain = unsafe.Add(gnuhash, bucketOff+uintptr(nbucket)*4)
		info.isGNUHash = true
	} else {
		nbucket := vdsoU32At(hash, 0)
		nchain := vdsoU32At(hash, 1)
		if nbucket == 0 || nchain == 0 {
			return
		}
		info.nbucket = nbucket
		info.nchain = nchain
		info.bucket = unsafe.Add(hash, 8)
		info.chain = unsafe.Add(hash, 8+uintptr(nbucket)*4)
	}
	info.valid = true
}

//go:nosplit
func vdsoFindVersion(info *vdsoInfo, ver *vdsoVersionKey) int32 {
	if !info.valid || info.verdef == nil {
		return 0
	}
	def := info.verdef
	for {
		if def.flags&vdsoVerFlgBase == 0 {
			aux := (*vdsoElfVerdaux)(unsafe.Add(unsafe.Pointer(def), uintptr(def.aux)))
			if def.hash == ver.verHash && vdsoStrEq(unsafe.Add(info.symstrings, uintptr(aux.name)), ver.version) {
				return int32(def.ndx & 0x7fff)
			}
		}
		if def.next == 0 {
			break
		}
		def = (*vdsoElfVerdef)(unsafe.Add(unsafe.Pointer(def), uintptr(def.next)))
	}
	return -1
}

//go:nosplit
func vdsoApplySym(info *vdsoInfo, symIndex uint32, version int32, k *vdsoSymbolKey) bool {
	sym := (*vdsoElfSym)(unsafe.Add(info.symtab, uintptr(symIndex)*unsafe.Sizeof(vdsoElfSym{})))
	typ := sym.info & 0xf
	bind := sym.info >> 4
	if (typ != vdsoSTTFunc && typ != vdsoSTTNotype) || (bind != vdsoSTBGlobal && bind != vdsoSTBWeak) || sym.shndx == vdsoSHNUndef {
		return false
	}
	if !vdsoStrEq(unsafe.Add(info.symstrings, uintptr(sym.name)), k.name) {
		return false
	}
	if info.versym != nil && version != 0 {
		v := *(*uint16)(unsafe.Add(info.versym, uintptr(symIndex)*2))
		if int32(v&0x7fff) != version {
			return false
		}
	}
	rtAtomicStore64((*uint64)(unsafe.Pointer(k.ptr)), uint64(info.loadOffset+uintptr(sym.value)))
	return true
}

//go:nosplit
func vdsoParseSymbols(info *vdsoInfo, version int32) {
	if !info.valid {
		return
	}
	if !info.isGNUHash {
		for i := range vdsoSymbolKeys {
			k := &vdsoSymbolKeys[i]
			for chain := vdsoU32At(info.bucket, k.symHash%info.nbucket); chain != 0 && chain < info.nchain; chain = vdsoU32At(info.chain, chain) {
				if vdsoApplySym(info, chain, version, k) {
					break
				}
			}
		}
		return
	}
	for i := range vdsoSymbolKeys {
		k := &vdsoSymbolKeys[i]
		symIndex := vdsoU32At(info.bucket, k.gnuHash%info.nbucket)
		if symIndex < info.symOff {
			continue
		}
		for ; ; symIndex++ {
			hash := vdsoU32At(info.chain, symIndex-info.symOff)
			if hash|1 == k.gnuHash|1 {
				if vdsoApplySym(info, symIndex, version, k) {
					break
				}
			}
			if hash&1 != 0 {
				break
			}
		}
	}
}

func vdsoEnsureInit() {
	if rtAtomicLoad32(&vdsoInitState) == 2 {
		return
	}
	if rtAtomicCas32(&vdsoInitState, 0, 1) {
		vec := linuxEnsureAuxv()
		var ehdrAddr uintptr
		for i := 0; i+1 < len(vec); i += 2 {
			switch vec[i] {
			case vdsoAtPagesz:
				if vec[i+1] >= 4096 && (vec[i+1]&(vec[i+1]-1)) == 0 {
					vdsoPageSize = vec[i+1]
				}
			case vdsoAtSysinfoEhdr:
				ehdrAddr = vec[i+1]
			}
		}
		if ehdrAddr != 0 {
			var info vdsoInfo
			vdsoInitFromEhdr(&info, (*vdsoElfEhdr)(unsafe.Pointer(ehdrAddr)))
			vdsoParseSymbols(&info, vdsoFindVersion(&info, &vdsoLinuxVersion))
			vgetrandomInit()
		}
		rtAtomicStore32(&vdsoInitState, 2)
		return
	}
	for rtAtomicLoad32(&vdsoInitState) != 2 {
		osYield()
	}
}

func init() {
	vdsoEnsureInit()
}

//go:noinline
//go:nosplit
//go:nowritebarrierrec
func vdsoCallClockGettime(clkid uintptr, ts *linuxTimespec) int32 {
	prevCtx := gTLS.closureCtx
	fvp := unsafe.Pointer(&vdsoClockgettimeSym)
	f := *(*func(uintptr, *linuxTimespec) int32)(unsafe.Pointer(&fvp))
	ret := f(clkid, ts)
	gTLS.closureCtx = prevCtx
	return ret
}

//go:nosplit
//go:nowritebarrierrec
func vdsoClockGettime(clkid uintptr, ts *linuxTimespec) bool {
	if rtAtomicLoadRelaxed64((*uint64)(unsafe.Pointer(&vdsoClockgettimeSym))) == 0 {
		return false
	}
	return vdsoCallClockGettime(clkid, ts) == 0
}
