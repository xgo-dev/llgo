/*
 * Copyright (c) 2026 The XGo Authors (xgo.dev). All rights reserved.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

// Package browserdebug converts standards-based WebAssembly DWARF into the
// compact query index used by LLGo's Chrome Language Extension. DWARF remains
// the source of truth; the index is generated for a debug session and is not a
// compiler-owned replacement debug format.
package browserdebug

import (
	"bytes"
	"debug/dwarf"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/xgo-dev/llgo/internal/debugabi"
	"github.com/xgo-dev/llgo/internal/wasmdebug"
)

const IndexVersion = 1

// PathMapping maps a source prefix recorded by the compiler to a local source
// prefix. The longest matching From prefix wins.
type PathMapping struct {
	From string
	To   string
}

// ParsePathMapping parses the debugger spelling FROM=TO.
func ParsePathMapping(value string) (PathMapping, error) {
	from, to, ok := strings.Cut(value, "=")
	if !ok || from == "" || to == "" {
		return PathMapping{}, fmt.Errorf("source mapping %q must be FROM=TO", value)
	}
	return PathMapping{From: filepath.Clean(from), To: filepath.Clean(to)}, nil
}

// Index is the transport-neutral state consumed by the browser extension.
type Index struct {
	Contract       string          `json:"contract"`
	Version        int             `json:"version"`
	BuildID        string          `json:"build_id"`
	Artifact       string          `json:"artifact"`
	Record         Record          `json:"record"`
	Sources        []Source        `json:"sources"`
	Lines          []LineRange     `json:"lines"`
	Functions      []Function      `json:"functions"`
	FunctionValues []FunctionValue `json:"function_values,omitempty"`
	Variables      []Variable      `json:"variables"`
	Types          []Type          `json:"types"`
	Diagnostics    []string        `json:"diagnostics,omitempty"`
}

type Record struct {
	RecordVersion        uint8              `json:"record_version"`
	SchemaVersion        uint8              `json:"schema_version"`
	RuntimeLayoutVersion uint8              `json:"runtime_layout_version"`
	LLGoABIVersion       uint8              `json:"llgo_abi_version"`
	PointerSize          uint8              `json:"pointer_size"`
	ByteOrder            debugabi.ByteOrder `json:"byte_order"`
}

type Source struct {
	ID    string `json:"id"`
	Path  string `json:"path"`
	URL   string `json:"url"`
	Local bool   `json:"local"`
}

type AddressRange struct {
	Start uint64 `json:"start"`
	End   uint64 `json:"end"`
}

type LineRange struct {
	Source string `json:"source"`
	Line   int    `json:"line"`
	Column int    `json:"column"`
	Start  uint64 `json:"start"`
	End    uint64 `json:"end"`
}

type Function struct {
	Name   string         `json:"name"`
	Ranges []AddressRange `json:"ranges"`
}

// FunctionValue joins a module-owned indirect-call index to its DWARF name
// and optional, compiler-described closure environment pointer type.
type FunctionValue struct {
	Index       uint32 `json:"index"`
	Name        string `json:"name"`
	Environment string `json:"environment,omitempty"`
}

type Location struct {
	Start      uint64 `json:"start,omitempty"`
	End        uint64 `json:"end,omitempty"`
	Expression string `json:"expression"`
}

type Constant struct {
	Kind  string `json:"kind"`
	Value string `json:"value"`
}

type Variable struct {
	Name      string         `json:"name"`
	Function  string         `json:"function,omitempty"`
	Scope     string         `json:"scope"`
	Type      string         `json:"type"`
	Ranges    []AddressRange `json:"ranges,omitempty"`
	Locations []Location     `json:"locations,omitempty"`
	FrameBase []Location     `json:"frame_base,omitempty"`
	Constant  *Constant      `json:"constant,omitempty"`
	Depth     int            `json:"depth"`
}

type Type struct {
	ID       string      `json:"id"`
	Name     string      `json:"name"`
	Kind     string      `json:"kind"`
	Size     int64       `json:"size"`
	Signed   bool        `json:"signed,omitempty"`
	Elem     string      `json:"elem,omitempty"`
	Count    int64       `json:"count,omitempty"`
	Fields   []TypeField `json:"fields,omitempty"`
	Enum     []EnumValue `json:"enum,omitempty"`
	Complete bool        `json:"complete"`
}

type TypeField struct {
	Name   string `json:"name"`
	Type   string `json:"type"`
	Offset int64  `json:"offset"`
}

type EnumValue struct {
	Name  string `json:"name"`
	Value int64  `json:"value"`
}

// Bundle retains the index and the local files needed to serve a browser
// session. SourceFiles is keyed by Source.ID.
type Bundle struct {
	Index       Index
	MainPath    string
	SymbolsPath string
	SourceFiles map[string]string
	sourceRoots []string
}

// ReadSource reads an indexed source within its trusted filesystem root.
// Root.ReadFile also prevents a symlink replacement after indexing from
// redirecting an HTTP request outside that root.
func (b *Bundle) ReadSource(id string) ([]byte, error) {
	path, ok := b.SourceFiles[id]
	if !ok {
		return nil, os.ErrNotExist
	}
	for _, directory := range b.sourceRoots {
		if relative, ok := pathPrefix(path, directory); ok {
			root, err := os.OpenRoot(directory)
			if err != nil {
				return nil, err
			}
			defer root.Close()
			return root.ReadFile(relative)
		}
	}
	return nil, os.ErrPermission
}

// MissingSymbolsError reports an unavailable external_debug_info target.
type MissingSymbolsError struct {
	URL  string
	Path string
	Err  error
}

func (e *MissingSymbolsError) Error() string {
	return fmt.Sprintf("external WebAssembly DWARF %q is unavailable at %q: %v", e.URL, e.Path, e.Err)
}

func (e *MissingSymbolsError) Unwrap() error { return e.Err }

// Load reads an embedded or external LLGo WebAssembly artifact and builds its
// browser query index. External sidecars must carry the same standard build_id
// as the main module. Sources are exposed only within the module directory,
// explicit mapping destinations, or sourceRoots supplied by a trusted build.
func Load(mainPath string, mappings []PathMapping, sourceRoots ...string) (*Bundle, error) {
	mainPath, err := filepath.Abs(mainPath)
	if err != nil {
		return nil, err
	}
	main, err := os.ReadFile(mainPath)
	if err != nil {
		return nil, fmt.Errorf("read browser WebAssembly artifact: %w", err)
	}
	record, ok, err := wasmdebug.DebuggerRecord(main)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errors.New("browser WebAssembly artifact has no LLGo debugger ABI record")
	}
	buildID, ok, err := wasmdebug.BuildID(main)
	if err != nil {
		return nil, err
	}
	if !ok || len(buildID) == 0 {
		return nil, errors.New("browser WebAssembly artifact has no build_id")
	}

	symbolsPath := mainPath
	symbols := main
	hasDWARF, err := wasmdebug.HasDWARF(main)
	if err != nil {
		return nil, err
	}
	external, hasExternal, err := wasmdebug.ExternalURL(main)
	if err != nil {
		return nil, err
	}
	if hasDWARF && hasExternal {
		return nil, errors.New("browser WebAssembly artifact contains both embedded and external DWARF")
	}
	artifactMode := "embedded"
	if !hasDWARF {
		if !hasExternal {
			return nil, errors.New("browser WebAssembly artifact contains no DWARF")
		}
		artifactMode = "external"
		symbolsPath, err = localExternalPath(mainPath, external)
		if err != nil {
			return nil, err
		}
		root, openErr := os.OpenRoot(filepath.Dir(mainPath))
		if openErr != nil {
			return nil, openErr
		}
		relative, _ := filepath.Rel(filepath.Dir(mainPath), symbolsPath)
		symbols, err = root.ReadFile(relative)
		root.Close()
		if err != nil {
			return nil, &MissingSymbolsError{URL: external, Path: symbolsPath, Err: err}
		}
		sidecarID, sidecarHasID, err := wasmdebug.BuildID(symbols)
		if err != nil {
			return nil, fmt.Errorf("read external WebAssembly DWARF build ID: %w", err)
		}
		if !sidecarHasID {
			return nil, errors.New("external WebAssembly DWARF has no build_id")
		}
		if !bytes.Equal(buildID, sidecarID) {
			return nil, fmt.Errorf("stale external WebAssembly DWARF: main build_id %x does not match sidecar %x", buildID, sidecarID)
		}
		sidecarRecord, sidecarHasRecord, err := wasmdebug.DebuggerRecord(symbols)
		if err != nil {
			return nil, fmt.Errorf("read external WebAssembly debugger record: %w", err)
		}
		if !sidecarHasRecord || sidecarRecord != record {
			return nil, errors.New("external WebAssembly debugger record does not match main module")
		}
		if sidecarHasDWARF, err := wasmdebug.HasDWARF(symbols); err != nil {
			return nil, err
		} else if !sidecarHasDWARF {
			return nil, errors.New("external WebAssembly DWARF sidecar contains no DWARF")
		}
	}

	sections, err := wasmdebug.DWARFSections(symbols)
	if err != nil {
		return nil, err
	}
	data, err := dwarfData(sections)
	if err != nil {
		return nil, fmt.Errorf("read WebAssembly DWARF: %w", err)
	}
	roots := append([]string{filepath.Dir(mainPath)}, sourceRoots...)
	for _, mapping := range mappings {
		roots = append(roots, mapping.To)
	}
	var trustedRoots []string
	for _, root := range roots {
		if canonical, err := filepath.EvalSymlinks(root); err == nil {
			if absolute, err := filepath.Abs(canonical); err == nil {
				trustedRoots = append(trustedRoots, absolute)
			}
		}
	}
	builder := indexBuilder{
		sourceRoots: trustedRoots,
		data:        data,
		sections:    sections,
		mappings:    normalizeMappings(mappings),
		index: Index{
			Sources:   []Source{},
			Lines:     []LineRange{},
			Functions: []Function{},
			Variables: []Variable{},
			Types:     []Type{},
		},
		sourceByPath: make(map[string]string),
		sourceFiles:  make(map[string]string),
		typeByKey:    make(map[uintptr]string),
	}
	if err := builder.build(); err != nil {
		return nil, err
	}
	// Externalize preserves element/name sections; the build_id check above
	// ensures the sidecar describes the same linked module as main.
	builder.addFunctionValues(symbols)
	builder.index.Contract = "llgo.browser.debug"
	builder.index.Version = IndexVersion
	builder.index.BuildID = hex.EncodeToString(buildID)
	builder.index.Artifact = artifactMode
	builder.index.Record = Record{
		RecordVersion:        record.RecordVersion,
		SchemaVersion:        record.SchemaVersion,
		RuntimeLayoutVersion: record.RuntimeLayoutVersion,
		LLGoABIVersion:       record.LLGoABIVersion,
		PointerSize:          record.PointerSize,
		ByteOrder:            record.ByteOrder,
	}
	builder.sort()
	return &Bundle{
		Index:       builder.index,
		MainPath:    mainPath,
		SymbolsPath: symbolsPath,
		SourceFiles: builder.sourceFiles,
		sourceRoots: trustedRoots,
	}, nil
}

func localExternalPath(mainPath, reference string) (string, error) {
	parsed, err := url.Parse(reference)
	if err != nil {
		return "", fmt.Errorf("parse external WebAssembly DWARF URL: %w", err)
	}
	if parsed.IsAbs() || parsed.Host != "" || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", fmt.Errorf("external WebAssembly DWARF URL %q is not a local relative URL", reference)
	}
	decoded, err := url.PathUnescape(parsed.EscapedPath())
	if err != nil {
		return "", fmt.Errorf("decode external WebAssembly DWARF URL: %w", err)
	}
	if decoded == "" {
		return "", errors.New("external WebAssembly DWARF URL is empty")
	}
	// URL paths use forward slashes on every host. Reject Windows separators
	// too, so a module cannot change meaning when moved between hosts.
	if strings.Contains(decoded, "\\") || !filepath.IsLocal(filepath.FromSlash(decoded)) {
		return "", fmt.Errorf("external WebAssembly DWARF URL %q escapes the module directory", reference)
	}
	root := filepath.Dir(mainPath)
	path := filepath.Join(root, filepath.FromSlash(decoded))
	canonical, err := filepath.EvalSymlinks(path)
	if err != nil {
		if os.IsNotExist(err) {
			return path, nil // Preserve MissingSymbolsError for a valid missing sidecar.
		}
		return "", err
	}
	canonicalRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", err
	}
	if _, ok := pathPrefix(canonical, canonicalRoot); !ok {
		return "", fmt.Errorf("external WebAssembly DWARF URL %q escapes the module directory", reference)
	}
	return path, nil
}

func dwarfData(sections map[string][]byte) (*dwarf.Data, error) {
	data, err := dwarf.New(
		sections[".debug_abbrev"], sections[".debug_aranges"],
		sections[".debug_frame"], sections[".debug_info"],
		sections[".debug_line"], sections[".debug_pubnames"],
		sections[".debug_ranges"], sections[".debug_str"],
	)
	if err != nil {
		return nil, err
	}
	for name, contents := range sections {
		switch name {
		case ".debug_abbrev", ".debug_aranges", ".debug_frame", ".debug_info",
			".debug_line", ".debug_pubnames", ".debug_ranges", ".debug_str":
			continue
		}
		if err := data.AddSection(name, contents); err != nil {
			return nil, err
		}
	}
	return data, nil
}
