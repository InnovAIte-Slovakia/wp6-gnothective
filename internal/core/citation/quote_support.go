package citation

// Deterministický quote-support check (review finding, sub-item A requirement)
// report-only podozrenie, že quoted_evidence claimu nepodopiera claim — teda
// citát je doslovný (prejde excerpt prahom 0.95), ale je POŽIČANÝ z iného
// (nesúvisiaceho) dôkazu. LLM quorum verifier taký claim odhalí iba na PROVEN
// reportoch (loop.go dispatchAction → quorum.runQuorumVerifier); non-PROVEN
// reporty dnes prechádzajú bez akejkoľvek semantickej kontroly quote↔claim.
//
// Tento check je ZJEDNOTENÝ pre všetky reporty (D13 precedens — rovnaké
// pravidlo pre každý report, non-PROVEN = garantované pokrytie podľa issue) a
// je ČISTO REPORT-ONLY: vracia zoznam flagov, NEMENÍ status/verdikt žiadneho
// claimu ani reportu. Kind je zhodný s menovkou, ktorú už pozná LLM verifier
// (quorum.go verifierCitationFailureKinds → quote_does_not_support), aby
// telemetria a čitateľnosť ostali jedna menovka, nie dve.

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/anchorextract"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// QuoteSupportKindDoesNotSupport — menovka flagu: citovaný text nepodopiera
// tvrdenie claimu (rovnaké meno ako LLM verifier kind, quorum.go:534).
const QuoteSupportKindDoesNotSupport = "quote_does_not_support"

// QuoteSupportKindSpecificsSubset — (R-b): tolerant-pass marker —
// claim abstrahuje konkrétne hodnoty (čísla/ID), citát ich nesie VŠETKY
// verbatim; literálny overlap je preto pod prahom, ale podpora je preukázaná
// subsetom špecifických hodnôt.
const QuoteSupportKindSpecificsSubset = "quote_specifics_subset"

// QuoteSupportKindSummaryTolerated — (R-c): tolerant-pass marker —
// claim neasertuje žiadnu konkrétnu hodnotu (sumarizuje), citát je
// gate-verifikovaný (excerpt prah už prešiel) a nesie reálne dátové hodnoty.
const QuoteSupportKindSummaryTolerated = "quote_summary_tolerated"

// quoteSupportSpecificMinDigits — R-b: identifikátor-shaped špecifická hodnota
// je token s aspoň 4-ciferným runom (polyId PC-20251207-…, serial, trace);
// modelové mená (mistral-small-3.2-24b) majú runy ≤2 a NIE sú špecifická
// hodnota — numericTokens ich z numerickej osi maskuje už dnes.
const quoteSupportSpecificMinDigits = 4

// quoteSupportIdentifierRe — kandidát na identifikátor-shaped token (písmená,
// číslice a bežné ID separátory); digit-run filter robí quoteSupportHasDigitRun.
var quoteSupportIdentifierRe = regexp.MustCompile(`[a-z0-9](?:[a-z0-9._/-]*[a-z0-9])?`)

// quoteSpecific — jedna konkrétna hodnota claimu pre R-b subset check.
// tok != nil = numerický token (identity cez numericUniverse.contains —
// rovnaký výklad čísel ako gate); tok == nil = identifikátor-shaped token.
type quoteSpecific struct {
	text string
	tok  *numericToken
}

// QuoteSupportTolerance —: tolerant-pass záznam deterministického
// quote-support checku. NIE JE failure: claim je podporený (R-b/R-c), záznam
// existuje pre budúce audity (merateľnosť triedy tolerancií; report.json
// quote_support_tolerances[]). Kind = QuoteSupportKindSpecificsSubset |
// QuoteSupportKindSummaryTolerated; Reason nesie diagnostické počty.
type QuoteSupportTolerance struct {
	ClaimIndex int
	EvidenceID string
	Kind       string
	Quote      string
	Reason     string
}

