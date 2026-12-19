package citation

// D13 (review finding phase-1) — deterministický grounding root_cause
// statementu. Citation rodina: rovnaký princíp ako numeric grounding claimu
// (S-5), len nad STATEMENTOM namiesto claim textu.
//
// Prečo: claim-level gate chráni claims[], ale root_cause.statement je voľná
// prozaická syntéza, ktorú nič neverbuje proti dôkazom — PROVEN statement môže
// niesť čísla/entity, ktoré v citovanej evidence nie sú (halucinácia na
// najviditeľnejšom mieste reportu). D13 overí čísla (numericTokens — tá istá
// normalizácia ako claim path: k/M/B suffix sa neporovnáva, porovnávajú sa
// číslice; % ostáva súčasťou tokenu) a entity (anchorextract.Anchors) proti
// textu dôkazov root_cause.evidence_ids.
//
// Efekt je zámerne úzky: IBA status == PROVEN sa flipuje na UNRESOLVED
// (ApplyStatementGrounding). ELIMINATED_ALL/UNRESOLVED ostávajú nedotknuté —
// grounding nemá čo "zachraňovať" ani "zhadzovať" na už nerozhodnutom
// stave.
//
// Zdroj bázy = ten istý port a tá istá geometria, akú používa citation gate
// v produkcii (EvidenceStore.Get → Material.Raw ∪ SourceQuery; docs: D5 —
// agentloop nesmie importovať citation, takže flip žije tu a volá ho cmd
// adaptér, ktorý port vlastní).
//
// Orezaný pohľad (Material.Truncated) NIE je dôkaz neprítomnosti — precedent
// requirement (absenceOverride vyžaduje kompletnú bázu). Pôvodná S1
// verzia to riešila FAIL-OPEN (orezaná báza → BasisTruncated + žiadny flag),
// čo review finding vyhodnotila ako defekt: PROVEN report tak niesol
// nepodložené číslo (5/5 PROVEN reportov cycle-6, napr. 3522efb1 "~44 GB"
// proti dôkazu 46 081 622 016). Od review finding je cesta FAIL-CLOSED
//   - view-orezaná báza (Material.Truncated) → plné uložené raw_result sa
//     dotiahne portom GetGroundingRaw a grounding beží ďalej nad NÍM
//     (Grounding.BasisTruncated ostáva true, TruncatedBasisStatements=1),
//   - uložené raw je DS-08 head-obálka (originál nezvratne preč) → token
//     v obálke = podložený, neprítomnosť = NEDOKÁZATEĽNÁ → Grounding.Unverified
//     (žiadny flip; report flag nastavuje cmd adaptér v S2).
//
// S1b kalibrácia (TASK-2026-10-22-issue204, orchestrátorské rozhodnutie D13):
// meranie S1 dalo FP 6/52; štyri mechanizmy FP sú vyriešené STIPULOVANE a LEN
// na statement ceste (claim cesta sa nesmie pohnúť — zdieľané helpery
// gateAnchors/anchorKey/numericUniverse.contains ostávajú bez zmeny):
//
//	A — chýbajúce basis evidence_id (fail-open): id neprítomné v store sa
//	    preskočí (neprispieva do bázy), statement sa NEflaguje kvôli nemu.
//	    Existencia id je claim-level kontrakt (F-403) a A4 unknown_evidence
//	    (fáza 3), nie D13.
//	B — dot-boundary containment: statement kotva je podložená, ak sa bázová
//	    kotva rovná alebo ju obsahuje na hranici bodky (doménový suffix:
//	    `a.b.c` podloží `b.c`, NIE `c` samotné ani čiastočné labely). Holé
//	    kotvy bez bodky = iba presná zhoda; IP sa NIKDY nepodkladá substringom.
//	C — endpoint host extrakcia: bázová kotva `host:port` sa rozdelí na host
//	    a port (oboje sú bázové tokeny: host ako alias kotvy, port ako číslo);
//	    oktetové skratky statementu (`.202`) podloží plná IP s tým posledným
//	    oktetom v báze.
//	D — odvodený cadence (derived): číslo v cadence kontexte (cue
//	    every/interval/~ + časová jednotka) je podložené, ak bázové timestampy
//	    obsahujú párový delta rovný hodnote (± numericInstantTolerance z
//	    normalize.go). Existujúce verbatim/universe pravidlo ostáva PRVÉ —
//	    cadence je len ďalšia (aditívna) cesta podloženia, takže sa nemôže
//	    stať novým FP zdrojom pre čísla, ktoré báza nesie doslova.

import (
	"context"
	"fmt"
	"net"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/anchorextract"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/textutil"
)

// ReasonStatementNotGrounded — RootCause.EliminationReason hodnota pre
// statement downgrade (D13). Nový reason konštant; claim-level reasony
// (citation.go Reason*) ostávajú bez zmeny.
const ReasonStatementNotGrounded = "statement_not_grounded"

// groundingAnchorSep — oddeľovač typu a hodnoty v ľudsky čitateľnom zázname
// nepodloženej kotvy (Sonar S1192: jediné miesto literálu).
const groundingAnchorSep = ":"

// anchorTypeIP — typ IP kotvy v anchorextract (rovnaký literál ako produkcia
// IPRe; C pravidlo sa týka LEN tejto rodiny).
const anchorTypeIP = "ip"

// anchorTypeErr — typ err kotvy v anchorextract (S3/I pravidlo: `HTTP <code>`
// podloží len HTTP-status assignment bázy; rovnaký literál ako produkcia errRe).
const anchorTypeErr = "err"

// Cadence limity (D pravidlo) — deterministické stropy, nie heuristika:
// párový delta sa hľadá len do 1 h (dlhšie kadencie nemajú zmysel pre
// statement grounding) a najviac nad 4096 unikátnymi sekundami bázy (drží
// O(n·m) na rozumnej miere; báza je aj tak orezaný view, precedent requirement).
const (
	cadenceMaxDeltaSeconds = 3600
	cadenceMaxBuckets      = 4096
)

// cadenceCueRe — D pravidlo: číslo v cadence kontexte. Cue (every/interval/~)
// je súčasťou kontextu zámerne — bez neho by "serving 200s" (HTTP 200s)
// vyzeralo ako kadencia a číslo by sa hľadalo v delta množine namiesto
// verbatim univerza.
var cadenceCueRe = regexp.MustCompile(`(?i)(?:every|interval|~)\s*~?\s*(\d+(?:\.\d+)?)\s*-?\s*(?:seconds|second|secs|sec|minutes|minute|mins|min|s|m)\b`)

