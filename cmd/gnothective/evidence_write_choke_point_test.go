package main

// review finding (AK-3) — write-path guard: každá produkčná zápisová cesta
// store.Evidence.RawResult MUSÍ prejsť kanonickým choke pointom
// jsonbSafeEvidence (guard/typing, nie konvencia). Dôvod: absence klasifikácia
// (surface gate + absence mapa) stojí na uloženom tvare; zápisová cesta, ktorá
// obíde choke point, môže zapísať empty-sémantiku mimo kanonickej normalizácie
// (a #234 ukázal, že dedukcia „producent to vie" je závislosť na jednom bode).
//
// Guard je statický (AST) nad produkčnými súbormi package main: žiadny iný
// súbor nesmie skladať store.Evidence s poľom RawResult bez volania
// jsonbSafeEvidence v tej istej funkcii. Test-only seeding (hpSeedEvidence) je
// mimo rozsahu — guard chráni produkčné cesty, nie fixtures.

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"strings"
	"testing"
)

// evidenceWriteChokePoint — jediný povolený kanonický choke point raw_result
// zápisu (cmd/gnothective/investigate_adapters.go).
const evidenceWriteChokePoint = "jsonbSafeEvidence"

// TestEvidenceRawWritesGoThroughChokePoint — AK-3 audit: každá funkcia, ktorá
// skladá store.Evidence s RawResult, musí v tele volať jsonbSafeEvidence.
// Guard nesmie byť vakuový: dnes existujú práve dve cesty (evidenceRecorder
// adapter.Record + createClusterContextSeedRow), obe cez choke point.
func TestEvidenceRawWritesGoThroughChokePoint(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read package dir: %v", err)
	}
	sites := 0
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		fset := token.NewFileSet()
		file, perr := parser.ParseFile(fset, name, nil, 0)
		if perr != nil {
			t.Fatalf("parse %s: %v", name, perr)
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			hasRawWrite, callsChoke := evidenceRawWriteScan(fn.Body)
			if !hasRawWrite {
				continue
			}
			sites++
			if !callsChoke {
				t.Errorf("%s: funkcia %s skladá store.Evidence.RawResult bez %s — AK-3: zápis raw_result musí prejsť kanonickým choke pointom",
					fset.Position(fn.Pos()), fn.Name.Name, evidenceWriteChokePoint)
			}
		}
	}
	if sites < 2 {
		t.Fatalf("guard našiel %d zápisových ciest, očakávam aspoň 2 (Record + createClusterContextSeedRow) — vakuový guard by nič nechránil", sites)
	}
}

// evidenceRawWriteScan — true keď funkcia obsahuje composite literal
// store.Evidence s kľúčom RawResult a true keď volá choke point.
func evidenceRawWriteScan(body ast.Node) (hasRawWrite, callsChoke bool) {
	ast.Inspect(body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.CompositeLit:
			if isStoreEvidenceLit(x) && hasRawResultField(x) {
				hasRawWrite = true
			}
		case *ast.CallExpr:
			if id, ok := x.Fun.(*ast.Ident); ok && id.Name == evidenceWriteChokePoint {
				callsChoke = true
			}
		}
		return true
	})
	return hasRawWrite, callsChoke
}

// isStoreEvidenceLit — composite literal typu store.Evidence.
func isStoreEvidenceLit(lit *ast.CompositeLit) bool {
	sel, ok := lit.Type.(*ast.SelectorExpr)
	if !ok || sel.Sel == nil || sel.Sel.Name != "Evidence" {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	return ok && pkg.Name == "store"
}

// hasRawResultField — keyed literal nesie kľúč RawResult.
func hasRawResultField(lit *ast.CompositeLit) bool {
	for _, el := range lit.Elts {
		kv, ok := el.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		if key, ok := kv.Key.(*ast.Ident); ok && key.Name == "RawResult" {
			return true
		}
	}
	return false
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
