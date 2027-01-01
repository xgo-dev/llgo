package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/sizereport"
)

func renderSizeOutput(w io.Writer, v *sizeDiagView, format string) error {
	if format == sizereport.FormatJSON {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(v)
	}
	var buf bytes.Buffer
	renderSizeText(&buf, v)
	_, err := w.Write(buf.Bytes())
	return err
}

func renderSizeText(w io.Writer, v *sizeDiagView) {
	fmt.Fprintf(w, "llgo size: %s (%s, file=%s)\n", v.Binary, v.Format, formatByteSummary(v.FileSize))
	fmt.Fprintf(w, "  flash=%s (code=%s rodata=%s data=%s)  ram=%s (data=%s bss=%s)\n",
		formatByteShort(v.Total.Flash),
		formatByteShort(v.Total.Code),
		formatByteShort(v.Total.ROData),
		formatByteShort(v.Total.Data),
		formatByteShort(v.Total.RAM),
		formatByteShort(v.Total.Data),
		formatByteShort(v.Total.BSS),
	)
	for _, warn := range v.Warnings {
		fmt.Fprintf(w, "  warning: %s\n", warn)
	}

	if len(v.Categories) > 0 {
		fmt.Fprintln(w, "\nSections by Category:")
		fmt.Fprintf(w, "  %-10s %10s %7s  %s\n", "CATEGORY", "BYTES", "FILE%", "SECTIONS")
		for _, c := range v.Categories {
			if c.Category == sizereport.CatBSS {
				fmt.Fprintf(w, "  %-10s %10d %7s  %d (RAM zerofill)\n", c.Category, c.Size, "-", c.Sections)
				continue
			}
			allocTag := ""
			if !c.Alloc {
				allocTag = " (non-alloc)"
			}
			fmt.Fprintf(w, "  %-10s %10d %6.1f%%  %d%s\n", c.Category, c.Size, c.Percent, c.Sections, allocTag)
		}
	}

	if len(v.Sections) > 0 {
		fmt.Fprintln(w, "\nTop Sections:")
		fmt.Fprintf(w, "  %-28s %-8s %10s %7s\n", "SECTION", "CAT", "BYTES", "FILE%")
		for _, s := range v.Sections {
			name := s.Name
			if s.Segment != "" && !strings.EqualFold(s.Segment, s.Name) {
				name = s.Segment + "/" + s.Name
			}
			if s.Category == sizereport.CatBSS {
				fmt.Fprintf(w, "  %-28s %-8s %10d %7s\n", name, s.Category, s.Size, "RAM")
				continue
			}
			fmt.Fprintf(w, "  %-28s %-8s %10d %6.1f%%\n", name, s.Category, s.Size, s.Percent)
		}
	}

	if len(v.Packages) > 0 {
		title := "Top Packages"
		if v.Level == sizereport.LevelModule {
			title = "Top Modules"
		}
		fmt.Fprintf(w, "\n%s (showing %d of %d):\n", title, len(v.Packages), v.TotalPackages)
		fmt.Fprintf(w, "  %9s %9s %9s %9s %6s  %s\n", "CODE", "RODATA", "DATA", "FLASH", "PCT", "NAME")
		for _, p := range v.Packages {
			fmt.Fprintf(w, "  %9d %9d %9d %9d %5.1f%%  %s\n", p.Code, p.ROData, p.Data, p.Flash, p.Percent, p.Name)
			if v.Why {
				if len(p.ReachChain) > 0 {
					fmt.Fprintf(w, "    reach: %s\n", strings.Join(p.ReachChain, " -> "))
				}
				var tags []string
				if p.FuncCount > 0 {
					tags = append(tags, fmt.Sprintf("funcs=%d", p.FuncCount))
				}
				if p.SuspendFuncCount > 0 {
					tags = append(tags, fmt.Sprintf("MaySuspend=%d", p.SuspendFuncCount))
				}
				if p.CoroOverheadBytes > 0 {
					tags = append(tags, fmt.Sprintf("coro_split=%s", formatByteShort(p.CoroOverheadBytes)))
				}
				if p.RTTIBytes > 0 {
					tags = append(tags, fmt.Sprintf("rtti=%s", formatByteShort(p.RTTIBytes)))
				}
				if len(tags) > 0 {
					fmt.Fprintf(w, "    why:   %s\n", strings.Join(tags, ", "))
				}
			}
		}
	}

	if len(v.Symbols) > 0 {
		fmt.Fprintf(w, "\nTop Symbols (showing %d of %d):\n", len(v.Symbols), v.TotalSymbols)
		fmt.Fprintf(w, "  %10s %6s %-7s %-20s  %s\n", "BYTES", "PCT", "CAT", "PACKAGE", "SYMBOL")
		for _, s := range v.Symbols {
			fmt.Fprintf(w, "  %10d %5.1f%% %-7s %-20s  %s\n", s.Size, s.Percent, s.Category, truncateMiddle(s.Package, 20), s.Name)
			if v.Why {
				renderSymbolWhyLines(w, &s)
			}
		}
	}

	if len(v.BSSSymbols) > 0 {
		fmt.Fprintf(w, "\nTop BSS / RAM Symbols (top %d, zero-fill):\n", len(v.BSSSymbols))
		fmt.Fprintf(w, "  %10s %6s %-7s %-20s  %s\n", "BYTES", "RAM%", "CAT", "PACKAGE", "SYMBOL")
		for _, s := range v.BSSSymbols {
			fmt.Fprintf(w, "  %10d %5.1f%% %-7s %-20s  %s\n", s.Size, s.Percent, s.Category, truncateMiddle(s.Package, 20), s.Name)
		}
	}

	if v.Why && v.WhyDetails != nil {
		renderSizeWhyDetails(w, v.WhyDetails, v.FileSize)
	}
}

