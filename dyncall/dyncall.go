package dyncall

import "errors"

// ErrUnsupported is the panic value raised by dyncall entry points when
// compiled without the LLGo runtime (Supported == false).
var ErrUnsupported = errors.New("dyncall: requires LLGo runtime")
