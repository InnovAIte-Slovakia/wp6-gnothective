package agentloop

// review finding (AK-5) — statický regresný pin verdiktovej/gate cesty
// pamäť investigácie (investigation memory) sa NIKDY nesmie objaviť vo
// verdiktovej ani gate ceste. Issue #254 note 14665 (2026-11-22, „Doplnenie
// zadania — audit 2026-11-22") pin explicitne vyžaduje: test musí zlyhať, ak
// by internal/core/verdict/ (alebo survivor.go) začal importovať alebo čítať
// pamäť; doimplementovanie pinu je podmienka AK brány.
//
// PREČO statický pin: bez neho drží izoláciu len konvencia a code review.
// Backing predikáty (anyBackingID / IsEliminationBacked / IsSurvivorBacked)
// rozhodujú PROVEN/UNPROVEN; fakt pamäte, ktorý by sa dostal do ich vstupu,
// by zmenil verdikt bez dôkazu — pamäť je as-least-once záznam, nie dôkaz.
// Preto test parsuje produkčné súbory a asertuje ABSENCIU memory symbolov:
// identifikátorov, importov a string literálov s menom pamäte.
//
// Rozsah (note 14665 + D4 verifikácia, evidence/d4-issue-254-verification.md):
//   - verdiktové súbory balíka agentloop: survivor.go (anyBackingID,
//     IsEliminationBacked, IsSurvivorBacked), quorum.go (verifier verdikt),
//   - gate/citácia balík ../citation a report balík ../reportgen,
//   - ../verdict je voliteľný: balík dnes neexistuje, pin sa aktivuje jeho
//     vznikom (note 14665 ho menuje ako prvý povrch).
//
// memory_write.go / memory_context.go / loop.go sú legitímne pamäťové seamy
// (zápis faktov, per-turn injekcia) a sú mimo rozsahu pinu.
//
// Pin je symbolový: chytá memory* názvy, importy a string literály; zámerne
// premenovaný seam bez memory názvu je mimo statickej dosiahnuteľnosti a
// zostáva na code review. Test je deterministický — žiadna sieť, DB ani LLM.

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// ak5MemoryToken — podreťazec (case-insensitive), ktorý nesie memory symbol:
// MemoryFact, InvestigationMemory, memoryContext, memory_write, MemorySummary.
const ak5MemoryToken = "memory"

// ak5GateFiles — produkčné súbory balíka agentloop, ktoré tvoria verdiktovú
// (gate) cestu; pamäť do nich nesmie preniknúť.
var ak5GateFiles = []string{"survivor.go", "quorum.go"}

// ak5ScopedPackageDirs — povinné balíky na gate/report ceste. Ich produkčné
// súbory musia ostať pamäťovo čisté (D4: dnes 0 referencií).
var ak5ScopedPackageDirs = []string{"../citation", "../reportgen"}

// ak5OptionalPackageDirs — balíky, ktoré dnes neexistujú; ak vzniknú, pin ich
// začne skenovať (note 14665 menuje internal/core/verdict/ ako prvý povrch).
var ak5OptionalPackageDirs = []string{"../verdict"}

// ak5GateAnchors — kotvy anti-vacuity: pin musí v gate súboroch nájsť práve
// tieto funkcie, inak by chránil neexistujúci povrch (rename/presun = RED).
var ak5GateAnchors = []string{"anyBackingID", "IsEliminationBacked", "IsSurvivorBacked"}

// TestGatePathMemoryIsolation_AK5 — AK-5 pin: verdiktová/gate cesta nesmie
// obsahovať referenciu na pamäť investigácie. Pri simulovanom memory symbole
// v gate súbore alebo v ../verdict balíku test padá (mutation proof v MR).
func TestGatePathMemoryIsolation_AK5(t *testing.T) {
	anchorHits := 0
	for _, name := range ak5GateFiles {
		decls, err := ak5FuncNames(name)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		for _, anchor := range ak5GateAnchors {
			if decls[anchor] {
				anchorHits++
			}
		}
	}
	if anchorHits != len(ak5GateAnchors) {
		t.Fatalf("anti-vacuity: našiel som %d/%d verdiktových kotiev %v v %v — pin by chránil neexistujúci povrch; aktualizuj kotvy, nie rozsah",
			anchorHits, len(ak5GateAnchors), ak5GateAnchors, ak5GateFiles)
	}

	scanned := 0
	for _, name := range ak5GateFiles {
		violations, err := ak5ScanMemoryRefs(name, nil)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		ak5ReportViolations(t, violations)
		scanned++
	}
	for _, dir := range ak5ScopedPackageDirs {
		scanned += ak5ScanPackageDir(t, dir, true)
	}
	for _, dir := range ak5OptionalPackageDirs {
		scanned += ak5ScanPackageDir(t, dir, false)
	}
	minimum := len(ak5GateFiles) + len(ak5ScopedPackageDirs)
	if scanned < minimum {
		t.Fatalf("anti-vacuity: skenovaných len %d súborov, očakávam aspoň %d (gate súbor + produkčný súbor v každom scoped balíku)",
			scanned, minimum)
	}
}