// octetShorthandRe — C pravidlo: `.202` skratka posledného oktetu (IP
// fragment). Plná IP (`203.0.113.180`) je maskovaná ako IP a jej interné
// bodky tomuto vzoru nevyhovujú (predchádzajúci znak je číslica).
var octetShorthandRe = regexp.MustCompile(`\.(\d{1,3})`)

// S3 kalibrácia (review finding) — normalizéry 6 STRICT rezíduí merania S1.
// Všetky sú STATEMENT-PATH-ONLY (statementCompounds / statementBasisView),
// aditívne (existujúce verbatim/universe pravidlá ostávajú PRVÉ) a viazané na
// COMPOUND tvary — žiadne holé substringové podloženie čísla (AK-3):
//
//	E — interval `X-Y`: podloží len vtedy, keď OBA okraje sú samostatné
//	    quantity tokeny bázy (37-39 pri báze findings=37..39). `37-41` sa
//	    flaguje ďalej (41 v báze nie je); 37 v báze ako `1937` nepodloží nič.
//	F — compound duration `NmSS[.fff]s`: druhá zložka (`17` z `1m17s`) je
//	    podložená len duration bázy s ROVNAKÝMI minútami a sekundami a s
//	    fraction-prefix pravidlom (tá istá konvencia ako timestamps v
//	    normalize.go: redukovaná presnosť prejde, iné zlomky nie).
//	G — odvodený súčet `healthy=H unhealthy=U` (precedent D — derived):
//	    statement total v kontexte `X of N` je podložený, ak báza nesie
//	    health pár H+U == N. `10 of 72` pri páre 61/10 sa flaguje ďalej.
//	H — redukovaná presnosť IP `198.51.100.x`: podloží len prefix, ktorý má
//	    v báze plnú IPv4 s TÝMI ISTÝMI tromi oktetmi (`198.51.100.6`);
//	    `192.0.2.x` ani `203.0.113.x` sa nepodložia (žiadny substring).
//	I — err kotva `HTTP <code>`: podloží len pri HTTP-status ASIGNMENTE bázy
//	    s tým istým kódom (`exception_status="500"`, `status_code=...`,
//	    `HTTP 500`/`HTTP/1.1 500`); port `:5003` ani iný kód nepodloží.
//	J — numerický fragment identifikátora (`67` z `2qm67`): fragment sa
//	    podloží len ak sa v statemente vyskytuje VÝHRADNE vnútri identifikátora
//	    a CELÝ identifikátor je v báze (presne, alebo na hranici `-`, ako B
//	    pravidlo pri bodke). `2qm68` sa flaguje ďalej.
const (
	// httpStatusCodeDigits — HTTP status kód má presne 3 číslice.
	httpStatusCodeDigits = 3
	// identifierFragmentSep — J: hranica identifikátora v báze (pod meno
	// `istio-ingressgateway-58ea54f7ea-2qm67` nesie fragment `2qm67`).
	identifierFragmentSep = "-"
	// rangeBoundsSep — E: oddeľovač okrajov intervalu v quantity tokene.
	rangeBoundsSep = byte('-')
)

var (
	// durationCompoundRe — E/F: compound duration `1m17s` / `1m17.965764s`
	// (aj v báze: litellm logy píšu `1m17.965764s`).
	durationCompoundRe = regexp.MustCompile(`(?i)\b(\d+)m(\d+)(?:\.(\d+))?s\b`)
	// wildcardIPv4Re — H: redukovaná presnosť IP `198.51.100.x` (3 oktety +
	// explicitný wildcard marker; holé 3-oktetové číslo sa týmto nepodloží).
	wildcardIPv4Re = regexp.MustCompile(`(?i)\b(\d{1,3}(?:\.\d{1,3}){2})\.x\b`)
	// ofTotalRe — G: kontext `10 of 71` (menovateľ = total, kandidát na
	// odvodený súčet).
	ofTotalRe = regexp.MustCompile(`(?i)\b\d+\s+of\s+(\d+)\b`)
	// healthCountsRe — G: bázový health pár `healthy=61 unhealthy=10`.
	healthCountsRe = regexp.MustCompile(`(?i)\bhealthy=(\d+)\s+unhealthy=(\d+)\b`)
	// httpStatusAssignRe — I: bázový HTTP-status assignment
	// (`exception_status="500"`, `status_code=500`, …). Kód sa overuje na
	// presne 3 číslice (RE2 nemá lookahead; dĺžku overuje volajúci).
	httpStatusAssignRe = regexp.MustCompile(`(?i)\b(?:exception_status|status_code|http_status|response_status)\s*[=:]\s*"?(\d+)"?`)
	// httpStatusLineRe — I: status-line tvary `HTTP 500` / `HTTP/1.1 500`.
	httpStatusLineRe = regexp.MustCompile(`(?i)\bhttp(?:/\d(?:\.\d)?)?\s+(\d+)\b`)
	// httpStatusAnchorRe — I: statement err kotva `HTTP 500` (anchorextract
	// errRe tvary uppercaseuje).
	httpStatusAnchorRe = regexp.MustCompile(`(?i)^http ?(\d+)$`)
)

// Grounding — výsledok deterministickej kontroly groundingu statementu.
type Grounding struct {
	// Evaluated — false = kontrola nemala čo overovať (prázdny statement alebo
	// statement bez čísel/entít) → vacuus PASS, žiadny flag.
	Evaluated bool
	// Ungrounded — nepodložené tokeny v poradí výskytu: najprv čísla
	// (numericTokens), potom entity ("typ:hodnota"). Prázdne = grounded.
	Ungrounded []string
	// BasisTruncated — true = aspoň jedna citovaná báza bola orezaný view
	// (Material.Truncated). Od review finding to NIE je fail-open: báza sa
	// dotiahne v plnom znení portom a grounding pokračuje (fail-closed).
	BasisTruncated bool
	// TruncatedBasisStatements — review finding: počet statementov, ktoré
	// vošli do truncation cesty (orezaný view → plné raw), bez ohľadu na to,
	// či sa tokeny recoverli. GroundStatement meria JEDEN statement → 0/1;
	// volajúci (cmd adaptér, S2) čísla sčíta a vystaví prometheus counter
	// (core žiadne metriky neemituje — D5).
	TruncatedBasisStatements int
	// Unverified — review finding: tokeny, ktorých NEPRÍTOMNOSŤ nemožno
	// dokázať, lebo aspoň jedna prispievajúca báza je DS-08 head-obálka
	// (uložené raw nie je originál; chýbajúca časť je nezvratne preč).
	// NIE sú to nepodložené tokeny: neprázdne Unverified = statement je
	// unverified (report flag unverified_claims nastaví cmd adaptér v S2),
	// žiadny flip. Prázdne = všetky chýbajúce tokeny sú skutočne nepodložené.
	Unverified []string
	// MissingBasis — A pravidlo: citované evidence_id, ktoré store nepozná.
	// Ich báza sa preskočí (fail-open); id sa reportuje pre observability
	// (existencia id je A4 unknown_evidence, fáza 3 — nie D13 flip).
	MissingBasis []string
}

