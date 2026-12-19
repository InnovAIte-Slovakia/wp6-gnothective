package citation

// citation_gate_view_test.go — d60 regresná brána geometrie agent pohľadu
// (RC-C / CR-10(c), F-403 supplement).
//
// Reprodukuje geometriu run d60bff9f deterministicky a offline
// Loki-štýl raw_result 220 riadkov / ~28 kB (zámerná kópia veľkosti d60 raw
// truncateLines len prvých 50 riadkov, citation gate pred #153 porovnával claim
// s CELÝM raw → 5× excerpt_mismatch so similarity 0.007–0.018 pri prahu 0.85
// (reálne verbatim citácie zahodené). Po #153: (S2/S3) claim sa porovnáva
// oknovo (tokenWindowRatio) s pohľadom, ktorý dodá adaptér (S4 head view) →
// verbatim citácie z head view PASSujú, citácia obsahu za head view FAILne.
//
// Fixture je zámerne dvojsvrstvová: riadky 1..50 = checkout stream (head view),
// riadky 51+ = payments stream (DISJUNKTNÝ slovník — inak by „obsah, ktorý
// agent nevidel" bol testovací artifact, nie vlastnosť geometrie). Kópia
// fixture žije v cmd/gnothective/investigate_adapters_test.go (adaptérova
// úroveň); drift medzi kópiami je zlý signál, obe držia tú istú geometriu.

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/anchorextract"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/textutil"
)

// d60Nato/d60Latin — disjunktne abecedy alfa tokenov (NATO head, latin stred).
// Tokeny MUSIA byť čisto alfabetické: číslice by normalizeTokens zrovnala na
// [num], susedné riadky by sa v okne matchedli navzájom a negatívny test (citát
// za head view) by falošne PASSol.
var (
	d60Nato  = []string{"alfa", "bravo", "charlie", "delta", "echo", "foxtrot", "golf", "hotel", "india", "juliett", "kilo", "lima", "mike", "november", "oscar", "papa", "quebec", "romeo", "sierra", "tango", "uniform", "victor", "whiskey", "xray", "yankee", "zulu"}
	d60Latin = []string{"prima", "secunda", "tertia", "quarta", "quinta", "sexta", "septima", "nona", "decima", "undecima", "duodecima", "terdecima", "quartadecima", "quintadecima", "sextadecima", "septimadecima"}
)

// d60HeadLines — počet riadkov, ktoré videl agent = head view. Drží sa
// agentloop DefaultLineTruncate (cmd adaptér to isté; byte-parita Get je
// pinnutá v cmd teste). Test zlyhá, ak sa konštanty rozíďu — to je zámer.
const d60HeadLines = agentloop.DefaultLineTruncate

// d60TagPair — deterministická dvojica alfa tokenov jedinečná pre riadok i.
func d60TagPair(alpha []string, i int) (string, string) {
	n := len(alpha)
	return alpha[i%n], alpha[(i/n)%n]
}

// d60UUID — kanonický UUID pre riadok (normalizuje sa na [uuid]).
func d60UUID(seed int) string { return fmt.Sprintf("%08x-1111-4ccc-8ddd-%012x", seed, seed) }

// d60HeadLine — riadok HEAD časti (checkout stream, logfmt Loki-štýl).
func d60HeadLine(i int) string {
	w1, w2 := d60TagPair(d60Nato, i)
	return fmt.Sprintf("2026-10-05T14:%02d:%02dZ level=error pod=checkout-%s-%s req=%s msg=\"%s %s queue depth exceeded watermark\"",
		i%60, (3*i)%60, w1, w2, d60UUID(i), w1, w2)
}

// d60MidLine — riadok STRED/tail časti (payments stream — iný formát aj slovník).
func d60MidLine(i int) string {
	w1, w2 := d60TagPair(d60Latin, i)
	return fmt.Sprintf("2026-10-05T15:%02d:%02dZ severity=critical host=paydb%s note=\"%s %s deadlock ix_invoice_state\" latency=%d",
		i%60, (5*i)%60, w1, w1, w2, 400+i)
}

