package citation_test

// D13 (review finding phase-1) — MERANIE statement groundingu nad golden
// korpusom (read-only vstup: tools/claim-audit/golden). Test NIE je v
// qualityreplay balíku (korpus je len vstup); store geometria je produkčná
// (qualityreplay.Corpus.EvidenceStore → citation.BuildMaterial), takže sa
// nemeria zjednodušený "celý raw" režim.
//
// Dve merania:
//   - prod: produkčná politika (orezaná báza = fail-closed: plné uložené raw
//     portom GetGroundingRaw; DS-08 obálka = unverified, žiadny flip — review finding)
//   - strict: tá istá kontrola bez orezania (Truncated=false) — ukazuje, čo
//     by grounding tvrdil na plnom texte dôkazov (TP potenciál aj FP riziko);
//     od S3 je to len KONTRAST k fence, nie gate.
//
// FP gate (frozen spec v2 §1): 0 flips → enforce; 1–5 → judgment; >5 →
// flag-first. Test preto tlačí tabuľku a PINUJE prod flips == 0; enforce
// rozhodnutie je v evidence/step1-grounding-measurement.md a v konštante
// adaptéra.

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/citation"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/qualityreplay"
)

// corpusGoldenDir — verzovaný korpus (relatívne k internal/core/citation).
const corpusGoldenDir = "../../../tools/claim-audit/golden"

// maxMeasureWorkers — strop paralelizmu merania. Dôvod: každý worker drží
// vlastné medzivýsledky groundingu (mapy kotiev/univerza pre jeden report);
// strop drží pamäťovú špičku predvídateľnú aj na veľkých CI runneroch a je
// zároveň deterministický (počet workerov neovplyvňuje výsledok, len čas).
const maxMeasureWorkers = 8

// untruncatedStore — dekorátor korpusového storeu: Truncated=false (strict
// meranie plného textu; Get inak nezmenený).
type untruncatedStore struct{ inner citation.EvidenceStore }

func (s untruncatedStore) Get(ctx context.Context, evidenceID string) (citation.Material, bool, error) {
	mat, found, err := s.inner.Get(ctx, evidenceID)
	mat.Truncated = false
	return mat, found, err
}

// GetGroundingRaw — review finding: strict meranie nemá truncation cestu
// (Truncated=false), takže sa sem nedostane; dekorátor ju musí aj tak
// implementovať — forward bez zmeny.
func (s untruncatedStore) GetGroundingRaw(ctx context.Context, evidenceID string) ([]byte, bool, bool, error) {
	return s.inner.GetGroundingRaw(ctx, evidenceID)
}

// groundingFlip — jeden would-flip záznam merania.
type groundingFlip struct {
	investigationID string
	tokens          []string
}

// corpusMeasure — nazbierané meranie (jeden prechod korpusom).
// unverifiedReports — review finding: PROVEN reporty, ktorých statement má
// aspoň jeden unverified token (DS-08 obálka); merajú sa, ale NEflipujú sa.
type corpusMeasure struct {
	proven, evaluated, truncatedBasis, missingBasisReports int
	unverifiedReports                                      int
	strictFlips, prodFlips                                 []groundingFlip
}

// reportMeasurement — výsledok merania JEDNÉHO reportu (paralelná jednotka).
// Namiesto t.Logf/t.Fatalf z workera (nie je goroutine-safe) sa poznámky a
// chyba nesú vo výsledku a vypisujú/vyhodnocujú sa až pri skladaní v poradí
// korpusu — log ostáva bajtovo rovnaký ako pri sekvenčnom behu.
type reportMeasurement struct {
	proven            bool
	evaluated         int
	truncatedBasis    int
	missingBasisReps  int
	unverifiedReports int
	strictFlips       []groundingFlip
	prodFlips         []groundingFlip
	notes             []string
	err               error
}

