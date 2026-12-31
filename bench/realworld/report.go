package main

import (
	"encoding/json"
	"fmt"
	"strings"
)

// EnvInfo records host hardware, OS, git revision, and toolchain versions.
type EnvInfo struct {
	TimestampUTC string  `json:"timestamp_utc"`
	GitCommit    string  `json:"git_commit"`
	GOOS         string  `json:"goos"`
	GOARCH       string  `json:"goarch"`
	OSVersion    string  `json:"os_version"`
	CPUModel     string  `json:"cpu_model"`
	NumCPU       int     `json:"num_cpu"`
	RAMGiB       float64 `json:"ram_gib"`
	GoBinary     string  `json:"go_binary"`
	GoVersion    string  `json:"go_version"`
	LLGoBinary   string  `json:"llgo_binary"`
	LLGoVersion  string  `json:"llgo_version"`
	ClangBinary  string  `json:"clang_binary"`
	ClangVersion string  `json:"clang_version"`
}

// Methodology records pinned flags and sampling parameters for reproducibility.
type Methodology struct {
	Rounds          int               `json:"rounds"`
	SamplesPerCase  int               `json:"samples_per_case"`
	Order           string            `json:"order"`
	PinnedFlags     map[string]string `json:"pinned_flags"`
	IsolatedCaches  bool              `json:"isolated_caches"`
	IncludeSelfHost bool              `json:"include_selfhost"`
}

// WebTargetResult captures Dim 1 metrics for one compiler.
type WebTargetResult struct {
	Flags       string          `json:"flags"`
	ReqPerSec   Summary         `json:"req_per_sec"`
	NSPerOp     Summary         `json:"ns_per_op"`
	P50NS       Summary         `json:"p50_ns"`
	P99NS       Summary         `json:"p99_ns"`
	MaxRSSBytes Summary         `json:"max_rss_bytes"`
	Binary      BinaryBreakdown `json:"binary"`
	Checksum    uint64          `json:"checksum"`
}

// WebResult captures Dim 1 (Web / JSON / Template Service) Go vs LLGo comparison.
type WebResult struct {
	Requests int             `json:"requests"`
	Warmup   int             `json:"warmup"`
	Workers  int             `json:"workers"`
	Go       WebTargetResult `json:"go"`
	LLGo     WebTargetResult `json:"llgo"`
}

// ComputeCaseResult captures one Dim 2 kernel across Go, LLGo -O3, and Clang -O3.
type ComputeCaseResult struct {
	Name        string  `json:"name"`
	Category    string  `json:"category"`
	Unit        string  `json:"unit"`
	Ops         int64   `json:"ops"`
	Checksum    int64   `json:"checksum"`
	Go          Summary `json:"go"`
	LLGo        Summary `json:"llgo"`
	Clang       Summary `json:"clang"`
	LLGoToGo    float64 `json:"llgo_to_go"`
	LLGoToClang float64 `json:"llgo_to_clang"`
}

// SizeVariant captures one compiled binary measurement in Dim 3.
type SizeVariant struct {
	Toolchain string          `json:"toolchain"`
	Flags     string          `json:"flags"`
	Breakdown BinaryBreakdown `json:"breakdown"`
}

// SizeCaseResult captures one Dim 3 binary size program across toolchains.
type SizeCaseResult struct {
	Name     string                 `json:"name"`
	Category string                 `json:"category"`
	Variants map[string]SizeVariant `json:"variants"`
}

// BuildCaseResult captures one Dim 4 build speed scenario comparing Go vs LLGo.
type BuildCaseResult struct {
	Name        string  `json:"name"`
	Description string  `json:"description"`
	GoMS        Summary `json:"go_ms"`
	LLGoMS      Summary `json:"llgo_ms"`
	LLGoToGo    float64 `json:"llgo_to_go"`
}

// Report is the top-level structured output for all 4 benchmark dimensions.
type Report struct {
	Environment EnvInfo             `json:"environment"`
	Methodology Methodology         `json:"methodology"`
	Dimensions  []string            `json:"dimensions"`
	Web         *WebResult          `json:"web,omitempty"`
	Compute     []ComputeCaseResult `json:"compute,omitempty"`
	Size        []SizeCaseResult    `json:"size,omitempty"`
	Build       []BuildCaseResult   `json:"build,omitempty"`
}