// Grounded — true keď statement nemá nepodložené tokeny (vrátane vacuus PASS).
// review finding: Unverified tokeny sem NEPATRIA — ich neprítomnosť nie je
// dôkaz nepodloženosti, takže Grounded() nerozhoduje o flipe (ApplyStatement-
// Grounding) a unverified statement sa NEzhadzuje. Pozor na čítanie:
// Grounded()==true ∧ Unverified≠∅ znamená "nie je čo flagovať, ale ani nie je
// dokázané" — konzument (S2) musí čítať aj Unverified.
func (g Grounding) Grounded() bool { return len(g.Ungrounded) == 0 }

// Detail — čitateľný zoznam nepodložených tokenov pre verdict_reason/WARN
// (jediné miesto skladania formátu).
func (g Grounding) Detail() string { return strings.Join(g.Ungrounded, ", ") }

// GroundStatement — D13: overí čísla a entity statementu proti textu dôkazov
// evidenceIDs (Material.Raw ∪ SourceQuery, rovnaká báza ako citation gate).
//
// Zmluva:
//   - prázdny statement → Grounding{} (no-op, žiadny flag),
//   - statement bez čísel aj entít → Grounding{} (vacuus PASS — nie je čo
//     verifikovať),
//   - prázdne evidenceIDs (statement má čo overovať) → VŠETKY tokeny
//     nepodložené (nie je proti čomu groundovať),
//   - neexistujúce evidence_id → A pravidlo: id sa preskočí (fail-open,
//     MissingBasis); ak nezostane žiadna báza, tokeny sú nepodložené (nie je
//     proti čomu groundovať),
//   - orezaná báza (Truncated) → review finding: BasisTruncated + TruncatedBasisStatements
//     báza sa dotiahne v plnom znení portom GetGroundingRaw a grounding beží
//     ďalej (fail-closed); plné raw neexistuje (DS-08 obálka) → chýbajúce
//     tokeny sú Unverified (nie Ungrounded, žiadny flip),
//   - uložené raw je DS-08 obálka AJ BEZ view-orezania (Material.StorageTruncated
//     — jednoriadková obálka, review finding S3 OOFS-216-2) → tá istá unverified
//     klasifikácia: neprítomnosť tokenu v prefixe originálu nič nedokazuje,
//     takže sa NEflaguje (žiadny FP smer na neprokazateľnú neprítomnosť),
//   - store chyba (Get aj GetGroundingRaw) → error (volajúci grounding
//     NEaplikuje; never-empty F-402/F-303 kultúra, rovnaká ako pri Gate).
//
// Determinizmus: poradie tokenov = poradie výskytu; I/O = Get + GetGroundingRaw
// (druhý len pre orezané bázy).
func GroundStatement(ctx context.Context, statement string, evidenceIDs []string, store EvidenceStore) (Grounding, error) {
	targets := statementGroundingTargets(statement)
	if !targets.evaluated() {
		return Grounding{}, nil
	}
	g := Grounding{Evaluated: true}
	if len(evidenceIDs) == 0 || store == nil {
		g.Ungrounded = targets.ungrounded(statementBasisView{})
		return g, nil
	}
	bases, missing, err := fetchGroundingBases(ctx, store, evidenceIDs)
	if err != nil {
		return Grounding{}, err
	}
	if anyBasisTruncated(bases) {
		// review finding: orezaný view nie je dôkaz neprítomnosti — plné uložené raw
		// nahrádza výrez a grounding pokračuje (fail-closed). Počíta sa aj
		// keď sa všetky tokeny recoverli (metric = "statement šiel cez
		// truncation cestu", nie "statement zlyhal").
		g.BasisTruncated = true
		g.TruncatedBasisStatements = 1
		var extraMissing []string
		bases, extraMissing, err = expandTruncatedBases(ctx, store, bases)
		if err != nil {
			return Grounding{}, err
		}
		missing = append(missing, extraMissing...)
	}
	g.MissingBasis = missing
	g.Ungrounded, g.Unverified = targets.classify(
		newStatementBasisView(bases, len(targets.compounds.cadence) > 0),
		anyBasisStorageTruncated(bases),
	)
	return g, nil
}

// ApplyStatementGrounding — D13 flip: IBA PROVEN → UNRESOLVED (+ elimination
// reason). UNRESOLVED/ELIMINATED_ALL aj grounded statement sú no-op (vrátane
// nil-safe prázdneho reportu — RootCause zero-value status "" nie je PROVEN).
// Zrkadlí ApplyDowngrade: verdict_reason segment skladá adaptér (D5).
//
// review finding: UNVERIFIED statement (Grounding.Unverified≠∅) sa NIKDY
// neflipuje — chýbajúca časť originálu nie je dôkaz nepodloženosti. Signál
// ostáva v Grounding (core ho NEkonzumuje do reportu; cmd adaptér nastaví
// FinalReport.UnverifiedClaims v S2).
func ApplyStatementGrounding(report agentloop.FinalReport, g Grounding) (agentloop.FinalReport, bool) {
	if report.RootCause.Status != agentloop.StatusProven || g.Grounded() {
		return report, false
	}
	report.RootCause.EliminationReason = ReasonStatementNotGrounded
	// review finding (AK-4 + pravidlo 5): PROVEN → UNRESOLVED je downgrade —
	// cez jediný downgrade helper (status + confidence penalty). Verdict_reason
	// segment skladá adaptér (D5, prepend nad flip segmentom).
	agentloop.DowngradeRootCause(&report, agentloop.StatusUnresolved, "downgrade: D13 statement not grounded", "")
	return report, true
}