// TestStatementGroundingCorpusMeasurement — FP meranie na VŠETKÝCH PROVEN
// reportoch korpusu + deterministický pin, že UNRESOLVED/ELIMINATED_ALL sa
// nikdy neflipujú (invariant D13).
func TestStatementGroundingCorpusMeasurement(t *testing.T) {
	if _, err := os.Stat(filepath.Clean(corpusGoldenDir)); err != nil {
		t.Skip("internal replay corpus absent in escrow export")
	}
	corpus, err := qualityreplay.LoadCorpus(filepath.Clean(corpusGoldenDir))
	if err != nil {
		t.Fatalf("LoadCorpus: %v", err)
	}
	m := measureCorpusGrounding(context.Background(), t, corpus, corpus.EvidenceStore())
	t.Logf("D13 FP meranie: PROVEN=%d evaluated=%d truncatedBasis=%d missingBasisReports=%d", m.proven, m.evaluated, m.truncatedBasis, m.missingBasisReports)
	t.Logf("D13 FP STRICT (plný text): flips=%d/%d (gate 0 → enforce, ≤5 → judgment, >5 → flag-first)", len(m.strictFlips), m.proven)
	for _, f := range m.strictFlips {
		t.Logf("  STRICT flip %s tokens=[%s]", f.investigationID, strings.Join(f.tokens, ", "))
	}
	t.Logf("D13 FP PROD (ER-36 fail-closed, plné raw): flips=%d/%d unverified=%d", len(m.prodFlips), m.proven, m.unverifiedReports)
	for _, f := range m.prodFlips {
		t.Logf("  PROD flip %s tokens=[%s]", f.investigationID, strings.Join(f.tokens, ", "))
	}
	if m.proven == 0 {
		t.Fatal("korpus nemá žiadny PROVEN report — meranie nemá zmysel")
	}
	if m.evaluated != m.proven {
		t.Fatalf("evaluated=%d != PROVEN=%d (statement bez čísel/entít sa nemeria?)", m.evaluated, m.proven)
	}
	// review finding S3 fence — OBNOVENÝ pôvodný S1b pin „PROD flips == 0".
	// S1 ho musel dočasne oslabiť na štrukturálny invariant prod ⊆ strict, lebo
	// fail-closed meranie ukázalo 6 STRICT rezíduí (STRICT aj PROD 6/52); S3 ich
	// kalibroval normalizérmi compound tvarov (E interval, F reduced-precision
	// duration, G odvodený health total, H wildcard IP prefix, I err HTTP status
	// assignment, J numerický fragment identifikátora) — každý s fabrikačným
	// protiprípadom v statement_grounding_test.go. STRICT meranie ostáva len
	// ako KONTRAST (nie gate): 0/52 znamená, že ani plný text dôkazov nič
	// neflaguje, teda PROD nemá z čoho vyrobiť FP.
	//
	// truncatedBasis 37 → 38 (S1b A pravidlo, nie regresia): 275b15a2 má 46
	// deklarovaných evidence_ids, korpus nesie 45 — pred A pravidlom chýbajúce
	// id short-circuitalo CELÝ statement, takže jeho orezaná báza sa nikdy
	// nepozorovala; po A pravidle sa statement vyhodnotí a jeho truncated báza
	// sa počíta (viď missingBasisReports=1 v logu vyššie).
	if len(m.prodFlips) != 0 {
		t.Fatalf("D13 ER-36/S3 kalibračný fence: PROD flips=%d/%d, čakám 0 — regresia voči kalibrácii %v",
			len(m.prodFlips), m.proven, flipIDs(m.prodFlips))
	}
}

// flipIDs — investigation_id z merania pre chybovú správu fence.
func flipIDs(flips []groundingFlip) []string {
	out := make([]string, 0, len(flips))
	for _, f := range flips {
		out = append(out, f.investigationID)
	}
	return out
}

// measureCorpusGrounding — prejde korpus; ne-PROVEN reporty idú do invariant
// kontroly, PROVEN do merania (strict aj prod politika).
//
// Výkon (MR !220 remediation): grounding je regex-heavy — jedno
// volanie stojí ~100 ms bez -race a ~2 s s -race nad celým textom dôkazov;
// korpus má ~95 volaní (52 PROVEN × strict+prod + ne-PROVEN invarianty), takže
// sekvenčný beh atakoval defaultný 10-minútový `go test` timeout v CI (trace
// job 33755 pipeline 3477: panic „test timed out after 10m0s", test bežal
// 9m31s; lokálne 187 s s -race → CI runner ~3× pomalší).
//
// Report-level meranie je NEZÁVISLÉ: korpusový store je read-only in-memory
// index (corpusEvidenceStore.Get = čistý BuildMaterial, žiadny mutovateľný
// stav) a grounding nemá zdieľanú cache, preto sa reporty merajú paralelne.
// NEjde o skrátenie merania ani o zmenu prahu: meria sa CELÝ korpus a tie isté
// invarianty; výsledky sa skladajú v poradí korpusu, takže log aj počty sú
// deterministické (poradie workerov do výstupu nevstupuje).
func measureCorpusGrounding(ctx context.Context, t *testing.T, corpus *qualityreplay.Corpus, store citation.EvidenceStore) corpusMeasure {
	t.Helper()
	strict := untruncatedStore{inner: store}
	results := measureReports(ctx, corpus.Investigations, store, strict)

	var m corpusMeasure
	for _, r := range results {
		if r.err != nil {
			t.Fatal(r.err)
		}
		for _, note := range r.notes {
			t.Log(note)
		}
		if !r.proven {
			continue
		}
		m.proven++
		m.evaluated += r.evaluated
		m.truncatedBasis += r.truncatedBasis
		m.missingBasisReports += r.missingBasisReps
		m.unverifiedReports += r.unverifiedReports
		m.strictFlips = append(m.strictFlips, r.strictFlips...)
		m.prodFlips = append(m.prodFlips, r.prodFlips...)
	}
	return m
}