// MarshalJSONReport encodes r as indented JSON with trailing newline.
func MarshalJSONReport(r *Report) ([]byte, error) {
	raw, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(raw, '\n'), nil
}

// RenderMarkdown formats r into a clean, pure-ASCII Markdown report.
func RenderMarkdown(r *Report) string {
	var b strings.Builder

	b.WriteString("# LLGo 4-Dimension Real-World Benchmark Report\n\n")
	writeEnvHeader(&b, r.Environment, r.Methodology)

	if r.Web != nil {
		writeWebSection(&b, r.Web)
	}
	if len(r.Compute) > 0 {
		writeComputeSection(&b, r.Compute)
	}
	if len(r.Size) > 0 {
		writeSizeSection(&b, r.Size)
	}
	if len(r.Build) > 0 {
		writeBuildSection(&b, r.Build)
	}

	return b.String()
}

func writeEnvHeader(b *strings.Builder, env EnvInfo, meth Methodology) {
	b.WriteString("## Environment and Methodology\n\n")
	fmt.Fprintf(b, "- **Timestamp (UTC)**: `%s`\n", orNA(env.TimestampUTC))
	fmt.Fprintf(b, "- **Git Commit**: `%s`\n", orNA(env.GitCommit))
	fmt.Fprintf(b, "- **Platform**: `%s/%s` (%s)\n", env.GOOS, env.GOARCH, orNA(env.OSVersion))
	if env.RAMGiB > 0 {
		fmt.Fprintf(b, "- **CPU / Memory**: `%s` (%d logical CPUs, %.0f GiB RAM)\n", orNA(env.CPUModel), env.NumCPU, env.RAMGiB)
	} else {
		fmt.Fprintf(b, "- **CPU**: `%s` (%d logical CPUs)\n", orNA(env.CPUModel), env.NumCPU)
	}
	fmt.Fprintf(b, "- **Go**: `%s`\n", orNA(env.GoVersion))
	fmt.Fprintf(b, "- **LLGo**: `%s`\n", orNA(env.LLGoVersion))
	fmt.Fprintf(b, "- **Clang**: `%s`\n", orNA(env.ClangVersion))
	fmt.Fprintf(b, "- **Execution Order**: %s (%d rounds -> %d samples per target, isolated temp caches)\n",
		orNA(meth.Order), meth.Rounds, meth.SamplesPerCase)
	if len(meth.PinnedFlags) > 0 {
		b.WriteString("- **Pinned Flags**:\n")
		for _, k := range []string{"web_go", "web_llgo", "compute_go", "compute_llgo", "compute_clang", "size_go", "size_llgo_o2", "size_llgo_oz", "size_clang", "build_go", "build_llgo"} {
			if v, ok := meth.PinnedFlags[k]; ok && v != "" {
				fmt.Fprintf(b, "  - `%s`: `%s`\n", k, v)
			}
		}
	}
	b.WriteString("\n")
}