// statementTargets — overované tokeny statementu: čísla (tá istá lexikálna
// normalizácia ako claim numeric grounding) + entity kotvy + S1b/S3 kontextové
// množiny (cadence literály, oktetové skratky, S3 compound kontexty).
type statementTargets struct {
	nums      []numericToken
	anchors   []domain.Anchor
	compounds statementCompounds
}

// evaluated — false = prázdny statement/statement bez čísel aj entít (vacuus
// PASS).
func (t statementTargets) evaluated() bool { return len(t.nums) > 0 || len(t.anchors) > 0 }

// statementGroundingTargets — extrahuj overované tokeny statementu. Prázdny/
// whitespace statement → prázdne všetko (vacuus PASS).
func statementGroundingTargets(statement string) statementTargets {
	if strings.TrimSpace(statement) == "" {
		return statementTargets{}
	}
	nums := numericTokens(statement)
	return statementTargets{
		nums:      nums,
		anchors:   anchorextract.Anchors(statement),
		compounds: statementCompoundsFrom(statement, nums),
	}
}

// ungrounded — tokeny, ktoré báza nepodkladá; poradie: čísla, potom entity
// (deterministické). Bez ENVELOPE bázy (unverifiable=false) — používa sa pri
// prázdnej báze a v testoch; produkčná cesta ide cez classify.
func (t statementTargets) ungrounded(v statementBasisView) []string {
	ungrounded, _ := t.classify(v, false)
	return ungrounded
}

// classify — review finding: rozdeľ overované tokeny na NEPODLOŽENÉ
// (chýbajú v báze a žiadna báza nie je DS-08 obálka) a NEVERIFIKOVATEĽNÉ
// (chýbajú v báze, ale aspoň jedna prispievajúca báza je obálka — chýbajúca
// časť originálu je nezvratne preč, takže neprítomnosť tokenu nič nedokazuje).
// Token podložený hocijakou bázou (aj obálkou) je podložený: prítomnosť
// v prefixe obálky ⇒ prítomnosť v origináli. Poradie: čísla, potom entity.
func (t statementTargets) classify(v statementBasisView, unverifiable bool) (ungrounded, unverified []string) {
	for _, tok := range t.nums {
		if v.groundsNumber(tok, t.compounds) {
			continue
		}
		if unverifiable {
			unverified = append(unverified, tok.text)
			continue
		}
		ungrounded = append(ungrounded, tok.text)
	}
	for _, a := range t.anchors {
		if v.groundsAnchor(a) {
			continue
		}
		label := a.Type + groundingAnchorSep + a.Value
		if unverifiable {
			unverified = append(unverified, label)
			continue
		}
		ungrounded = append(ungrounded, label)
	}
	return ungrounded, unverified
}

// cadenceTokenTexts — D pravidlo: číselné literály statementu v cadence
// kontexte (cue every/interval/~ + časová jednotka). Množina textov sa
// porovnáva s numericToken.text, takže "15s" aj "15 seconds" dajú "15".
func cadenceTokenTexts(statement string) map[string]bool {
	var out map[string]bool
	for _, m := range cadenceCueRe.FindAllStringSubmatch(statement, -1) {
		if out == nil {
			out = make(map[string]bool)
		}
		out[m[1]] = true
	}
	return out
}

// octetShorthandTexts — C pravidlo: `.202` skratky posledného oktetu. Bodka
// nesmie byť súčasťou čísla (predchádzajúci znak) ani pokračovať číslicou či
// desatinným zlomkom (`.digit`) — inak ide o plnú IP/desatinné číslo, ktoré má
// vlastné pravidlá. Bodka za číslicami je interpunkcia (`.180, .202` / `.180.`),
// nie pokračovanie hodnoty.
func octetShorthandTexts(statement string) map[string]bool {
	var out map[string]bool
	for _, m := range octetShorthandRe.FindAllStringSubmatchIndex(statement, -1) {
		dot := m[0]
		if dot > 0 {
			prev := statement[dot-1]
			if (prev >= '0' && prev <= '9') || prev == '.' {
				continue
			}
		}
		if end := m[3]; end < len(statement) && isDecimalContinuation(statement, end) {
			continue
		}
		if out == nil {
			out = make(map[string]bool)
		}
		out[statement[m[2]:m[3]]] = true
	}
	return out
}

// isDecimalContinuation — true keď na pozícii i pokračuje číslo: číslica alebo
// bodka + číslica (`.180.5` je desatinné číslo, `.180.` je koniec vety).
func isDecimalContinuation(s string, i int) bool {
	if s[i] >= '0' && s[i] <= '9' {
		return true
	}
	return s[i] == '.' && i+1 < len(s) && s[i+1] >= '0' && s[i+1] <= '9'
}

// statementCompounds — S1b/S3 kontextové množiny statementu (statement-path
// only; claim cesta ich nevidí). Každá množina povoľuje podloženie LEN keď
// príslušný compound (celý interval, celý duration, celý prefix, celý
// identifikátor) existuje v báze — nikdy holé číslo ako substring.
type statementCompounds struct {
	// cadence — D pravidlo (S1b): texty čísel v cadence kontexte.
	cadence map[string]bool
	// octets — C pravidlo (S1b): `.202` skratky posledného oktetu.
	octets map[string]bool
	// ofTotals — G: menovatele fráz `X of N` (kandidáti na odvodený súčet).
	ofTotals map[string]bool
	// wildcard — H: prefixy z `198.51.100.x` (redukovaná presnosť IP).
	wildcard map[string]bool
	// durations — F: druhá zložka compound duration (`17` / `17.8`) →
	// rozložené duration statementu (minúty/sekundy/zlomok).
	durations map[string][]durationParts
	// fragments — J: numerický fragment → identifikátory statementu, ktoré ho
	// nesú (`67` → `2qm67`).
	fragments map[string][]string
	// fragmentOnly — J: fragment sa v statemente vyskytuje VÝHRADNE vnútri
	// kvalifikovaných identifikátorov (inak by mohol byť aj holé číslo a
	// fragmentové pravidlo by ho nesmelo podložiť).
	fragmentOnly map[string]bool
}

// durationParts — F: rozložený compound duration `NmSS[.fff]s` (S3).
type durationParts struct{ minutes, seconds, frac string }

