// Package citation — deterministická citation gate (requirement
// F-403, §2.5:343).
//
// Gate je ČISTÝ deterministický kód (NIE LLM, F-403): validuje, či každý claim
// v reporte (agentloop.FinalReport.Claims) má platnú citáciu v Evidence Store.
// Posledný článok reťaze po verifieri (requirement) a report kontexte (requirement).
//
// Platná citácia = tri nezávislé zložky (requirement, F-403)
//  1. EXISTENCIA: každé evidence_id claimu existuje v Evidence Store.
//  2. QUOTED SNIPPETS: aspoň jeden quoted_evidence snippet (3-8 tokenov,
//     doslovný citát) matchuje aspoň jednu použiteľnú citovanú evidenciu —
//     oknové normalizované token-ratio >= prah (default 0.95,
//     GNOT_CITATION_THRESHOLD); prázdne quoted_evidence = neoveriteľný claim.
//  3. ENTITNÝ SUBSET: entity z claim textu (IP/host/error/svc/k8s) musia byť
//     ⊆ zjednotenie entít použiteľných citovaných dôkazov a ich zdrojových
//     identít (evidence query — F-311, requirement; anchorextract
//     deterministické).
//
// Báza s prázdnym/pod-minimálnym obsahom (head view) sa z krokov 2/3 vylúči
// (N-3: nemá zmysel porovnávať claim s prázdnym reťazcom) — claim
// bez použiteľnej bázy FAILuje s no_usable_evidence. Výnimka
// requirement): CITOVATEĽNÁ prázdna obálka (IsCitableEmpty — nesie text absence
// napr. "0 entries for …") zostáva použiteľnou bázou krokov 2/3; vylúčená je
// len syntakticky prázdna obálka bez porovnávacieho textu (usableCited).
//
// Dôsledok: claim bez platnej citácie je automaticky
// preklasifikovaný z ROOT CAUSE na HYPOTHESIS (ApplyDowngrade): odstráni sa z
// claims[], pridá do hypotheses[] ako UNRESOLVED (elimination_reason = dôvod
// zlyhania); ak zlyhal aspoň jeden claim a root_cause bol PROVEN, klesne na
// UNRESOLVED.
//
// Layering (§4.5): core balík. Nepozná store — Evidence Store pristupuje
// cez injektovaný port citation.EvidenceStore (konkrétny adaptér žije v cmd,
// D5). Žiadne vedľajšie účinky okrem volania store portu; chyby ako hodnoty.
package citation

import (
	"context"
	"fmt"
	"math"
	"os"
	"regexp"
	"strconv"
	"strings"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/anchorextract"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
)

// DefaultThreshold — defaultný prah podobnosti QUOTED SNIPPET-u 0.95 (issue
// requirement). Doslovnosť zostáva tvrdá požiadavka, len na správnom
// mieste: porovnáva sa krátky quoted_evidence snippet (3-8 tokenov), NIE celý
// analytický claim text (ten je parafráza — CR-11/N-1: 0/287 claimov prešlo
// pri starom prahu 0.85 nad claim textom).
const DefaultThreshold = 0.95

// EnvThreshold — meno env premennej pre prah (konfigurovateľný, F-403).
const EnvThreshold = "GNOT_CITATION_THRESHOLD"

// minUsableEvidenceTokens — minimálny počet normalizovaných tokenov head view
// bázy, aby bola použiteľná pre kroky 2/3 (requirement, N-3
// 931/1865 báz prázdnych — prázdna/pod-minimálna báza sa vylúči a claim bez
// použiteľnej bázy FAILuje s no_usable_evidence).
const minUsableEvidenceTokens = 3

// Dôvody FAIL verdiktu (deterministické menovky; text v elimination_reason je
// čitateľnejší, táto menovka je strojová identita).
const (
	// ReasonEvidenceNotFound — aspoň jedno evidence_id claimu neexistuje.
	ReasonEvidenceNotFound = "evidence_not_found"
	// ReasonNoUsableEvidence — žiadna citovaná evidence nemá použiteľný obsah
	// (head view prázdny alebo pod minUsableEvidenceTokens); odlíšené od
	// excerpt_mismatch, aby bol downgrade forenzne čitateľný (N-3).
	ReasonNoUsableEvidence = "no_usable_evidence"
	// ReasonExcerptMismatch — quoted_evidence snippet neprejde prahom VOČI
	// použiteľnej báze (alebo claim nemá žiadne quoted_evidence — strict:
	// chýbajúce citáty = neoveriteľný claim, requirement).
	ReasonExcerptMismatch = "excerpt_mismatch"
	// ReasonEntityMismatch — entity claim textu nie sú ⊆ entity použiteľných
	// citovaných dôkazov (deterministické, LLM ich neparafrázuje — F-403 (c)).
	ReasonEntityMismatch = "entity_mismatch"
	// ReasonNumberMismatch — S-5 (requirement, defekt H4): číselný token
	// claimu (timestamp/count/rate) sa nenachádza v citovanej evidence. Nový
	// posledný krok gate — anti-halucinačná diera: claim s vymysleným časom či
	// počtom nesmie prejsť (fb3130fb#8: 18:35:24.353Z mimo cited evidence).
	ReasonNumberMismatch = "number_mismatch"
	// ReasonToolErrorBacking — E15 (item 15): citovaný záznam je
	// tool_error obálka (zlyhaný tool call, E14) a povrch je eliminated_by —
	// zlyhanie nástroja nesmie byť PROTIDÔKAZOM („error = absence"). Vzťahuje
	// sa VÝHRADNE na eliminated_by; na claim/root_cause/surviving povrchu je
	// zlyhanie citovateľné tvrdenie (AK-1), preto tam tento dôvod nevzniká.
	ReasonToolErrorBacking = "tool_error_backing"
	// ReasonAbsenceBacking — #204 rezíduum 1b: citovaný záznam je CITOVATEĽNÁ
	// prázdna obálka (IsCitableEmpty — tool zbehol, nič nevrátil, requirement) a
	// povrch je eliminated_by — neprítomnosť dôkazu nie je protidôkaz.
	// Vzťahuje sa VÝHRADNE na eliminated_by: na claim/root_cause/surviving
	// povrchu je tá istá obálka legitímne citovateľné tvrdenie o absencii.
	ReasonAbsenceBacking = "absence_backing"
)

// S-D near-miss repair band — konštanty eligibility pre
// re-quote/re-map repair pass. Repair je povolený IBA pre excerpt_mismatch
// s ratiom v near-miss bande; všetko ostatné (vrátane halucinačného pásma)
// zostáva FAIL bez repairu (AK-1 „cap na podozrenie").
const (
	// RepairHallucinationFloor — horná hranica halucinačného pásma: claim
	// s ratiom < 0.3 nemá s citovaným dôkazom takmer nič spoločné (typ
	// 09ec8ee2#3) — repair by bol hádanie, nie oprava citácie. Explicitná
	// podlaha drží anti-halucinačnú kultúru (L252 pin, GS-112, GS-147) aj
	// keby sa near-miss band v budúcnosti posunul.
	RepairHallucinationFloor = 0.3
	// RepairNearMissFloor — spodná hranica near-miss bandu: excerpt sa už
	// takmer zhoduje (parafráza/1-2 tokeny), takže oprava citácie je
	// zmysluplná bez zmeny obsahu claimu (AK-1).
	RepairNearMissFloor = 0.8
)

