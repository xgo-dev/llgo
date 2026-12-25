//go:build llgo && !unix

// Package plugin provides the non-Unix stub for Go dynamic plugins.
package plugin

import "errors"

// Plugin is a loaded Go plugin.
type Plugin struct {
	pluginpath string
}

// A Symbol is a pointer to a variable or function.
type Symbol any

// Open returns an error on platforms without POSIX dynamic plugin loading.
func Open(path string) (*Plugin, error) {
	return nil, errors.New(`plugin.Open("` + path + `"): not implemented on this platform`)
}

// Lookup returns an error on platforms without POSIX dynamic plugin loading.
func (p *Plugin) Lookup(symName string) (Symbol, error) {
	return nil, errors.New(`plugin: symbol ` + symName + ` not found`)
}