// statementCompoundsFrom — postav S3 kontextové množiny statementu. Pure,
// deterministické; nums = už extrahované číselné tokeny statementu (kvôli
// počítaniu výskytov fragmentov, viď identifierFragments).
func statementCompoundsFrom(statement string, nums []numericToken) statementCompounds {
	fragments, fragmentOnly := identifierFragments(statement, nums)
	return statementCompounds{
		cadence:      cadenceTokenTexts(statement),
		octets:       octetShorthandTexts(statement),
		ofTotals:     ofTotalTexts(statement),
		wildcard:     wildcardPrefixTexts(statement),
		durations:    statementDurations(statement),
		fragments:    fragments,
		fragmentOnly: fragmentOnly,
	}
}

// ofTotalTexts — G: texty menovateľov fráz `X of N` (window-meta frázy s
// rows/entries/results sú maskované už v numericTokens, takže ich tokeny
// neexistujú a tu nemajú efekt).
func ofTotalTexts(statement string) map[string]bool {
	var out map[string]bool
	for _, m := range ofTotalRe.FindAllStringSubmatch(statement, -1) {
		if out == nil {
			out = make(map[string]bool)
		}
		out[m[1]] = true
	}
	return out
}

// wildcardPrefixTexts — H: 3-oktetové prefixy s explicitným `.x` wildcardom.
// Holé 3-oktetové číslo (bez `.x`) sa sem nedostane, takže redukovaná
// presnosť sa nepodloží len preto, že statement obsahuje podobný prefix.
func wildcardPrefixTexts(statement string) map[string]bool {
	var out map[string]bool
	for _, m := range wildcardIPv4Re.FindAllStringSubmatch(statement, -1) {
		if out == nil {
			out = make(map[string]bool)
		}
		out[m[1]] = true
	}
	return out
}

// statementDurations — F: compound duration statementu podľa TOKEN textu
// druhej zložky (`1m17s` → `17`, `1m17.8s` → `17.8`), aby sa pravidlo dalo
// vyhodnotiť pri groundsNumber bez znalosti pozície tokenu.
func statementDurations(statement string) map[string][]durationParts {
	var out map[string][]durationParts
	for _, m := range durationCompoundRe.FindAllStringSubmatch(statement, -1) {
		d := durationParts{minutes: m[1], seconds: m[2], frac: m[3]}
		key := durationTokenText(d)
		if out == nil {
			out = make(map[string][]durationParts)
		}
		out[key] = append(out[key], d)
	}
	return out
}

// durationTokenText — F: text, ktorý numericTokens vyrobí pre druhú zložku
// duration (`17` bez zlomku, `17.8` so zlomkom).
func durationTokenText(d durationParts) string {
	if d.frac == "" {
		return d.seconds
	}
	return d.seconds + "." + d.frac
}

// statementIdentifiers — J: kvalifikované identifikátory statementu — tokeny
// host-lexiky (`[A-Za-z0-9_.-]+`), ktoré ZAČÍNAJÚ číslicou a obsahujú aspoň
// jedno písmeno. Presne tá trieda, ktorú blankIdentifierToken NEmaskuje
// (písmeno pred prvou číslicou chýba), takže jej číslice prepadnú do
// quantity univerza ako fragmenty (`2qm67` → `2`, `67`).
func statementIdentifiers(statement string) []string {
	var out []string
	for _, tok := range numericHostTokenRe.FindAllString(statement, -1) {
		if !identifierFragmentCandidate(tok) {
			continue
		}
		out = append(out, tok)
	}
	return out
}

// identifierFragmentCandidate — J: token začína číslicou a nesie písmeno
// (identifikátor s numerickým fragmentom, nie holé číslo ani IP).
func identifierFragmentCandidate(tok string) bool {
	if tok == "" || tok[0] < '0' || tok[0] > '9' {
		return false
	}
	for i := 0; i < len(tok); i++ {
		c := tok[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			return true
		}
	}
	return false
}

// identifierFragments — J: numerické fragmenty kvalifikovaných identifikátorov
// statementu a množina fragmentov, ktoré sa v statemente vyskytujú VÝHRADNE
// vnútri takých identifikátorov. Počítanie výskytov chráni pred podložením
// holého čísla: ak sa ten istý text v statemente použil aj samostatne
// (`6` z `6p8wq` aj `6 failures`), fragmentové pravidlo sa NEuplatní.
func identifierFragments(statement string, nums []numericToken) (fragments map[string][]string, fragmentOnly map[string]bool) {
	total := make(map[string]int)
	for _, tok := range nums {
		if tok.kind == 'n' {
			total[tok.text]++
		}
	}
	inside := make(map[string]int)
	for _, id := range statementIdentifiers(statement) {
		for _, frag := range numericTokens(id) {
			if frag.kind != 'n' {
				continue
			}
			inside[frag.text]++
			if fragments == nil {
				fragments = make(map[string][]string)
			}
			fragments[frag.text] = append(fragments[frag.text], id)
		}
	}
	for text, count := range inside {
		if fragmentOnly == nil {
			fragmentOnly = make(map[string]bool)
		}
		fragmentOnly[text] = count == total[text]
	}
	return fragments, fragmentOnly
}

// statementBasisView — báza groundingu zložená z citovaných dôkazov: presné
// kotvy (vrátane C aliasov host z `host:port`), bodkované hodnoty pre B
// containment, posledné oktety IP (C skratky), porty ako čísla (C), číselné
// univerzum claim cesty (nezmenené pravidlá) a S3 odvodené množiny (derived
// health total, duration páry, IP prefixy, identifikátory, HTTP statusy).
type statementBasisView struct {
	exact    map[string]bool
	dotted   map[string][]string
	octets   map[string]bool
	numbers  map[string]bool
	deltas   map[int64]bool
	universe numericUniverse
	// derivedTotals — G: súčty bázových health párov `healthy=H unhealthy=U`.
	derivedTotals map[string]bool
	// durations — F: bázové duration podľa `minúty|sekundy` → zlomky.
	durations map[string][]string
	// wildcardPrefixes — H: 3-oktetové prefixy plných IPv4 bázy.
	wildcardPrefixes map[string]bool
	// identifiers — J: host-tokeny bázy (celé pod mená; fragment sa podloží
	// na hranici `-`, ekvivalent B pravidla pri bodke).
	identifiers map[string]bool
	// httpStatus — I: HTTP status kódy, ktoré báza nesie ako assignment/status
	// line (nikdy holé číslo — port `:5003` nie je status).
	httpStatus map[string]bool
}