// RepairEligible — S-D (AK-1): smie dostať repair pass claim
// s verdiktom excerpt_mismatch a ratiom v near-miss bande
// [RepairNearMissFloor, threshold)? Horná hranica je prah gate: claim na
// prahu a vyššie už PASSuje, takže pásmo je prirodzene otvorené smerom
// nahor (default threshold 0.95 → [0.8, 0.95)). Halucinačné pásmo
// (< RepairHallucinationFloor) je vylúčené explicitne — „cap na podozrenie".
//
// review finding: repairovateľný je AJ number_mismatch — model si pomýlil
// číslo („findings=4" vs dôkaz „findings=3"), nie vymyslel fakt; to je
// najopraviteľnejšia trieda. Near-miss pásmo sa naň NEaplikuje: krok 4 gate
// beží až PO quoted kroku, takže number_mismatch verdikt má vždy
// Ratio >= threshold (band [0.8, threshold) by bol mŕtvy kód). Platí iba
// anti-halucinačná podlaha (rovnaká ako pre excerpt) + sanity Number — bez
// chýbajúceho číselného tokenu by hint nemal čo povedať.
//
// Pure funkcia (žiadny I/O) — eligibility rozhoduje gate-adjacent kód, NIE
// agentloop (D5: agentloop neimportuje citation); cmd adaptér ju volá pri
// stavbe structured hintu.
func RepairEligible(v Verdict, threshold float64) bool {
	if v.Pass {
		return false
	}
	if v.Ratio < RepairHallucinationFloor {
		return false // anti-halucinačná podlaha — nikdy repairovateľné
	}
	switch v.Reason {
	case ReasonExcerptMismatch:
		return v.Ratio >= RepairNearMissFloor && v.Ratio < threshold
	case ReasonNumberMismatch:
		return v.Number != ""
	default:
		return false
	}
}

// EntityMismatchRepairEligible — S-6(a) (requirement): smie dostať S-D
// repair turn claim s verdiktom entity_mismatch, ktorý je ABSENCE claimom s
// práve jednou chýbajúcou kotvou (target) a scope kotvami pokrytými jednou
// bázou. Je to rovnaká deterministická podmienka, akú vyhodnocuje
// absenceOverride (cue + exactly-one-missing + neprázdny scope + scope
// covered by base); ak override prešiel, claim by PASSol — repair je pre
// prípady, keď override odmietol (napr. orezaná báza: claim je legitímny, ale
// agent musí re-quote/re-map na kompletný dôkaz). Pure funkcia (žiadne I/O,
// D5: rozhoduje cmd adaptér).
//
// Na rozdiel od absenceOverride sa tu NEPožaduje kompletná (netruncovaná)
// báza: práve orezaná/neúplná báza je typický dôvod, prečo claim padol a prečo
// má agent dostať hint s kandidátmi (re-map na dôkaz, ktorý scope pokrýva).
func EntityMismatchRepairEligible(claimText string, bases []Material) bool {
	if !absenceCueRe.MatchString(claimText) {
		return false
	}
	claimAnchors := anchorextract.Anchors(claimText)
	if len(claimAnchors) == 0 {
		return false
	}
	citedBases := make([]cited, 0, len(bases))
	for _, m := range bases {
		citedBases = append(citedBases, cited{raw: m.Raw, query: m.SourceQuery, tool: m.SourceTool, truncated: m.Truncated})
	}
	sets, present := baseAnchorSets(citedBases)
	missing, scope := 0, 0
	for _, a := range claimAnchors {
		if !present[anchorKey(a)] {
			missing++
			continue
		}
		scope++
	}
	if missing != 1 || scope == 0 {
		return false
	}
	for _, set := range sets {
		if scopeCoveredByBase(claimAnchors, present, set) {
			return true
		}
	}
	return false
}

// Material — porovnávacia báza dôkazu pre gate: Raw = text, proti ktorému sa
// meria excerpt (entity-view — zmluva Get nižšie) a SourceQuery = zdrojová
// identita dôkazu (agentom autorovaná query nástroja, napr. LogQL selektor
// {service_name="..."}; F-311, store.Evidence.Query). SourceQuery je DRUHÁ
// zložka entitnej bázy (requirement): entity claimu sa hľadajú v
// Raw ∪ SourceQuery — identita zdroja patrí dôkazu rovnako ako jeho obsah
// (excerpt často meno služby neobsahuje, napr. kontajnerová log linka bez
// service_name). Prázdna SourceQuery = excerpt-only báza (pôvodné správanie).
//
// requirement (review finding): Raw je od tejto zmeny KEY-LINE ENTITY-VIEW: head
// view ∪ ±N riadkov okolo anchor matchov SourceQuery v PLNOM raw_result
// (textutil.KeyLineView, markerless; bounded okno — nikdy celý raw). Zdrojová
// identita tým slúži DVOJAKO: entitná báza kroku 3 (requirement) AJ geometria okien.
// Parita invariant (dizajn (3)) "gate báza ⊇ agent view" je ŠTRUKTURÁLNA:
// agentloop doRefetch počíta agentskú podobu tou istou textutil geometriou
// (KeyLineAgentText — tá istá KeyLineKeep jadro). Bez anchorov (prázdna/
// nezhodná query) = pôvodný head view (byte-parita #153).
type Material struct {
	Raw         []byte // porovnávacia báza excerptu (key-line entity-view — viz zmluva Get vyššie, #190)
	SourceQuery string // zdrojová identita dôkazu (F-311); "" = bez zdrojovej identity
	// SourceTool — requirement (S-A): kanonické meno nástroja, ktorým bol
	// dôkaz získaný (store.Evidence.Tool). Do entitnej bázy vstupuje cez
	// SourceIdentity(tool, query) — normalizovaná identita SYSTÉMU (alias
	// loki_query→loki, prom_query→prometheus, litellm_api→litellm, …;
	// sourceidentity.go), pridaná k query kotvám. Claim menujúci zdrojový
	// systém ("No Loki logs…") tak nájde identitu v báze dôkazu. "" = žiadna
	// tool identita (kompozícia degeneruje na query — pôvodné správanie).
	SourceTool string
	// Truncated — requirement: true = Raw NEPOKRÝVA celý raw_result
	// (existuje vynechaný riadok — head ani key-line okná ho nepokryli; issue
	// requirement), teda NIE kompletný pohľad na dôkaz. Absence override entity
	// kroku (A2, absenceOverride) vyžaduje netruncovanú bázu: chýbajúci riadok
	// môže byť práve ten, kde hľadaná entita je — orezaný dôkaz nič nedokazuje.
	//
	// Zero-value asymetria (úmyselná): implementátori, ktorí pole nepopulujú,
	// nesú false = "netruncované" — false NIKDY nevyrába falošný FAIL, ale
	// teoreticky môže uvoľniť absence override na orezanej báze (loose smer).
	// Preto ho smú vynechať len implementátori, ktorí Raw NEorezávajú (plný
	// raw = netruncovaný); in-tree evidenceStoreView (cmd) ho počíta.
	Truncated bool
	// StorageTruncated — review finding S3 (OOFS-216-2): true = ULOŽENÉ
	// raw_result, z ktorého je Raw postavený, je DS-08 head-obálka
	// ({"_truncated":true,…,"payload_head":…} / {"_truncated_head":…}) —
	// pôvodný obsah sa do store nezmestil a je NEZVRATNE preč. Raw je teda
	// najlepšie dostupné znenie (prefix originálu), nie dôkaz neprítomnosti.
	//
	// Prečo na Material a nie len na porte GetGroundingRaw: jednoriadková
	// obálka je pre view KOMPLETNE POKRYTÁ (KeyLineView ju celú prečíta), takže
	// Material.Truncated=false a D13 grounding by port GetGroundingRaw nikdy
	// nezavolal — neprítomný token by sa flagoval ako nepodložený, hoci
	// neprítomnosť je NEDOKÁZATEĽNÁ (fail-closed smer na neprokazateľnú
	// neprítomnosť = FP). Preto sa storage-orezanie nesie už z BUILD času
	// (BuildMaterial → StoredRawTruncated) a statement grounding ho číta na
	// VŠETKÝCH cestách (view-orezaná expanzia aj normálna cesta).
	//
	// Zero-value asymetria (úmyselná, zrkadlí Truncated): implementátori, ktorí
	// pole nepopulujú, nesú false = "uložené raw je kompletné" — to je
	// KONZERVATÍVNY (fail-closed) smer: chýbajúci token sa flaguje ako
	// nepodložený. Preto ho smú vynechať len implementátori, ktorí uložené raw
	// NEorezávajú; in-tree evidenceStoreView (cmd, cez BuildMaterial) a
	// qualityreplay corpusEvidenceStore ho počítajú.
	//
	// Claim cesta (absenceOverride) pole ZÁMERNE nečíta — claim gate ostáva na
	// Material.Truncated (#216 S3: claim správanie bez zmeny).
	StorageTruncated bool
}