func renderSymbolWhyLines(w io.Writer, s *sizeSymbolView) {
	if len(s.ReachChain) > 0 {
		fmt.Fprintf(w, "    reach:   %s\n", strings.Join(s.ReachChain, " -> "))
	}
	if s.CoroRole != "" {
		switch s.CoroRole {
		case "base":
			fmt.Fprintf(w, "    coro:    MaySuspend=true (+%s resume split)\n", formatByteShort(s.CoroPairedBytes))
		default:
			fmt.Fprintf(w, "    coro:    %s of %s (base=%s)\n", s.CoroRole, s.CoroBase, formatByteShort(s.CoroPairedBytes))
		}
	} else if s.MaySuspend {
		fmt.Fprintln(w, "    coro:    MaySuspend=true")
	}
	if len(s.SuspendChain) > 0 {
		fmt.Fprintf(w, "    suspend: %s\n", ipa.FormatProvenanceChain(s.SuspendChain))
	}
	if s.GenericBase != "" {
		fmt.Fprintf(w, "    generic: template %s (%d instantiation(s))\n", s.GenericBase, s.GenericSiblings)
	}
	if len(s.InlinedCallees) > 0 {
		shown := s.InlinedCallees
		suffix := ""
		if len(shown) > 4 {
			suffix = fmt.Sprintf(" (+%d more)", len(shown)-4)
			shown = shown[:4]
		}
		fmt.Fprintf(w, "    inlined: %s%s\n", strings.Join(shown, ", "), suffix)
	}
	if s.MetadataKind != "" {
		fmt.Fprintf(w, "    meta:    %s\n", s.MetadataKind)
	}
}

