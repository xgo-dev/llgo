//go:build llgo && baremetal && (esp32c3 || esp32s31)

package nvs

import (
	"sync"
	"unsafe"

	"github.com/xgo-dev/llgo/pkg/esp/internal/flash"
)

const (
	defaultNVSOffset uint32 = 0x9000
	defaultNVSSize   uint32 = 0x6000
)

var (
	globalMu    sync.Mutex
	globalStore *store

	// Staging buffers backing the pkg/esp/nvs Go API contract (MaxValue, MaxKeys).
	valBuf [MaxValue]byte
	keyTbl [MaxKeys * (MaxKeyLen + 1)]byte
)

func getOrCreateStore() *store {
	globalMu.Lock()
	defer globalMu.Unlock()
	if globalStore != nil {
		return globalStore
	}
	dev := flash.Default()
	off, sz := defaultNVSOffset, defaultNVSSize
	if p, ok, err := flash.FindPartition(dev, flash.PartTypeData, flash.PartSubTypeDataNVS, "nvs"); err == nil && ok && p.Size >= 2*pageSize {
		off, sz = p.Offset, p.Size
	}
	globalStore = newStore(dev, off, sz)
	return globalStore
}

func flashInit() int32 {
	st := getOrCreateStore()
	rc := st.init()
	if rc == espErrNVSNoFreePages || rc == espErrNVSNewVersion {
		if erc := st.eraseAll(); erc != espOK {
			return erc
		}
		rc = st.init()
	}
	return rc
}

func flashDeinit() int32 {
	globalMu.Lock()
	st := globalStore
	globalMu.Unlock()
	if st == nil {
		return espErrNVSNotInit
	}
	return st.deinit()
}

func bytesString(p *byte, n int32) string {
	if p == nil || n <= 0 {
		return ""
	}
	return string(unsafe.Slice(p, int(n)))
}

func cString(p *byte) string {
	if p == nil {
		return ""
	}
	n := 0
	for n < 4096 {
		if *(*byte)(unsafe.Add(unsafe.Pointer(p), n)) == 0 {
			break
		}
		n++
	}
	if n == 0 {
		return ""
	}
	return string(unsafe.Slice(p, n))
}

func openNs(ns *byte, nsLen int32, handle *uintptr) int32 {
	st := getOrCreateStore()
	h, rc := st.open(bytesString(ns, nsLen), false)
	if rc != espOK {
		return rc
	}
	*handle = h
	return espOK
}

func closeNs(handle uintptr) {
	globalMu.Lock()
	st := globalStore
	globalMu.Unlock()
	if st != nil {
		st.close(handle)
	}
}

func getU8(h uintptr, key *byte, keyLen int32, out *uint8) int32 {
	st := getOrCreateStore()
	v, rc := st.getPrim(h, bytesString(key, keyLen), itemTypeU8)
	if rc == espOK {
		*out = uint8(v)
	}
	return rc
}

func getI32(h uintptr, key *byte, keyLen int32, out *int32) int32 {
	st := getOrCreateStore()
	v, rc := st.getPrim(h, bytesString(key, keyLen), itemTypeI32)
	if rc == espOK {
		*out = int32(uint32(v))
	}
	return rc
}

func getU64(h uintptr, key *byte, keyLen int32, out *uint64) int32 {
	st := getOrCreateStore()
	v, rc := st.getPrim(h, bytesString(key, keyLen), itemTypeU64)
	if rc == espOK {
		*out = v
	}
	return rc
}

func getStr(h uintptr, key *byte, keyLen int32, outLen *int32, outBuf **byte) int32 {
	st := getOrCreateStore()
	b, rc := st.getString(h, bytesString(key, keyLen))
	if rc != espOK {
		return rc
	}
	if len(b) > MaxValue {
		return errTooLong
	}
	copy(valBuf[:], b)
	*outLen = int32(len(b))
	*outBuf = &valBuf[0]
	return espOK
}

func getBlob(h uintptr, key *byte, keyLen int32, outLen *int32, outBuf **byte) int32 {
	st := getOrCreateStore()
	b, rc := st.getBlob(h, bytesString(key, keyLen))
	if rc != espOK {
		return rc
	}
	if len(b) > MaxValue {
		return errTooLong
	}
	copy(valBuf[:], b)
	*outLen = int32(len(b))
	*outBuf = &valBuf[0]
	return espOK
}

func setU8(h uintptr, key *byte, keyLen int32, v uint8) int32 {
	return getOrCreateStore().setPrim(h, bytesString(key, keyLen), itemTypeU8, uint64(v))
}

func setI32(h uintptr, key *byte, keyLen int32, v int32) int32 {
	return getOrCreateStore().setPrim(h, bytesString(key, keyLen), itemTypeI32, uint64(uint32(v)))
}

func setU64(h uintptr, key *byte, keyLen int32, v uint64) int32 {
	return getOrCreateStore().setPrim(h, bytesString(key, keyLen), itemTypeU64, v)
}

func setStr(h uintptr, key *byte, keyLen int32, val *byte) int32 {
	s := cString(val)
	return getOrCreateStore().setString(h, bytesString(key, keyLen), []byte(s))
}

func setBlob(h uintptr, key *byte, keyLen int32, val *byte, valLen int32) int32 {
	var b []byte
	if val != nil && valLen > 0 {
		b = unsafe.Slice(val, int(valLen))
	}
	return getOrCreateStore().setBlob(h, bytesString(key, keyLen), b)
}

