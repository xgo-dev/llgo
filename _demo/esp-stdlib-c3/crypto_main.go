//go:build crypto

// crypto variant: `-tags crypto`.
package main

func main() {
	println("=== esp32c3 baremetal stdlib crypto probe ===")
	testCrypto()
	summary()
}
