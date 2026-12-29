//go:build !llgo

package ixgo

import "testing"

func TestIxgoRequiresLLGo(t *testing.T) {
	t.Skip("ixgo runtime dynamic method registration tests require llgo")
}
