// Verdict banner — server-side derivácie pre GET /investigations/{id}
// (UI-14, vlna F4; nález C z prototypu QA: „verdikt + dôvod
// 2-3 viewporty preč, holé % bez kontextu, stav a verdikt zliate"). Banner
// nesie DVE osi (procesný stav badge ZVLÁŠŤ od verdiktu chip), jednu causačnú
// vetu (prvý claim report.json), certainty riadok (survivors · eliminácie
// s protidôkazom · citácie overené · coverage · verifier) a hypotézy s
// protidôkazom. Šablóna len zobrazuje — žiadna logika v HTML (D4).
//
// report.json Document je jsonb verbatim a jeho štruktúru vlastní producer
// (agentloop FinalReport); api nesmie importovať core/agentloop, preto je tu
// LOKÁLNY minimálny mirror (claims + data_coverage.ratio) — presne polia,
// ktoré banner číta. Chýbajúce/neplatné pole ⇒ úprimné „—" / nuly, nikdy 500
// za pozadie detailu (rovnaká degradácia ako guiVerdictReason/guiDataLimited).
package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

// guiReportClaim — jeden claim report.json (text + evidence_ids, ktoré ho
// podopierajú). Citácie sa overujú proti dôkazom investigácie (seam E-05).
type guiReportClaim struct {
	Text        string   `json:"text"`
	EvidenceIDs []string `json:"evidence_ids"`
}

// guiReportCoverage — data_coverage z report.json; banner zobrazuje iba ratio
// (sources sú diagnostika producenta, do UI kontraktu banneru nepatria).
type guiReportCoverage struct {
	Ratio *float64 `json:"ratio"`
}

// guiReportDoc — minimálny mirror report.json pre banner (claims + coverage).
type guiReportDoc struct {
	Claims       []guiReportClaim   `json:"claims"`
	DataCoverage *guiReportCoverage `json:"data_coverage"`
}

// guiParseReportDoc — Document jsonb → mirror. Prázdny/neplatný dokument ⇒
// nulový mirror (banner degraduje na „—", nikdy chyba stránky).
func guiParseReportDoc(raw json.RawMessage) guiReportDoc {
	var doc guiReportDoc
	if len(bytes.TrimSpace(raw)) == 0 {
		return doc
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return guiReportDoc{}
	}
	return doc
}

// guiBannerVerdict — verdikt pre label „Prečo <VERDIKT> (1 veta):" — kanonický
// root_cause_status reportu (PROVEN/UNRESOLVED/…), nie display label chipu
// (RESOLVED). Prázdny ⇒ „—" (úprimná absencia).
func guiBannerVerdict(status string) string {
	if s := strings.ToUpper(strings.TrimSpace(status)); s != "" {
		return s
	}
	return "—"
}

// guiBannerCause — causačná veta banneru: prvý NEprázdny claim text z
// report.json. Report bez claimov ⇒ veta odvodená z root_cause_status (úprimná:
// „report neuvádza claim text"), žiadny status ⇒ „—".
func guiBannerCause(doc guiReportDoc, status string) string {
	for _, c := range doc.Claims {
		if t := strings.TrimSpace(c.Text); t != "" {
			return t
		}
	}
	if s := strings.ToUpper(strings.TrimSpace(status)); s != "" {
		return fmt.Sprintf("Report has no claim text — root cause status %s.", s)
	}
	return "—"
}

// guiCoveragePct — data_coverage.ratio (0..1) → „NN %" pre banner certainty aj
// Beh panel; chýbajúce ratio ⇒ „—" (nikdy vymyslené číslo), mimo rozsahu
// orezané na 0..100.
func guiCoveragePct(doc guiReportDoc) string {
	if doc.DataCoverage == nil || doc.DataCoverage.Ratio == nil {
		return "—"
	}
	r := *doc.DataCoverage.Ratio
	if r < 0 {
		r = 0
	}
	if r > 1 {
		r = 1
	}
	return fmt.Sprintf("%.0f %%", r*100)
}