// EvidenceStore — read-only pohľad na Evidence Store potrebný pre gate. Port je
// v core (citation nepozná store); konkrétnu implementáciu nad
// store.EvidenceRepository stavia cmd adaptér (D5).
//
// Zmluva Get — vrátený Material nesie porovnávaciu bázu: Raw je KEY-LINE
// ENTITY-VIEW dôkazu — head-N riadkov (ekvivalent textutil.HeadLines) ∪
// ±DefaultKeyLineWindow okolo anchor matchov SourceQuery v PLNOM raw_result
// (textutil.KeyLineView; bez truncation markera — requirement), NIE
// nutne plný raw_result
// CR-10(c): claim bol doteraz porovnávaný s celým raw ~5K tokenov →
// systematické falošné excerpt_mismatch). SourceQuery je zdrojová identita
// dôkazu (F-311; requirement) — entitná báza kroku 3 je zjednotenie
// entít Raw ∪ SourceIdentity(SourceTool, SourceQuery) a zároveň zdroj
// anchorov key-line okien (S-A/: tool identita je súčasť zdrojovej
// identity dôkazu — sourceidentity.go).
// Zodpovednosť za stavbu view nesie cmd adaptér (evidenceStoreView, S4);
// core gate len meria oknové ratio proti tomu, čo Get vráti. Material.
// Truncated (requirement) nesie informáciu, či view pokrýva CELÝ raw_result
// (populácia = zodpovednosť implementátora portu; zero-value false =
// netruncované, viz Material).
//
// Zmluva Get (existencia/Error hrany, nezmenené):
//   - (Material{...}, true, nil) — evidence existuje, raw_result dostupné;
//   - (Material{}, false, nil)  — evidence NEexistuje (deterministická existencia);
//     ne-UUID formát ID = neexistujúce ID (deterministický existence-FAIL), nie
//     store chyba — ne-UUID nemôže byť kľúč v Evidence Store
//   - (Material{}, false, err)  — store chyba (gate nemôže validovať → Gate vracia chybu).
//
// GetGroundingRaw — review finding: DRUHÝ (a jediný ďalší) člen portu.
// D13 statement grounding potreboval zrušiť fail-open na orezanej báze: keď je
// Material.Truncated=true, chýbajúci token mohol byť práve vo vynechanej časti
// view. Port preto vystavuje PLNÉ uložené raw_resultové bajty (to, z čoho Get
// stavia svoj view) — grounding tak rozhoduje nad celým dôkazom, nie nad
// výrezom.
//
// Zmluva GetGroundingRaw (semantika (a)/(b) z)
//   - (raw, false, true, nil) — evidence existuje a uložené raw_result je
//     KOMPLETNÉ: raw = všetky uložené bajty raw_resultu (nie view). Grounding
//     smie vyhlásiť token za nepodložený, ak v nich nie je (fail-closed).
//   - (raw, true, true, nil)  — uložené raw_result je samo DS-08 head-obálka
//     ({"_truncated":true,…,"payload_head":…}; agentloop.TruncateEvidence,
//     §DS-08): pôvodný obsah je NEZVRATNE preč. Grounding dostane
//     obálku ako najlepšiu dostupnú bázu: token v obálke = podložený,
//     neprítomnosť tokenu = NEDOKÁZATEĽNÁ (unverified — žiadny flip).
//   - (nil, false, false, nil) — evidence NEexistuje (deterministická
//     existencia; rovnaká hrana ako Get, vrátane ne-UUID id).
//   - (nil, false, false, err) — store chyba (grounding sa nesmie aplikovať
//     naslepo — never-empty kultúra F-402/F-303).
//
// Zero-value pravidlo: storageTruncated=false je "kompletné uložené raw" —
// konzervatívny smer (fail-closed; chýbajúci token sa flaguje). Implementátor,
// ktorý raw NEorezáva, môže vrátiť tie isté bajty ako Material.Raw. in-tree
// implementátori: cmd evidenceStoreView (produkcia) a qualityreplay
// corpusEvidenceStore (replay).
type EvidenceStore interface {
	Get(ctx context.Context, evidenceID string) (Material, bool, error)
	GetGroundingRaw(ctx context.Context, evidenceID string) (raw []byte, storageTruncated bool, found bool, err error)
}

// Verdict — verdikt pre jeden claim (v poradí report.Claims).
type Verdict struct {
	ClaimIndex int     // index do report.Claims
	Text       string  // claim text
	Pass       bool    // true = citácia validná
	Reason     string  // "" pri PASS; inak ReasonEvidenceNotFound / ReasonNoUsableEvidence / ReasonExcerptMismatch / ReasonEntityMismatch / ReasonNumberMismatch
	EvidenceID string  // priestupné evidence_id (chýbajúce, alebo best-match pri mismatch)
	Ratio      float64 // best normalizovaný token-ratio (zmysluplné pri mismatch; 0 pri chýbajúcom evidence)
	// Number — S-5 (requirement, H4): prvý číselný token claimu, ktorý
	// chýba v citovanej evidence (zmysluplné iba pri ReasonNumberMismatch).
	Number string
}

// Detail — čitateľný popis dôvodu FAIL (do elimination_reason / logu).
func (v Verdict) Detail() string {
	switch v.Reason {
	case ReasonEvidenceNotFound:
		return fmt.Sprintf("citation gate: evidence_id %q not found in Evidence Store", v.EvidenceID)
	case ReasonNoUsableEvidence:
		return "citation gate: no usable evidence — all cited evidence excerpts are empty or below minimal content"
	case ReasonExcerptMismatch:
		return fmt.Sprintf("citation gate: excerpt similarity %.3f below threshold (evidence_id %q)", v.Ratio, v.EvidenceID)
	case ReasonEntityMismatch:
		return fmt.Sprintf("citation gate: claim entities are not present in cited evidence (evidence_id %q)", v.EvidenceID)
	case ReasonNumberMismatch:
		return fmt.Sprintf("citation gate: numeric token %q is not present in cited evidence", v.Number)
	default:
		return "citation gate: claim passed"
	}
}

// Gate — validuj všetky claims v reporte proti Evidence Store (trojzložkovo,
// requirement): (1) existencia evidence_id (nezmenené, #146/#147
// kontrakty platia); (2) quoted_evidence snippet ~verbatim matchuje použiteľnú
// citovanú evidenciu (tokenWindowRatio >= threshold; prázdne quoted_evidence =
// FAIL); (3) entitný subset claim textu ⊆ entity použiteľných citovaných
// dôkazov ∪ ich zdrojových identít (query, F-311; anchorextract; claim bez
// entít = vacuus PASS).
//
// Poradie FAIL dôvodov (prvý zlyhaný krok): evidence_not_found >
// no_usable_evidence > excerpt_mismatch > entity_mismatch > number_mismatch.
//
// S-5 (requirement, H4): po entitnom kroku beží NUMERIC GROUNDING —
// každý číselný token claimu (timestamp/count/rate) musí byť prítomný
// v použiteľných citovaných bázach (Raw ∪ SourceQuery). Claim s neprázdnym
// derived_from (provenance odvodených čísel; id musia existovať) je z kroku
// vyňatý — marker je auditovateľný v report.json.
//
// Od requirement sa entitný FAIL najprv ponúkne absence override
// (absenceOverride): claim s negáciou tvrdiaci neprítomnosť PRÁVE JEDNEJ
// entity (target) prejde, ak ho podopiera kompletná netruncovaná báza
// pokrývajúca ostatné kotvy claimu. Existence + quoted kroky bežia predtým
// bez zmeny a absence PASS je normálny PASS (žiadny nový reason string).
//
// Návrat: verdikty pre každý claim (v poradí report.Claims; prázdny claims[] →
// prázdny zoznam) + chyba IBA keď store nie je dostupný (Get vráti ne-nil chybu
// pre nejaké evidence_id — nie je to existencia/excerpt problém, tie sú
// deterministický FAIL vo verdikte). Volajúci pri chybe gate NEaplikuje downgrade
// (never-empty: persistne report bez downgrade, len zaloguje — wiring).
// D12 (review finding, item 12): Gate od tejto zmeny beží AJ povrchovú
// kontrolu (root_cause.evidence_ids, surviving hypotheses[].evidence_ids,
// eliminated_by eliminated hypotéz) — pozri surface_gate.go. Návratový tvar
// je nezmenený (claim verdikty), aby replay/metriky ostali bajtovo identické;
// povrchové verdikty sprístupňuje GateReport, ktorý používa cmd adaptér
// (repair pass + survivor recompute).
func Gate(ctx context.Context, report agentloop.FinalReport, store EvidenceStore, threshold float64) ([]Verdict, error) {
	result, err := GateReport(ctx, report, store, threshold)
	if err != nil {
		return nil, err
	}
	return result.Claims, nil
}

