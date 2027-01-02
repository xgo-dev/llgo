package compiler

import (
	"os"
	"path/filepath"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
)

// NewSelfExec runs the driver's own action entry point. Standalone tools and
// any worker we cannot identify retain strict snapshot verification.
func NewSelfExec(args ...string) (*Exec, error) {
	path, err := os.Executable()
	if err != nil {
		return nil, err
	}
	self, _ := os.Stat(path)
	return &Exec{Path: path, Args: args, self: self}, nil
}

func (e *Exec) selfReply() bool {
	if e.self == nil || !filepath.IsAbs(e.Path) {
		return false
	}
	info, err := os.Stat(e.Path)
	return err == nil && os.SameFile(e.self, info)
}

func (e *Exec) decodePackageReply(data []byte) (*goir.Package, error) {
	if e.selfReply() {
		return goir.DecodePackageFromCompiler(data)
	}
	return goir.DecodePackage(data)
}

func (e *Exec) decodeCGUReply(data []byte) (*lir.CGU, error) {
	if e.selfReply() {
		return lir.DecodeCGUFromCompiler(data)
	}
	return lir.DecodeCGU(data)
}
