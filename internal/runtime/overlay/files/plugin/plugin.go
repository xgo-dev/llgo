//go:build llgo

// Package plugin implements LLGo NewGen's thin dlopen/dlsym plugin overlay
// without depending on cmd/compile's gc-specific runtime module linker tables.
package plugin

import (
	"errors"
	"unsafe"
)

// Plugin is a loaded Go plugin.
type Plugin struct {
	pluginpath string
	handle     unsafe.Pointer
}

// A Symbol is a pointer to a variable or function.
type Symbol any

//go:linkname pluginDlopen C.__llgo_dlopen
func pluginDlopen(path *byte, pathLen int64, errBuf *byte, errCap int64, outErrLen *int64) unsafe.Pointer

//go:linkname pluginDlsym C.__llgo_dlsym
func pluginDlsym(h unsafe.Pointer, name *byte, nameLen int64, errBuf *byte, errCap int64, outErrLen *int64) unsafe.Pointer

// Open opens a Go plugin.
func Open(path string) (*Plugin, error) {
	var errBuf [512]byte
	var errLen int64
	h := pluginDlopen(unsafe.StringData(path), int64(len(path)), &errBuf[0], int64(len(errBuf)), &errLen)
	if h == nil {
		msg := string(errBuf[:errLen])
		if msg == "" {
			msg = "cannot open plugin"
		}
		return nil, errors.New(`plugin.Open("` + path + `"): ` + msg)
	}
	return &Plugin{pluginpath: path, handle: h}, nil
}

// Lookup searches for a symbol named symName in plugin p.
func (p *Plugin) Lookup(symName string) (Symbol, error) {
	if p == nil || p.handle == nil {
		return nil, errors.New(`plugin: symbol ` + symName + ` not found`)
	}
	var errBuf [512]byte
	var errLen int64
	sym := pluginDlsym(p.handle, unsafe.StringData(symName), int64(len(symName)), &errBuf[0], int64(len(errBuf)), &errLen)
	if sym == nil {
		msg := string(errBuf[:errLen])
		if msg == "" {
			msg = "symbol not found"
		}
		return nil, errors.New(`plugin: symbol ` + symName + ` not found in plugin ` + p.pluginpath + `: ` + msg)
	}
	return sym, nil
}