// gateClaims — claim časť gate (pôvodné telo Gate, trojzložková validácia
// claims[]); oddelené od GateReport kvôli D12 povrchovej časti a Sonar
// cognitive complexity capu.
func gateClaims(ctx context.Context, report agentloop.FinalReport, store EvidenceStore, threshold float64) ([]Verdict, error) {
	verdicts := make([]Verdict, 0, len(report.Claims))
	for i, cl := range report.Claims {
		v, err := gateClaim(ctx, store, cl, threshold)
		if err != nil {
			return nil, err
		}
		v.ClaimIndex = i
		verdicts = append(verdicts, v)
	}
	return verdicts, nil
}

// gateClaim — vyhodnotí jeden claim v poradí krokov gate (1 existencia +
// 1b derived_from provenance → použiteľnosť bázy → 2 quoted → 3 entitný
// subset/absence override → 4 numeric grounding). Chybu vracia IBA pri
// zlyhaní store (Get); ostatné porušenia sú deterministické FAIL verdikty.
// Extrahované z Gate kvôli Sonar go:S3776 (cognitive complexity 15).
func gateClaim(ctx context.Context, store EvidenceStore, cl agentloop.Claim, threshold float64) (Verdict, error) {
	v := Verdict{Text: cl.Text}

	// 1. EXISTENCIA + 1b. DERIVED_FROM PROVENANCIA (S-5) — detail
	// v fetchGateEvidence: cited id aj deklarované derived_from id musia
	// existovať; prvé chýbajúce id je reason evidence_not_found.
	citedRaw, derivedRaw, missing, err := fetchGateEvidence(ctx, store, cl)
	if err != nil {
		return v, err
	}
	if missing != "" {
		v.Pass, v.Reason, v.EvidenceID = false, ReasonEvidenceNotFound, missing
		return v, nil
	}

	// POUŽITEĽNOSŤ BÁZY: prázdny/pod-minimálny head view sa vylúči z krokov
	// 2/3 (N-3); claim bez použiteľnej bázy = no_usable_evidence.
	usable := usableCited(citedRaw)
	if len(usable) == 0 {
		v.Pass, v.Reason = false, ReasonNoUsableEvidence
		return v, nil
	}

	// 2. QUOTED SNIPPETS: aspoň jeden doslovný snippet musí matchnúť aspoň
	// jednu použiteľnú bázu (strict: prázdne quoted_evidence = neoveriteľný
	// claim → FAIL, requirement).
	best, bestID, excerptFailed := quotedEvidenceFailure(cl.QuotedEvidence, usable, threshold)
	v.Ratio, v.EvidenceID = best, bestID // best-matching báza (informatívne aj pre PASS)
	if excerptFailed {
		v.Pass, v.Reason = false, ReasonExcerptMismatch
		return v, nil
	}

	// 3. ENTITNÝ SUBSET: entity claim textu musia byť ⊆ zjednotenie entít
	// použiteľných báz a ich zdrojových identít (query dôkazu, F-311;
	// deterministické, LLM ich neparafrázuje — F-403 (c), requirement).
	// requirement: entitný FAIL sa najprv ponúkne absence override
	// (A2) — claim o neprítomnosti práve jednej entity prejde, ak ho
	// podopiera kompletná (netruncovaná) báza pokrývajúca zvyšné kotvy;
	// vakuové scope (jediná kotva = target) override nezíska (D1/S4);
	// inak ostáva entity_mismatch (poradie dôvodov bez zmeny).
	if entityBasisMismatch(cl.Text, usable, citedRaw) {
		v.Pass, v.Reason = false, ReasonEntityMismatch
		return v, nil
	}

	// 4. NUMERIC GROUNDING (S-5/, H4) — detail v numericGroundingFailure.
	// S-5d: derived claim sa už nevynecháva — čísla sa overujú
	// voči zjednoteniu citovaných a derived_from báz.
	if num, failed := numericGroundingFailure(cl, usable, derivedRaw); failed {
		v.Pass, v.Reason, v.Number = false, ReasonNumberMismatch, num
		return v, nil
	}

	v.Pass = true
	return v, nil
}

// quotedEvidenceFailure — krok 2 gate (F-403 quoted snippets): vráti
// best-matching ratio a evidence id; failed=true, ak claim nemá quoted
// evidenciu (neoveriteľný claim, requirement) alebo je najlepší ratio
// pod prahom. Extrahované z Gate kvôli Sonar go:S3776.
func quotedEvidenceFailure(quoted []string, usable []cited, threshold float64) (best float64, bestID string, failed bool) {
	if len(quoted) == 0 {
		return 0, "", true
	}
	best, bestID = bestQuotedRatio(quoted, usable)
	return best, bestID, best < threshold
}

// entityBasisMismatch — krok 3 gate: entitný subset claimu voči použiteľným
// bázam ∪ ich zdrojovým identitám; pred FAILom sa ponúkne absence override
// (requirement). Extrahované z Gate kvôli Sonar go:S3776.
func entityBasisMismatch(claimText string, usable, citedRaw []cited) bool {
	return !claimAnchorsSubset(claimText, usable) && !absenceOverride(claimText, citedRaw)
}

// fetchGateEvidence — kroky 1 a 1b gate: načíta citované Materialy a overí
// existenciu id deklarovaných v derived_from (S-5, requirement). Prvé
// chýbajúce id vráti ako missing (cited id má prednosť pred derived_from);
// store chyba sa propaguje. S-5d: derived_from Materialy sa
// načítajú CELÉ (nielen existencia) — numerický krok ich potrebuje ako
// rozšírenú bázu. Extrahované z Gate kvôli golangci funlen.
func fetchGateEvidence(ctx context.Context, store EvidenceStore, cl agentloop.Claim) (citedRaw, derivedRaw []cited, missing string, err error) {
	citedRaw, missing, err = fetchCitedEvidence(ctx, store, cl.EvidenceIDs)
	if err != nil || missing != "" {
		return citedRaw, nil, missing, err
	}
	derivedRaw, missing, err = fetchCitedEvidence(ctx, store, cl.DerivedFrom)
	return citedRaw, derivedRaw, missing, err
}

// numericGroundingFailure — krok 4 gate (S-5, requirement): vráti prvý
// číselný token claimu (timestamp, count, rate), ktorý chýba v použiteľných
// bázach (Raw ∪ SourceQuery), a failed=true. S-5d: claim s
// derived_from sa NEVYNECHÁVA — čísla odvodené z viacerých riadkov sa
// overujú voči ZJEDNOTENIU použiteľných citovaných báz a VŠETKÝCH
// deklarovaných derived_from báz; číslo prítomné v ktorejkoľvek deklarovanej báze je
// podporené, číslo v žiadnej = number_mismatch (pôvodný blanket skip
// schovával halucinácie za marker). Existenciu derived_from id rieši krok 1b.
// Extrahované z Gate kvôli golangci gocognit (advisory min-complexity 20).
func numericGroundingFailure(cl agentloop.Claim, usable, derived []cited) (string, bool) {
	bases := usable
	if len(derived) > 0 {
		bases = make([]cited, 0, len(usable)+len(derived))
		bases = append(bases, usable...)
		bases = append(bases, derived...)
	}
	nums := missingNumericTokens(cl.Text, bases)
	if len(nums) == 0 {
		return "", false
	}
	return nums[0], true
}