// minQuoteSupportTokenOverlap — N: minimálny počet ZDIEĽANÝCH obsahových
// tokenov (normalizeTokens bez placeholderov), aby citát platil za slabú
// podporu claimu, ktorý nemá ani spoločnú entitu, ani spoločné číslo.
//
// Hodnota 2 (nie 1): jediné spoločné obsahové slovo je slabý signál — bežné
// sloveso/spojka ("failed", "after") sa v akomkoľvek nesúvisiacom logu nájde
// náhodou; dva zdieľané obsahové tokeny už nesú tému claimu.
//
// Kalibrácia (I4, claim-audit korpus 2026-10-26): N=2 ostáva — non-PROVEN
// flag rate 0,7 % (n=135 claimov; celý korpus 2,4 %, n=466), golden gate-PASS
// 9,1 % (adversariálny stres set, n=77), absence 5,3 % vs non-absence 10,3 %
// (flag nie je absence-driven; preto žiadne absence skip-pravidlo) a trieda
// čistej nuly (0 kotiev/0 čísel/0 obsahových tokenov) flaguje pri každom N.
// N je nastaviteľné — mení sa IBA táto konštanta, semantics checku ostáva.
const minQuoteSupportTokenOverlap = 2

// QuoteSupportFlag — jedno report-only podozrenie pre claim: jeho quoted
// evidence (zjednotenie snippetov) nezdieľa s claim textom ani entitu, ani
// číslo, ani ≥N obsahových tokenov.
type QuoteSupportFlag struct {
	// ClaimIndex — index do report.Claims (rovnaká konvencia ako Verdict).
	ClaimIndex int
	// EvidenceID — prvý citovaný evidence id claimu (forenzná stopa; prázdny
	// reťazec, ak claim žiadne id neuvádza — existence sa overuje v gate).
	EvidenceID string
	// Kind — QuoteSupportKindDoesNotSupport.
	Kind string
	// Quote — prvý neprázdny quoted snippet claimu (doslovný citát, ktorý
	// claim nepodopiera); whitespace-only snippety sa preskakujú.
	Quote string
	// Reason — diagnostika počtov: sharedAnchors / sharedNumbers / tokenOverlap.
	Reason string
}

// QuoteSupportCheck — prejde claimy reportu a vráti flagy podozrenia
// quote_does_not_support. Pure: žiadny I/O, žiadny store, deterministické
// poradie (v poradí claimov). Prázdny výsledok = žiadne podozrenie (nil).
//
// Semantika (Frozen Spec §2): claim je podozrivý ⇔
// |Anchors(claim) ∩ Anchors(quoteUnion)| == 0
// AND |numericTokens(claim) ∩ numericTokens(quoteUnion)| == 0
// AND obsahový token overlap < minQuoteSupportTokenOverlap.
//
// Skip pravidlá (nič na kontrolu → NIKDY neflagovať):
//   - claim nemá žiadnu quoted evidenciu (alebo sú všetky snippety prázdne) —
//     chýbajúci citát rieši gate krok 2 (excerpt_mismatch), nie tento check;
//   - claim nemá ani kotvy, ani čísla, ani obsahové tokeny (neasertuje nič
//     porovnateľné).
//
// Viacero citovaných dôkazov na claim: používa sa ZJEDNOTENIE ich quoted
// textov (podpora z ktoréhokoľvek citovaného dôkazu stačí).
//
// Issue #328 (RCA 2026-11-26): literálna trojzložková zhoda je pri abstrahujúcich
// claimoch príliš prísna — claim, ktorý sumarizuje hodnoty citátu (IP zoznam,
// polyId enumerácia, health počítadlá), nemá s citátom spoločný token a padal
// na flag aj keď citát claim SEMANTICKY podopiera (oba živé prípady).
// Preto sa po neúspešnej literálnej zhode uplatnia tolerancie:
//
//	R-a loose tokenizácia (quoteSupportContentTokens: split na každom
//	    ne-alfanumerickom znaku — "healthy=71" → {healthy,71}; pokrýva
//	    `=`, `:`, `_`, `-`, `/`, `.`),
//	R-b specifics-subset: VŠETKY konkrétne hodnoty claimu (numericTokens ∪
//	    identifikátory s ≥4-ciferným runom) sú prítomné v citáte → podporené
//	    bez ohľadu na overlap (polyId prípad),
//	R-c summary tolerancia: claim bez konkrétnych hodnôt + citát nesie reálne
//	    dátové hodnoty (číslo/ID) → podporené ako sumarizácia (audit marker),
//	R-d halucinačný guard: ktorákoľvek konkrétna hodnota claimu CHÝBA v citáte
//	    → flag zostáva (R-b/R-c sa neuplatnia).
func QuoteSupportCheck(claims []agentloop.Claim) []QuoteSupportFlag {
	flags, _ := QuoteSupportCheckDetailed(claims)
	return flags
}

