// Copyright (c) 2026 The XGo Authors (xgo.dev). All rights reserved.
// Licensed under the Apache License, Version 2.0.

package sizereport

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
)

// Format writes report in text or JSON format according to opts and propagates
// any write or configuration errors.
func Format(w io.Writer, r *Report, opts FormatOptions) error {
	if r == nil {
		return fmt.Errorf("size report is nil")
	}
	format, err := ValidateFormat(opts.Format)
	if err != nil {
		return err
	}
	switch format {
	case FormatText:
		var buf bytes.Buffer
		printTextReport(&buf, r)
		_, err := w.Write(buf.Bytes())
		return err
	case FormatJSON:
		return emitJSONReport(w, r)
	default:
		return fmt.Errorf("unknown size format %q (valid: text,json)", opts.Format)
	}
}

// Write emits a text or JSON report and propagates output failures.
func Write(w io.Writer, report *Report, format string) error {
	return Format(w, report, FormatOptions{Format: format})
}

func emitJSONReport(w io.Writer, report *Report) error {
	type moduleJSON struct {
		Name   string  `json:"name"`
		Code   uint64  `json:"code"`
		ROData uint64  `json:"rodata"`
		Data   uint64  `json:"data"`
		BSS    uint64  `json:"bss"`
		Flash  *uint64 `json:"flash,omitempty"`
		RAM    *uint64 `json:"ram,omitempty"`
	}
	moduleValue := func(m *Module) moduleJSON {
		value := moduleJSON{Name: m.Name, Code: m.Code, ROData: m.ROData, Data: m.Data, BSS: m.BSS}
		if report.Wasm == nil {
			flash, ram := m.Flash(), m.RAM()
			value.Flash, value.RAM = &flash, &ram
		}
		return value
	}
	mods := report.SortedModules()
	jsonMods := make([]moduleJSON, 0, len(mods))
	for _, m := range mods {
		jsonMods = append(jsonMods, moduleValue(m))
	}
	total := moduleValue(&report.Total)
	total.Name = "total"
	type artifactJSON struct {
		Path   string `json:"path"`
		Format string `json:"format"`
		Role   string `json:"role"`
		Size   int64  `json:"size"`
	}
	artifacts := make([]artifactJSON, 0, len(report.Artifacts))
	for _, a := range report.Artifacts {
		artifacts = append(artifacts, artifactJSON{Path: a.Path, Format: a.Format, Role: a.Role, Size: a.Size})
	}
	payload := struct {
		Version   int            `json:"version"`
		Format    string         `json:"format"`
		Level     string         `json:"level,omitempty"`
		FileSize  uint64         `json:"file_size"`
		Binary    string         `json:"binary"`
		Modules   []moduleJSON   `json:"modules"`
		Total     moduleJSON     `json:"total"`
		Wasm      *WasmDetails   `json:"wasm,omitempty"`
		Artifacts []artifactJSON `json:"artifacts"`
		Warnings  []string       `json:"warnings,omitempty"`
	}{
		Version:   1,
		Format:    report.Format,
		Level:     report.Level,
		FileSize:  report.FileSize,
		Binary:    filepath.Clean(report.Binary),
		Modules:   jsonMods,
		Total:     total,
		Wasm:      report.Wasm,
		Artifacts: artifacts,
		Warnings:  report.Warnings,
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(payload)
}

func printTextReport(w io.Writer, report *Report) {
	fmt.Fprintf(w, "\nSize report for %s\n", filepath.Clean(report.Binary))
	fmt.Fprintf(w, "Final file: %d bytes (%s)\n", report.FileSize, report.Format)
	for _, a := range report.Artifacts {
		fmt.Fprintf(w, "Artifact: %d bytes, %s, %s, %s\n", a.Size, a.Role, a.Format, a.Path)
	}
	for _, warning := range report.Warnings {
		fmt.Fprintf(w, "Warning: %s\n", warning)
	}
	if report.Wasm != nil {
		fmt.Fprintln(w, "   code    data | module (encoded function bodies / stored data bytes)")
		for _, m := range report.SortedModules() {
			fmt.Fprintf(w, "%7d %7d | %s\n", m.Code, m.Data, m.Name)
		}
		fmt.Fprintf(w, "%7d %7d | total\n", report.Total.Code, report.Total.Data)
		fmt.Fprintf(w, "Custom sections: %d bytes; other encoding: %d bytes\n", report.Wasm.CustomBytes, report.Wasm.StructureBytes)
		fmt.Fprintf(w, "Wasm imports: %d, exports: %d\n", len(report.Wasm.Imports), len(report.Wasm.Exports))
		for i, memory := range report.Wasm.Memories {
			fmt.Fprintf(w, "Memory %d: initial=%d", i, memory.InitialBytes)
			if memory.MaximumBytes != nil {
				fmt.Fprintf(w, " maximum=%d", *memory.MaximumBytes)
			}
			fmt.Fprintf(w, " imported=%t shared=%t memory64=%t\n", memory.Imported, memory.Shared, memory.Memory64)
		}
		fmt.Fprintln(w, "Memory limits include reservations; static BSS and peak RAM are not inferred.")
		return
	}
	fmt.Fprintln(w, "   code  rodata    data     bss |   flash     ram | module")
	fmt.Fprintln(w, "------------------------------- | --------------- | ----------------")
	for _, m := range report.SortedModules() {
		fmt.Fprintf(w, "%7d %7d %7d %7d | %7d %7d | %s\n", m.Code, m.ROData, m.Data, m.BSS, m.Flash(), m.RAM(), m.Name)
	}
	fmt.Fprintln(w, "------------------------------- | --------------- | ----------------")
	fmt.Fprintf(w, "%7d %7d %7d %7d | %7d %7d | total\n", report.Total.Code, report.Total.ROData, report.Total.Data, report.Total.BSS, report.Total.Flash(), report.Total.RAM())
}