// cited — jeden existujúci citovaný dôkaz: evidence_id + jeho porovnávacia
// báza (raw head view) + zdrojová identita dôkazu (query, F-311; issue
// requirement — druhá zložka entitnej bázy kroku 3).
type cited struct {
	id    string
	raw   []byte
	query string
	// tool — requirement (S-A): kanonické meno nástroja dôkazu
	// (Material.SourceTool). Entitná báza je Anchors(raw) ∪
	// Anchors(SourceIdentity(tool, query)) — identita systému, ktorým bol
	// dôkaz získaný, patrí dôkazu rovnako ako jeho query.
	tool string
	// truncated — requirement: báza je OREZANÝ head view
	// (Material.Truncated). Orezaný pohľad je pre absence override
	// nepoužiteľný: chýbajúci riadok môže byť práve ten s hľadanou entitou.
	truncated bool
	// storageTruncated — review finding: uložené raw_result je DS-08
	// head-obálka (GetGroundingRaw storageTruncated=true) — pôvodný obsah je
	// nezvratne preč, takže neprítomnosť tokenu v tejto báze NIE je dôkaz
	// neprítomnosti (statement sa vtedy flaguje ako unverified, nie
	// nepodložený). Zero-value false = kompletné uložené raw; claim cesta pole
	// nepopuluje (fail-closed smer, správanie claim groundingu bez zmeny).
	storageTruncated bool
}

// fetchCitedEvidence — 1. podmienka F-403 (EXISTENCIA): načíta Material
// (raw head view + zdrojová query, F-311) každého citovaného evidence_id. Prvé
// NEEXISTUJÚCE id vráti ako missing (poradie zachované — deterministické) a
// načítanie preruší; chýbajúce id teda nikdy neovplyvní fuzzy krok. Store
// chyba → chyba (gate nemôže validovať). Material.Truncated (requirement) sa nesie
// do cited.truncated — absence override potrebuje vedieť, či je pohľad úplný.
func fetchCitedEvidence(ctx context.Context, store EvidenceStore, ids []string) (citedRaw []cited, missing string, err error) {
	for _, eid := range ids {
		mat, found, gErr := store.Get(ctx, eid)
		if gErr != nil {
			return nil, "", fmt.Errorf("citation: evidence store unavailable: %w", gErr)
		}
		if !found {
			return nil, eid, nil
		}
		citedRaw = append(citedRaw, cited{id: eid, raw: mat.Raw, query: mat.SourceQuery, tool: mat.SourceTool, truncated: mat.Truncated})
	}
	return citedRaw, "", nil
}

// usableCited — bázy použiteľné pre kroky 2/3: syntakticky prázdne tvary sa
// vylúčia klasifikátorom (IsEmptyEvidence — requirement; kanonický stamp
// {"text":"","empty":true} má 3 normalizované tokeny a sám by prešiel token
// floorom, preto je klasifikátor primárna vylučovacia zložka); pre zvyšok musí
// head view po normalizácii mať aspoň minUsableEvidenceTokens tokenov
// (N-3; prázdna báza sa nesmie porovnávať — token floor zostáva
// fallback pre pod-minimálny obsah, ktorý klasifikátor nechytá).
//
// Výnimka (requirement): CITOVATEĽNÁ prázdna obálka (IsCitableEmpty —
// empty:true s neprázdnym "text" nesúcim tvrdenie o absencii, napr.
// loki "0 entries for …") je použiteľná báza krokov 2/3 rovnako ako hociktorá
// iná — storage ju zachoval práve preto (jsonbSafeEvidence passthrough).
// Vylúčená ostáva len syntakticky prázdna obálka bez porovnávacieho textu
// (kanonický stamp a spol.).
func usableCited(citedRaw []cited) []cited {
	usable := make([]cited, 0, len(citedRaw))
	for _, c := range citedRaw {
		if IsEmptyEvidence(c.raw) && !IsCitableEmpty(c.raw) {
			continue
		}
		if len(normalizeTokens(string(c.raw))) >= minUsableEvidenceTokens {
			usable = append(usable, c)
		}
	}
	return usable
}

// bestQuotedRatio — 2. zložka F-403 (QUOTED SNIPPETS): best normalizovaný
// token-ratio spomedzi všetkých quoted_evidence snippetov voči všetkým
// použiteľným bázam dôkazov (oknová geometria, tokenWindowRatio — snippet je
// krátky, báza je head view) + id bázy s najlepším ratiom.
//
// best začína na -1 (nie 0): inak by pri r=0.0 zostal bestID prázdny a
// Verdict.Detail by hlásil evidence_id "" (I-1 z Proof Reportu); pri
// neprázdnych vstupoch je bestID po prvom porovnaní vždy nastavené.
//
// B3 (review finding): PRED tokenWindowRatio beží verbatim fast-path —
// byte-strict substring snippetu v TOM ISTOM dekódovanom view texte, proti
// ktorému by inak merala oknová geometria. PREČO: verbatim substring je
// silnejší dôkaz než token-window približná zhoda — ak sa citát nachádza
// v dôkaze bajt po baji, nemá čo zlyhať na tokenizácii. Oknové ratio padá
// pod prah aj pre KRATŠÍ doslovný citát, ktorého hranica pretne token
// (okno matchne "refused", citát končí "refuse" → sim 0,667; reálny prípad
// z behu 90f986c9). Ratio prah 0,95 preto platí LEN pre ne-verbatim citáty;
// zásah fast-pathu hlási Ratio 1.0 (žiadne nové polia Verdict — replay
// byte-parita). Whitepace sa NEnormalizuje a case sa NEskladá: fast-path je
// striktne bajtový (MUST NOT B3), prázdny/whitespace-only snippet ním nikdy
// neprejde (neverbálny citát nie je dôkaz obsahu).
func bestQuotedRatio(snippets []string, usable []cited) (best float64, bestID string) {
	best = -1.0
	for _, s := range snippets {
		snippetToks := normalizeTokens(s)
		for _, c := range usable {
			view := string(c.raw)
			if verbatimQuote(view, s) {
				if 1.0 > best {
					best, bestID = 1.0, c.id
				}
				continue
			}
			if r := tokenWindowRatio(snippetToks, normalizeTokens(view)); r > best {
				best, bestID = r, c.id
			}
		}
	}
	return best, bestID
}

// verbatimQuote — B3 (review finding) fast-path test: je snippet
// byte-strict podreťazcom view textu? Žiadne trimovanie v porovnaní (trim je
// len podmienka NEprázdnosti — prázdny snippet sa v každom view "nachádza"
// triviálne a nesmie dostať ratio 1.0), žiadny case-fold. Volá sa IBA z
// bestQuotedRatio pre pár snippet × použiteľná báza.
func verbatimQuote(view, snippet string) bool {
	if strings.TrimSpace(snippet) == "" {
		return false
	}
	return strings.Contains(view, snippet)
}

// anchorKey — kanonický kľúč kotvy pre množinové operácie gate v tvare
// "type|value"; jediné miesto skladania literálu (S1192 prevencia, requirement L2).
func anchorKey(a domain.Anchor) string { return a.Type + "|" + a.Value }

// gateIdentifierTokenRe — tokeny obsahujúce podčiarknik (query a metrické
// mená: cnpg_io_cluster, litellm_proxy_total_requests_metric_total,
// service_name, __name__ label). Gate-scoped S-2 lexikón.
var gateIdentifierTokenRe = regexp.MustCompile(`[A-Za-z0-9]+(?:_[A-Za-z0-9]+)+`)