// QuoteSupportCheckDetailed —: plný výstup checku — flagy podozrenia
// A tolerant-pass záznamy (R-b/R-c). Tolerancie NIE sú failure: claim je
// podporený, záznam slúži budúcim auditom (report.json
// quote_support_tolerances[]). Poradie je deterministické (poradie claimov).
func QuoteSupportCheckDetailed(claims []agentloop.Claim) ([]QuoteSupportFlag, []QuoteSupportTolerance) {
	var flags []QuoteSupportFlag
	var tolerances []QuoteSupportTolerance
	for i, cl := range claims {
		flag, tolerance, suspect := quoteSupportFlagFor(i, cl)
		if suspect {
			flags = append(flags, flag)
		}
		if tolerance.Kind != "" {
			tolerances = append(tolerances, tolerance)
		}
	}
	return flags, tolerances
}

// quoteSupportFlagFor — vyhodnotí jeden claim; suspect=false znamená skip,
// podporený claim (literálne alebo toleranciou R-b/R-c) alebo tolerant-pass
// (druhý návrat nesie záznam pre audit).
func quoteSupportFlagFor(index int, cl agentloop.Claim) (QuoteSupportFlag, QuoteSupportTolerance, bool) {
	quoteUnion := quoteSupportQuoteUnion(cl.QuotedEvidence)
	if quoteUnion == "" {
		return QuoteSupportFlag{}, QuoteSupportTolerance{}, false
	}
	claimAnchors := anchorextract.Anchors(cl.Text)
	claimNumbers := numericTokens(cl.Text)
	claimTokens := quoteSupportContentTokens(cl.Text)
	if len(claimAnchors) == 0 && len(claimNumbers) == 0 && len(claimTokens) == 0 {
		return QuoteSupportFlag{}, QuoteSupportTolerance{}, false
	}
	sharedAnchors := quoteSupportSharedAnchors(claimAnchors, quoteUnion)
	sharedNumbers := quoteSupportSharedNumbers(claimNumbers, quoteUnion)
	overlap := quoteSupportTokenOverlap(claimTokens, quoteSupportContentTokens(quoteUnion))
	literalSupport := sharedAnchors > 0 || sharedNumbers > 0 || overlap >= minQuoteSupportTokenOverlap
	specifics := quoteSupportClaimSpecifics(cl.Text)
	if len(specifics) > 0 {
		// R-d dominuje literálnej zhode: fragmenty identifikátora (spoločný
		// prefix/serial) NIE sú dôkaz hodnoty — chýbajúca konkrétna hodnota
		// claimu v citáte = flag, aj keď loose overlap prejde prah.
		present := quoteSupportSpecificsPresent(specifics, quoteUnion)
		if present != len(specifics) {
			return quoteSupportSuspectFlag(index, cl, sharedAnchors, sharedNumbers, overlap), QuoteSupportTolerance{}, true
		}
		if literalSupport {
			return QuoteSupportFlag{}, QuoteSupportTolerance{}, false
		}
		return QuoteSupportFlag{}, quoteSupportSpecificsTolerance(index, cl, present, len(specifics)), false
	}
	if literalSupport {
		return QuoteSupportFlag{}, QuoteSupportTolerance{}, false
	}
	if tolerance, ok := quoteSupportSummaryTolerance(index, cl, quoteUnion); ok {
		return QuoteSupportFlag{}, tolerance, false
	}
	return quoteSupportSuspectFlag(index, cl, sharedAnchors, sharedNumbers, overlap), QuoteSupportTolerance{}, true
}

