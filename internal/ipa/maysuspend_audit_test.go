package ipa_test

import (
	"bytes"
	"cmp"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/goir/summary"
	"github.com/xgo-dev/llgo/internal/ipa"
)

func TestAuditCacheMaySuspend(t *testing.T) {
	cacheDir := os.Getenv("LLGO_AUDIT_CACHE_DIR")
	if cacheDir == "" {
		t.Skip("set LLGO_AUDIT_CACHE_DIR to inspect cached RawSummary taint")
	}
	sumMagic := []byte("LLGOSUM1")
	byPkg := make(map[string]*goir.RawSummary)
	_ = filepath.WalkDir(cacheDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, "-d") {
			return nil
		}
		data, rerr := os.ReadFile(path)
		if rerr != nil || len(data) < 8 || !bytes.Equal(data[:8], sumMagic) {
			return nil
		}
		if rs, derr := summary.Decode(data); derr == nil && rs != nil && rs.PkgPath != "" {
			byPkg[rs.PkgPath] = rs
		}
		return nil
	})
	var sums []*goir.RawSummary
	for _, rs := range byPkg {
		sums = append(sums, rs)
	}
	rep := ipa.ExplainMaySuspend(sums, ipa.PlanOptions{
		EntryID:           "main",
		EnableLoopPreempt: true,
	})
	pf := rep.Facts

	allSusp := rep.ReachableMaySuspend()
	t.Logf("TotalReachableMaySuspend=%d (LoopPreemptActive=%v ClosedTypeDomain=%v)",
		len(allSusp), pf.LoopPreemptActive(), pf.ClosedTypeDomain())

	rootCount := make(map[string]int)
	seedKindCount := make(map[string]int)
	pkgCount := make(map[string]int)
	for _, sym := range allSusp {
		ch := rep.Chain(sym)
		root := "(empty)"
		if len(ch) > 0 {
			root = ch[len(ch)-1]
		}
		rootCount[root]++
		if lb := rep.SeedReason(sym); lb != "" {
			seedKindCount[lb]++
		}
		pkg := sym
		if strings.HasPrefix(pkg, "(") {
			if idx := strings.Index(pkg, ")."); idx > 1 {
				pkg = strings.TrimPrefix(pkg[1:idx], "*")
			}
		}
		if dot := strings.LastIndexByte(pkg, '.'); dot > 0 {
			pkg = pkg[:dot]
		}
		pkgCount[pkg]++
	}
	type kv struct {
		k string
		v int
	}
	sortKV := func(m map[string]int) []kv {
		out := make([]kv, 0, len(m))
		for k, v := range m {
			out = append(out, kv{k, v})
		}
		slices.SortFunc(out, func(a, b kv) int {
			return cmp.Or(cmp.Compare(b.v, a.v), cmp.Compare(a.k, b.k))
		})
		return out
	}

	t.Log("=== DIRECT SEED KINDS ===")
	for _, p := range sortKV(seedKindCount) {
		t.Logf("  %4d  %s", p.v, p.k)
	}
	t.Log("=== TOP 40 ROOTS BY REACHABLE MAYSUSPEND FAN-OUT ===")
	roots := sortKV(rootCount)
	for i, p := range roots {
		if i >= 40 {
			break
		}
		t.Logf("  %4d  %s", p.v, p.k)
	}
	t.Log("=== TOP 25 PACKAGES BY MAYSUSPEND COUNT ===")
	pkgs := sortKV(pkgCount)
	for i, p := range pkgs {
		if i >= 25 {
			break
		}
		t.Logf("  %4d  %s", p.v, p.k)
	}

	samples := []string{
		"(*crypto/elliptic.CurveParams).addJacobian",
		"crypto/internal/fips140/mldsa.signInternal",
		"encoding/asn1.parseField",
		"(math/big.nat).divRecursiveStep",
		"crypto/x509.parseCertificate",
		"(*fmt.pp).printValue",
		"crypto/hpke.newContext",
		"crypto/internal/fips140/ecdsa.newDRBG[hash.Hash]",
		"crypto/internal/fips140/ecdsa.newDRBG[*crypto/internal/fips140/sha512.Digest]",
		"crypto/internal/fips140/hmac.New[*crypto/internal/fips140/sha256.Digest]",
		"crypto/x509.init",
		"(*crypto/x509.Certificate).VerifyHostname",
		"(*compress/flate.fastEncL6).encode",
		"mime.FormatMediaType",
		"time.LoadLocationFromTZData",
		"(*vendor/golang.org/x/net/idna.Profile).process",
		"crypto/tls.parseECHConfig",
		"(*net/http.Request).write",
		"(*net/http.chunkWriter).writeHeader",
		"os.Getwd",
		"sync.OnceFunc$func1",
		"(*sync.Once).Do",
		"(*sync.Once).doSlow",
	}
	t.Log("=== SAMPLE EXPLAIN CHAINS ===")
	if extra := os.Getenv("LLGO_AUDIT_SYMS"); extra != "" {
		for _, sym := range strings.Split(extra, ",") {
			if sym = strings.TrimSpace(sym); sym != "" {
				samples = append(samples, sym)
			}
		}
	}
	for _, sym := range samples {
		ff := pf.Func(sym)
		t.Logf("  %s: reach=%v susp=%v base=%v paramMask=0x%x chain=%v",
			sym, ff.Reachable(), ff.MaySuspend(), ff.BaseMaySuspend(), ff.ParamSuspendMask(),
			rep.Chain(sym))
	}

	if os.Getenv("LLGO_AUDIT_DUMP") != "" {
		bySym := make(map[string]*goir.FuncSummary)
		pkgOf := make(map[string]string)
		for _, rs := range sums {
			for i := range rs.Funcs {
				bySym[rs.Funcs[i].Sym] = &rs.Funcs[i]
				pkgOf[rs.Funcs[i].Sym] = rs.PkgPath
			}
		}
		t.Log("=== ALL LOOP-PREEMPT SEEDS ===")
		var lps []string
		for _, sym := range allSusp {
			if rep.SeedReason(sym) == "loop-preempt" {
				lps = append(lps, sym)
			}
		}
		slices.Sort(lps)
		for _, sym := range lps {
			fs := bySym[sym]
			t.Logf("  %-65s noSusp=%v ifNoAt=%v exitDyn=%v exitPM=0x%x exitCalls=%v hasAt=%v",
				sym, fs.LoopsNoSuspend, fs.LoopsNoSuspendIfNoAtomicCall, fs.LoopExitDynamic,
				fs.LoopExitParamMask, fs.LoopExitDirectCalls, fs.HasAtomicOp)
		}
		t.Log("=== SIG func()->() DIRECT CALLERS (addTLS$func1) ===")
		for _, sym := range allSusp {
			ch := rep.Chain(sym)
			if len(ch) == 3 && strings.Contains(ch[2], "addTLS$func1") && strings.Contains(ch[1], "sig:func()->()") {
				fs := bySym[sym]
				t.Logf("  [pkg=%s] %s indSigs=%v fCalls=%d", pkgOf[sym], sym, fs.IndirectCallSigs, len(fs.FactoryClosureCalls))
			}
		}
		t.Log("=== DRBG / REQUEST.WRITE ===")
		for _, sym := range []string{
			"crypto/internal/fips140/drbg.Read",
			"crypto/internal/fips140/drbg.SetTestingReader",
			"(*net/http.Request).write",
			"runtime.rtDarwinChainOldHandler",
		} {
			fs := bySym[sym]
			ff := pf.Func(sym)
			if fs == nil {
				continue
			}
			t.Logf("  %s: reach=%v susp=%v indSigs=%v ifaceSlots=%v chain=%v",
				sym, ff.Reachable(), ff.MaySuspend(), fs.IndirectCallSigs, fs.IfaceCallSlots, rep.Chain(sym))
		}
	}
}