// gateAnchors — S-2 (requirement, defekt H2): entitná báza gate kroku
// extrahuje kotvy z textu AJ z tokenov s `_` rozdelených na medzery.
//
// Prečo: `_` je word char, takže `\b` v anchorextract.svcRe sa v
// `cnpg_io_cluster` ani `litellm_proxy_…` nerozhodí a svc kotva z metrického
// mena sa do bázy nikdy nedostane (Anchors("cnpg_io_cluster") = [],
// Anchors("CNPG") = [svc|cnpg]) — claim menujúci systém potom padá na
// entity_mismatch, hoci dôkaz ho obsahuje. Rovnakú normalizáciu už robí
// normalizedToolIdentity pre tool aliasy (sourceidentity.go).
//
// Gate-scoped zámerne (MND3, AK-2): zmena NIE je v anchorextract — globálny
// `_`-split v svcRe rozbíja triage fingerprint pins (hosted_vllm → svc|vllm
// re-key, anchorextract_test.go:241-322 + correlation_test.go:340).
//
// Výsledok je NADMNOŽINA Anchors(text): pôvodné kotvy sa nikdy nestrácajú
// (split sa aplikuje len ako ďalší zdroj, nie náhrada), token sa nerozdeľuje
// globálne v celom texte (model= / pod= hodnoty zostávajú nedotknuté).
func gateAnchors(text string) []domain.Anchor {
	out := anchorextract.Anchors(text)
	for _, tok := range gateIdentifierTokenRe.FindAllString(text, -1) {
		out = append(out, anchorextract.Anchors(strings.ReplaceAll(tok, "_", " "))...)
	}
	return out
}

// claimAnchorsSubset — 3. zložka F-403 (ENTITNÝ SUBSET): entity z claim textu
// musia byť ⊆ zjednotenie entít použiteľných báz a ich zdrojových identít
// (anchorextract — tie isté regex-y ako triage fingerprint, LLM entity
// neparafrázuje). Zdrojová identita je PER-CITED basis (SourceIdentity(tool,
// query) toho dôkazu — F-311 + S-A/: tool meno sa normalizuje na
// identitu systému, sourceidentity.go; query kotvy ostávajú — kompozícia ich
// obsahuje): evidence bez tool aj zdrojovej query prispieva len excerptom.
// Prázdna množina claim entít = vacuus PASS (claim bez entít nemá čo
// verifikovať).
//
// S-2 (requirement, H2): BÁZA sa skenuje cez gateAnchors (tokeny s `_`
// rozdelené) — claim strana ostáva na holom anchorextract.Anchors (sprísnenie
// claimu by bolo nové správanie mimo zadania; báza je tá, ktorá má obsahovať
// to, čo dôkaz reálne nesie).
//
// B2 (review finding): registrácia bázových kotiev ide cez
// addAnchorWithComponents (báza nesie aj komponenty host:port / user@host /
// k8s ns/name hodnôt) a claim kotva je splnená presným kľúčom ALEBO svojím
// identitným komponentom (host pri host:port, meno objektu pri ns/name).
// Aditívne: len pribúdajú splniteľné kotvy, žiadna sa neodoberá.
func claimAnchorsSubset(text string, usable []cited) bool {
	claimAnchors := anchorextract.Anchors(text)
	if len(claimAnchors) == 0 {
		return true
	}
	have := make(map[string]bool)
	for _, c := range usable {
		for _, a := range gateAnchors(string(c.raw)) {
			addAnchorWithComponents(have, a)
		}
		// Zdrojová identita dôkazu (tool systém ∪ query — LogQL selektor a
		// pod.); prázdny tool aj query → Anchors vráti prázdno → excerpt-only
		// báza (žiadny fallback, žiadna syntetika).
		for _, a := range gateAnchors(SourceIdentity(c.tool, c.query)) {
			addAnchorWithComponents(have, a)
		}
	}
	for _, a := range claimAnchors {
		if !have[anchorKey(a)] && !anchorSatisfiedByComponent(a, have) {
			return false
		}
	}
	return true
}

// absenceCueRe — deterministický lexikón negácie pre absence claimy (requirement
// A2 override; rozšírený requirement #191 S2a + S-4/#195 H3b).
// Celoslovná alternácia (case-insensitive): čiastočné zhody typu
// "annotation"/"note" NIE sú cue; holá číslica 0 tiež NIE (IP adresy ako
// 203.0.113.47 by inak falošne prepli). \b hranice držia aj nové slová ("only"
// nematchuje v "lonely"/"onlyif"; fráza "routine\s+activity" drží hranice na
// oboch koncoch; pomlčkové zloženiny typu "read-only" \b prepustí — cue je len
// NUTNÁ podmienka override, nie postačujúca: navyše treba práve 1 target kotvu
// + neprázdny scope + kompletnú bázu).
// Minimalizovaná množina pokrýva aj frázy z issue: "does not exist"/"does not
// contain"/"not present" → "not", "cannot find" → "cannot", "doesn't contain" →
// "doesn't", "0 "/"zero" → "zero"; implicitné absenčné formulácie z reálneho
// behu a85dfa07 ("only …", "solely …", "without …", "routine activity").
//
// S-4 (requirement, defekt H3b): NOMINÁLNE tvary — "absence"/"absences"
// (reálny claim bfb2fee4#7: „the anchor IP's absence is specific to…"; pred
// S-4 cue=false, hoci S-E prompt explicitnú negáciu vyžaduje), plus explicitné
// frázy "not present", "absent from", "missing from" (v lexikóne zostávajú
// aj ako samostatné alternatívy pred holými slovami — čitateľná zmluva
// lexikónu, rovnaký výsledok). Viacslovné alternatívy sú PRED holými, aby
// alternácia nekonzumovala len prvé slovo frázy.
var absenceCueRe = regexp.MustCompile(`(?i)\b(?:not\s+present|absent\s+from|missing\s+from|absences|absence|not|none|no|zero|absent|missing|cannot|doesn't|only|solely|without|routine\s+activity)\b`)

// absenceOverride — A2 override entity kroku gate pre absence claimy (requirement
// claim s negáciou, ktorý tvrdí neprítomnosť PRÁVE JEDNEJ entity
// (target — kotva prítomná v ŽIADNEJ báze), smie prejsť entitným krokom, ak
// existuje KOMPLETNÁ báza (netruncovaná; syntakticky prázdna obálka
// vylúčená, CITOVATEĽNÁ prázdna obálka použiteľná — S-3 nižšie), ktorá
// pokrýva všetky ostatné (scope) kotvy claimu vo svojom uzle
// Anchors(raw)∪Anchors(SourceIdentity(tool, query)) (zdrojová identita
// dôkazu, F-311/requirement + S-A).
// Vracia true = PASS entity kroku; volá sa IBA po zlyhaní claimAnchorsSubset
// (existence + quoted kroky bežia predtým — precedencia dôvodov bez zmeny).
//
// S-3 (requirement, defekt H3a): CITOVATEĽNÁ prázdna báza
// (IsCitableEmpty — empty:true s textom o absencii, napr. „0 entries for …")
// je pre override ELIGIBILNÁ — zrkadlí výnimku usableCited (S-B/requirement
// Predtým IsEmptyEvidence v override slučke prebíjal S-B
// výnimku: ten istý text s empty:false override dostal, s empty:true nie —
// hoci storage citable-empty obálku zachováva práve preto, že nesie tvrdenie
// o absencii. Syntakticky prázdna obálka (kanonický stamp) ostáva vylúčená.
//
// Anti-halucinácia: viac chýbajúcich kotiev (multi-target) override neudelí;
// vakuové scope (jediná kotva claimu je target — žiadna kotva nekotví claim
// v dôkaze) tiež nie (D1, S4 — GS-035 hallucination hole: absence tvrdenie
// podopreté entitne úplne cudzím dôkazom). Orezaná (Truncated) báza nič
// nedokazuje. Kotvy bez negácie (claim asserting presence) override nikdy
// nezíska (cue lexikón vyššie).
func absenceOverride(claimText string, bases []cited) bool {
	if !absenceCueRe.MatchString(claimText) {
		return false
	}
	claimAnchors := anchorextract.Anchors(claimText)
	if len(claimAnchors) == 0 {
		return false // žiadna kotva claimu — entitný krok by ani nezlyhal
	}
	sets, present := baseAnchorSets(bases)
	missing, scope := 0, 0
	for _, a := range claimAnchors {
		if !present[anchorKey(a)] {
			missing++
			continue
		}
		scope++
	}
	if missing != 1 {
		return false // presne jeden target; multi-target absencia nie je overridovateľná
	}
	if scope == 0 {
		// D1 (S4, zero-trust): vakuové scope — jediná kotva claimu je target;
		// dôkaz nekotví claim v žiadnej entite → override by bol halucinačný
		// (GS-035: absence tvrdenie podopreté entitne cudzím argocd dôkazom).
		return false
	}
	for i, b := range bases {
		if (IsEmptyEvidence(b.raw) && !IsCitableEmpty(b.raw)) || b.truncated {
			continue // syntakticky prázdny alebo orezaný pohľad nič nedokazuje
		}
		if scopeCoveredByBase(claimAnchors, present, sets[i]) {
			return true
		}
	}
	return false
}

