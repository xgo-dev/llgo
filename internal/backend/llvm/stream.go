package llvm

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm/cabi"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/llvmfmv"
)

const streamIRBufBytes = 256 << 10

// irWriter either buffers emitted LLVM textual IR into a reusable byte slice
// (for EmitIR or scratch debug-location capture) or streams it directly into a
// bufio.Writer (for clang stdin pipes or temp files) without materializing the
// full module text in Go heap.
type irWriter struct {
	buf []byte
	bw  *bufio.Writer
	err error
}

func (w *irWriter) WriteString(s string) (int, error) {
	if w.bw != nil {
		if w.err != nil {
			return 0, w.err
		}
		n, err := w.bw.WriteString(s)
		if err != nil {
			w.err = err
		}
		return n, err
	}
	w.buf = append(w.buf, s...)
	return len(s), nil
}

func (w *irWriter) WriteByte(c byte) error {
	if w.bw != nil {
		if w.err != nil {
			return w.err
		}
		if err := w.bw.WriteByte(c); err != nil {
			w.err = err
			return err
		}
		return nil
	}
	w.buf = append(w.buf, c)
	return nil
}

func (w *irWriter) Write(p []byte) (int, error) {
	if w.bw != nil {
		if w.err != nil {
			return 0, w.err
		}
		n, err := w.bw.Write(p)
		if err != nil {
			w.err = err
		}
		return n, err
	}
	w.buf = append(w.buf, p...)
	return len(p), nil
}

func (w *irWriter) WriteInt(n int64) {
	if w.bw == nil {
		w.buf = strconv.AppendInt(w.buf, n, 10)
		return
	}
	var buf [24]byte
	_, _ = w.Write(strconv.AppendInt(buf[:0], n, 10))
}

func (w *irWriter) WriteUint(n uint64) {
	if w.bw == nil {
		w.buf = strconv.AppendUint(w.buf, n, 10)
		return
	}
	var buf [24]byte
	_, _ = w.Write(strconv.AppendUint(buf[:0], n, 10))
}

func (w *irWriter) Grow(n int) {
	if w.bw == nil && n > 0 {
		w.buf = slices.Grow(w.buf, n)
	}
}

func (w *irWriter) Reset() {
	w.buf = w.buf[:0]
	w.err = nil
}

func (w *irWriter) Bytes() []byte {
	return w.buf
}

func (w *irWriter) String() string {
	return string(w.buf)
}

func (w *irWriter) Flush() error {
	if w.bw == nil {
		return nil
	}
	if w.err != nil {
		return w.err
	}
	if err := w.bw.Flush(); err != nil {
		w.err = err
		return err
	}
	return nil
}

func emitModuleIR(cgu *lir.CGU, rt resolvedTarget, opts backend.Options, compat irCompat, cabiReg *cabi.Registry) (string, error) {
	irText, _, err := emitModuleIRToWriter(cgu, rt, opts, compat, false, false, cabiReg, nil)
	return irText, err
}

func emitModuleIRLineTables(cgu *lir.CGU, rt resolvedTarget, opts backend.Options, compat irCompat) (string, error) {
	irText, _, err := emitModuleIRToWriter(cgu, rt, opts, compat, true, false, nil, nil)
	return irText, err
}

func emitModuleIRUnnamed(cgu *lir.CGU, rt resolvedTarget, opts backend.Options, compat irCompat, lineTableOnly bool, cabiReg *cabi.Registry) (string, error) {
	irText, _, err := emitModuleIRToWriter(cgu, rt, opts, compat, lineTableOnly, true, cabiReg, nil)
	return irText, err
}

// EmitIRToWriter validates cgu via cgu.VerifyForRead() and streams identical
// deterministic LLVM 22 textual IR directly to w without materializing the full
// module string in memory.
func EmitIRToWriter(cgu *lir.CGU, opts backend.Options, w io.Writer) error {
	if cgu == nil {
		return fmt.Errorf("llvm: nil CGU")
	}
	if w == nil {
		return fmt.Errorf("llvm: nil writer")
	}
	if _, err := cgu.VerifyForRead(); err != nil {
		return fmt.Errorf("llvm: CGU verification failed: %w", err)
	}
	rt, err := resolveTarget(opts.Target, cgu.AddrSize)
	if err != nil {
		return err
	}
	cgu, err = llvmfmv.Run(cgu, opts.Target)
	if err != nil {
		return err
	}
	bw, ok := w.(*bufio.Writer)
	if !ok {
		bw = bufio.NewWriterSize(w, streamIRBufBytes)
	}
	_, writeErr, emitErr := emitModuleIRToWriter(cgu, rt, opts, irCompat{}, false, false, nil, bw)
	if emitErr != nil {
		return emitErr
	}
	return writeErr
}