// measureReports — paralelný beh merania po reportoch; návrat je indexovaný
// rovnako ako vstup (poradie korpusu), takže skladanie vyššie je
// deterministické bez ohľadu na počet workerov.
func measureReports(ctx context.Context, investigations []qualityreplay.Investigation, store, strict citation.EvidenceStore) []reportMeasurement {
	results := make([]reportMeasurement, len(investigations))
	workers := runtime.GOMAXPROCS(0)
	if workers > maxMeasureWorkers {
		workers = maxMeasureWorkers
	}
	if workers < 1 {
		workers = 1
	}
	jobs := make(chan int)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				results[i] = measureReport(ctx, investigations[i], store, strict)
			}
		}()
	}
	for i := range investigations {
		jobs <- i
	}
	close(jobs)
	wg.Wait()
	return results
}

// measureReport — jedno report meranie: ne-PROVEN → invariant, PROVEN →
// strict + prod grounding (rovnaké poradie volaní ako sekvenčná verzia, aby
// chybová správa pri store chybe ostala rovnaká).
func measureReport(ctx context.Context, inv qualityreplay.Investigation, store, strict citation.EvidenceStore) reportMeasurement {
	var r reportMeasurement
	if inv.Report == nil {
		return r
	}
	report := inv.Report.Final
	if report.RootCause.Status != agentloop.StatusProven {
		r.err = nonProvenFlipError(ctx, inv.InvestigationID, report, store)
		return r
	}
	r.proven = true
	measureProvenReport(ctx, inv.InvestigationID, report, store, strict, &r)
	return r
}

// nonProvenFlipError — invariant: ne-PROVEN sa nesmie flipnúť (grounding naň
// nesiaha). Návratová chyba namiesto t.Fatalf — volá sa z workera.
func nonProvenFlipError(ctx context.Context, invID string, report agentloop.FinalReport, store citation.EvidenceStore) error {
	strictG, err := citation.GroundStatement(ctx, report.RootCause.Statement, report.RootCause.EvidenceIDs, store)
	if err != nil {
		return fmt.Errorf("%s: GroundStatement: %w", invID, err)
	}
	if _, flipped := citation.ApplyStatementGrounding(report, strictG); flipped {
		return fmt.Errorf("%s: ne-PROVEN report (%s) sa flipol — invariant D13 porušený",
			invID, report.RootCause.Status)
	}
	return nil
}

// measureProvenReport — strict + prod grounding jedného PROVEN reportu; chýbajúci
// statement sa preskakuje gracefully. Poznámky/chyby sa nesú vo výsledku
// (worker nesmie volať t.Logf/t.Fatalf).
func measureProvenReport(ctx context.Context, invID string, report agentloop.FinalReport, store, strict citation.EvidenceStore, r *reportMeasurement) {
	statement := report.RootCause.Statement
	if strings.TrimSpace(statement) == "" {
		return
	}
	strictG, err := citation.GroundStatement(ctx, statement, report.RootCause.EvidenceIDs, strict)
	if err != nil {
		r.err = fmt.Errorf("%s: GroundStatement(strict): %w", invID, err)
		return
	}
	prodG, err := citation.GroundStatement(ctx, statement, report.RootCause.EvidenceIDs, store)
	if err != nil {
		r.err = fmt.Errorf("%s: GroundStatement(prod): %w", invID, err)
		return
	}
	if strictG.Evaluated {
		r.evaluated++
	}
	if prodG.BasisTruncated {
		r.truncatedBasis++
	}
	if len(prodG.MissingBasis) > 0 {
		r.missingBasisReps++
		r.notes = append(r.notes, fmt.Sprintf("  MISSING basis %s ids=%v", invID, prodG.MissingBasis))
	}
	if !strictG.Grounded() {
		r.strictFlips = append(r.strictFlips, groundingFlip{invID, strictG.Ungrounded})
	}
	if len(prodG.Unverified) > 0 {
		r.unverifiedReports++
		r.notes = append(r.notes, fmt.Sprintf("  UNVERIFIED %s tokens=[%s]", invID, strings.Join(prodG.Unverified, ", ")))
	}
	if !prodG.Grounded() {
		r.prodFlips = append(r.prodFlips, groundingFlip{invID, prodG.Ungrounded})
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