// baseAnchorSets — kotvové množiny všetkých báz (v poradí bases) + ich
// zjednotenie (present) v tvare "type|value"; spoločný základ pre scope/target
// split absence override. Per báza = Anchors(raw) ∪
// Anchors(SourceIdentity(tool, query)) (rovnaká zjednotka ako
// claimAnchorsSubset — F-311/requirement + S-A).
func baseAnchorSets(bases []cited) ([]map[string]bool, map[string]bool) {
	sets := make([]map[string]bool, len(bases))
	present := make(map[string]bool)
	for i, b := range bases {
		sets[i] = baseAnchorSet(b)
		for k := range sets[i] {
			present[k] = true
		}
	}
	return sets, present
}

// baseAnchorSet — množina kotiev jednej bázy: Anchors(raw) ∪
// Anchors(SourceIdentity(tool, query)) v tvare "type|value" (zdrojová
// identita dôkazu — tool systém ∪ query — patrí báze; F-311/requirement + S-A).
// S-2 (requirement, H2): obe zložky idú cez gateAnchors — tokeny s `_`
// (metrické/query mená) prispievajú svc kotvou; zhodné s claimAnchorsSubset
// (jedna zjednotka, žiadny druhý výklad bázy).
// B2 (review finding): registrácia cez addAnchorWithComponents — báza
// nesie aj komponenty hodnôt (host:port → host+port, k8s ns/name → ns+name);
// aditívne kľúče, presná kotva ostáva prítomná.
func baseAnchorSet(b cited) map[string]bool {
	set := make(map[string]bool)
	for _, a := range gateAnchors(string(b.raw)) {
		addAnchorWithComponents(set, a)
	}
	for _, a := range gateAnchors(SourceIdentity(b.tool, b.query)) {
		addAnchorWithComponents(set, a)
	}
	return set
}

// scopeCoveredByBase — true, ak JEDNA báza (set) pokrýva všetky SCOPE kotvy
// claimu (tie, čo sú prítomné aspoň v jednej báze — present); chýbajúca target
// kotva (present=false) sa preskakuje — je neprítomná všade (overené
// volajúcim: práve jedna). Vakuové scope (žiadna scope kotva) volajúci
// vylučuje pred volaním (D1/S4) — tu by inak vrátila true.
func scopeCoveredByBase(claimAnchors []domain.Anchor, present, set map[string]bool) bool {
	for _, a := range claimAnchors {
		key := anchorKey(a)
		if !present[key] {
			continue
		}
		if !set[key] {
			return false
		}
	}
	return true
}

// ApplyDowngrade — aplikuj verdikty na report (ROOT CAUSE → REJECTED CLAIM).
//
// Každý FAIL claim: klasifikuje sa na ROZHODOVACIU alebo OKRAJOVÚ vetvu
// (review finding D1)
//   - rozhodovacia vetva (claim zdieľa evidence id s root_cause.EvidenceIDs;
//     prázdne root_cause.EvidenceIDs → všetky claimy sú rozhodovacia vetva =
//     dnešné správanie): odstráni sa z claims[] a pridá do rejected_claims[]
//     so statusom REJECTED_CLAIM (elimination_reason = Verdict.Detail;
//     evidence_ids aj quoted_evidence zachované — forenzná stopa). Claim NIE JE
//     hypotéza (N5/N8): ostáva MIMO hypotheses[], aby neskresľoval počet
//     survivors (Q7 #204) — review finding #209 D3 (§4.3 N5/N8, HYBRID).
//   - okrajová vetva (AK-5): claim sa ZAHODÍ (nie rejected_claims), do
//     report.History.Timeline pribudne `claim_dropped: ... reason=
//     peripheral_citation_fail` a verdikt sa NEMENÍ (žiadna demócia len pre
//     okrajový claim).
//
// Ak zlyhal aspoň jeden claim ROZHODOVACEJ vetvy a root_cause.status bol
// PROVEN, klesne na UNRESOLVED (vrstvená obrana #83) — agregátna semantika
// ostáva: demócia je viazaná na rozhodovaciu vetvu, nie na počet failov.
//
// Návrat: upravený report + príznak zmeny (true ak aspoň jeden claim zlyhal).
// PASS report (alebo prázdne claims[]) → report nezmenený, changed=false.
func ApplyDowngrade(report agentloop.FinalReport, verdicts []Verdict) (agentloop.FinalReport, bool) {
	return applyDowngrade(report, verdicts, context.Background(), nil)
}

// ApplyDowngradeObserved — ApplyDowngrade + metrická observácia okrajových
// dropov (review finding AK-5). Recorder je existujúci agentloop
// CitationRepairRecorder seam (nil = no-op, nil-seam kultúra), takže
// gnothective_citation_claim_dropped_total{reason="peripheral_citation_fail"}
// rastie z rovnakej cesty ako repair dropy a audit (History.Timeline) a
// metrika sa nemôžu rozísť. Citation balík NESMIE importovať telemetry
// (vrstvenie §4.5) — preto seam, nie priama metrika.
func ApplyDowngradeObserved(report agentloop.FinalReport, verdicts []Verdict,
	ctx context.Context, rec agentloop.CitationRepairRecorder) (agentloop.FinalReport, bool) {
	return applyDowngrade(report, verdicts, ctx, rec)
}

// applyDowngrade — telo oboch vstupných bodov; klasifikácia vetiev je
// extrahovaná do IsDecisionBranchClaim / dropPeripheralClaim, aby funkcia
// ostala pod complexity limitom (gocyclo 15 — táto oblasť ho už raz prekročila).
func applyDowngrade(report agentloop.FinalReport, verdicts []Verdict, ctx context.Context,
	rec agentloop.CitationRepairRecorder) (agentloop.FinalReport, bool) {
	failed := make(map[int]Verdict, len(verdicts))
	anyFail := false
	for _, v := range verdicts {
		if !v.Pass {
			failed[v.ClaimIndex] = v
			anyFail = true
		}
	}
	if !anyFail {
		return report, false
	}

	rootIDs := report.RootCause.EvidenceIDs
	newClaims := make([]agentloop.Claim, 0, len(report.Claims))
	rejected := append([]agentloop.Hypothesis(nil), report.RejectedClaims...)
	decisionBranchFail := false
	for i, cl := range report.Claims {
		fv, ok := failed[i]
		if !ok {
			newClaims = append(newClaims, cl)
			continue
		}
		if !IsDecisionBranchClaim(cl, rootIDs) {
			report = dropPeripheralClaim(report, i, cl, ctx, rec)
			continue
		}
		decisionBranchFail = true
		rejected = append(rejected, rejectedClaim(i, cl, fv))
	}

	report.Claims = newClaims
	report.RejectedClaims = rejected
	if decisionBranchFail {
		// review finding (AK-4 + pravidlo 5): PROVEN → UNRESOLVED je downgrade —
		// ide cez jediný downgrade helper (status + confidence penalty). Verdict_reason
		// segment skladá volajúci adaptér (D5, rovnaký vzor ako pri D13 flipe).
		// review finding: segment NENESIE claim_index ani evidence_id —
		// odmietnuté claimy sú v rejected_claims[] (elimination_reason = detail),
		// takže verdict_reason neodkazuje na claim/evidence mimo záverečných
		// claims[] a verdikt ostáva re-konštruovateľný z uloženého reportu.
		agentloop.DowngradeRootCause(&report, agentloop.StatusUnresolved,
			VerdictReasonCitationGateDowngrade, VerdictReasonCitationGateDowngrade)
	}
	return report, true
}