func (b *Backend) compileCGUStreaming(
	cgu *lir.CGU,
	rt resolvedTarget,
	opts backend.Options,
	compat irCompat,
	wantPCLN bool,
	wantWasmLineTables bool,
) (*backend.CompileOutput, error) {
	out := &backend.CompileOutput{}
	if wantPCLN {
		objLineTables := !opts.DebugInfo && cgu.Debug != nil
		obj, pclnUnit, err := b.compileObjectWithPCLNStream(cgu, rt, opts, compat, objLineTables)
		if err != nil {
			return nil, err
		}
		out.Object = obj
		out.PCLN = pclnUnit
		if opts.EmitBitcode {
			bcOpts := opts
			bcOpts.EmitObject = false
			bcOpts.EmitBitcode = true
			bcOpts.EmitIR = false
			_, bc, err := b.compileCGUWithClangStream(cgu, rt, bcOpts, compat, false)
			if err != nil {
				return nil, err
			}
			out.Bitcode = bc
		}
		return out, nil
	}
	if wantWasmLineTables {
		objOpts := opts
		objOpts.EmitObject = true
		objOpts.EmitBitcode = false
		objOpts.EmitIR = false
		objOpts.DebugInfo = false
		obj, _, err := b.compileCGUWithClangStream(cgu, rt, objOpts, compat, true)
		if err != nil {
			return nil, err
		}
		out.Object = obj
		if opts.EmitBitcode {
			bcOpts := opts
			bcOpts.EmitObject = false
			bcOpts.EmitBitcode = true
			bcOpts.EmitIR = false
			_, bc, err := b.compileCGUWithClangStream(cgu, rt, bcOpts, compat, false)
			if err != nil {
				return nil, err
			}
			out.Bitcode = bc
		}
		return out, nil
	}
	obj, bc, err := b.compileCGUWithClangStream(cgu, rt, opts, compat, false)
	if err != nil {
		return nil, err
	}
	out.Object = obj
	out.Bitcode = bc
	return out, nil
}

func (b *Backend) compileObjectWithPCLNStream(
	cgu *lir.CGU,
	rt resolvedTarget,
	opts backend.Options,
	compat irCompat,
	lineTableOnly bool,
) ([]byte, []byte, error) {
	objOpts := opts
	objOpts.EmitObject = true
	objOpts.EmitBitcode = false
	objOpts.EmitIR = false
	obj, _, err := b.compileCGUWithClangStream(cgu, rt, objOpts, compat, lineTableOnly)
	if err != nil {
		return nil, nil, err
	}
	return finishObjectWithPCLN(obj, cgu, rt, opts)
}