func eraseKey(h uintptr, key *byte, keyLen int32) int32 {
	return getOrCreateStore().eraseKey(h, bytesString(key, keyLen))
}

func commit(h uintptr) int32 {
	return getOrCreateStore().commit(h)
}

func listKeys(ns *byte, nsLen int32, outCount *int32, outTable **byte) int32 {
	keys, rc := getOrCreateStore().listKeys(bytesString(ns, nsLen))
	if rc != espOK {
		return rc
	}
	if len(keys) > MaxKeys {
		return errTooManyKeys
	}
	stride := MaxKeyLen + 1
	for i, k := range keys {
		base := i * stride
		for j := 0; j < stride; j++ {
			keyTbl[base+j] = 0
		}
		copy(keyTbl[base:base+MaxKeyLen], k)
	}
	*outCount = int32(len(keys))
	*outTable = &keyTbl[0]
	return espOK
}

func getStats(used *int32, free *int32, available *int32, total *int32, nsCount *int32) int32 {
	st, rc := getOrCreateStore().stats()
	if rc != espOK {
		return rc
	}
	*used = st.Used
	*free = st.Free
	*available = st.Available
	*total = st.Total
	*nsCount = st.Namespaces
	return espOK
}

// ---- Standard ESP-IDF C NVS exports (strong overrides for Bluedroid/WiFi/PHY) ----

//export nvs_flash_init
func cNVSFlashInit() int32 {
	return flashInit()
}

//export nvs_flash_deinit
func cNVSFlashDeinit() int32 {
	return flashDeinit()
}

//export nvs_flash_erase
func cNVSFlashErase() int32 {
	return getOrCreateStore().eraseAll()
}

// The blob's btc_config persists stack parameters in the "config"
// namespace. The values regenerate from defaults every boot, so the
// namespace is served inert: opens succeed, writes commit to nothing,
// reads report not-found. The store's write path currently trips a
// heap-corruption bug on the chunked-blob path (slice header trampled
// between staging and commit), and config persistence buys nothing
// during bring-up - see the S31 campaign notes.
const inertConfigHandle = uint32(0xCAFEC001)

// WriteGate defaults closed: every store write/commit is acknowledged
// without touching flash. The BTC config path trips a heap-corruption bug
// on the chunked-blob write (slice header trampled between staging and
// commit - GC-precision investigation pending), and BT/BLE bring-up needs
// no persistence: stack parameters regenerate from defaults each boot.
// pkg/esp/wifi reopens the gate via SetWriteGate(true) when it links in.
var writeGateClosed = true

// SetWriteGate opens/closes the store write path (wifi persistence on).
func SetWriteGate(open bool) { writeGateClosed = !open }

func isInertHandle(h uint32) bool {
	return writeGateClosed || h == inertConfigHandle
}

//export nvs_open
func cNVSOpen(name *byte, openMode uint32, outHandle *uint32) int32 {
	if outHandle == nil {
		return espErrInvalidArg
	}
	if cString(name) == "config" {
		*outHandle = inertConfigHandle
		return espOK
	}
	h, rc := getOrCreateStore().open(cString(name), openMode == 0)
	if rc == espOK {
		*outHandle = uint32(h)
	}
	return rc
}

//export nvs_close
func cNVSClose(handle uint32) {
	if isInertHandle(handle) {
		return
	}
	closeNs(uintptr(handle))
}

//export nvs_commit
func cNVSCommit(handle uint32) int32 {
	if isInertHandle(handle) {
		return espOK
	}
	return commit(uintptr(handle))
}

//export nvs_get_blob
func cNVSGetBlob(handle uint32, key *byte, outValue unsafe.Pointer, length *uintptr) int32 {
	if isInertHandle(handle) {
		return espErrNVSNotFound
	}
	if length == nil {
		return espErrInvalidArg
	}
	b, rc := getOrCreateStore().getBlob(uintptr(handle), cString(key))
	if rc != espOK {
		return rc
	}
	if outValue == nil {
		*length = uintptr(len(b))
		return espOK
	}
	if *length < uintptr(len(b)) {
		*length = uintptr(len(b))
		return espErrNVSInvalidLen
	}
	if len(b) > 0 {
		copy(unsafe.Slice((*byte)(outValue), len(b)), b)
	}
	*length = uintptr(len(b))
	return espOK
}

//export nvs_set_blob
func cNVSSetBlob(handle uint32, key *byte, value unsafe.Pointer, length uintptr) int32 {
	if isInertHandle(handle) {
		return espOK
	}
	if value == nil && length > 0 {
		return espErrInvalidArg
	}
	var b []byte
	if value != nil && length > 0 {
		b = unsafe.Slice((*byte)(value), int(length))
	}
	return getOrCreateStore().setBlob(uintptr(handle), cString(key), b)
}

//export nvs_erase_key
func cNVSEraseKey(handle uint32, key *byte) int32 {
	if isInertHandle(handle) {
		return espOK
	}
	return getOrCreateStore().eraseKey(uintptr(handle), cString(key))
}

//export nvs_erase_all
func cNVSEraseAll(handle uint32) int32 {
	if isInertHandle(handle) {
		return espOK
	}
	return getOrCreateStore().eraseNamespace(uintptr(handle))
}