// quoteSupportSuspectFlag — flag quote_does_not_support (Reason formát
// sharedAnchors/sharedNumbers/tokenOverlap zostáva kontraktom review finding).
func quoteSupportSuspectFlag(index int, cl agentloop.Claim, sharedAnchors, sharedNumbers, overlap int) QuoteSupportFlag {
	return QuoteSupportFlag{
		ClaimIndex: index,
		EvidenceID: quoteSupportEvidenceID(cl),
		Kind:       QuoteSupportKindDoesNotSupport,
		Quote:      quoteSupportFirstQuote(cl.QuotedEvidence),
		Reason:     fmt.Sprintf("sharedAnchors=%d sharedNumbers=%d tokenOverlap=%d", sharedAnchors, sharedNumbers, overlap),
	}
}

// quoteSupportToleranceFor —: tolerant-pass rozhodnutie pre claim
// ktorý má konkrétne hodnoty a tie sú VŠETKY prítomné (R-b), alebo nemá žiadne
// a citát nesie dátové hodnoty (R-c). ok=false = žiadna tolerancia (claim
// zostáva podozrivý; R-d chýbajúcu hodnotu rieši volajúci flagom).
func quoteSupportToleranceFor(index int, cl agentloop.Claim, quoteUnion string) (QuoteSupportTolerance, bool) {
	specifics := quoteSupportClaimSpecifics(cl.Text)
	if len(specifics) > 0 {
		present := quoteSupportSpecificsPresent(specifics, quoteUnion)
		if present != len(specifics) {
			return QuoteSupportTolerance{}, false // R-d: chýbajúca hodnota = flag
		}
		return quoteSupportSpecificsTolerance(index, cl, present, len(specifics)), true
	}
	return quoteSupportSummaryTolerance(index, cl, quoteUnion)
}

// quoteSupportSpecificsTolerance — R-b tolerant-pass záznam.
func quoteSupportSpecificsTolerance(index int, cl agentloop.Claim, present, total int) QuoteSupportTolerance {
	return QuoteSupportTolerance{
		ClaimIndex: index,
		EvidenceID: quoteSupportEvidenceID(cl),
		Kind:       QuoteSupportKindSpecificsSubset,
		Quote:      quoteSupportFirstQuote(cl.QuotedEvidence),
		Reason:     fmt.Sprintf("specifics=%d/%d", present, total),
	}
}

// quoteSupportSummaryTolerance — R-c tolerant-pass záznam: claim bez
// konkrétnych hodnôt + citát nesie reálne dátové hodnoty (číslo/ID).
func quoteSupportSummaryTolerance(index int, cl agentloop.Claim, quoteUnion string) (QuoteSupportTolerance, bool) {
	if !quoteSupportQuoteDataBearing(quoteUnion) {
		return QuoteSupportTolerance{}, false
	}
	return QuoteSupportTolerance{
		ClaimIndex: index,
		EvidenceID: quoteSupportEvidenceID(cl),
		Kind:       QuoteSupportKindSummaryTolerated,
		Quote:      quoteSupportFirstQuote(cl.QuotedEvidence),
		Reason:     fmt.Sprintf("specifics=0 quoteTokens=%d", len(quoteSupportContentTokens(quoteUnion))),
	}, true
}