func (b *Backend) compileCGUWithClangStream(
	cgu *lir.CGU,
	rt resolvedTarget,
	opts backend.Options,
	compat irCompat,
	lineTableOnly bool,
) (obj []byte, bc []byte, err error) {
	if b.clangPath == "" {
		return nil, nil, errors.New("llvm: clang toolchain not found (set Config.ClangPath or install clang on PATH)")
	}
	if !b.clangIsApple && b.clangMajor > 0 && b.clangMajor < 16 {
		return nil, nil, fmt.Errorf("llvm: unsupported clang major version %d (%q); minimum supported LLVM major is 16", b.clangMajor, b.clangVersion)
	}

	baseArgs, err := b.buildClangBaseArgs(rt, opts)
	if err != nil {
		return nil, nil, err
	}

	tmpDir, err := os.MkdirTemp(b.tempDir, "llgo-llvm-*")
	if err != nil {
		return nil, nil, fmt.Errorf("llvm: create temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	allowCC1 := b.canUseDirectCC1(opts)
	unnamedSSA := !opts.EmitIR
	emitFn := func(bw *bufio.Writer) (error, error) {
		_, writeErr, emitErr := emitModuleIRToWriter(cgu, rt, opts, compat, lineTableOnly, unnamedSSA, nil, bw)
		return writeErr, emitErr
	}

	if opts.EmitObject && opts.EmitBitcode {
		inPath := filepath.Join(tmpDir, "in.ll")
		if err := writeStreamIRFile(inPath, emitFn); err != nil {
			return nil, nil, err
		}
		objPath := filepath.Join(tmpDir, "out.o")
		if err := b.compileArtifactFromFile(baseArgs, false, false, objPath, inPath, allowCC1); err != nil {
			return nil, nil, err
		}
		obj, err = os.ReadFile(objPath)
		if err != nil {
			return nil, nil, fmt.Errorf("llvm: read compiled object: %w", err)
		}
		bcPath := filepath.Join(tmpDir, "out.bc")
		if err := b.compileArtifactFromFile(baseArgs, true, opts.LTOThin, bcPath, inPath, allowCC1); err != nil {
			return nil, nil, err
		}
		bc, err = os.ReadFile(bcPath)
		if err != nil {
			return nil, nil, fmt.Errorf("llvm: read compiled bitcode: %w", err)
		}
		return obj, bc, nil
	}

	if opts.EmitObject {
		outPath := filepath.Join(tmpDir, "out.o")
		if b.canUseDirectLLC(cgu, rt, opts) {
			if llcArgs, ok := b.lookupLLCArgs(baseArgs, rt, opts, outPath); ok {
				startErr, runErr := b.runCommandStream(b.llcPath, llcArgs, emitFn)
				if runErr == nil {
					obj, err = os.ReadFile(outPath)
					if err != nil {
						return nil, nil, fmt.Errorf("llvm: read compiled object: %w", err)
					}
					return obj, nil, nil
				}
				if startErr == nil || !errors.Is(startErr, os.ErrNotExist) {
					return nil, nil, runErr
				}
			}
		}
		if err := b.compileArtifactStream(baseArgs, false, false, outPath, allowCC1, emitFn); err != nil {
			return nil, nil, err
		}
		obj, err = os.ReadFile(outPath)
		if err != nil {
			return nil, nil, fmt.Errorf("llvm: read compiled object: %w", err)
		}
		return obj, nil, nil
	}

	if opts.EmitBitcode {
		outPath := filepath.Join(tmpDir, "out.bc")
		if err := b.compileArtifactStream(baseArgs, true, opts.LTOThin, outPath, allowCC1, emitFn); err != nil {
			return nil, nil, err
		}
		bc, err = os.ReadFile(outPath)
		if err != nil {
			return nil, nil, fmt.Errorf("llvm: read compiled bitcode: %w", err)
		}
		return nil, bc, nil
	}

	return nil, nil, nil
}

func writeStreamIRFile(inPath string, emitFn func(*bufio.Writer) (error, error)) error {
	f, err := os.Create(inPath)
	if err != nil {
		return fmt.Errorf("llvm: create temp IR file: %w", err)
	}
	bw := bufio.NewWriterSize(f, streamIRBufBytes)
	writeErr, emitErr := emitFn(bw)
	closeErr := f.Close()
	if emitErr != nil {
		return emitErr
	}
	if writeErr != nil {
		return fmt.Errorf("llvm: write temp IR file: %w", writeErr)
	}
	if closeErr != nil {
		return fmt.Errorf("llvm: close temp IR file: %w", closeErr)
	}
	return nil
}

func (b *Backend) compileArtifactStream(
	baseArgs []string,
	emitBitcode, ltoThin bool,
	outPath string,
	allowCC1 bool,
	emitFn func(*bufio.Writer) (writeErr, emitErr error),
) error {
	if allowCC1 {
		if tmpl, ok := b.lookupOrProbeCC1(baseArgs, emitBitcode, ltoThin); ok && tmpl.Valid {
			args := instantiateCC1Args(tmpl, outPath)
			startErr, runErr := b.runCommandStream(tmpl.Exe, args, emitFn)
			if runErr == nil {
				return nil
			}
			if startErr != nil && errors.Is(startErr, os.ErrNotExist) {
				b.invalidateCC1(cc1CacheKey(baseArgs, emitBitcode, ltoThin))
			} else {
				return runErr
			}
		}
	}
	_, runErr := b.runCommandStream(b.clangPath, driverArgsForArtifact(baseArgs, emitBitcode, ltoThin, outPath), emitFn)
	return runErr
}

func (b *Backend) compileArtifactFromFile(
	baseArgs []string,
	emitBitcode, ltoThin bool,
	outPath, inPath string,
	allowCC1 bool,
) error {
	if allowCC1 {
		if tmpl, ok := b.lookupOrProbeCC1(baseArgs, emitBitcode, ltoThin); ok && tmpl.Valid {
			args := instantiateCC1Args(tmpl, outPath)
			err := b.runCommandFile(tmpl.Exe, args, inPath)
			if err == nil {
				return nil
			}
			if errors.Is(err, os.ErrNotExist) {
				b.invalidateCC1(cc1CacheKey(baseArgs, emitBitcode, ltoThin))
			} else {
				return err
			}
		}
	}
	return b.runCommandFile(b.clangPath, driverArgsForArtifact(baseArgs, emitBitcode, ltoThin, outPath), inPath)
}

func (b *Backend) runCommandStream(
	exe string,
	args []string,
	emitFn func(*bufio.Writer) (writeErr, emitErr error),
) (startErr, runErr error) {
	cmd := exec.Command(exe, args...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("llvm: clang stdin pipe: %w", err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return err, fmt.Errorf("llvm: clang failed: %w", err)
	}

	bw := bufio.NewWriterSize(stdin, streamIRBufBytes)
	writeErr, emitErr := emitFn(bw)
	closeErr := stdin.Close()
	waitErr := cmd.Wait()

	if emitErr != nil {
		return nil, emitErr
	}
	if waitErr != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return nil, fmt.Errorf("llvm: clang failed (%w):\n%s", waitErr, msg)
		}
		return nil, fmt.Errorf("llvm: clang failed: %w", waitErr)
	}
	if writeErr != nil {
		return nil, fmt.Errorf("llvm: write IR to clang stdin: %w", writeErr)
	}
	if closeErr != nil {
		return nil, fmt.Errorf("llvm: close clang stdin: %w", closeErr)
	}
	return nil, nil
}

func (b *Backend) runCommandFile(exe string, args []string, inPath string) error {
	f, err := os.Open(inPath)
	if err != nil {
		return fmt.Errorf("llvm: open temp IR file: %w", err)
	}
	defer f.Close()

	cmd := exec.Command(exe, args...)
	cmd.Stdin = f
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return fmt.Errorf("llvm: clang failed (%w):\n%s", err, msg)
		}
		return fmt.Errorf("llvm: clang failed: %w", err)
	}
	return nil
}