// d60RawFixture — celý raw_result (220 riadkov, ~28 kB). Head 1..50 checkout,
// 51+ payments.
func d60RawFixture(lines int) string {
	if lines < 52 {
		lines = 52
	}
	out := make([]string, 0, lines)
	for i := 1; i <= lines; i++ {
		if i <= 50 {
			out = append(out, d60HeadLine(i))
			continue
		}
		out = append(out, d60MidLine(i))
	}
	return strings.Join(out, "\n")
}

// d60Line — i-ty riadok rawu (1-indexovaný).
func d60Line(raw string, i int) string { return strings.Split(raw, "\n")[i-1] }

// d60HeadView — porovnávacia báza, ktorú dodá cmd adaptér: prvých
// d60HeadLines riadkov BEZ truncation markeru (textutil.HeadLines; tu lokálne,
// aby core test nemal závislosť na cmd vrstvu).
func d60HeadView(raw string) string {
	lines := strings.Split(raw, "\n")
	return strings.Join(lines[:d60HeadLines], "\n")
}

const (
	d60EvidenceID  = "6d60f00d-0000-4000-8000-000000000153" // evidence_id celého raw
	d60HeadTokenID = "6d60f00d-1111-4111-8111-000000000153" // evidence_id head view
)

// d60Snippet — quoted_evidence snippet (requirement): 5-tokenový doslovný
// fragment z head riadku i — "<tag1> <tag2> queue depth exceeded" (tokeny
// MUSIA byť súvislé v head view, aby oknové ratio dalo 1.0).
func d60Snippet(i int) string {
	w1, w2 := d60TagPair(d60Nato, i)
	return fmt.Sprintf("%s %s queue depth exceeded", w1, w2)
}

// d60MidSnippet — snippet z mid (payments) časti riadku 61 — obsah, ktorý agent
// v head view nikdy nevidel (disjunktný slovník → žiadna zhoda v head view).
func d60MidSnippet() string {
	w1, w2 := d60TagPair(d60Latin, 61)
	return fmt.Sprintf("%s %s deadlock", w1, w2)
}

// d60PassClaims — 4 near-verbatim citácie z PRVÝCH 50 riadkov (to, čo agent
// videl), každá s inou normalizovateľnou variáciou: verbatim, iné UUID + iný
// ISO čas, iná kaze, collapse whitespace. Quoted_evidence snippet (issue
// requirement) = doslovný fragment z toho istého head riadku — všetky MUSIA
// prejsť pri DefaultThreshold (0.95).
func d60PassClaims(raw string) []agentloop.Claim {
	l7 := d60Line(raw, 7)
	// S-5 (requirement): timestamp claimu musí byť v cited evidence (numeric
	// grounding) — mení sa iba UUID (normalizovaná variácia); čas ostáva
	// pôvodný, takže test stále meria normalizáciu identifikátorov.
	l17 := strings.ReplaceAll(d60Line(raw, 17), d60UUID(17), "11111111-2222-4333-8444-555555555555")
	l29 := strings.ToUpper(d60Line(raw, 29))
	l44 := strings.ReplaceAll(d60Line(raw, 44), " ", "  ")
	one := func(text, snippet string) agentloop.Claim {
		return agentloop.Claim{
			Text:           text,
			EvidenceIDs:    []string{d60EvidenceID},
			QuotedEvidence: []string{snippet},
		}
	}
	return []agentloop.Claim{
		one(l7, d60Snippet(7)), // verbatim
		one(fmt.Sprintf("%s\n%s", l17, d60Line(raw, 18)), d60Snippet(17)), // iné UUID + iný ts (2-riadkový citát)
		one(l29, d60Snippet(29)), // kaze
		one(l44, d60Snippet(44)), // whitespace collapse
	}
}

