package main

import "crypto/rand"

func main() {
	println("rand-fail: start")
	var b [16]byte
	_, _ = rand.Read(b[:])
	println("rand-fail: UNEXPECTED SUCCESS")
}
