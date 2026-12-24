//go:build llgo && unix

// Package plugin implements LLGo NewGen's thin POSIX dlopen/dlsym plugin
// overlay directly against libSystem (darwin) / libdl (unix) with zero custom C glue.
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

const rtldNowGlobal = 0x2 | 0x8

//go:linkname posixDlopen C.dlopen
func posixDlopen(path *byte, mode int32) unsafe.Pointer

//go:linkname posixDlsym C.dlsym
func posixDlsym(h unsafe.Pointer, name *byte) unsafe.Pointer

//go:linkname posixDlerror C.dlerror
func posixDlerror() *byte

func cstrBytes(s string) []byte {
	b := make([]byte, len(s)+1)
	copy(b, s)
	return b
}

func dlErrorString(fallback string) string {
	p := posixDlerror()
	if p == nil {
		return fallback
	}
	n := 0
	for *(*byte)(unsafe.Add(unsafe.Pointer(p), n)) != 0 {
		n++
	}
	if n == 0 {
		return fallback
	}
	return unsafe.String(p, n)
}

// Open opens a Go plugin.
func Open(path string) (*Plugin, error) {
	cpath := cstrBytes(path)
	h := posixDlopen(&cpath[0], rtldNowGlobal)
	if h == nil {
		return nil, errors.New(`plugin.Open("` + path + `"): ` + dlErrorString("cannot open plugin"))
	}
	return &Plugin{pluginpath: path, handle: h}, nil
}

// Lookup searches for a symbol named symName in plugin p.
func (p *Plugin) Lookup(symName string) (Symbol, error) {
	if p == nil || p.handle == nil {
		return nil, errors.New(`plugin: symbol ` + symName + ` not found`)
	}
	cname := cstrBytes(symName)
	sym := posixDlsym(p.handle, &cname[0])
	if sym == nil {
		return nil, errors.New(`plugin: symbol ` + symName + ` not found in plugin ` + p.pluginpath + `: ` + dlErrorString("symbol not found"))
	}
	return sym, nil
}