// d60FailClaim — citácia riadkov 61..62 (payments stream): obsah, ktorý agent
// v head view nikdy nevidel. Musí FAILnúť excerpt_mismatch: quoted_evidence
// snippet z toho istého mid obsahu nemá v head view žiadnu zhodu (issue
// requirement — doslovnosť snippetu zostáva; obsah za head view je nedostupný).
func d60FailClaim(raw string) agentloop.Claim {
	return agentloop.Claim{
		Text:           fmt.Sprintf("%s\n%s", d60Line(raw, 61), d60Line(raw, 62)),
		EvidenceIDs:    []string{d60EvidenceID},
		QuotedEvidence: []string{d60MidSnippet()},
	}
}

// d60Report — report s 5 claimami (4 head citácie + 1 citácia za head view),
// root cause PROVEN (tak, ako ho dodá loop pred gate).
func d60Report(raw string) agentloop.FinalReport {
	claims := d60PassClaims(raw)
	claims = append(claims, d60FailClaim(raw))
	return agentloop.FinalReport{
		RootCause: agentloop.RootCause{Status: agentloop.StatusProven, Statement: "checkout queue watermark"},
		Claims:    claims,
	}
}

// TestGateD60RealClaimsPass — d60 acceptance (≥4 z 5 claimov PASS pri
// DefaultThreshold bez zmeny prahu): 4 near-verbatim head snippety PASSujú,
// každý s EvidenceID best-matching dôkazu a ratio ≥ DefaultThreshold. Falošný
// FAIL (rc-C) tu zahodil všetky štyri.
func TestGateD60RealClaimsPass(t *testing.T) {
	raw := d60RawFixture(220)
	if n := strings.Count(raw, "\n") + 1; n < 200 {
		t.Fatalf("fixture musí mať ~220 riadkov, got %d", n)
	}
	store := &fakeStore{data: map[string][]byte{
		d60EvidenceID: []byte(d60HeadView(raw)),
	}}

	verdicts, err := Gate(context.Background(), d60Report(raw), store, DefaultThreshold)
	if err != nil {
		t.Fatalf("Gate neočakával chybu: %v", err)
	}
	if len(verdicts) != 5 {
		t.Fatalf("verdiktov = %d, want 5", len(verdicts))
	}
	pass := 0
	for _, v := range verdicts[:4] {
		if !v.Pass {
			t.Fatalf("head citácia (claim %d) musí PASSnúť pri prahu %.2f, got ratio=%.3f reason=%s detail=%q",
				v.ClaimIndex, DefaultThreshold, v.Ratio, v.Reason, v.Detail())
		}
		if v.Ratio < DefaultThreshold {
			t.Fatalf("claim %d: ratio %.3f < prah %.2f", v.ClaimIndex, v.Ratio, DefaultThreshold)
		}
		if v.EvidenceID != d60EvidenceID {
			t.Fatalf("claim %d: EvidenceID = %q, want best-match %q", v.ClaimIndex, v.EvidenceID, d60EvidenceID)
		}
		pass++
	}
	if pass != 4 {
		t.Fatalf("prešlo %d head claimov, want 4", pass)
	}
}