// guiIsSurvivorStatus — survivor = hypotéza, ktorá nebola vyradená (PROVEN po
// gate, ACTIVE = prežívajúca, 000034 CHECK množina).
func guiIsSurvivorStatus(status string) bool {
	switch strings.ToUpper(strings.TrimSpace(status)) {
	case "PROVEN", "ACTIVE":
		return true
	}
	return false
}

// guiSurvivorCount — počet survivors (banner certainty komponent).
func guiSurvivorCount(hyps []HypothesisRow) int {
	n := 0
	for _, h := range hyps {
		if guiIsSurvivorStatus(h.Status) {
			n++
		}
	}
	return n
}

// guiHypHasCounterEvidence — má vyradená hypotéza ULOŽENÝ protidôkaz?
// (quoted_evidence snippet z 000032, eliminated_by IDs z 000038 alebo reason).
// Fallback text „neuložený" sa NEPOČÍTA — certainty riadok musí byť pravdivý.
func guiHypHasCounterEvidence(h HypothesisRow) bool {
	return len(h.QuotedEvidence) > 0 || len(h.EliminatedBy) > 0 || strings.TrimSpace(h.Reason) != ""
}

// guiEliminatedCounts — (s protidôkazom, celkom) pre ELIMINATED hypotézy.
func guiEliminatedCounts(hyps []HypothesisRow) (backed, total int) {
	for _, h := range hyps {
		if strings.ToUpper(strings.TrimSpace(h.Status)) != "ELIMINATED" {
			continue
		}
		total++
		if guiHypHasCounterEvidence(h) {
			backed++
		}
	}
	return backed, total
}

// guiCitationsVerified — koľko evidence_ids z claimov reportu ukazuje na dôkaz,
// ktorý investigácia naozaj má (verified/total). Cudzí/zmazaný dôkaz sa počíta
// ako neverejný — úprimný menovateľ, žiadne zelené „všetko overené".
func guiCitationsVerified(claims []guiReportClaim, evs []EvidenceRow) (verified, total int) {
	known := make(map[string]struct{}, len(evs))
	for _, e := range evs {
		known[e.ID] = struct{}{}
	}
	for _, c := range claims {
		for _, id := range c.EvidenceIDs {
			total++
			if _, ok := known[strings.TrimSpace(id)]; ok {
				verified++
			}
		}
	}
	return verified, total
}

// guiBannerCertaintyText — certainty riadok bez coverage (coverage ide do
// vlastného elementu s data-testid="coverage-value", aby pytest vedel overiť
// „žiadne holé % mimo coverage"). Formát: „survivors N · eliminácie
// s protidôkazom x/y · citácie overené x/y ·".
func guiBannerCertaintyText(hyps []HypothesisRow, claims []guiReportClaim, evs []EvidenceRow) string {
	backed, elim := guiEliminatedCounts(hyps)
	verified, total := guiCitationsVerified(claims, evs)
	return fmt.Sprintf("survivors %d · eliminations with counter-evidence %d/%d · citations verified %d/%d ·",
		guiSurvivorCount(hyps), backed, elim, verified, total)
}

// guiHypCard — hypotéza pripravená na render: kind riadi CSS triedu aj to, či
// sa protidôkaz vôbec vykreslí (iba eliminated); CounterEvidence je NEprázdny
// na každom ELIMINATED riadku (AK „každá vyradená má protidôkaz").
type guiHypCard struct {
	Ord             int
	Text            string
	Kind            string // survivor|eliminated|unresolved|rejected
	Glyph           string
	Label           string
	CitationCount   int
	Chips           []guiCitationChip
	CounterEvidence string
}

// guiHypKind — status (000034 CHECK: PROVEN|ELIMINATED|UNRESOLVED|ACTIVE|
// REJECTED_CLAIM) → render kind + glyf + SK popis. Glyf aj text — farba nikdy
// nie je jediný nosič významu.
func guiHypKind(status string) (kind, glyph, label string) {
	switch strings.ToUpper(strings.TrimSpace(status)) {
	case "PROVEN", "ACTIVE":
		return "survivor", "△", "survived"
	case "ELIMINATED":
		return "eliminated", "✓", "eliminated"
	case "REJECTED_CLAIM":
		return "rejected", "✕", "rejected claim"
	default:
		return "unresolved", "?", "unresolved"
	}
}