// quoteSupportClaimSpecifics — konkrétne hodnoty claimu pre R-b/R-d: quantity
// numerické tokeny (count/rate — numericClaimTokens, claim-side modifikátory už
// maskované) ∪ identifikátor-shaped tokeny s ≥4-ciferným runom (polyId/serial).
//
// Timestamp/clock tokeny sa NEPOČÍTAJÚ: temporálne hodnoty claimu sú už
// overené gate numerickým krokom voči CELÉMU citovanému dôkazu (claim-side
// numericClaimTokens vs evidence universe) a claim typu "skopírovaný riadok
// logu" bežne obsahuje timestamp, ktorý v kratšom verbatim quote nie je —
// vyžadovať ho v quote by bol FP (review finding test: "ERROR: disk full … at <ts>"
// s quote "ERROR: disk full on /dev/sda1"). Identifikátorová extrakcia preto
// timestamp/clock span najprv vymaže. Deterministické poradie, bez duplicít.
func quoteSupportClaimSpecifics(text string) []quoteSpecific {
	seen := make(map[string]bool)
	out := make([]quoteSpecific, 0, 4)
	appendSpecific := func(s quoteSpecific) {
		key := s.text
		if s.tok != nil {
			key = string(s.tok.kind) + ":" + s.tok.text
		}
		if key == "" || seen[key] {
			return
		}
		seen[key] = true
		out = append(out, s)
	}
	for _, tok := range numericClaimTokens(text) {
		if tok.kind != 'n' {
			continue // timestamp/clock: overené gate numerickým krokom, nie quote
		}
		appendSpecific(quoteSpecific{text: tok.text, tok: &tok})
	}
	for _, id := range quoteSupportIdentifierTokens(text) {
		appendSpecific(quoteSpecific{text: id})
	}
	return out
}

// quoteSupportIdentifierTokens — identifikátor-shaped tokeny textu s aspoň
// quoteSupportSpecificMinDigits-ciferným runom (polyId/serial/trace). Modelové
// mená a IP adresy tento filter neprejdú (krátke digit-runy; IP nemá písmeno).
func quoteSupportIdentifierTokens(text string) []string {
	lower := strings.ToLower(text)
	// Timestamp/clock span sa vymažú PRED identifikátorovou extrakciou — rok
	// ("2026-…") by inak vyrobil falošný ≥4-ciferný "identifikátor".
	lower = numericTimestampRe.ReplaceAllString(lower, " ")
	lower = numericClockRe.ReplaceAllString(lower, " ")
	matches := quoteSupportIdentifierRe.FindAllString(lower, -1)
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		if quoteSupportHasDigitRun(m, quoteSupportSpecificMinDigits) {
			out = append(out, m)
		}
	}
	return out
}

// quoteSupportHasDigitRun — true ak token obsahuje súvislý run aspoň n číslic.
func quoteSupportHasDigitRun(tok string, n int) bool {
	run := 0
	for _, r := range tok {
		if r >= '0' && r <= '9' {
			run++
			if run >= n {
				return true
			}
			continue
		}
		run = 0
	}
	return false
}

// quoteSupportSpecificsPresent — počet konkrétnych hodnôt claimu prítomných
// v citáte. Identifikátor = lowercase substring citátu; numerický token =
// numericUniverse.contains (rovnaká identita ako sharedNumbers).
func quoteSupportSpecificsPresent(specifics []quoteSpecific, quoteUnion string) int {
	lowerQuote := strings.ToLower(quoteUnion)
	universe := newNumericUniverse([]cited{{raw: []byte(quoteUnion)}})
	present := 0
	for _, s := range specifics {
		if strings.Contains(lowerQuote, s.text) {
			present++
			continue
		}
		if s.tok != nil && universe.contains(*s.tok) {
			present++
		}
	}
	return present
}

// quoteSupportQuoteDataBearing — R-c: citát nesie reálne dátové hodnoty
// (numerický token alebo číslicový/ID token). Guard proti tolerovaniu
// "prázdneho" citátu (jedno generické slovo).
func quoteSupportQuoteDataBearing(quote string) bool {
	if len(numericTokens(quote)) > 0 {
		return true
	}
	for tok := range quoteSupportContentTokens(quote) {
		if quoteSupportHasDigitRun(tok, 1) {
			return true
		}
	}
	return false
}

// quoteSupportQuoteUnion — zjednotenie quoted snippetov claimu (poradie
// zachované, prázdne snippety vynechané). Prázdny reťazec = žiadny citát.
func quoteSupportQuoteUnion(quotes []string) string {
	parts := make([]string, 0, len(quotes))
	for _, q := range quotes {
		if t := strings.TrimSpace(q); t != "" {
			parts = append(parts, t)
		}
	}
	return strings.Join(parts, "\n")
}