// newStatementBasisView — postav bázu z citovaných dôkazov. Anchor zložka je
// gateAnchors(Raw) ∪ gateAnchors(SourceIdentity(tool, query)) — ROVNAKÁ
// kompozícia ako claim entitný subset (claimAnchorsSubset), aby statement
// grounding nemal vlastnú (divergujúcu) lexikálnu politiku bázy. Delta množina
// (D) sa počíta len keď statement má cadence kandidáta (lazy — žiadna práca
// navyše pre statementy bez kadencií); S3 odvodené množiny sa počítajú vždy
// (sú to jednoduché skeny textu bázy, ktoré grounding aj tak prechádza).
func newStatementBasisView(bases []cited, withDeltas bool) statementBasisView {
	v := statementBasisView{
		exact:            make(map[string]bool),
		dotted:           make(map[string][]string),
		octets:           make(map[string]bool),
		numbers:          make(map[string]bool),
		universe:         newNumericUniverse(bases),
		derivedTotals:    make(map[string]bool),
		durations:        make(map[string][]string),
		wildcardPrefixes: make(map[string]bool),
		identifiers:      make(map[string]bool),
		httpStatus:       make(map[string]bool),
	}
	for _, c := range bases {
		for _, a := range gateAnchors(string(c.raw)) {
			v.addAnchor(a)
		}
		for _, a := range gateAnchors(SourceIdentity(c.tool, c.query)) {
			v.addAnchor(a)
		}
		v.addBasisDerivations(string(c.raw) + "\n" + c.query)
	}
	if withDeltas {
		v.deltas = cadenceDeltas(v.universe.instants)
	}
	return v
}

// addBasisDerivations — S3: doplň odvodené množiny z JEDNÉHO bázového textu
// (raw ∪ query — rovnaká kompozícia ako numericUniverse). Každá množina je
// viazaná na explicitný compound tvar bázy, takže pravidlá nesiahajú na holé
// čísla.
func (v statementBasisView) addBasisDerivations(text string) {
	for _, m := range healthCountsRe.FindAllStringSubmatch(text, -1) {
		healthy, okHealthy := strconv.Atoi(m[1])
		unhealthy, okUnhealthy := strconv.Atoi(m[2])
		if okHealthy == nil && okUnhealthy == nil {
			v.derivedTotals[strconv.Itoa(healthy+unhealthy)] = true
		}
	}
	for _, m := range durationCompoundRe.FindAllStringSubmatch(text, -1) {
		key := m[1] + "|" + m[2]
		v.durations[key] = append(v.durations[key], m[3])
	}
	for _, ip := range numericIPRe.FindAllString(text, -1) {
		if i := strings.LastIndexByte(ip, '.'); i > 0 {
			v.wildcardPrefixes[ip[:i]] = true
		}
	}
	for _, m := range httpStatusAssignRe.FindAllStringSubmatch(text, -1) {
		v.addHTTPStatus(m[1])
	}
	for _, m := range httpStatusLineRe.FindAllStringSubmatch(text, -1) {
		v.addHTTPStatus(m[1])
	}
	for _, id := range numericHostTokenRe.FindAllString(text, -1) {
		v.identifiers[id] = true
	}
}

// addHTTPStatus — I: zaeviduj HTTP status kód len ak má presne 3 číslice
// (port `5003` ani dlhší číselný run sa statusom nestane).
func (v statementBasisView) addHTTPStatus(code string) {
	if len(code) != httpStatusCodeDigits {
		return
	}
	v.httpStatus[code] = true
}

// addAnchor — zaeviduj bázovú kotvu vrátane C rozkladu endpointu. Hodnota
// `host:port` (IPRe) sa rozdelí: host sa stane presným aliasom kotvy (statement
// môže uviesť holý host) a port číselným tokenom bázy. Oktetová množina nesie
// posledný oktet plnej IP (C skratky typu `.202`).
func (v statementBasisView) addAnchor(a domain.Anchor) {
	v.exact[anchorKey(a)] = true
	if a.Type != anchorTypeIP {
		if strings.Contains(a.Value, ".") {
			v.dotted[a.Type] = append(v.dotted[a.Type], a.Value)
		}
		// B2 (review finding): komponenty hodnoty (k8s `ns/name` → ns+name
		// `host:port` → host+port) sa evidujú ako presné aliasy TEHO ISTÉHO
		// typu — statement, ktorý menuje holé meno objektu/host, je podložený.
		// Aditívne: pôvodný kľúč ostáva, žiadny sa neodoberá.
		if b2DecomposableType(a.Type) {
			for _, component := range decomposeAnchorValue(a.Value) {
				v.exact[anchorKey(domain.Anchor{Type: a.Type, Value: component})] = true
			}
		}
		return
	}
	host, port, hasPort := splitEndpoint(a.Value)
	if hasPort {
		v.exact[anchorKey(domain.Anchor{Type: anchorTypeIP, Value: host})] = true
		v.numbers[port] = true
	}
	if octet, ok := ipv4LastOctet(host); ok {
		v.octets[octet] = true
	}
}

// groundsAnchor — B/C pravidlá pre jednu statement kotvu: presná zhoda (vrátane
// C host aliasu) → podložená; S3 err kotva `HTTP <code>` → podložená
// len HTTP-status assignmentom bázy s tým istým kódom; IP rodina iné nepozná
// (NIKDY substring — ani po C, spec MUST NOT); inak dot-boundary containment
// v rámci toho istého typu.
func (v statementBasisView) groundsAnchor(a domain.Anchor) bool {
	if v.exact[anchorKey(a)] {
		return true
	}
	if a.Type == anchorTypeErr {
		if code, ok := httpStatusAnchorCode(a.Value); ok && v.httpStatus[code] {
			return true
		}
	}
	// B2 (review finding): identitný komponent statement kotvy pre NE-IP
	// rodiny — k8s `ns/name` je podložený holým menom objektu bázy (rovnaké
	// pravidlo ako claim entitný subset). IP rodina zostáva presná: port je
	// súčasť endpointu a vymyslený port musí ostať flagovaný (TP prípad
	// „fabricated port" v statement_grounding_test.go — ground truth, nie
	// bug); holý host ↔ host:port už dnes rieši C alias v addAnchor.
	if a.Type != anchorTypeIP && b2DecomposableType(a.Type) {
		if identity, ok := anchorIdentityComponent(a.Value); ok &&
			v.exact[anchorKey(domain.Anchor{Type: a.Type, Value: identity})] {
			return true
		}
	}
	if a.Type == anchorTypeIP || !strings.Contains(a.Value, ".") {
		return false
	}
	suffix := "." + a.Value
	for _, base := range v.dotted[a.Type] {
		if strings.HasSuffix(base, suffix) {
			return true
		}
	}
	return false
}