// TestGateIssue153AgentViewGeometry — plná geometria d60bff9f: 5 claimov proti
// head view (prvých 50 riadkov). Očakávanie: EXAKTNE 4 PASS + 1 FAIL, a to
// FAIL je práve ten, čo cituje riadky 61..62 (Reason=excerpt_mismatch, Detail
// obsahuje 'below threshold' — #148 formát, EvidenceID neprázdne, ratio < prah).
//
// Druhý záver (kontrolný negatív): ten istý claim za head view PASSNE proti
// store držiacemu PLNÝ raw — dokazuje, že FAIL cause je GEOMETRIA POHĽADU
// (agent obsah nevidel), nie slepota metriky.
func TestGateIssue153AgentViewGeometry(t *testing.T) {
	raw := d60RawFixture(220)
	report := d60Report(raw)

	// (a) produkčná geometria: adaptér dodá head view.
	headStore := &fakeStore{data: map[string][]byte{d60EvidenceID: []byte(d60HeadView(raw))}}
	verdicts, err := Gate(context.Background(), report, headStore, DefaultThreshold)
	if err != nil {
		t.Fatalf("Gate neočakával chybu: %v", err)
	}
	pass, fail := 0, 0
	for _, v := range verdicts {
		if v.Pass {
			pass++
			if v.ClaimIndex > 3 {
				t.Fatalf("claim %d (citácia za head view) nesmie PASSnúť, ratio=%.3f", v.ClaimIndex, v.Ratio)
			}
			continue
		}
		fail++
		if v.ClaimIndex != 4 {
			t.Fatalf("FAIL claim = %d, want 4 (citácia riadkov 61..62); detail=%q", v.ClaimIndex, v.Detail())
		}
		if v.Reason != ReasonExcerptMismatch {
			t.Fatalf("reason = %q, want %q", v.Reason, ReasonExcerptMismatch)
		}
		if v.EvidenceID == "" {
			t.Fatal("EvidenceID nesmie byť prázdne ani pri najhoršom mismatchi (I-1)")
		}
		if v.Ratio >= DefaultThreshold {
			t.Fatalf("FAIL claim: ratio %.3f nesmie byť >= prah %.2f", v.Ratio, DefaultThreshold)
		}
		if !strings.Contains(v.Detail(), "below threshold") {
			t.Fatalf("detail = %q, want obsahuje 'below threshold'", v.Detail())
		}
	}
	if pass != 4 || fail != 1 {
		t.Fatalf("rozdelenie verdiktov = %d PASS / %d FAIL, want 4/1", pass, fail)
	}

	// (b) ApplyDowngrade na tejto množine (sémantika TestApplyDowngrade, #148;
	// review finding #209 D3): 4 claimy ostanú, 1 → rejected_claims[] so statusom
	// REJECTED_CLAIM a elimination_reason 'below threshold' (NIE hypotheses[]),
	// root cause PROVEN → UNRESOLVED.
	out, changed := ApplyDowngrade(report, verdicts)
	if !changed {
		t.Fatal("changed = false, want true (jeden claim FAILol)")
	}
	if len(out.Claims) != 4 {
		t.Fatalf("claims po downgrade = %d, want 4", len(out.Claims))
	}
	if len(out.Hypotheses) != 0 {
		t.Fatalf("hypotheses = %d, want 0 (claim nie je hypotéza)", len(out.Hypotheses))
	}
	if len(out.RejectedClaims) != 1 {
		t.Fatalf("rejected_claims = %d, want 1", len(out.RejectedClaims))
	}
	h := out.RejectedClaims[0]
	if h.Status != agentloop.StatusRejectedClaim {
		t.Fatalf("status = %q, want REJECTED_CLAIM", h.Status)
	}
	if !strings.Contains(h.EliminationReason, "below threshold") {
		t.Fatalf("elimination_reason = %q, want formát #148 s 'below threshold'", h.EliminationReason)
	}
	if h.Text != report.Claims[4].Text {
		t.Fatal("downgrade hypothesis nenesie text FAIL claimu")
	}
	if out.RootCause.Status != agentloop.StatusUnresolved {
		t.Fatalf("root_cause = %q, want UNRESOLVED (aspoň jeden claim FAILol)", out.RootCause.Status)
	}

	// (c) kontrolný negatív geometrie: ten istý claim proti PLNÉMU raw PASSne
	// (oknová metrika nájde okno hocikde) → FAIL v (a) je dôsledok pohľadu
	// agenta, nie straty obsahu metrikou.
	midStore := &fakeStore{data: map[string][]byte{d60EvidenceID: []byte(raw)}}
	midVerdicts, err := Gate(context.Background(), reportWithClaims(d60FailClaim(raw)), midStore, DefaultThreshold)
	if err != nil {
		t.Fatalf("Gate (plný raw) neočakával chybu: %v", err)
	}
	if !midVerdicts[0].Pass {
		t.Fatalf("citácia riadkov 61..62 proti PLNÉMU raw musí PASSnúť (metrika nie je slepá), got ratio=%.3f", midVerdicts[0].Ratio)
	}
}

