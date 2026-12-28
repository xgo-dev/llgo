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
	for _, sym := range samples {
		ff := pf.Func(sym)
		t.Logf("  %s: reach=%v susp=%v base=%v paramMask=0x%x shortMu=%v shortWrap=%v chain=%v",
			sym, ff.Reachable(), ff.MaySuspend(), ff.BaseMaySuspend(), ff.ParamSuspendMask(),
			ff.ShortMutexNoSuspend(), ff.ShortMutexParamWrap(), rep.Chain(sym))
	}
}
