//go:build llgo && freestanding && embedded

package runtime

// Crypto/FIPS linkname hooks needed by bare-metal stdlib builds. The hosted
// and Wasm hook files cover their own build modes; bare-metal crypto/rand,
// sha3, hmac and entropy pull these symbols without importing hosted OS code.

var (
	bmFipsBypassed  bool
	bmFipsIndicator uint8
)

//go:linkname bmFipsIsBypassed crypto/fips140.isBypassed
func bmFipsIsBypassed() bool { return bmFipsBypassed }

//go:linkname bmFipsSetBypass crypto/fips140.setBypass
func bmFipsSetBypass() { bmFipsBypassed = true }

//go:linkname bmFipsUnsetBypass crypto/fips140.unsetBypass
func bmFipsUnsetBypass() { bmFipsBypassed = false }

//go:linkname bmFipsInternalFatal crypto/internal/fips140.fatal
func bmFipsInternalFatal(s string) { gopanic(plainError(s)) }

//go:linkname bmFipsGetIndicator crypto/internal/fips140.getIndicator
func bmFipsGetIndicator() uint8 { return bmFipsIndicator }

//go:linkname bmFipsSetIndicator crypto/internal/fips140.setIndicator
func bmFipsSetIndicator(v uint8) { bmFipsIndicator = v }

//go:linkname bmFipsMonoTime crypto/internal/fips140deps/time.monoTime
func bmFipsMonoTime() int64 { return osNanotime() }

//go:linkname bmCryptoDigestFatal crypto/internal/sysrand.fatal
func bmCryptoDigestFatal(s string) { gopanic(plainError(s)) }

//go:linkname bmRandFatal crypto/rand.fatal
func bmRandFatal(s string) { gopanic(plainError(s)) }

//go:linkname bmSubtleSetDITEnabled crypto/subtle.setDITEnabled
func bmSubtleSetDITEnabled() bool { return false }

//go:linkname bmSubtleSetDITDisabled crypto/subtle.setDITDisabled
func bmSubtleSetDITDisabled() {}