// TestGateIssue153EmptyViewFailsDeterministically — hranica S4 + N-3 (issue
// requirement): adaptér vráti prázdnu bázu (prázdny raw_result) → báza je
// nepoužiteľná (pod minUsableEvidenceTokens) → Gate MUSÍ claim zamietnuť
// no_usable_evidence s ratio 0 — nie prepustiť, ani vrátiť chybu (žiadny
// phantom PASS). Snippet je prítomný, ale poradie F-403 dôvodov dáva
// no_usable_evidence pred snippet krokom (báza sa najprv vylúči).
func TestGateIssue153EmptyViewFailsDeterministically(t *testing.T) {
	store := &fakeStore{data: map[string][]byte{d60HeadTokenID: []byte("")}}
	report := reportWithClaims(agentloop.Claim{
		Text:           d60HeadLine(3),
		EvidenceIDs:    []string{d60HeadTokenID},
		QuotedEvidence: []string{"queue depth exceeded watermark"},
	})
	verdicts, err := Gate(context.Background(), report, store, DefaultThreshold)
	if err != nil {
		t.Fatalf("prázdna báza nie je store chyba: %v", err)
	}
	if len(verdicts) != 1 || verdicts[0].Pass {
		t.Fatalf("očakávam FAIL, got %+v", verdicts)
	}
	if verdicts[0].Reason != ReasonNoUsableEvidence || verdicts[0].Ratio != 0 {
		t.Fatalf("reason=%q ratio=%.3f, want no_usable_evidence + 0", verdicts[0].Reason, verdicts[0].Ratio)
	}
}

// TestGateIssue153HeadViewMarkerless — parita pohľadu: truncation marker
// ("... [truncated: N more lines]") NESMIE byť súčasťou porovnávacej bázy.
// Klame metricu (marker = tokeny navyše v okne) a mení ratio verzus to, čo
// videl agent; adaptér preto posiela HeadLines, nie TruncateLines.
func TestGateIssue153HeadViewMarkerless(t *testing.T) {
	raw := d60RawFixture(220)
	head := d60HeadView(raw)
	marked := fmt.Sprintf("%s\n... [truncated: %d more lines]", head, strings.Count(raw, "\n")+1-d60HeadLines)
	claim := agentloop.Claim{Text: d60Line(raw, 50), EvidenceIDs: []string{d60EvidenceID}}

	rHead := tokenWindowRatio(normalizeTokens(claim.Text), normalizeTokens(head))
	rMarked := tokenWindowRatio(normalizeTokens(claim.Text), normalizeTokens(marked))
	if rHead != 1.0 {
		t.Fatalf("verbatim posledný riadok head view: ratio = %.3f, want 1.0", rHead)
	}
	// marker je o 6 tokenov dlhší → pri oknovej metrike tento rozdiel nesmie
	// nikdy stiahnuť ratio pod prah (inak by bol marker hrozbou pre platné
	// citácie — práve preto sa posiela HeadLines bez neho).
	if rMarked < DefaultThreshold {
		t.Fatalf("marker zhodil ratio pod prah (%.3f) — head view musí ísť bez markera", rMarked)
	}
}

// --- requirement (review finding): key-line entity-basis (AK-2/AK-4) -----------

// klGateEntity — anchor entita key-line fixture; v raw sa vyskytuje LEN na
// riadku 53 (za head-50 hranicou) — tvar reálneho prípadu 3fae8f51 claim-3.
const klGateEntity = "report-service.example.com"