// quoteSupportFirstQuote — prvý neprázdny snippet (forenzná stopa flagu).
func quoteSupportFirstQuote(quotes []string) string {
	for _, q := range quotes {
		if t := strings.TrimSpace(q); t != "" {
			return t
		}
	}
	return ""
}

// quoteSupportEvidenceID — prvý citovaný evidence id claimu.
func quoteSupportEvidenceID(cl agentloop.Claim) string {
	if len(cl.EvidenceIDs) == 0 {
		return ""
	}
	return cl.EvidenceIDs[0]
}

// quoteSupportContentTokens — obsahové tokeny textu: R-a loose
// tokenization — text sa delí na KAŽDOM ne-alfanumerickom znaku (medzery,
// interpunkcia, `=`, `:`, `_`, `-`, `/`, `.`), lowercase. Dôvod: pôvodná
// normalizeTokens tokenizácia držala "healthy=71" ako {healthy,[num]} a
// "healthy_endpoints" ako jeden token, takže keyword zhoda sa nepočítala
// (oba živé prípady #328: 0/0/0 overlap napriek sémantickej podpore).
// Jednoznakové tokeny sa vynechávajú (šum: "a", "v"); číslice ostávajú.
func quoteSupportContentTokens(text string) map[string]bool {
	set := make(map[string]bool)
	for _, tok := range quoteSupportLooseTokens(text) {
		if len(tok) < 2 {
			continue
		}
		set[tok] = true
	}
	return set
}

// quoteSupportLooseTokens — R-a tokenizér: súvislý run písmen/číslic,
// lowercase; všetko ostatné je separátor. Deterministické poradie vstupu.
func quoteSupportLooseTokens(text string) []string {
	lower := strings.ToLower(text)
	out := make([]string, 0, 32)
	start := -1
	for i, r := range lower {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			if start < 0 {
				start = i
			}
			continue
		}
		if start >= 0 {
			out = append(out, lower[start:i])
			start = -1
		}
	}
	if start >= 0 {
		out = append(out, lower[start:])
	}
	return out
}

// quoteSupportTokenOverlap — počet obsahových tokenov claimu prítomných
// v množine obsahových tokenov citátu.
func quoteSupportTokenOverlap(claimTokens, quoteTokens map[string]bool) int {
	overlap := 0
	for tok := range claimTokens {
		if quoteTokens[tok] {
			overlap++
		}
	}
	return overlap
}

// quoteSupportSharedAnchors — počet kotiev claimu, ktoré sa nachádzajú aj
// v kotvách citátu (anchorKey = type|value, rovnaká identita ako gate krok 3).
//
// Poznámka (reziduálne riziko pre I4): gate báza používa gateAnchors (S-2
// rozklad tokenov s `_`), tento check porovnáva claim↔citát cez
// anchorextract.Anchors na oboch stranách podľa Frozen Spec; identifikátory
// s `_` preto pokrýva obsahový token overlap (normalizeTokens drží
// `cnpg_io_cluster` ako jeden token).
func quoteSupportSharedAnchors(claimAnchors []domain.Anchor, quoteText string) int {
	have := make(map[string]bool)
	for _, a := range anchorextract.Anchors(quoteText) {
		have[anchorKey(a)] = true
	}
	shared := 0
	for _, a := range claimAnchors {
		if have[anchorKey(a)] {
			shared++
		}
	}
	return shared
}

// quoteSupportSharedNumbers — počet číselných tokenov claimu podporených
// citátom. Semantika identity je ZNOVUPOUŽITÁ z gate numerického kroku
// (numericUniverse.contains: quantity exactne, timestamp/clock s
// fraction-prefix pravidlom) — jeden výklad čísel v balíku, nie druhý.
func quoteSupportSharedNumbers(claimNumbers []numericToken, quoteText string) int {
	u := newNumericUniverse([]cited{{raw: []byte(quoteText)}})
	shared := 0
	for _, tok := range claimNumbers {
		if u.contains(tok) {
			shared++
		}
	}
	return shared
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