// guiHypCounterEvidence — protidôkaz vyradenej hypotézy: primárne forenzný
// snippet, ktorý gate odmietol (quoted_evidence[0]), inak odvodený text
// z eliminated_by (gate-verified ID, skrátené na 8 znakov) a vždy reason.
// Nič uložené ⇒ úprimné „protidôkaz neuložený (—)" — text NIE je prázdny, ale
// certainty riadok ho nepočíta ako podložený (guiHypHasCounterEvidence).
func guiHypCounterEvidence(h HypothesisRow) string {
	parts := make([]string, 0, 2)
	for _, q := range h.QuotedEvidence {
		if q = strings.TrimSpace(q); q != "" {
			parts = append(parts, "„"+q+"“")
			break
		}
	}
	if len(parts) == 0 && len(h.EliminatedBy) > 0 {
		id := h.EliminatedBy[0]
		if len(id) > 8 {
			id = id[:8]
		}
		parts = append(parts, "eliminated by evidence "+id)
	}
	if r := strings.TrimSpace(h.Reason); r != "" {
		parts = append(parts, r)
	}
	if len(parts) == 0 {
		return "counter-evidence not stored (—)"
	}
	return strings.Join(parts, " · ")
}

// guiHypCards — hypotézy → render karty v poradí seamu (ord ASC). Prázdne
// (staré investigácie bez hypotéz) ⇒ nil (šablóna ukáže „—").
func guiHypCards(hyps []HypothesisRow, idx map[string]EvidenceRow) []guiHypCard {
	if len(hyps) == 0 {
		return nil
	}
	out := make([]guiHypCard, 0, len(hyps))
	for _, h := range hyps {
		kind, glyph, label := guiHypKind(h.Status)
		card := guiHypCard{
			Ord: h.Ord, Text: guiDash(h.Text), Kind: kind, Glyph: glyph,
			Label: label, CitationCount: len(h.EvidenceIDs),
			Chips: guiCitationChips(h.EvidenceIDs, idx),
		}
		if kind == "eliminated" {
			card.CounterEvidence = guiHypCounterEvidence(h)
		}
		out = append(out, card)
	}
	return out
}

// ---- Klikateľné citácie + receipt dôkazov (UI-15) ---------------
//
// Citácia v claim/hypotéze sa NIKDY nezobrazuje ako surové UUID: chip nesie
// tool + čas dôkazu a klik otvorí excerpt TEJ ISTEJ investigácie existujúcou
// UI-11 cestou (GET /investigations/{id}/evidence/{eid}, cieľ inv-evidence-slot).
// Cudzí alebo chýbajúci dôkaz ⇒ neaktívny chip „dôkaz nedostupný" — excerpt
// cudzieho dôkazu sa nesmie zobraziť (Blok K, nálezy D). Receipt panel = tie
// isté dôkazy zoradené podľa ts (čas · tool · 1-riadkový excerpt).

// guiCitationChip — jedna citácia pripravená na render. Resolvable = dôkaz
// patrí tejto investigácii (inak sa hx-get vôbec nevykreslí).
type guiCitationChip struct {
	EvidenceID string
	Resolvable bool
	Label      string
}

// guiClaimCard — claim reportu + chipy jeho citácií (text ostáva plain text).
type guiClaimCard struct {
	Text  string
	Chips []guiCitationChip
}

// guiReceiptRow — riadok receipt panelu: čas · tool · 1-riadkový excerpt.
type guiReceiptRow struct {
	EvidenceID string
	Ts         string
	TsISO      string
	Tool       string
	Excerpt    string
}

// guiEvidenceIndex — id → dôkaz investigácie (jediná pravda o tom, ktorý dôkaz
// sa smie otvoriť; cudzí id v ňom nie je, takže chip zneaktívnie).
func guiEvidenceIndex(evs []EvidenceRow) map[string]EvidenceRow {
	idx := make(map[string]EvidenceRow, len(evs))
	for _, e := range evs {
		idx[e.ID] = e
	}
	return idx
}