// VerdictReasonCitationGateDowngrade — review finding: verdict_reason
// segment pre demóciu PROVEN→UNRESOLVED spôsobenú FAIL claimom rozhodovacej
// vetvy. Bez claim_index a evidence_id (tie nesú rejected_claims[]) — presne
// to je kontrakt AK „failure musí byť dohľadateľný z uloženého reportu";
// per-claim detail ostáva v rejected_claims[].elimination_reason.
const VerdictReasonCitationGateDowngrade = "downgrade: citation gate FAIL claimov"

// ClaimDropReasonPeripheralCitationFail — bounded dôvod zahodenia okrajového
// claimu (review finding AK-5). Je to ZÁROVEŇ label metriky
// gnothective_citation_claim_dropped_total aj reason v auditnom riadku
// History.Timeline — jediný zdroj pravdy, aby sa audit a counter nemohli
// rozísť (rovnaká kultúra ako claimDropFailureClass v review finding). Zrkadlo
// telemetry.CitationRepairReasonPeripheralCitationFail (pin v cmd).
const ClaimDropReasonPeripheralCitationFail = "peripheral_citation_fail"

// IsDecisionBranchClaim — D1 (review finding AK-5): claim patrí do
// ROZHODOVACEJ vetvy, keď zdieľa aspoň jeden evidence id s
// root_cause.EvidenceIDs. Prázdne root_cause.EvidenceIDs → VŠETKY claimy sú
// rozhodovacia vetva (dnešné správanie ostáva zachované — bez kotevnej
// množiny nemožno okrajovosť určiť, takže sa nič nezahadzuje).
func IsDecisionBranchClaim(cl agentloop.Claim, rootEvidenceIDs []string) bool {
	if len(rootEvidenceIDs) == 0 {
		return true
	}
	root := make(map[string]struct{}, len(rootEvidenceIDs))
	for _, id := range rootEvidenceIDs {
		root[id] = struct{}{}
	}
	for _, id := range cl.EvidenceIDs {
		if _, ok := root[id]; ok {
			return true
		}
	}
	return false
}

// rejectedClaim — claim → REJECTED_CLAIM hypotéza (review finding #209; forenzná stopa
// elimination_reason + quoted_evidence + evidence_ids). Extrahované z cyklu
// ApplyDowngrade (funlen/gocyclo).
func rejectedClaim(i int, cl agentloop.Claim, fv Verdict) agentloop.Hypothesis {
	return agentloop.Hypothesis{
		ID:          fmt.Sprintf("claim-%d", i+1),
		Text:        cl.Text,
		Status:      agentloop.StatusRejectedClaim,
		EvidenceIDs: cl.EvidenceIDs,
		// S-7 (requirement): forenzná stopa — ktoré quoted_evidence
		// gate odmietol (audit trail „prečo claim zlyhal"; M8 #207).
		QuotedEvidence:    append([]string(nil), cl.QuotedEvidence...),
		EliminationReason: fv.Detail(),
	}
}

// claimDropAuditTextChars — koľko znakov (RUN) claim textu nesie auditný
// riadok claim_dropped (review finding AK-5). Zrkadlí agentloop claimDropAuditTextChars
// (review finding S3c, 120) — citation nemôže použiť agentloop helper (unexported
// quorum.go), takže lokálna kópia so ROVNAKÝMI sémantikami: auditný riadok
// má v oboch producentoch rovnaký tvar aj rovnaké skrátenie.
const claimDropAuditTextChars = 120

// truncateAuditText — rune-safe skrátenie na maxChars + marker (rovnomocný
// agentloop.truncateChars: krátky reťazec alebo maxChars<=0 vracia vstup).
func truncateAuditText(s string, maxChars int) string {
	if maxChars <= 0 || len([]rune(s)) <= maxChars {
		return s
	}
	return string([]rune(s)[:maxChars]) + "... [excerpt truncated]"
}

// dropPeripheralClaim — okrajový FAIL claim (review finding AK-5): claim sa ZAHODÍ
// (neide do rejected_claims — nie je to demócia verdiktu, len šum v tele
// notifikácie), do History.Timeline pribudne auditný riadok v tvare review finding
// (`claim_dropped: index=%d text=%q reason=%s`, text skrátený na
// claimDropAuditTextChars znakov — DLHÝ claim z LLM reportu nesmie nafúknuť
// audit) a ak je zapojený recorder, +1 do claim-drop countera s bounded
// dôvodom.
func dropPeripheralClaim(report agentloop.FinalReport, i int, cl agentloop.Claim,
	ctx context.Context, rec agentloop.CitationRepairRecorder) agentloop.FinalReport {
	timeline := append([]string(nil), report.History.Timeline...)
	timeline = append(timeline, fmt.Sprintf("claim_dropped: index=%d text=%q reason=%s",
		i, truncateAuditText(cl.Text, claimDropAuditTextChars), ClaimDropReasonPeripheralCitationFail))
	report.History.Timeline = timeline
	if rec != nil {
		rec.RecordClaimDrop(ctx, ClaimDropReasonPeripheralCitationFail)
	}
	return report
}

// LoadThreshold — threshold z env GNOT_CITATION_THRESHOLD (default 0.95).
//
// Semantika (F-403 „konfigurovateľné", nie fail-fast): neprítomná/nepovinná
// premenná → default; prítomná ale neplatná hodnota (nie float, NaN, ±Inf,
// mimo <0,1>) → default + WARN log (log nie je nil-safe). Na rozdiel od
// config.Load NIE JE to fatálna chyba štartu — gate má svoj vlastný fallback.
func LoadThreshold(lookup func(string) (string, bool), log investigate.Logger) float64 {
	if lookup == nil {
		lookup = os.LookupEnv
	}
	raw, present := lookup(EnvThreshold)
	if !present {
		return DefaultThreshold
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		warnThreshold(log, "is present but empty")
		return DefaultThreshold
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		warnThreshold(log, fmt.Sprintf("must be a number in 0..1, got %q", raw))
		return DefaultThreshold
	}
	if math.IsNaN(v) || v < 0 || v > 1 {
		warnThreshold(log, fmt.Sprintf("must be in 0..1, got %q", raw))
		return DefaultThreshold
	}
	return v
}

func warnThreshold(log investigate.Logger, detail string) {
	if log == nil {
		return
	}
	log.Warn("citation_threshold_invalid", map[string]any{
		"env":    EnvThreshold,
		"detail": detail,
		"used":   DefaultThreshold,
	})
}

// Modified by AI Kilo, used model gti-litellm/ornith-1.5 (review finding S4/AK-5: ApplyDowngradeObserved + applyDowngrade per-claim klasifikácia — IsDecisionBranchClaim (D1: claim ∩ root_cause.evidence_ids; prázdne root ids = všetko rozhodovacia vetva), rejectedClaim extrakcia, dropPeripheralClaim (zahodenie + claim_dropped audit v tvare review finding s truncation + RecordClaimDrop cez agentloop.CitationRepairRecorder nil-seam), ClaimDropReasonPeripheralCitationFail; demócia ostáva viazaná na rozhodovaciu vetvu)
// Generated/modified by AI Kilo, used model litellm/ornith-1.5