func writeWebSection(b *strings.Builder, w *WebResult) {
	b.WriteString("## Dimension 1: Real Web / JSON / Template Service\n\n")
	fmt.Fprintf(b, "HTTP/1.1 loopback (`127.0.0.1`) + JSON encode/decode + `text/template` render + %d concurrent workers (%d requests, %d warmup, verified checksum `0x%x`).\n\n",
		w.Workers, w.Requests, w.Warmup, w.LLGo.Checksum)

	b.WriteString("| Metric | Go (Median; IQR; min..max) | LLGo -O2 (Median; IQR; min..max) | LLGo / Go |\n")
	b.WriteString("| --- | ---: | ---: | ---: |\n")

	fmt.Fprintf(b, "| Throughput (req/s, higher better) | %s | %s | %.2fx |\n",
		fmtSummary(w.Go.ReqPerSec, 1, ""),
		fmtSummary(w.LLGo.ReqPerSec, 1, ""),
		safeRatio(w.LLGo.ReqPerSec.Median, w.Go.ReqPerSec.Median))

	fmt.Fprintf(b, "| Avg Latency (us/req, lower better) | %s | %s | %.2fx |\n",
		fmtScaledSummary(w.Go.NSPerOp, 1e-3, 1, ""),
		fmtScaledSummary(w.LLGo.NSPerOp, 1e-3, 1, ""),
		safeRatio(w.LLGo.NSPerOp.Median, w.Go.NSPerOp.Median))

	fmt.Fprintf(b, "| P99 Latency (us, lower better) | %s | %s | %.2fx |\n",
		fmtScaledSummary(w.Go.P99NS, 1e-3, 1, ""),
		fmtScaledSummary(w.LLGo.P99NS, 1e-3, 1, ""),
		safeRatio(w.LLGo.P99NS.Median, w.Go.P99NS.Median))

	fmt.Fprintf(b, "| MaxRSS (MiB, lower better) | %s | %s | %.2fx |\n",
		fmtScaledSummary(w.Go.MaxRSSBytes, 1.0/(1024*1024), 2, ""),
		fmtScaledSummary(w.LLGo.MaxRSSBytes, 1.0/(1024*1024), 2, ""),
		safeRatio(w.LLGo.MaxRSSBytes.Median, w.Go.MaxRSSBytes.Median))

	fmt.Fprintf(b, "| Stripped Binary Size (lower better) | %s | %s | %.2fx |\n\n",
		fmtBytes(w.Go.Binary.FileBytes),
		fmtBytes(w.LLGo.Binary.FileBytes),
		safeRatio(float64(w.LLGo.Binary.FileBytes), float64(w.Go.Binary.FileBytes)))
}

func writeComputeSection(b *strings.Builder, cases []ComputeCaseResult) {
	b.WriteString("## Dimension 2: Compute and C/C++ FFI Interop\n\n")
	b.WriteString("Lower is better (`<1.00x` means LLGo is faster; `1.00x` means parity). All three toolchains produce identical verified checksums.\n\n")
	b.WriteString("| Benchmark | Unit | Go (Median; IQR; min..max) | LLGo -O3 (Median; IQR; min..max) | Clang -O3 (Median; IQR; min..max) | LLGo / Go | LLGo / Clang |\n")
	b.WriteString("| --- | --- | ---: | ---: | ---: | ---: | ---: |\n")

	for _, c := range cases {
		prec := 2
		if c.Unit == "ms/call" {
			prec = 2
		}
		fmt.Fprintf(b, "| `%s` | %s | %s | %s | %s | %.2fx | %.2fx |\n",
			c.Name,
			c.Unit,
			fmtSummary(c.Go, prec, ""),
			fmtSummary(c.LLGo, prec, ""),
			fmtSummary(c.Clang, prec, ""),
			c.LLGoToGo,
			c.LLGoToClang)
	}
	b.WriteString("\n")
}