// guiChipTS — krátky čas do chip labelu (tool · MM-DD HH:MM); nulový ⇒ „—".
func guiChipTS(t time.Time) string {
	if t.IsZero() {
		return "—"
	}
	return t.UTC().Format("01-02 15:04")
}

// guiCitationChips — evidence_ids → chipy v poradí citácie. Prázdny id sa
// preskočí; nerozpoznaný dôkaz ⇒ neaktívny chip s textom „dôkaz nedostupný".
func guiCitationChips(ids []string, idx map[string]EvidenceRow) []guiCitationChip {
	out := make([]guiCitationChip, 0, len(ids))
	for _, raw := range ids {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		chip := guiCitationChip{EvidenceID: id, Label: "evidence unavailable"}
		if ev, ok := idx[id]; ok {
			chip.Resolvable = true
			chip.Label = guiDash(ev.Tool) + " · " + guiChipTS(ev.Ts)
		}
		out = append(out, chip)
	}
	return out
}

// guiClaimCards — claims report.json → karty s chipmi. Claim bez textu sa
// nevykresľuje (úprimná absencia, žiadny prázdny riadok).
func guiClaimCards(claims []guiReportClaim, idx map[string]EvidenceRow) []guiClaimCard {
	out := make([]guiClaimCard, 0, len(claims))
	for _, c := range claims {
		text := strings.TrimSpace(c.Text)
		if text == "" {
			continue
		}
		out = append(out, guiClaimCard{Text: text, Chips: guiCitationChips(c.EvidenceIDs, idx)})
	}
	return out
}

// guiReceiptRows — dôkazy investigácie ako receipt riadky ZORADENÉ podľa ts
// (časová línia; store poradie negarantuje). Zoradenie je stabilné, takže
// rovnaké ts drží poradie zo seamu.
func guiReceiptRows(evs []EvidenceRow) []guiReceiptRow {
	sorted := make([]EvidenceRow, len(evs))
	copy(sorted, evs)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Ts.Before(sorted[j].Ts) })
	out := make([]guiReceiptRow, 0, len(sorted))
	for _, e := range sorted {
		out = append(out, guiReceiptRow{
			EvidenceID: e.ID, Ts: guiTime(e.Ts), TsISO: guiEvidenceTSISO(e.Ts),
			Tool: guiDash(e.Tool), Excerpt: guiEvidenceExcerpt1line(e.RawResult),
		})
	}
	return out
}

// guiEvidenceExcerpt1line — 1-riadkový excerpt z raw_result pre receipt panel.
func guiEvidenceExcerpt1line(raw json.RawMessage) string {
	if s := guiClip1line(guiEvidenceRawText(raw), 120); s != "" {
		return s
	}
	return "—"
}

// guiEvidenceRawText — raw_result → plain text: JSON reťazec = text sám,
// objekt s poľom "text" = to pole (rovnaký tvar ako excerpt endpoint UI-11),
// inak kompaktný JSON. Prázdny vstup ⇒ "" (volajúci dosadí „—").
func guiEvidenceRawText(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(trimmed, &s); err == nil {
		return s
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &obj); err == nil {
		var text string
		if t, ok := obj["text"]; ok && json.Unmarshal(t, &text) == nil {
			return text
		}
	}
	return string(trimmed)
}

// guiClip1line — whitespace (vrátane nových riadkov) zbalí na jednu medzeru
// a oreže na n rune („…" za) — receipt riadok musí ostať jednoriadkový.
func guiClip1line(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if s == "" {
		return ""
	}
	return guiTrunc(s, n)
}

// guiBehPanel — pravý stĺpec „Beh" (model/verifier/tokeny/volania-budget/
// trvanie/coverage). Všetko derivované z InvestigationRow + report Document.
type guiBehPanel struct {
	AgentModel    string
	VerifierModel string
	Tokens        int64
	Calls         int
	MaxCalls      int
	BudgetFill    int // šírka budget baru v %, 0..100
	Duration      string
	Coverage      string
}