func renderSizeWhyDetails(w io.Writer, why *sizeWhyView, fileSize uint64) {
	// 1. Coroutine Split Attribution.
	c := why.Coro
	fmt.Fprintln(w, "\nCoroutine Split Attribution:")
	fmt.Fprintf(w, "  split_funcs=%d  split_bytes=%s (resume=%s single_body=%s unwind=%s)  coro_helpers=%s  (%.1f%% of code)\n",
		c.SplitFuncCount,
		formatByteShort(c.TotalSplitBytes),
		formatByteShort(c.ResumeBytes),
		formatByteShort(c.SingleBodyBytes),
		formatByteShort(c.UnwindBytes),
		formatByteShort(c.HelperBytes),
		c.TextPercent,
	)
	for _, fn := range c.TopFunctions {
		fmt.Fprintf(w, "  - %s: base=%s + split=%s (total=%s)\n",
			fn.BaseSymbol, formatByteShort(fn.BaseBytes), formatByteShort(fn.ResumeBytes), formatByteShort(fn.TotalBytes))
		if len(fn.SuspendChain) > 0 {
			fmt.Fprintf(w, "      suspend: %s\n", ipa.FormatProvenanceChain(fn.SuspendChain))
		}
	}
	if len(c.TopSuspendRoots) > 0 {
		fmt.Fprintln(w, "  Top MaySuspend Taint Roots:")
		for _, r := range c.TopSuspendRoots {
			fmt.Fprintf(w, "    %4d funcs <- %s [%s]\n", r.AffectedCount, r.Node, r.Reason)
		}
	}

	// 2. Generic Instantiation Footprint.
	g := why.Generics
	fmt.Fprintln(w, "\nGeneric Instantiation Footprint:")
	if len(g.Groups) == 0 {
		fmt.Fprintln(w, "  (none matched)")
	} else {
		fmt.Fprintf(w, "  templates=%d  instances=%d  total=%s (%.1f%% of code)\n",
			g.GroupCount, g.InstanceCount, formatByteShort(g.TotalBytes), g.TextPercent)
		for _, grp := range g.Groups {
			fmt.Fprintf(w, "  - %s: %d inst(s), %s\n", grp.Base, grp.Count, formatByteShort(grp.TotalSize))
			limit := min(len(grp.Instances), 4)
			for i := range limit {
				inst := grp.Instances[i]
				fmt.Fprintf(w, "      [%s] %s\n", inst.TypeArgs, formatByteShort(inst.Size))
			}
			if len(grp.Instances) > limit {
				fmt.Fprintf(w, "      ... +%d more instantiation(s)\n", len(grp.Instances)-limit)
			}
		}
	}

	// 3. Metadata Breakdown.
	m := why.Metadata
	fmt.Fprintln(w, "\nMetadata Breakdown:")
	fmt.Fprintf(w, "  RTTI:   sections=%s  symbols=%s (types=%s gc=%s itabs=%s helpers=%s)\n",
		formatByteShort(m.RTTISectionBytes),
		formatByteShort(m.RTTISymbolBytes),
		formatByteShort(m.RTTITypeBytes),
		formatByteShort(m.RTTIGCBytes),
		formatByteShort(m.RTTIItabBytes),
		formatByteShort(m.RTTIHelperBytes),
	)
	fmt.Fprintf(w, "  PCLN:   embedded=%s (%.1f%% of file)", formatByteShort(m.PCLNBytes), pctOf(m.PCLNBytes, fileSize))
	if m.PCLNExternalBytes > 0 {
		fmt.Fprintf(w, "  external=%s", formatByteShort(m.PCLNExternalBytes))
	}
	if m.PCLNEntries > 0 {
		fmt.Fprintf(w, "  entries=%d  inlined_sites=%d", m.PCLNEntries, m.PCLNInlinedSites)
	}
	fmt.Fprintln(w)
	fmt.Fprintf(w, "  Unwind: %s (%.1f%% of file)   DWARF: %s (%.1f%% of file)\n",
		formatByteShort(m.UnwindBytes), pctOf(m.UnwindBytes, fileSize),
		formatByteShort(m.DWARFBytes), pctOf(m.DWARFBytes, fileSize),
	)
	if m.Caps != nil {
		fmt.Fprintf(w, "  IPA Retention: closed_type_domain=%v  needs_all_method_tables=%v  method_metadata=%v  needs_typelinks=%v  visible_types=%d  live_methods=%d\n",
			m.Caps.ClosedTypeDomain,
			m.Caps.NeedsAllMethodTables,
			m.Caps.MethodMetadataObservable,
			m.Caps.NeedsTypeLinks,
			m.Caps.VisibleTypeCount,
			m.Caps.LiveMethodNameCount,
		)
		if len(m.Caps.ReflectTriggers) > 0 {
			fmt.Fprintf(w, "    reflect triggers:      %s\n", strings.Join(m.Caps.ReflectTriggers, ", "))
		}
		if len(m.Caps.DynamicIfaceTriggers) > 0 {
			fmt.Fprintf(w, "    dynamic iface triggers: %s\n", strings.Join(m.Caps.DynamicIfaceTriggers, ", "))
		}
		if len(m.Caps.TypeLinksTriggers) > 0 {
			fmt.Fprintf(w, "    typelinks triggers:    %s\n", strings.Join(m.Caps.TypeLinksTriggers, ", "))
		}
	}
}

func formatByteShort(n uint64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 10<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

func formatByteSummary(n uint64) string {
	if n >= 10<<10 {
		return fmt.Sprintf("%s / %d bytes", formatByteShort(n), n)
	}
	return fmt.Sprintf("%d bytes", n)
}

func truncateMiddle(s string, maxLen int) string {
	if len(s) <= maxLen || maxLen < 6 {
		return s
	}
	keep := (maxLen - 3) / 2
	return s[:keep] + "..." + s[len(s)-(maxLen-3-keep):]
}