func writeSizeSection(b *strings.Builder, cases []SizeCaseResult) {
	b.WriteString("## Dimension 3: Binary Size Spectrum (Stripped)\n\n")
	b.WriteString("### File Size Overview\n\n")
	b.WriteString("| Program | Tier | Go | LLGo -O2 | LLGo -Oz | Clang -O3 | LLGo -O2 / Go | LLGo -Oz / Go |\n")
	b.WriteString("| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: |\n")

	for _, c := range cases {
		goV, hasGo := c.Variants["go"]
		o2V, hasO2 := c.Variants["llgo_o2"]
		ozV, hasOz := c.Variants["llgo_oz"]
		clV, hasCl := c.Variants["clang_o3"]

		goStr := "N/A"
		if hasGo {
			goStr = fmtBytes(goV.Breakdown.FileBytes)
		}
		o2Str := "N/A"
		if hasO2 {
			o2Str = fmtBytes(o2V.Breakdown.FileBytes)
		}
		ozStr := "N/A"
		if hasOz {
			ozStr = fmtBytes(ozV.Breakdown.FileBytes)
		}
		clStr := "N/A"
		if hasCl {
			clStr = fmtBytes(clV.Breakdown.FileBytes)
		}
		rO2 := "N/A"
		if hasGo && hasO2 && goV.Breakdown.FileBytes > 0 {
			rO2 = fmt.Sprintf("%.2fx", safeRatio(float64(o2V.Breakdown.FileBytes), float64(goV.Breakdown.FileBytes)))
		}
		rOz := "N/A"
		if hasGo && hasOz && goV.Breakdown.FileBytes > 0 {
			rOz = fmt.Sprintf("%.2fx", safeRatio(float64(ozV.Breakdown.FileBytes), float64(goV.Breakdown.FileBytes)))
		}
		fmt.Fprintf(b, "| `%s` | %s | %s | %s | %s | %s | %s | %s |\n",
			c.Name, c.Category, goStr, o2Str, ozStr, clStr, rO2, rOz)
	}

	b.WriteString("\n### Section Breakdown (Mach-O / ELF)\n\n")
	b.WriteString("| Program | Variant | Format | File | `__text` | `__rodata` | `__data` | PCLN / Meta |\n")
	b.WriteString("| --- | --- | --- | ---: | ---: | ---: | ---: | ---: |\n")

	order := []string{"go", "llgo_o2", "llgo_oz", "clang_o3"}
	labels := map[string]string{
		"go":       "Go",
		"llgo_o2":  "LLGo -O2",
		"llgo_oz":  "LLGo -Oz",
		"clang_o3": "Clang -O3",
	}
	for _, c := range cases {
		for _, key := range order {
			v, ok := c.Variants[key]
			if !ok {
				continue
			}
			bd := v.Breakdown
			fmt.Fprintf(b, "| `%s` | %s | %s | %s | %s | %s | %s | %s |\n",
				c.Name, labels[key], bd.Format,
				fmtBytes(bd.FileBytes),
				fmtBytes(bd.TextBytes),
				fmtBytes(bd.RODataBytes),
				fmtBytes(bd.DataBytes),
				fmtBytes(bd.PCLNMetaBytes))
		}
	}
	b.WriteString("\n")
}

func writeBuildSection(b *strings.Builder, cases []BuildCaseResult) {
	b.WriteString("## Dimension 4: Build Speed (Isolated Caches)\n\n")
	b.WriteString("Lower is better (`<1.00x` means LLGo is faster).\n\n")
	b.WriteString("| Scenario | Workload | `go build` ms (Median; IQR; min..max) | `llgo build -O2` ms (Median; IQR; min..max) | LLGo / Go |\n")
	b.WriteString("| --- | --- | ---: | ---: | ---: |\n")

	for _, c := range cases {
		fmt.Fprintf(b, "| `%s` | %s | %s | %s | %.2fx |\n",
			c.Name,
			c.Description,
			fmtSummary(c.GoMS, 1, ""),
			fmtSummary(c.LLGoMS, 1, ""),
			c.LLGoToGo)
	}
	b.WriteString("\n")
}

func fmtSummary(s Summary, prec int, suffix string) string {
	if s.Count == 0 {
		return "N/A"
	}
	return fmt.Sprintf("%.*f%s (IQR %.*f; %.*f..%.*f)",
		prec, s.Median, suffix,
		prec, s.IQR,
		prec, s.Min,
		prec, s.Max)
}

func fmtScaledSummary(s Summary, scale float64, prec int, suffix string) string {
	if s.Count == 0 {
		return "N/A"
	}
	return fmt.Sprintf("%.*f%s (IQR %.*f; %.*f..%.*f)",
		prec, s.Median*scale, suffix,
		prec, s.IQR*scale,
		prec, s.Min*scale,
		prec, s.Max*scale)
}

func fmtBytes(n uint64) string {
	switch {
	case n >= 1024*1024:
		return fmt.Sprintf("%.2f MiB (%d B)", float64(n)/(1024*1024), n)
	case n >= 1024:
		return fmt.Sprintf("%.1f KiB (%d B)", float64(n)/1024, n)
	default:
		return fmt.Sprintf("%d B", n)
	}
}

func orNA(s string) string {
	if strings.TrimSpace(s) == "" {
		return "N/A"
	}
	return s
}