// guiJSONIntField — číselné pole z jsonb objektu (budget/budget_used sú jsonb
// verbatim, štruktúru definuje L5 budgeting). Prázdny/neplatný JSON, chýbajúce
// pole aj nečíselná hodnota ⇒ 0 (úprimná nula, šablóna ju ukáže ako 0).
func guiJSONIntField(raw json.RawMessage, key string) int {
	if len(bytes.TrimSpace(raw)) == 0 {
		return 0
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return 0
	}
	v, ok := fields[key]
	if !ok {
		return 0
	}
	var n json.Number
	if err := json.Unmarshal(v, &n); err != nil {
		return 0
	}
	i, err := n.Int64()
	if err != nil {
		return 0
	}
	return int(i)
}

// guiBehBudget — volania/budget z jsonb páru (calls z budget_used, max_calls
// z budget) + šírka baru. Chýbajúci max_calls ⇒ fill 0 (bar bez pomeru).
func guiBehBudget(row InvestigationRow) (calls, maxCalls, fill int) {
	calls = guiJSONIntField(row.BudgetUsed, "calls")
	maxCalls = guiJSONIntField(row.Budget, "max_calls")
	if maxCalls <= 0 {
		return calls, maxCalls, 0
	}
	fill = calls * 100 / maxCalls
	if fill < 0 {
		fill = 0
	}
	if fill > 100 {
		fill = 100
	}
	return calls, maxCalls, fill
}

// guiInvestigationDuration — trvanie finished−started; otvorená investigácia
// (bez started/finished) ⇒ „—" (žiadne odvodenie z now(), ktoré by kolísalo).
func guiInvestigationDuration(row InvestigationRow) string {
	if row.StartedAt.IsZero() || row.FinishedAt.IsZero() {
		return "—"
	}
	secs := row.FinishedAt.Sub(row.StartedAt).Seconds()
	if secs < 0 {
		return "—"
	}
	return guiHumanDur(secs)
}

// guiBeh — Beh panel z riadku investigácie + (voliteľne) report dokumentu;
// bez reportu je coverage „—" (panel sa renderuje aj pre bežiacu investigáciu).
func guiBeh(row InvestigationRow, doc guiReportDoc) guiBehPanel {
	calls, maxCalls, fill := guiBehBudget(row)
	return guiBehPanel{
		AgentModel: row.AgentModel, VerifierModel: row.VerifierModel,
		Tokens: row.TokenCost, Calls: calls, MaxCalls: maxCalls, BudgetFill: fill,
		Duration: guiInvestigationDuration(row), Coverage: guiCoveragePct(doc),
	}
}

// guiInvestigationBanner — naplní banner + Beh polia payloadu. Volá sa po
// prečítaní reportu (doc = nulový mirror, keď report nie je) — drží payload
// builder krátky a derivácie na jednom mieste.
func guiInvestigationBanner(d *guiInvestigationData, doc guiReportDoc, row InvestigationRow) {
	idx := guiEvidenceIndex(d.Evidence)
	d.HypCards = guiHypCards(d.Hypotheses, idx)
	d.Beh = guiBeh(row, doc)
	// Klikateľné citácie + receipt (UI-15): tie isté prečítané dáta
	// žiadne nové query; chip sa aktivuje len pre dôkaz TEJTO investigácie.
	d.ReceiptRows = guiReceiptRows(d.Evidence)
	d.ClaimCards = guiClaimCards(doc.Claims, idx)
	if d.Report == nil {
		return
	}
	d.BannerVerdict = guiBannerVerdict(d.Report.RootCauseStatus)
	d.BannerCause = guiBannerCause(doc, d.Report.RootCauseStatus)
	d.BannerCertaintyText = guiBannerCertaintyText(d.Hypotheses, doc.Claims, d.Evidence)
	d.BannerCoverage = guiCoveragePct(doc)
	d.BannerVerifier = guiDash(d.Report.VerifierVerdict)
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
// Modified by AI Kilo (csa-implementor), used model gti-litellm/ornith-1.5 (EN sweep — display konštanty preložené podľa záväzného glossára; komentáre, interné non-UI errory, routy a #311 EN konštanty nedotknuté)
