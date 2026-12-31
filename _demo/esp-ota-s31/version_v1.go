//go:build !ota_v2 && !ota_v2_noconfirm

package main

const (
	demoVersion = "v1"
	skipConfirm = false
)