// httpStatusAnchorCode — I: kód z err kotvy `HTTP 500` / `HTTP500` (kotva nesie
// uppercase hodnotu z anchorextract.errRe); iný err tvar (ENOTFOUND, x509, …)
// sa týmto pravidlom nepodkladá (false).
func httpStatusAnchorCode(value string) (string, bool) {
	m := httpStatusAnchorRe.FindStringSubmatch(value)
	if m == nil || len(m[1]) != httpStatusCodeDigits {
		return "", false
	}
	return m[1], true
}

// groundsNumber — číslo je podložené, ak ho univerzum obsahuje (existujúce
// pravidlá claim cesty — PRVÉ, takže verbatim hodnoty sa nesprísňujú), alebo
// ide o C port/oktetový komponent bázy, alebo o D cadence s reálnym delta,
// alebo o niektorý S3 compound tvar (interval, duration, odvodený total, IP
// prefix, fragment identifikátora).
func (v statementBasisView) groundsNumber(tok numericToken, c statementCompounds) bool {
	if v.universe.contains(tok) {
		return true
	}
	if tok.kind != 'n' {
		return false
	}
	if v.numbers[tok.text] {
		return true
	}
	if c.octets[tok.text] && v.octets[tok.text] {
		return true
	}
	if c.cadence[tok.text] && v.cadenceGrounded(tok.text) {
		return true
	}
	return v.compoundGrounded(tok.text, c)
}

// compoundGrounded — S3 compound pravidlá, aditívne za univerzom
// každé podloží token LEN keď báza nesie príslušný compound tvar (oba okraje
// intervalu, duration s rovnakými minútami/sekundami, health pár dávajúci total,
// plnú IP s tým istým prefixom, celý identifikátor s fragmentom).
func (v statementBasisView) compoundGrounded(text string, c statementCompounds) bool {
	if v.rangeGrounded(text) {
		return true
	}
	if v.durationGrounded(text, c.durations) {
		return true
	}
	if c.ofTotals[text] && v.derivedTotals[text] {
		return true
	}
	if c.wildcard[text] && v.wildcardPrefixes[text] {
		return true
	}
	return c.fragmentOnly[text] && v.identifiersGround(c.fragments[text])
}

// rangeGrounded — E: interval `X-Y` je podložený len ak OBA okraje sú
// samostatné quantity tokeny bázy. `37-41` pri báze 37/39 ostáva nepodložený
// (41 v báze nie je); číslo 37 ukryté v `1937` tokenom `37` nie je.
func (v statementBasisView) rangeGrounded(text string) bool {
	lo, hi, ok := rangeBounds(text)
	if !ok {
		return false
	}
	return v.universe.contains(numericToken{kind: 'n', text: lo}) &&
		v.universe.contains(numericToken{kind: 'n', text: hi})
}

// rangeBounds — E: rozlož intervalový token na okraje; iný tvar (dátum,
// desatinné číslo, viac oddeľovačov) vracia false.
func rangeBounds(text string) (lo, hi string, ok bool) {
	i := strings.IndexByte(text, rangeBoundsSep)
	if i <= 0 || i == len(text)-1 || strings.IndexByte(text[i+1:], rangeBoundsSep) >= 0 {
		return "", "", false
	}
	lo, hi = text[:i], text[i+1:]
	if !allDigits(lo) || !allDigits(hi) {
		return "", "", false
	}
	return lo, hi, true
}

// allDigits — true pre neprázdny reťazec zložený výhradne z číslic.
func allDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// durationGrounded — F: druhá zložka compound duration statementu je
// podložená, ak báza nesie duration s ROVNAKÝMI minútami a sekundami a so
// zlomkom kompatibilným fraction-prefix pravidlom (statement bez zlomku =
// redukovaná presnosť; statement zlomok musí byť prefixom bázy — rovnaká
// konvencia ako timeTokenMatches v normalize.go).
func (v statementBasisView) durationGrounded(text string, durations map[string][]durationParts) bool {
	for _, d := range durations[text] {
		for _, baseFrac := range v.durations[d.minutes+"|"+d.seconds] {
			if d.frac == "" || strings.HasPrefix(baseFrac, d.frac) {
				return true
			}
		}
	}
	return false
}

// identifiersGround — J: fragment je podložený len keď VŠETKY identifikátory,
// ktoré ho v statemente nesú, sú v báze (konzervatívny smer: neistý
// identifikátor fragment nepodloží).
func (v statementBasisView) identifiersGround(ids []string) bool {
	if len(ids) == 0 {
		return false
	}
	for _, id := range ids {
		if !v.identifierGrounds(id) {
			return false
		}
	}
	return true
}

// identifierGrounds — J: identifikátor statementu je v báze presne alebo ako
// suffix na hranici `-` (pod meno `istio-ingressgateway-58ea54f7ea-2qm67`
// podloží statement token `2qm67`) — hranicové containment, nie substring.
func (v statementBasisView) identifierGrounds(id string) bool {
	if v.identifiers[id] {
		return true
	}
	suffix := identifierFragmentSep + id
	for base := range v.identifiers {
		if strings.HasSuffix(base, suffix) {
			return true
		}
	}
	return false
}

// cadenceGrounded — D pravidlo: existuje párový delta timestampov bázy rovný
// hodnote čísla (± numericInstantTolerance — tá istá konvencia ako porovnanie
// instantov v normalize.go).
func (v statementBasisView) cadenceGrounded(text string) bool {
	value, err := strconv.ParseFloat(text, 64)
	if err != nil {
		return false
	}
	want := int64(value)
	tolerance := int64(numericInstantTolerance / time.Second)
	for delta := want - tolerance; delta <= want+tolerance; delta++ {
		if v.deltas[delta] {
			return true
		}
	}
	return false
}

// splitEndpoint — C pravidlo: `host:port` → (host, port, true). Port musí byť
// číselný; hodnota bez dvojbodky alebo s nečíselným suffixom sa nerozdeľuje.
func splitEndpoint(value string) (host, port string, ok bool) {
	i := strings.LastIndexByte(value, ':')
	if i <= 0 || i == len(value)-1 {
		return value, "", false
	}
	host, port = value[:i], value[i+1:]
	for j := 0; j < len(port); j++ {
		if port[j] < '0' || port[j] > '9' {
			return value, "", false
		}
	}
	return host, port, true
}