// TestGatePathMemoryDetectorSelfCheck_AK5 — anti-vacuity samotného detektora:
// na ukážke s pamäťou musí hlásiť porušenia, na čistej ukážke žiadne. Drží
// pin funkčný aj keby sa skenovaný povrch zúžil na minimum.
func TestGatePathMemoryDetectorSelfCheck_AK5(t *testing.T) {
	const dirty = `package p

func f() {
	_ = MemoryFact{}
	_ = "memory_write"
}
`
	violations, err := ak5ScanMemoryRefs("dirty.go", dirty)
	if err != nil {
		t.Fatalf("parse dirty sample: %v", err)
	}
	if len(violations) < 2 {
		t.Fatalf("detektor našiel %d porušení v ukážke s pamäťou, očakávam aspoň 2 (identifikátor + string literal) — vakuový detektor", len(violations))
	}

	const clean = `package p

func f(ids []string, verified map[string]bool) bool {
	return len(ids) > 0 && verified[ids[0]]
}
`
	violations, err = ak5ScanMemoryRefs("clean.go", clean)
	if err != nil {
		t.Fatalf("parse clean sample: %v", err)
	}
	if len(violations) != 0 {
		t.Fatalf("detektor hlási falošný pozitív na čistej ukážke: %v", violations)
	}
}

// ak5ScanPackageDir — skenuje produkčné .go súbory balíka (testy a podadresáre
// sa preskakujú) a vracia počet skenovaných súborov. required=false znamená
// voliteľný balík: neexistencia nie je chyba, existujúci prázdny balík áno.
func ak5ScanPackageDir(t *testing.T, dir string, required bool) int {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		if required {
			t.Fatalf("read balík %s: %v", dir, err)
		}
		return 0
	}
	scanned := 0
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		path := filepath.Join(dir, name)
		violations, err := ak5ScanMemoryRefs(path, nil)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		ak5ReportViolations(t, violations)
		scanned++
	}
	if required && scanned == 0 {
		t.Fatalf("anti-vacuity: balík %s nemá žiadny produkčný .go súbor — pin by nič nechránil", dir)
	}
	return scanned
}

// ak5FuncNames — mená top-level funkcií v súbore (kotvy anti-vacuity).
func ak5FuncNames(path string) (map[string]bool, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		return nil, err
	}
	names := make(map[string]bool, len(file.Decls))
	for _, decl := range file.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok {
			names[fn.Name.Name] = true
		}
	}
	return names, nil
}

// ak5ScanMemoryRefs — AST sken súboru (src=nil → čítaj path): vracia porušenia
// pre import s memory menom, identifikátor s memory menom a string literal s
// memory menom. Komentáre sa neskenujú (mode 0) — komentár pamäť nečíta.
func ak5ScanMemoryRefs(path string, src any) ([]string, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, src, 0)
	if err != nil {
		return nil, err
	}
	importLits := make(map[token.Pos]struct{}, len(file.Imports))
	for _, imp := range file.Imports {
		importLits[imp.Path.Pos()] = struct{}{}
	}
	var violations []string
	ast.Inspect(file, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.Ident:
			if ak5NamesMemory(x.Name) {
				violations = append(violations, fmt.Sprintf("%s: identifikátor %q odkazuje na pamäť investigácie",
					fset.Position(x.Pos()), x.Name))
			}
		case *ast.BasicLit:
			if x.Kind != token.STRING {
				break
			}
			value, uerr := strconv.Unquote(x.Value)
			if uerr != nil || !ak5NamesMemory(value) {
				break
			}
			if _, isImport := importLits[x.Pos()]; isImport {
				violations = append(violations, fmt.Sprintf("%s: import %q odkazuje na pamäť investigácie",
					fset.Position(x.Pos()), value))
				break
			}
			violations = append(violations, fmt.Sprintf("%s: string literal %q odkazuje na pamäť investigácie",
				fset.Position(x.Pos()), value))
		}
		return true
	})
	return violations, nil
}

// ak5NamesMemory — true keď reťazec nesie memory meno (case-insensitive).
func ak5NamesMemory(s string) bool {
	return strings.Contains(strings.ToLower(s), ak5MemoryToken)
}

// ak5ReportViolations — každé porušenie = RED s pozíciou v produkčnom súbore.
func ak5ReportViolations(t *testing.T, violations []string) {
	t.Helper()
	for _, v := range violations {
		t.Errorf("%s — AK-5: pamäť investigácie nesmie vstúpiť do verdiktovej/gate cesty (issue #254 note 14665)", v)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