// klGateEvidenceID — evidence_id fixture páru (UUID tvar).
const klGateEvidenceID = "6d60f00d-2222-4222-8222-000000000190"

// klGateQuery — zdrojová identita dôkazu (F-311): zachytáva anchor entitu
// (anchorextract.Values → ["report-service.example.com"]).
func klGateQuery() string { return `{host="` + klGateEntity + `"}` }

// klGateRaw — 60-riadkový raw: head 1..50 + riadky 51..58 NATO páry (entity
// na riadku 53), riadky 59..60 DISJUNKTNÝ slovník (latin) — obsah, ktorý je
// v rawe ale MIMO key-line view (nedá sa citovať: agent ho nikdy nevidel).
func klGateRaw() string {
	lines := make([]string, 0, 60)
	for i := 1; i <= 60; i++ {
		switch {
		case i == 53:
			lines = append(lines, fmt.Sprintf("line-%03d entity=%s tag=bravo-charlie state=steady", i, klGateEntity))
		case i > 58:
			w1, w2 := d60TagPair(d60Latin, i)
			lines = append(lines, fmt.Sprintf("line-%03d tag=%s-%s state=frozen", i, w1, w2))
		default:
			w1, w2 := d60TagPair(d60Nato, i)
			lines = append(lines, fmt.Sprintf("line-%03d tag=%s-%s state=steady", i, w1, w2))
		}
	}
	return strings.Join(lines, "\n")
}

// TestGateKeyLineEntityBasis — AK-2 (requirement): presence claim s entitou
// na riadku 53/60 (3fae8f51 claim-3 tvar: entita za hranicou head-50) PREJDE
// proti key-line entity-view (head ∪ ±DefaultKeyLineWindow okolo anchor
// matchov zdrojovej query; tu textutil.KeyLineView — presne to, čo dodá cmd
// evidenceStoreView cez Material.Raw). Regresný kontrast: tá istá dávka proti
// head-only báze (#153 geometria pred #190) padá excerpt_mismatch < prah —
// PASS je teda dôsledok key-line bázy, nie uvoľnenia metriky.
func TestGateKeyLineEntityBasis(t *testing.T) {
	raw := klGateRaw()
	view, covered := textutil.KeyLineView(raw, anchorextract.Values(klGateQuery()), d60HeadLines, textutil.DefaultKeyLineWindow)
	if covered {
		t.Fatal("fixture: view nesmie pokrývať celý raw (riadky 59..60 vynechané)")
	}
	if !strings.Contains(view, "entity="+klGateEntity) {
		t.Fatal("fixture: view musí obsahovať riadok 53 (anchor entita)")
	}
	claim := agentloop.Claim{
		Text:           fmt.Sprintf("Presence: %s is failing — line-053 carries entity=%s", klGateEntity, klGateEntity),
		EvidenceIDs:    []string{klGateEvidenceID},
		QuotedEvidence: []string{"tag=bravo-charlie state=steady"},
	}
	report := reportWithClaims(claim)

	// (a) key-line báza (produkčná geometria #190): PASS.
	store := &fakeStore{
		data:    map[string][]byte{klGateEvidenceID: []byte(view)},
		sources: map[string]string{klGateEvidenceID: klGateQuery()},
	}
	verdicts, err := Gate(context.Background(), report, store, DefaultThreshold)
	if err != nil {
		t.Fatalf("Gate neočakával chybu: %v", err)
	}
	if !verdicts[0].Pass {
		t.Fatalf("claim na key-line báze musí PASSnúť: reason=%s ratio=%.3f detail=%q",
			verdicts[0].Reason, verdicts[0].Ratio, verdicts[0].Detail())
	}
	if verdicts[0].Ratio < DefaultThreshold {
		t.Fatalf("ratio %.3f < prah %.2f", verdicts[0].Ratio, DefaultThreshold)
	}

	// (b) regresný kontrast #153: head-only báza → excerpt_mismatch (0.889 tvar:
	// citát žije za head hranicou, v head view nemá súvislú zhodu).
	headStore := &fakeStore{
		data:    map[string][]byte{klGateEvidenceID: []byte(textutil.HeadLines(raw, d60HeadLines))},
		sources: map[string]string{klGateEvidenceID: klGateQuery()},
	}
	hv, err := Gate(context.Background(), report, headStore, DefaultThreshold)
	if err != nil {
		t.Fatalf("Gate (head báza) neočakával chybu: %v", err)
	}
	if hv[0].Pass {
		t.Fatal("head-only báza nesmie claim prepustiť (regresná trieda 3fae8f51)")
	}
	if hv[0].Reason != ReasonExcerptMismatch {
		t.Fatalf("head-only reason = %q, want %q", hv[0].Reason, ReasonExcerptMismatch)
	}
	if hv[0].Ratio >= DefaultThreshold {
		t.Fatalf("head-only ratio %.3f nesmie byť >= prah %.2f", hv[0].Ratio, DefaultThreshold)
	}
}

