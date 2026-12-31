// Ed25519 lazy basepoint-table regression fixture.
//
// The baremetal source patch replaces the static [32]affineLookupTable and
// nafLookupTable8 storage with new() allocations filled under sync.Once.
// This fixture checks the RFC 8032 test vector 1 signature (which exercises
// basepointTable) and verification (which exercises basepointNafTable), and
// runs the first-use calls from several goroutines so the Once path is
// exercised on the fiber scheduler.
package main

import (
	"bytes"
	"crypto/ed25519"
	"encoding/hex"
	"sync"
)

const (
	testSeed = "9d61b19deffd5a60ba844af492ec2cc44449c5697b326919703bac031cae7f60"
	testPub  = "d75a980182b10ab7d54bfed3c964073a0ee172f3daa62325af021a68f707511a"
	testSig  = "e5564300c360ac729086e2cc806e828a84877f1eb8e5d974d873e065224901555fb8821590a33bacc61e39701cf9b46bd25bf5f0595bbe24655141438e7a100b"
)

func main() {
	seed, _ := hex.DecodeString(testSeed)
	pub, _ := hex.DecodeString(testPub)
	want, _ := hex.DecodeString(testSig)
	priv := ed25519.NewKeyFromSeed(seed)

	// Run the first ScalarBaseMult/Verify calls from multiple goroutines.
	// The shared Once must fill the tables exactly once before any caller
	// uses them; every result must match the RFC vector.
	const n = 4
	var wg sync.WaitGroup
	results := make(chan bool, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sig := ed25519.Sign(priv, nil)
			ok := bytes.Equal(sig, want) &&
				bytes.Equal(priv.Public().(ed25519.PublicKey), pub) &&
				ed25519.Verify(pub, nil, sig)
			results <- ok
		}()
	}
	wg.Wait()
	close(results)
	ok := true
	for r := range results {
		ok = ok && r
	}
	if !ok {
		println("ed25519lazy FAIL")
		return
	}
	println("ed25519lazy ok")
}