// ipv4LastOctet — posledný oktet IPv4 adresy (C skratky). Ne-IPv4 vstup
// (hostname, IPv6) vracia false — žiadne oktetové podloženie.
func ipv4LastOctet(value string) (string, bool) {
	ip := net.ParseIP(value)
	if ip == nil || ip.To4() == nil {
		return "", false
	}
	return value[strings.LastIndexByte(value, '.')+1:], true
}

// cadenceDeltas — D pravidlo: množina párových delta (v sekundách) medzi
// okamihmi báz. Okamihy sa zoradia, deduplikujú na sekundové buckety (tolerancia
// ±2 s robí subsekundovú presnosť irelevantnou) a páry sa berú do
// cadenceMaxDeltaSeconds; nad cadenceMaxBuckets unikátnych sekúnd sa používa
// prvých N (deterministické, dokumentované — báza je orezaný view).
func cadenceDeltas(instants []instantEntry) map[int64]bool {
	if len(instants) < 2 {
		return nil
	}
	sorted := make([]instantEntry, len(instants))
	copy(sorted, instants)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].at.Before(sorted[j].at) })
	seconds := make([]int64, 0, len(sorted))
	for _, e := range sorted {
		s := e.at.Unix()
		if len(seconds) > 0 && seconds[len(seconds)-1] == s {
			continue
		}
		seconds = append(seconds, s)
		if len(seconds) == cadenceMaxBuckets {
			break
		}
	}
	if len(seconds) < 2 {
		return nil
	}
	out := make(map[int64]bool)
	for i := 0; i < len(seconds); i++ {
		for j := i + 1; j < len(seconds); j++ {
			delta := seconds[j] - seconds[i]
			if delta > cadenceMaxDeltaSeconds {
				break
			}
			out[delta] = true
		}
	}
	return out
}

// fetchGroundingBases — A pravidlo: načíta Material každého citovaného
// evidence_id; NEEXISTUJÚCE id sa preskočí (fail-open — jeho báza neprispieva,
// ale statement sa kvôli nemu NEflaguje) a vráti sa v missing pre
// observability. Store chyba → chyba (grounding sa nesmie aplikovať naslepo).
// Claim cesta má vlastnú striktnú verziu (fetchCitedEvidence — existencia id
// je tam F-403 kontrakt); táto funkcia ju NEmení.
//
// review finding S3 (OOFS-216-2): báza si nesie AJ Material.StorageTruncated
// — storage-orezanie je vlastnosť ULOŽENÉHO raw, nie view, takže sa musí
// propagovať bez ohľadu na to, či view bol orezaný (jednoriadková DS-08 obálka
// má Truncated=false a napriek tomu je neprítomnosť tokenu nedokázateľná).
func fetchGroundingBases(ctx context.Context, store EvidenceStore, ids []string) (bases []cited, missing []string, err error) {
	for _, eid := range ids {
		mat, found, gErr := store.Get(ctx, eid)
		if gErr != nil {
			return nil, nil, fmt.Errorf("citation: evidence store unavailable: %w", gErr)
		}
		if !found {
			missing = append(missing, eid)
			continue
		}
		bases = append(bases, cited{
			id:               eid,
			raw:              mat.Raw,
			query:            mat.SourceQuery,
			tool:             mat.SourceTool,
			truncated:        mat.Truncated,
			storageTruncated: mat.StorageTruncated,
		})
	}
	return bases, missing, nil
}

// anyBasisTruncated — true keď aspoň jedna citovaná báza je orezaný view:
// chýbajúci token môže byť práve vo vynechanej časti (requirement precedent; od
// review finding to spúšťa fail-closed expanziu, nie fail-open skip).
func anyBasisTruncated(bases []cited) bool {
	for _, c := range bases {
		if c.truncated {
			return true
		}
	}
	return false
}

// expandTruncatedBases — review finding: nahraď každú VIEW-orezanú bázu
// PLNÝM uloženým raw_resultom z portu (GetGroundingRaw). Zdrojová identita
// dôkazu (query/tool) sa NEMENÍ — je to identita, nie obsah; po substitúcii
// je báza kompletná (truncated=false), takže grounding smie chýbajúci token
// vyhlásiť za nepodložený.
//
// Hrany:
//   - uložené raw je DS-08 head-obálka (storageTruncated=true) → báza ostáva
//     obálka (najlepšie dostupné znenie) a nesie storageTruncated=true —
//     chýbajúce tokeny sa potom klasifikujú ako unverified, nie nepodložené,
//   - plné raw pre id neexistuje (found=false) → A pravidlo: id sa presunie
//     do missing (fail-open, rovnaká semantika ako fetchGroundingBases),
//   - store chyba → chyba (grounding sa nesmie aplikovať naslepo; rovnaká
//     hrana ako Get — never-empty F-402/F-303).
//
// EnvelopeText: view Get bol postavený nad DEKÓDOVANÝM textom jsonb obálky
// (BuildMaterial), takže aj plná báza musí byť dekódovaná — inak by sa
// porovnávala iná lexikálna podoba než view (escapovaný JSON).
func expandTruncatedBases(ctx context.Context, store EvidenceStore, bases []cited) (out []cited, missing []string, err error) {
	out = make([]cited, 0, len(bases))
	for _, b := range bases {
		if !b.truncated {
			out = append(out, b)
			continue
		}
		raw, storageTruncated, found, gErr := store.GetGroundingRaw(ctx, b.id)
		if gErr != nil {
			return nil, nil, fmt.Errorf("citation: evidence store unavailable: %w", gErr)
		}
		if !found {
			missing = append(missing, b.id)
			continue
		}
		b.raw = []byte(textutil.EnvelopeText(string(raw)))
		// review finding S3: príznak sa NIKDY neznižuje — Material
		// (build čas) aj port (GetGroundingRaw) hovoria o TOM ISTOM uloženom
		// raw; ak sa rozídu, platí konzervatívny smer (obálka = nedokázateľná
		// neprítomnosť ⇒ unverified, žiadny flip).
		b.storageTruncated = storageTruncated || b.storageTruncated
		b.truncated = false
		out = append(out, b)
	}
	return out, missing, nil
}

// anyBasisStorageTruncated — true keď aspoň jedna prispievajúca báza je DS-08
// head-obálka: neprítomnosť tokenu v takej báze nedokazuje neprítomnosť
// v origináli (review finding unverified cesta).
func anyBasisStorageTruncated(bases []cited) bool {
	for _, c := range bases {
		if c.storageTruncated {
			return true
		}
	}
	return false
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