// TestGateKeyLineAntiHallucination — AK-4 (requirement, dizajn (6))
// agent cituje len obsah, ktorý SKUTOČNE vidí vo svojom view. Dve negatívne
// kontroly proti tej istej key-line báze: (a) citát obsahu z rawu, ktorý je
// MIMO view (riadky 59..60 — poctivo vynechané oknom; dokazuje, že báza je
// bounded view, nie plný raw — vylúčená alternatíva "gate vs plný raw"), (b)
// syntetický vyfabrikovaný citát (tokeny nikde v rawe) — oba MUSIA padnúť
// excerpt_mismatch.
func TestGateKeyLineAntiHallucination(t *testing.T) {
	raw := klGateRaw()
	view, _ := textutil.KeyLineView(raw, anchorextract.Values(klGateQuery()), d60HeadLines, textutil.DefaultKeyLineWindow)
	w1, w2 := d60TagPair(d60Latin, 59)
	outsideQuote := fmt.Sprintf("tag=%s-%s state=frozen", w1, w2)
	if !strings.Contains(raw, outsideQuote) {
		t.Fatalf("fixture: citát mimo view musí byť v rawe (dôkaz bounded bázy): %q", outsideQuote)
	}
	if strings.Contains(view, "frozen") || strings.Contains(view, w1) {
		t.Fatal("fixture: obsah riadkov 59..60 nesmie byť vo view")
	}
	claims := []agentloop.Claim{
		{
			Text:           fmt.Sprintf("Presence: %s froze — line-059/60 evidence", klGateEntity),
			EvidenceIDs:    []string{klGateEvidenceID},
			QuotedEvidence: []string{outsideQuote},
		},
		{
			Text:           fmt.Sprintf("Presence: %s — quantum flux anomaly detected", klGateEntity),
			EvidenceIDs:    []string{klGateEvidenceID},
			QuotedEvidence: []string{"quantum flux anomaly detected"},
		},
	}
	store := &fakeStore{
		data:    map[string][]byte{klGateEvidenceID: []byte(view)},
		sources: map[string]string{klGateEvidenceID: klGateQuery()},
	}
	verdicts, err := Gate(context.Background(), reportWithClaims(claims...), store, DefaultThreshold)
	if err != nil {
		t.Fatalf("Gate neočakával chybu: %v", err)
	}
	for i, v := range verdicts {
		if v.Pass {
			t.Fatalf("claim %d (obsah mimo view / halucinácia) nesmie PASSnúť: ratio=%.3f", i, v.Ratio)
		}
		if v.Reason != ReasonExcerptMismatch {
			t.Fatalf("claim %d: reason = %q, want %q", i, v.Reason, ReasonExcerptMismatch)
		}
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
