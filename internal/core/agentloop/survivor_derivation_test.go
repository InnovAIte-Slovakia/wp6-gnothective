package agentloop

import (
	"reflect"
	"testing"
)

// verifiedSet — testovací helper: množina overených evidence ID.
func verifiedSet(ids ...string) map[string]bool {
	set := make(map[string]bool, len(ids))
	for _, id := range ids {
		set[id] = true
	}
	return set
}

// absenceSet — testovací helper: množina evidence ID klasifikovaných ako
// absencia (#204 rezíduum 1a).
func absenceSet(ids ...string) map[string]struct{} {
	set := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		set[id] = struct{}{}
	}
	return set
}

// seedSet — testovací helper: množina evidence ID klasifikovaných ako
// META/SEED (review finding): produkčne len cluster_context_seed riadky.
func seedSet(ids ...string) map[string]struct{} {
	set := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		set[id] = struct{}{}
	}
	return set
}

// toolErrSet — testovací helper: množina evidence ID klasifikovaných ako
// tool_error obálky (review finding): produkčne riadky, ktorých uložený
// payload je E14 obálka (agentloop.ToolErrorEnvelopeType).
func toolErrSet(ids ...string) map[string]struct{} {
	set := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		set[id] = struct{}{}
	}
	return set
}

// survivorVerdictCase — jeden riadok tabuľky pre TestDeriveSurvivorVerdict.
type survivorVerdictCase struct {
	name          string
	hypotheses    []Hypothesis
	verified      map[string]bool
	absence       map[string]struct{}
	failures      []string
	wantStatus    string
	wantSurvivors int
	wantRepaired  int
	wantEffective int
	wantLifecycle bool
	wantDecisive  []string
	// conclusiveAbsence — review finding: konkluzívna podmnožina absence
	// (falsifies_existence/closed_world). nil = žiadny konkluzívny klasifikátor
	// (správanie pred review finding).
	conclusiveAbsence map[string]struct{}
	// wantReason — review finding: stabilný reason marker pri UNPROVEN z
	// pravidla „survivor musí mať ≥1 pozitívny dôkaz".
	wantReason string
	// seeds — review finding: ID klasifikované ako META/SEED (dáta z cmd
	// adaptéra). nil = žiadne seed ID (pôvodné správanie pre všetky staré
	// prípady tabuľky).
	seeds map[string]struct{}
	// toolErrors — review finding: ID klasifikované ako tool_error obálka
	// (dáta z cmd adaptéra). nil = žiadna tool_error klasifikácia (pôvodné
	// správanie pre všetky staré prípady tabuľky).
	toolErrors map[string]struct{}
}

func TestDeriveSurvivorVerdict(t *testing.T) {
	cases := []survivorVerdictCase{
		{
			name:       "nil hypotheses → žiadny lifecycle, žiadny verdikt",
			hypotheses: nil,
			verified:   verifiedSet("ev-1"),
		},
		{
			name:       "prázdne hypotheses → žiadny lifecycle, žiadny verdikt",
			hypotheses: []Hypothesis{},
			verified:   verifiedSet("ev-1"),
		},
		{
			// review finding: prázdny Status pri hypotézach s nekanonickým
			// statusom bol fail-open (adapter nechal root_cause.status na
			// modelovej hodnote PROVEN). Fail-closed: UNRESOLVED + marker,
			// HasLifecycle=true → verdikt sa aplikuje.
			name: "hypotézy bez lifecycle statusov → UNRESOLVED + unknown_hypothesis_status (ER-59 fail-closed)",
			hypotheses: []Hypothesis{
				{ID: "H1", Status: StatusUnresolved, EvidenceIDs: []string{"ev-1"}},
				{ID: "H2", Status: "", EvidenceIDs: []string{"ev-2"}},
			},
			verified:      verifiedSet("ev-1", "ev-2"),
			wantStatus:    StatusUnresolved,
			wantLifecycle: true,
			wantDecisive:  []string{},
			wantReason:    ReasonUnknownHypothesisStatus,
		},
		{
			name: "0 survivorov (všetky eliminácie podložené) → ELIMINATED_ALL (R2)",
			hypotheses: []Hypothesis{
				{ID: "H1", Status: "ELIMINATED", EliminatedBy: []string{"ev-1"}},
				{ID: "H2", Status: "ELIMINATED", EliminatedBy: []string{"ev-2"}},
			},
			verified:      verifiedSet("ev-1", "ev-2"),
			wantStatus:    StatusEliminatedAll,
			wantLifecycle: true,
			wantReason:    ReasonEliminatedAllBacked,
		},
		{
			name: "1 survivor bez eliminácií → PROVEN (decisive = jeho evidence_ids)",
			hypotheses: []Hypothesis{
				{ID: "H1", Status: StatusProven, EvidenceIDs: []string{"ev-2", "ev-1"}},
			},
			verified:      verifiedSet("ev-1", "ev-2"),
			wantStatus:    StatusProven,
			wantSurvivors: 1,
			wantEffective: 1,
			wantLifecycle: true,
			wantDecisive:  []string{"ev-1", "ev-2"},
		},
		{
			name: "1 survivor + podložená eliminácia → PROVEN + decisive (survivor ∪ eliminated_by)",
			hypotheses: []Hypothesis{
				{ID: "H1", Status: StatusProven, EvidenceIDs: []string{"ev-3"}},
				{ID: "H2", Status: "ELIMINATED", EvidenceIDs: []string{"ev-1"}, EliminatedBy: []string{"ev-1"}},
			},
			verified:      verifiedSet("ev-1", "ev-3"),
			wantStatus:    StatusProven,
			wantSurvivors: 1,
			wantEffective: 1,
			wantLifecycle: true,
			wantDecisive:  []string{"ev-1", "ev-3"},
		},
		{
			name: "1 survivor + citation_failures → UNRESOLVED (PROVEN blokované), bez decisive",
			hypotheses: []Hypothesis{
				{ID: "H1", Status: StatusProven, EvidenceIDs: []string{"ev-1"}},
			},
			verified:      verifiedSet("ev-1"),
			failures:      []string{"excerpt_mismatch"},
			wantStatus:    StatusUnresolved,
			wantSurvivors: 1,
			wantEffective: 1,
			wantLifecycle: true,
		},
		{
			name: "2 survivori → UNPROVEN, bez decisive",
			hypotheses: []Hypothesis{
				{ID: "H1", Status: StatusProven, EvidenceIDs: []string{"ev-1"}},
				{ID: "H2", Status: StatusActive, EvidenceIDs: []string{"ev-2"}},
			},
			verified:      verifiedSet("ev-1", "ev-2"),
			wantStatus:    StatusUnproven,
			wantSurvivors: 2,
			wantEffective: 2,
			wantLifecycle: true,
		},
		{
			name: "3 survivori s overenými dôkazmi → UNPROVEN, bez decisive",
			hypotheses: []Hypothesis{
				{ID: "H1", Status: StatusProven, EvidenceIDs: []string{"ev-1"}},
				{ID: "H2", Status: StatusActive, EvidenceIDs: []string{"ev-2"}},
				{ID: "H3", Status: hypothesisStatusSurvived, EvidenceIDs: []string{"ev-3"}},
			},
			verified:      verifiedSet("ev-1", "ev-2", "ev-3"),
			wantStatus:    StatusUnproven,
			wantSurvivors: 3,
			wantEffective: 3,
			wantLifecycle: true,
		},
		{
			// #204-r2: zero-evidence survivori nie sú podložení — nesmú
			// vygenerovať UNPROVEN („cenný nález") ani PROVEN.
			name: "3 survivori bez dôkazov → UNRESOLVED (survivor backing)",
			hypotheses: []Hypothesis{
				{ID: "H1", Status: StatusProven},
				{ID: "H2", Status: StatusActive},
				{ID: "H3", Status: hypothesisStatusSurvived},
			},
			verified:      verifiedSet(),
			wantStatus:    StatusUnresolved,
			wantSurvivors: 3,
			wantEffective: 3,
			wantLifecycle: true,
		},
		{
			// (a) jediný survivor bez jediného evidence_id.
			name:          "jediný survivor bez dôkazov → UNRESOLVED (nikdy PROVEN)",
			hypotheses:    []Hypothesis{{ID: "H1", Status: StatusActive}},
			verified:      verifiedSet("ev-1"),
			wantStatus:    StatusUnresolved,
			wantSurvivors: 1,
			wantEffective: 1,
			wantLifecycle: true,
		},
		{
			// (b) MIXED strict (user-locked): podložený survivor + zero-evidence
			// survivor → UNRESOLVED, nie UNPROVEN.
			name: "MIXED: 1 podložený + 1 zero-evidence survivor → POTENTIAL_CANDIDATE (R4)",
			hypotheses: []Hypothesis{
				{ID: "H1", Status: StatusActive, EvidenceIDs: []string{"ev-1"}},
				{ID: "H2", Status: StatusActive},
			},
			verified:      verifiedSet("ev-1"),
			wantStatus:    StatusPotentialCandidate,
			wantSurvivors: 2,
			wantEffective: 2,
			wantLifecycle: true,
			wantReason:    ReasonPotentialCandidate,
		},
		{
			name: "nepodložená eliminácia sa repairuje na survivora bez dôkazu (1 → 2) → POTENTIAL_CANDIDATE (R4)",
			hypotheses: []Hypothesis{
				{ID: "H1", Status: StatusProven, EvidenceIDs: []string{"ev-1"}},
				{ID: "H2", Status: "ELIMINATED"},
			},
			verified:      verifiedSet("ev-1"),
			wantStatus:    StatusPotentialCandidate,
			wantSurvivors: 1,
			wantRepaired:  1,
			wantEffective: 2,
			wantLifecycle: true,
			wantReason:    ReasonPotentialCandidate,
		},
		{
			name: "0 statusových survivorov + repair jednej eliminácie → PROVEN (decisive z repairnutej)",
			hypotheses: []Hypothesis{
				{ID: "H1", Status: "ELIMINATED", EvidenceIDs: []string{"ev-4"}, EliminatedBy: []string{"ghost-1"}},
			},
			verified:      verifiedSet("ev-4"),
			wantStatus:    StatusProven,
			wantRepaired:  1,
			wantEffective: 1,
			wantLifecycle: true,
			wantDecisive:  []string{"ev-4"},
		},
		{
			name: "eliminated_by s fantómovým ID sa NEzachraňuje evidence_ids fallbackom → repair (R4)",
			hypotheses: []Hypothesis{
				{ID: "H1", Status: StatusProven, EvidenceIDs: []string{"ev-1"}},
				{ID: "H2", Status: "ELIMINATED", EvidenceIDs: []string{"ev-9"}, EliminatedBy: []string{"ghost-1"}},
			},
			verified:      verifiedSet("ev-1", "ev-9"),
			wantStatus:    StatusPotentialCandidate,
			wantSurvivors: 1,
			wantRepaired:  1,
			wantEffective: 2,
			wantLifecycle: true,
			wantReason:    ReasonPotentialCandidate,
		},
		{
			// RC-F (review finding, §E2.7): eliminácia bez
			// eliminated_by sa NESMIE zavesiť na cudzí overený dôkaz —
			// pozitívny záznam nie je protidôkaz. Repair na survivora →
			// 2 efektívni survivori → UNPROVEN (PROVEN padá).
			name: "RC-F: eliminácia bez eliminated_by s cudzím overeným evidence_id = NEPODLOŽENÁ → repair (R4)",
			hypotheses: []Hypothesis{
				{ID: "H1", Status: StatusProven, EvidenceIDs: []string{"ev-1"}},
				{ID: "H2", Status: "ELIMINATED", EvidenceIDs: []string{"ev-2"}},
			},
			verified:      verifiedSet("ev-1", "ev-2"),
			wantStatus:    StatusPotentialCandidate,
			wantSurvivors: 1,
			wantRepaired:  1,
			wantEffective: 2,
			wantLifecycle: true,
			wantDecisive:  []string{},
			wantReason:    ReasonPotentialCandidate,
		},
		{
			// RC-F zrušil fallback; tento prípad ostáva rovnaký aj po RC-F
			// (eliminácia nemá žiadny overený dôkaz) — repairovaný survivor bez
			// overeného evidence_id nesmie držať UNPROVEN (#204-r2).
			name: "eliminácia bez overeného evidence_id = nepodložená → repair → POTENTIAL_CANDIDATE (R4)",
			hypotheses: []Hypothesis{
				{ID: "H1", Status: StatusProven, EvidenceIDs: []string{"ev-1"}},
				{ID: "H2", Status: "ELIMINATED", EvidenceIDs: []string{"ev-9"}},
			},
			verified:      verifiedSet("ev-1"),
			wantStatus:    StatusPotentialCandidate,
			wantSurvivors: 1,
			wantRepaired:  1,
			wantEffective: 2,
			wantLifecycle: true,
			wantReason:    ReasonPotentialCandidate,
		},
		{
			name: "case-insensitive statusy ( Active / Proven / eliminated / survived ) s podloženými dôkazmi",
			hypotheses: []Hypothesis{
				{ID: "H1", Status: " active ", EvidenceIDs: []string{"ev-2"}},
				{ID: "H2", Status: "Proven", EvidenceIDs: []string{"ev-3"}},
				// RC-F: eliminácia MUSÍ deklarovať protidôkaz (eliminated_by),
				// inak ju derivačná aritmetika vráti medzi survivorov.
				{ID: "H3", Status: " ELIMINATED ", EvidenceIDs: []string{"ev-1"}, EliminatedBy: []string{"ev-1"}},
				{ID: "H4", Status: "survived", EvidenceIDs: []string{"ev-4"}},
			},
			verified:      verifiedSet("ev-1", "ev-2", "ev-3", "ev-4"),
			wantStatus:    StatusUnproven,
			wantSurvivors: 3,
			wantEffective: 3,
			wantLifecycle: true,
		},
		{
			name: "nil verified set → eliminated_by sa nedá overiť → repair → UNRESOLVED (repairovaný survivor bez dôkazu)",
			hypotheses: []Hypothesis{
				{ID: "H1", Status: "ELIMINATED", EliminatedBy: []string{"ev-1"}},
			},
			verified:      nil,
			wantStatus:    StatusUnresolved,
			wantRepaired:  1,
			wantEffective: 1,
			wantLifecycle: true,
			wantDecisive:  []string{},
		},
		{
			name: "decisive je sort+unique (duplicity medzi survivorom a eliminated_by)",
			hypotheses: []Hypothesis{
				{ID: "H1", Status: StatusProven, EvidenceIDs: []string{"ev-2", "ev-1", "ev-2"}},
				{ID: "H2", Status: "ELIMINATED", EliminatedBy: []string{"ev-1", "ev-3"}},
			},
			verified:      verifiedSet("ev-1", "ev-2", "ev-3"),
			wantStatus:    StatusProven,
			wantSurvivors: 1,
			wantEffective: 1,
			wantLifecycle: true,
			wantDecisive:  []string{"ev-1", "ev-2", "ev-3"},
		},
		{
			// (i) #204 rezíduum 1a — legacy vetva: jediný „protidôkaz" je
			// absence obálka. Absencia nie je protidôkaz (I1) → repair na
			// survivora; obaja efektívni survivori sú podložení (H1 ev-1,
			// repairovaný H2 ev-abs) → UNPROVEN (2 efektívni).
			name: "legacy eliminácia podložená IBA absence ID → repair → POTENTIAL_CANDIDATE (R4)",
			hypotheses: []Hypothesis{
				{ID: "H1", Status: StatusProven, EvidenceIDs: []string{"ev-1"}},
				{ID: "H2", Status: "ELIMINATED", EvidenceIDs: []string{"ev-abs"}},
			},
			verified:      verifiedSet("ev-1", "ev-abs"),
			absence:       absenceSet("ev-abs"),
			wantStatus:    StatusPotentialCandidate,
			wantSurvivors: 1,
			wantRepaired:  1,
			wantEffective: 2,
			wantLifecycle: true,
			wantReason:    ReasonPotentialCandidate,
		},
		{
			// (ii) explicit eliminated_by vetva: absence ID v eliminated_by
			// NESMIE byť „zachránené" reálnym overeným evidence_id hypotézy —
			// deklarácia je autoritatívna, fallback sa neuplatní → repair.
			name: "eliminated_by obsahuje IBA absence ID (reálne ID len v evidence_ids) → repair → POTENTIAL_CANDIDATE (R4)",
			hypotheses: []Hypothesis{
				{ID: "H1", Status: StatusProven, EvidenceIDs: []string{"ev-1"}},
				{ID: "H2", Status: "ELIMINATED", EvidenceIDs: []string{"ev-2"}, EliminatedBy: []string{"ev-abs"}},
			},
			verified:      verifiedSet("ev-1", "ev-2", "ev-abs"),
			absence:       absenceSet("ev-abs"),
			wantStatus:    StatusPotentialCandidate,
			wantSurvivors: 1,
			wantRepaired:  1,
			wantEffective: 2,
			wantLifecycle: true,
			wantReason:    ReasonPotentialCandidate,
		},
		{
			// (iii) review finding ZUŽUJE pôvodnú I2 pozitívnu kontrolu
			// absence-cited survivor ostáva PODLOŽENÝ (IsSurvivorBacked), ale
			// bez jediného POZITÍVNEHO dôkazu nesie verdikt UNPROVEN s reason
			// markerom — absencia sama neunesie záver (komisia 3/3).
			name: "absence-cited survivor bez pozitívneho dôkazu → UNPROVEN (no_positive_survivor_support)",
			hypotheses: []Hypothesis{
				{ID: "H1", Status: StatusProven, EvidenceIDs: []string{"ev-abs"}},
			},
			verified:      verifiedSet("ev-abs"),
			absence:       absenceSet("ev-abs"),
			wantStatus:    StatusUnproven,
			wantSurvivors: 1,
			wantEffective: 1,
			wantLifecycle: true,
			wantDecisive:  []string{},
			wantReason:    ReasonNoPositiveSurvivorSupport,
		},
		{
			// review finding: KONKLUZÍVNA absencia elimináciu podloží, ale survivor ju
			// ako pozitívny dôkaz neberie (vyvracia, nepotvrdzuje) → UNPROVEN.
			name: "absence-cited survivor s konkluzívnou absenciou → UNPROVEN (konkluzívnosť nie je pozitivita)",
			hypotheses: []Hypothesis{
				{ID: "H1", Status: StatusProven, EvidenceIDs: []string{"ev-abs"}},
			},
			verified:          verifiedSet("ev-abs"),
			absence:           absenceSet("ev-abs"),
			conclusiveAbsence: absenceSet("ev-abs"),
			wantStatus:        StatusUnproven,
			wantSurvivors:     1,
			wantEffective:     1,
			wantLifecycle:     true,
			wantDecisive:      []string{},
			wantReason:        ReasonNoPositiveSurvivorSupport,
		},
		{
			// review finding vetva „s elimináciami": absencia citovaná
			// survivorom nie je pozitívny dôkaz ani vtedy, keď report nesie
			// podloženú elimináciu (eliminated_by = reálny overený protidôkaz).
			name: "absence-cited survivor + podložená eliminácia → UNPROVEN (no_positive_survivor_support)",
			hypotheses: []Hypothesis{
				{ID: "H1", Status: StatusProven, EvidenceIDs: []string{"ev-abs"}},
				{ID: "H2", Status: "ELIMINATED", EliminatedBy: []string{"ev-1"}},
			},
			verified:      verifiedSet("ev-abs", "ev-1"),
			absence:       absenceSet("ev-abs"),
			wantStatus:    StatusUnproven,
			wantSurvivors: 1,
			wantEffective: 1,
			wantLifecycle: true,
			wantDecisive:  []string{},
			wantReason:    ReasonNoPositiveSurvivorSupport,
		},
		{
			// review finding pozitívna kontrola: survivor s reálnym dôkazom +
			// eliminácia podložená KONKLUZÍVNOU absenciou → PROVEN.
			name: "survivor s pozitívnym dôkazom + eliminácia podložená konkluzívnou absenciou → PROVEN",
			hypotheses: []Hypothesis{
				{ID: "H1", Status: StatusProven, EvidenceIDs: []string{"ev-1"}},
				{ID: "H2", Status: "ELIMINATED", EliminatedBy: []string{"ev-abs"}},
			},
			verified:          verifiedSet("ev-1", "ev-abs"),
			absence:           absenceSet("ev-abs"),
			conclusiveAbsence: absenceSet("ev-abs"),
			wantStatus:        StatusProven,
			wantSurvivors:     1,
			wantEffective:     1,
			wantLifecycle:     true,
			wantDecisive:      []string{"ev-1"},
		},
		{
			// (iv) zmiešaný eliminated_by: reálne overené ID elimináciu podloží
			// (bežná aritmetika), absence ID sa však nesmie objaviť v decisive
			// protidôkaze. Survivor nesie POZITÍVNY dôkaz — pod review finding by
			// absence-cited survivor padol na UNPROVEN a purity assert by
			// stratil zmysel (pôvodný fixture preto dostal ev-both).
			name: "eliminácia podložená reálnym ID + survivor s pozitívnym dôkazom → PROVEN, absence mimo decisive eliminated_by",
			hypotheses: []Hypothesis{
				{ID: "H1", Status: StatusProven, EvidenceIDs: []string{"ev-both"}},
				{ID: "H2", Status: "ELIMINATED", EliminatedBy: []string{"ev-abs", "ev-1"}},
			},
			verified:      verifiedSet("ev-abs", "ev-1", "ev-both"),
			absence:       absenceSet("ev-abs"),
			wantStatus:    StatusProven,
			wantSurvivors: 1,
			wantEffective: 1,
			wantLifecycle: true,
			wantDecisive:  []string{"ev-1", "ev-both"},
		},
		{
			// review finding komisia: 9f81cd52-shaped — dve eliminácie
			// podložené IBA vacuous absenciou (restarts/pod phase 0 series bez
			// pozorovaného podmetu) sa repaireujú na survivorov; 3 efektívni
			// survivori → UNPROVEN. Mechanizmus je pravidlo ≥2 survivori (H1
			// má pozitívny dôkaz), NIE nové no-positive pravidlo.
			name: "9f81cd52-shaped: dve vacuous-absence eliminácie → repair → POTENTIAL_CANDIDATE (R4)",
			hypotheses: []Hypothesis{
				{ID: "H1", Status: StatusProven, EvidenceIDs: []string{"ev-ctx"}},
				{ID: "H2", Status: "ELIMINATED", EvidenceIDs: []string{"ev-vac1"}},
				{ID: "H3", Status: "ELIMINATED", EvidenceIDs: []string{"ev-vac2"}},
			},
			verified:          verifiedSet("ev-ctx", "ev-vac1", "ev-vac2"),
			absence:           absenceSet("ev-vac1", "ev-vac2"),
			conclusiveAbsence: absenceSet(),
			wantStatus:        StatusPotentialCandidate,
			wantSurvivors:     1,
			wantRepaired:      2,
			wantEffective:     3,
			wantLifecycle:     true,
			wantDecisive:      []string{},
			wantReason:        ReasonPotentialCandidate,
		},
		{
			// f05959e3-shaped (komisia 3/3, PROVEN zostáva): eliminácia H1
			// podložená reálnym pozitívnym dôkazom (pod ready=1), eliminácia H2
			// podložená KONKLUZÍVNOU absenciou („anchor IP appears in logs" →
			// 0 entries, podmet 198.51.100.12 pozorovaný); survivor H3 má
			// pozitívne dôkazy → PROVEN.
			name: "f05959e3-shaped: pozitívna + konkluzívna eliminácia, pozitívny survivor → PROVEN",
			hypotheses: []Hypothesis{
				// RC-F: eliminácie deklarujú protidôkaz explicitne (bez toho by
				// ich aritmetika vrátila medzi survivorov).
				{ID: "H1", Status: "ELIMINATED", EvidenceIDs: []string{"ev-ready"}, EliminatedBy: []string{"ev-ready"}},
				{ID: "H3", Status: StatusProven, EvidenceIDs: []string{"ev-count", "ev-ctx"}},
				{ID: "H2", Status: "ELIMINATED", EvidenceIDs: []string{"ev-abs-ip"}, EliminatedBy: []string{"ev-abs-ip"}},
			},
			verified:          verifiedSet("ev-ready", "ev-abs-ip", "ev-count", "ev-ctx"),
			absence:           absenceSet("ev-abs-ip"),
			conclusiveAbsence: absenceSet("ev-abs-ip"),
			wantStatus:        StatusProven,
			wantSurvivors:     1,
			wantEffective:     1,
			wantLifecycle:     true,
			// RC-F: decisive nesie aj overené eliminated_by ID podložených
			// eliminácií (ev-abs-ip je absence → vylúčené, ev-ready ostáva).
			wantDecisive: []string{"ev-count", "ev-ctx", "ev-ready"},
		},
		{
			// review finding AK-1: jediný survivor má ako evidence_id LEN
			// cluster_context_seed riadok (fixtúra 01a1abfd: statement o
			// chýbajúcich CRD, dôkaz = 2× seed). Seed ID je overené (dostalo sa
			// do verified setu cez PASS claim), ale nesmie podložiť survivora →
			// unbacked → UNRESOLVED, nikdy PROVEN.
			name:          "ER-71 AK-1: jediný survivor backed len seedom → UNRESOLVED (nikdy PROVEN)",
			hypotheses:    []Hypothesis{{ID: "H1", Status: hypothesisStatusSurvived, EvidenceIDs: []string{"ev-seed-cluster"}}},
			verified:      verifiedSet("ev-seed-cluster"),
			seeds:         seedSet("ev-seed-cluster"),
			wantStatus:    StatusUnresolved,
			wantSurvivors: 1,
			wantEffective: 1,
			wantLifecycle: true,
			wantDecisive:  []string{},
		},
		{
			// review finding AK-1 parity (opt-in): tá istá fixtúra BEZ seed množiny
			// (nil = volajúci nemá Tool klasifikáciu) → pôvodné správanie:
			// seed-cited survivor je backed → PROVEN s decisive ID. Vylúčenie
			// je dátové, nie globálna zmena definície.
			name:          "ER-71 AK-1 parity: seeds=nil → seed-cited survivor PROVEN (pôvodné správanie)",
			hypotheses:    []Hypothesis{{ID: "H1", Status: hypothesisStatusSurvived, EvidenceIDs: []string{"ev-seed-cluster"}}},
			verified:      verifiedSet("ev-seed-cluster"),
			wantStatus:    StatusProven,
			wantSurvivors: 1,
			wantEffective: 1,
			wantLifecycle: true,
			wantDecisive:  []string{"ev-seed-cluster"},
		},
		{
			// review finding AK-1: seed + reálny dôkaz → backed reálnym ID; seed sa
			// nikdy neuvádza ako decisive.
			name:          "ER-71 AK-1: survivor so seed + reálnym dôkazom → PROVEN, decisive bez seedu",
			hypotheses:    []Hypothesis{{ID: "H1", Status: hypothesisStatusSurvived, EvidenceIDs: []string{"ev-seed-cluster", "ev-real-crd"}}},
			verified:      verifiedSet("ev-seed-cluster", "ev-real-crd"),
			seeds:         seedSet("ev-seed-cluster"),
			wantStatus:    StatusProven,
			wantSurvivors: 1,
			wantEffective: 1,
			wantLifecycle: true,
			wantDecisive:  []string{"ev-real-crd"},
		},
		{
			// review finding AK-1 + review finding: survivor so seedom a overenou absenciou —
			// absencia ho podloží (I2), ale pozitívny dôkaz neexistuje (seed
			// nie je pozitívny, absencia tiež nie) → UNPROVEN + reason marker.
			name:          "ER-71 AK-1 + ER-52: seed + absencia → UNPROVEN no_positive_survivor_support",
			hypotheses:    []Hypothesis{{ID: "H1", Status: hypothesisStatusSurvived, EvidenceIDs: []string{"ev-seed-cluster", "ev-abs-crd"}}},
			verified:      verifiedSet("ev-seed-cluster", "ev-abs-crd"),
			absence:       absenceSet("ev-abs-crd"),
			seeds:         seedSet("ev-seed-cluster"),
			wantStatus:    StatusUnproven,
			wantSurvivors: 1,
			wantEffective: 1,
			wantLifecycle: true,
			wantDecisive:  []string{},
			wantReason:    ReasonNoPositiveSurvivorSupport,
		},
		{
			// review finding AK-2: eliminácia deklaruje ako protidôkaz LEN seed ID →
			// nepodložená → repair na survivora → 2 efektívni survivori →
			// UNPROVEN (nikdy PROVEN).
			name: "ER-71 AK-2: eliminácia backed len seedom → repair → POTENTIAL_CANDIDATE (R4)",
			hypotheses: []Hypothesis{
				{ID: "H1", Status: hypothesisStatusSurvived, EvidenceIDs: []string{"ev-real-crd"}},
				{ID: "H2", Status: hypothesisStatusEliminated, EvidenceIDs: []string{"ev-real-crd"}, EliminatedBy: []string{"ev-seed-cluster"}},
			},
			verified:      verifiedSet("ev-real-crd", "ev-seed-cluster"),
			seeds:         seedSet("ev-seed-cluster"),
			wantStatus:    StatusPotentialCandidate,
			wantSurvivors: 1,
			wantRepaired:  1,
			wantEffective: 2,
			wantLifecycle: true,
			wantDecisive:  []string{},
			wantReason:    ReasonPotentialCandidate,
		},
		{
			// review finding prípad (a): jediný survivor, ktorého pozitívna
			// podpora je VÝHRADNE tool_error obálka → cap UNPROVEN + marker.
			// tool_error ostáva podloženie (IsSurvivorBacked=true), takže
			// verdikt NESMIE byť UNRESOLVED (strict unbacked vetva sa nemení).
			name: "ER-61 (a): tool-error-only survivor → UNPROVEN + evidence_is_tool_error (nikdy PROVEN)",
			hypotheses: []Hypothesis{
				{ID: "H1", Status: hypothesisStatusSurvived, EvidenceIDs: []string{"ev-toolerr-loki"}},
			},
			verified:      verifiedSet("ev-toolerr-loki"),
			toolErrors:    toolErrSet("ev-toolerr-loki"),
			wantStatus:    StatusUnproven,
			wantSurvivors: 1,
			wantEffective: 1,
			wantLifecycle: true,
			wantDecisive:  []string{},
			wantReason:    ReasonEvidenceIsToolError,
		},
		{
			// review finding prípad (b): tool_error + reálny pozitívny dôkaz → PROVEN
			// zostáva dostupné; marker sa NEuplatní (reason path prázdna).
			name: "ER-61 (b): tool_error + reálny dôkaz → PROVEN (marker absent)",
			hypotheses: []Hypothesis{
				{ID: "H1", Status: hypothesisStatusSurvived, EvidenceIDs: []string{"ev-toolerr-loki", "ev-real-pos"}},
			},
			verified:      verifiedSet("ev-toolerr-loki", "ev-real-pos"),
			toolErrors:    toolErrSet("ev-toolerr-loki"),
			wantStatus:    StatusProven,
			wantSurvivors: 1,
			wantEffective: 1,
			wantLifecycle: true,
			wantDecisive:  []string{"ev-real-pos", "ev-toolerr-loki"},
		},
		{
			// review finding prípad (c): žiadne tool_error zapojenie (množina je
			// neprázdna, ale disjunktná) → verdict bajtovo ako pred #245.
			name: "ER-61 (c): toolErrors disjunktné s dôkazmi → PROVEN (bajtovo pôvodné správanie)",
			hypotheses: []Hypothesis{
				{ID: "H1", Status: hypothesisStatusSurvived, EvidenceIDs: []string{"ev-real-pos"}},
			},
			verified:      verifiedSet("ev-real-pos"),
			toolErrors:    toolErrSet("ev-toolerr-other"),
			wantStatus:    StatusProven,
			wantSurvivors: 1,
			wantEffective: 1,
			wantLifecycle: true,
			wantDecisive:  []string{"ev-real-pos"},
		},
		{
			// review finding prípad (d): nil aj prázdna toolErrors množina = opt-in
			// backcompat — tool_error-cited survivor je PROVEN ako pred #245.
			name: "ER-61 (d): toolErrors nil (a prázdna) → pôvodné správanie PROVEN",
			hypotheses: []Hypothesis{
				{ID: "H1", Status: hypothesisStatusSurvived, EvidenceIDs: []string{"ev-toolerr-loki"}},
			},
			verified:      verifiedSet("ev-toolerr-loki"),
			wantStatus:    StatusProven,
			wantSurvivors: 1,
			wantEffective: 1,
			wantLifecycle: true,
			wantDecisive:  []string{"ev-toolerr-loki"},
		},
		{
			// review finding prípad (e): tool-error-only + ≥2 survivori → verdikt je
			// UNPROVEN už pravidlom ≥2 survivori (case ordering); cap pravidlo
			// sa neuplatní, marker sa nereportuje (reason segment sa píše len
			// na PROVEN downgrade ceste — adaptér). „Max UNPROVEN" splnené.
			name: "ER-61 (e): tool-error-only + 2 survivori → UNPROVEN (pravidlo ≥2, bez markera)",
			hypotheses: []Hypothesis{
				{ID: "H1", Status: hypothesisStatusSurvived, EvidenceIDs: []string{"ev-toolerr-loki"}},
				{ID: "H2", Status: StatusActive, EvidenceIDs: []string{"ev-toolerr-prom"}},
			},
			verified:      verifiedSet("ev-toolerr-loki", "ev-toolerr-prom"),
			toolErrors:    toolErrSet("ev-toolerr-loki", "ev-toolerr-prom"),
			wantStatus:    StatusUnproven,
			wantSurvivors: 2,
			wantEffective: 2,
			wantLifecycle: true,
			wantDecisive:  []string{},
		},
		{
			// review finding: tool-error-only + PODLOŽENÁ eliminácia (separátny D12
			// PASS dôkaz) → cap stále platí: eliminácia nie je pozitívna
			// podpora survivora, PROVEN sa nedosiahne.
			name: "ER-61: tool-error-only survivor + podložená eliminácia → UNPROVEN + marker",
			hypotheses: []Hypothesis{
				{ID: "H1", Status: hypothesisStatusSurvived, EvidenceIDs: []string{"ev-toolerr-loki"}},
				{ID: "H2", Status: hypothesisStatusEliminated, EliminatedBy: []string{"ev-counter-real"}},
			},
			verified:      verifiedSet("ev-toolerr-loki", "ev-counter-real"),
			toolErrors:    toolErrSet("ev-toolerr-loki"),
			wantStatus:    StatusUnproven,
			wantSurvivors: 1,
			wantEffective: 1,
			wantLifecycle: true,
			wantDecisive:  []string{},
			wantReason:    ReasonEvidenceIsToolError,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertSurvivorVerdict(t, DeriveSurvivorVerdict(tc.hypotheses, tc.verified, tc.failures, tc.absence, tc.conclusiveAbsence, tc.seeds, tc.toolErrors), tc)
		})
	}
}

// assertSurvivorVerdict — asserty jedného prípadu (Sonar S3776: kognitívna
// komplexita testu aj helpera ≤15; tabuľka ostáva jediným zdrojom prípadov).
func assertSurvivorVerdict(t *testing.T, got SurvivorVerdict, tc survivorVerdictCase) {
	t.Helper()
	if got.Status != tc.wantStatus {
		t.Fatalf("status=%q, čakám %q", got.Status, tc.wantStatus)
	}
	if got.Survivors != tc.wantSurvivors {
		t.Fatalf("survivors=%d, čakám %d", got.Survivors, tc.wantSurvivors)
	}
	if got.RepairedEliminations != tc.wantRepaired {
		t.Fatalf("repaired=%d, čakám %d", got.RepairedEliminations, tc.wantRepaired)
	}
	if got.EffectiveSurvivors != tc.wantEffective {
		t.Fatalf("effective=%d, čakám %d", got.EffectiveSurvivors, tc.wantEffective)
	}
	if got.HasLifecycle != tc.wantLifecycle {
		t.Fatalf("hasLifecycle=%v, čakám %v", got.HasLifecycle, tc.wantLifecycle)
	}
	want := tc.wantDecisive
	if want == nil {
		want = []string{}
	}
	if !reflect.DeepEqual(got.DecisiveEvidenceIDs, want) {
		t.Fatalf("decisive=%v, čakám %v", got.DecisiveEvidenceIDs, want)
	}
	assertSurvivorReason(t, got, tc)
}

// assertSurvivorReason — review finding reason kontrakt jedného prípadu
// (S3776 rozklad: assertSurvivorVerdict ostáva na baseline komplexite).
// Tabuľka pinuje konkrétny marker len tam, kde je predmetom prípadu; úplnú
// enumeráciu všetkých 9 vetiev s presnými stringmi drží
// TestDeriveSurvivorVerdictBranchReasonCodes.
func assertSurvivorReason(t *testing.T, got SurvivorVerdict, tc survivorVerdictCase) {
	t.Helper()
	if tc.wantReason != "" {
		if got.Reason != tc.wantReason {
			t.Fatalf("reason=%q, čakám %q", got.Reason, tc.wantReason)
		}
		return
	}
	if tc.wantLifecycle && got.Reason == "" {
		t.Fatal("reason prázdny pri lifecycle verdikte (ER-78: každá vetva nesie marker)")
	}
}

// TestIsEliminationBackedConclusiveAbsence — review finding: eliminácia je
// podložená reálnym overeným dôkazom VŽDY, absenciou len keď je KONKLUZÍVNA
// (falsifies_existence/closed_world — komisia 3/3). Vacuous/partial absencia
// ostáva neprotidôkaz (invariant I1 pred review finding). Obe vetvy (explicitné
// eliminated_by aj legacy fallback) musia mať rovnakú definíciu.
func TestIsEliminationBackedConclusiveAbsence(t *testing.T) {
	verified := verifiedSet("ev-real", "ev-conc", "ev-vac", "ev-nil", "ev-seed")
	absence := absenceSet("ev-conc", "ev-vac")
	conclusive := absenceSet("ev-conc")
	cases := []struct {
		name string
		h    Hypothesis
		// seeds — review finding: meta/seed ID množina; nil = bez filtra.
		seeds map[string]struct{}
		want  bool
	}{
		{
			name: "explicit eliminated_by: reálny pozitívny dôkaz → backed",
			h:    Hypothesis{ID: "H1", EliminatedBy: []string{"ev-real"}},
			want: true,
		},
		{
			name: "explicit eliminated_by: konkluzívna absencia → backed",
			h:    Hypothesis{ID: "H1", EliminatedBy: []string{"ev-conc"}},
			want: true,
		},
		{
			name: "explicit eliminated_by: vacuous absencia → unbacked",
			h:    Hypothesis{ID: "H1", EliminatedBy: []string{"ev-vac"}},
			want: false,
		},
		{
			name: "explicit eliminated_by: kombinácia konkluzívna + vacuous → backed",
			h:    Hypothesis{ID: "H1", EliminatedBy: []string{"ev-vac", "ev-conc"}},
			want: true,
		},
		{
			// RC-F (review finding): legacy fallback na evidence_ids ZRUŠENÝ —
			// konkluzívna absencia v evidence_ids už elimináciu nepodloží, kým
			// nie je deklarovaná v eliminated_by.
			name: "RC-F: konkluzívna absencia len v evidence_ids (bez eliminated_by) → unbacked",
			h:    Hypothesis{ID: "H1", EvidenceIDs: []string{"ev-conc"}},
			want: false,
		},
		{
			name: "RC-F: pozitívny overený dôkaz len v evidence_ids (bez eliminated_by) → unbacked",
			h:    Hypothesis{ID: "H1", EvidenceIDs: []string{"ev-real"}},
			want: false,
		},
		{
			name: "RC-F: vacuous absencia len v evidence_ids → unbacked",
			h:    Hypothesis{ID: "H1", EvidenceIDs: []string{"ev-vac"}},
			want: false,
		},
		{
			name: "neoverené ID → unbacked",
			h:    Hypothesis{ID: "H1", EliminatedBy: []string{"ev-missing"}},
			want: false,
		},
		{
			name: "nil absence aj conclusive množiny → konkluzívne neexistuje (správanie pred ER-52)",
			h:    Hypothesis{ID: "H1", EliminatedBy: []string{"ev-real"}},
			want: true,
		},
		{
			// review finding AK-2: eliminácia deklaruje ako protidôkaz
			// LEN cluster_context_seed ID — overené, ale meta → nepodložená.
			name:  "ER-71 AK-2: eliminated_by len seed → unbacked",
			h:     Hypothesis{ID: "H1", EliminatedBy: []string{"ev-seed"}},
			seeds: seedSet("ev-seed"),
			want:  false,
		},
		{
			// review finding AK-2 parity: bez seed množiny (nil) je to pôvodné
			// správanie — seed-cited protidôkaz je backed.
			name: "ER-71 AK-2 parity: seeds=nil → seed-cited eliminated_by backed",
			h:    Hypothesis{ID: "H1", EliminatedBy: []string{"ev-seed"}},
			want: true,
		},
		{
			// review finding AK-2: reálny protidôkaz vedľa seedu elimináciu podloží
			// seed sa len nesmie počítať ako podloženie.
			name:  "ER-71 AK-2: seed + reálny protidôkaz → backed",
			h:     Hypothesis{ID: "H1", EliminatedBy: []string{"ev-seed", "ev-real"}},
			seeds: seedSet("ev-seed"),
			want:  true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			concl := conclusive
			if tc.name == "nil absence aj conclusive množiny → konkluzívne neexistuje (správanie pred ER-52)" {
				concl = nil
			}
			if got := IsEliminationBacked(tc.h, verified, absence, concl, tc.seeds); got != tc.want {
				t.Fatalf("IsEliminationBacked=%v, čakám %v", got, tc.want)
			}
		})
	}
}

// TestDeriveSurvivorVerdictUnknownStatusFailClosed — review finding zákaz
// fail-open: hypotéza so statusom mimo lifecycle množiny ({survived, active,
// proven} ∪ {eliminated}) nesmie vypadnúť z oboch lifecycle vetiev. Každý
// NEZNÁMY status (draft/candidate/DRAFT/" draft "/prázdny/neznámy text) →
// verdikt UNRESOLVED + ReasonUnknownHypothesisStatus, HasLifecycle (verdikt sa
// aplikuje na root_cause.status), žiadne decisive ID. review finding
// ABANDONED z tohto zoznamu VYSTÚPIL — je známy perzistenčný status a nesie
// vlastný marker (TestDeriveSurvivorVerdictNonSurvivorStatusMarker).
func TestDeriveSurvivorVerdictUnknownStatusFailClosed(t *testing.T) {
	t.Parallel()
	statuses := []string{"draft", "candidate", "DRAFT", " draft ", "", "weird-status"}
	for _, status := range statuses {
		t.Run("status="+status, func(t *testing.T) {
			t.Parallel()
			got := DeriveSurvivorVerdict(
				[]Hypothesis{{ID: "H1", Status: status, EvidenceIDs: []string{"ev-1"}}},
				verifiedSet("ev-1"), nil, nil, nil, nil, nil,
			)
			assertSurvivorVerdict(t, got, survivorVerdictCase{
				wantStatus:    StatusUnresolved,
				wantLifecycle: true,
				wantDecisive:  []string{},
				wantReason:    ReasonUnknownHypothesisStatus,
			})
		})
	}
}

// TestDeriveSurvivorVerdictBranchReasonCodes — review finding AK: každá
// vetva resolveSurvivorStatus (7 statusových) aj obe non-lifecycle override
// vetvy (2) vracia NEprázdny stabilný reason kód. Test enumeruje VŠETKY vetvy,
// pinuje presné stringy verejného kontraktu report.verdict_reason a tým drží
// „0 prázdnych vetiev" (mutation: vyprázdnenie ktoréhokoľvek returnu zlyhá).
func TestDeriveSurvivorVerdictBranchReasonCodes(t *testing.T) {
	t.Parallel()
	if ReasonNoEffectiveSurvivors != "no_effective_survivors" ||
		ReasonUnbackedSurvivor != "unbacked_survivor" ||
		ReasonMultipleEffectiveSurvivors != "multiple_effective_survivors" ||
		ReasonCitationFailuresBlockProven != "citation_failures_block_proven" ||
		ReasonSurvivorArithmeticProven != "survivor_arithmetic_proven" {
		t.Fatal("ER-78 reason kódy sa nesmú premenovať — verejný verdict_reason kontrakt")
	}
	cases := []struct {
		name       string
		hypotheses []Hypothesis
		verified   map[string]bool
		failures   []string
		absence    map[string]struct{}
		conclusive map[string]struct{}
		seeds      map[string]struct{}
		toolErrors map[string]struct{}
		wantStatus string
		wantReason string
	}{
		{
			name:       "resolve: 0 efektívnych survivorov (všetko vyvrátené) → ELIMINATED_ALL + eliminated_all_backed (R2)",
			hypotheses: []Hypothesis{{ID: "H1", Status: hypothesisStatusEliminated, EliminatedBy: []string{"ev-1"}}},
			verified:   verifiedSet("ev-1"),
			wantStatus: StatusEliminatedAll,
			wantReason: ReasonEliminatedAllBacked,
		},
		{
			name:       "resolve: nepodložený survivor → UNRESOLVED + unbacked_survivor",
			hypotheses: []Hypothesis{{ID: "H1", Status: StatusActive, EvidenceIDs: []string{"ev-ghost"}}},
			verified:   verifiedSet("ev-1"),
			wantStatus: StatusUnresolved,
			wantReason: ReasonUnbackedSurvivor,
		},
		{
			name: "resolve: 2 efektívni survivori s podložením → UNPROVEN + multiple_supported (R5)",
			hypotheses: []Hypothesis{
				{ID: "H1", Status: StatusActive, EvidenceIDs: []string{"ev-1"}},
				{ID: "H2", Status: StatusActive, EvidenceIDs: []string{"ev-2"}},
			},
			verified:   verifiedSet("ev-1", "ev-2"),
			wantStatus: StatusUnproven,
			wantReason: ReasonMultipleSupported,
		},
		{
			name:       "resolve: citation failures blokujú PROVEN → UNRESOLVED + unverified_claim (R6)",
			hypotheses: []Hypothesis{{ID: "H1", Status: StatusProven, EvidenceIDs: []string{"ev-1"}}},
			verified:   verifiedSet("ev-1"),
			failures:   []string{"excerpt_mismatch"},
			wantStatus: StatusUnresolved,
			wantReason: ReasonUnverifiedClaim,
		},
		{
			name:       "resolve: jediný survivor bez pozitívneho dôkazu → UNPROVEN + no_positive_survivor_support",
			hypotheses: []Hypothesis{{ID: "H1", Status: StatusProven, EvidenceIDs: []string{"ev-abs"}}},
			verified:   verifiedSet("ev-abs"),
			absence:    absenceSet("ev-abs"),
			wantStatus: StatusUnproven,
			wantReason: ReasonNoPositiveSurvivorSupport,
		},
		{
			name:       "resolve: pozitivita výhradne tool_error → UNPROVEN + evidence_is_tool_error",
			hypotheses: []Hypothesis{{ID: "H1", Status: StatusProven, EvidenceIDs: []string{"ev-toolerr"}}},
			verified:   verifiedSet("ev-toolerr"),
			toolErrors: toolErrSet("ev-toolerr"),
			wantStatus: StatusUnproven,
			wantReason: ReasonEvidenceIsToolError,
		},
		{
			name:       "resolve: PROVEN vetva → PROVEN + survivor_arithmetic_proven",
			hypotheses: []Hypothesis{{ID: "H1", Status: StatusProven, EvidenceIDs: []string{"ev-1"}}},
			verified:   verifiedSet("ev-1"),
			wantStatus: StatusProven,
			wantReason: ReasonSurvivorArithmeticProven,
		},
		{
			name:       "override: neznámy status → UNRESOLVED + unknown_hypothesis_status",
			hypotheses: []Hypothesis{{ID: "H1", Status: "draft", EvidenceIDs: []string{"ev-1"}}},
			verified:   verifiedSet("ev-1"),
			wantStatus: StatusUnresolved,
			wantReason: ReasonUnknownHypothesisStatus,
		},
		{
			name:       "override: známy non-survivor status → UNRESOLVED + non_survivor_hypothesis_status",
			hypotheses: []Hypothesis{{ID: "H1", Status: StatusAbandoned, EvidenceIDs: []string{"ev-1"}}},
			verified:   verifiedSet("ev-1"),
			wantStatus: StatusUnresolved,
			wantReason: ReasonNonSurvivorHypothesisStatus,
		},
	}
	if len(cases) != 9 {
		t.Fatalf("enumerácia vetiev=%d, čakám 9 (7 resolve + 2 override)", len(cases))
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := DeriveSurvivorVerdict(tc.hypotheses, tc.verified, tc.failures, tc.absence, tc.conclusive, tc.seeds, tc.toolErrors)
			if got.Status != tc.wantStatus {
				t.Fatalf("status=%q, čakám %q", got.Status, tc.wantStatus)
			}
			if got.Reason != tc.wantReason {
				t.Fatalf("reason=%q, čakám %q", got.Reason, tc.wantReason)
			}
			if got.Reason == "" {
				t.Fatal("prázdny reason — ER-78 kontrakt porušený")
			}
		})
	}
}

// TestDeriveSurvivorVerdictUnverifiedEliminationBackedSurvivor —
// backed-but-unverified eliminácia sa počíta ako survivor s PODLOŽENÍM
// (backing = gate-verified eliminated_by), takže legacy aritmetika vidí
// 2 efektívnych survivorov → UNPROVEN; NIKDY unbacked_survivor UNRESOLVED
// (H2 nemá evidence_ids — repair vetva by ho inak počítala ako unbacked).
func TestDeriveSurvivorVerdictUnverifiedEliminationBackedSurvivor(t *testing.T) {
	t.Parallel()
	got := DeriveSurvivorVerdictWithVerifierFailures(SurvivorVerdictInput{
		Hypotheses: []Hypothesis{
			{ID: "H1", Status: StatusProven, EvidenceIDs: []string{"ev-holder"}},
			{ID: "H2", Status: "ELIMINATED", EliminatedBy: []string{"ev-counter"}},
		},
		Verified: verifiedSet("ev-holder", "ev-counter"),
		Verifier: AdjudicationVerifierInput{UnverifiedEliminations: []int{1}},
	})
	if got.Status != StatusUnproven {
		t.Fatalf("status=%q, čakám UNPROVEN (nikdy unbacked_survivor UNRESOLVED)", got.Status)
	}
	if got.Reason != ReasonUnverifiedRivalCounter {
		t.Fatalf("reason=%q, čakám %q", got.Reason, ReasonUnverifiedRivalCounter)
	}
	if got.Survivors != 1 || got.RepairedEliminations != 1 || got.EffectiveSurvivors != 2 {
		t.Fatalf("survivors=%d repaired=%d effective=%d, čakám 1/1/2",
			got.Survivors, got.RepairedEliminations, got.EffectiveSurvivors)
	}
	if !got.UnverifiedRivalDowngrade {
		t.Fatal("UnverifiedRivalDowngrade=false — segment nemôže pomenovať príčinu")
	}
	if len(got.DecisiveEvidenceIDs) != 0 {
		t.Fatalf("decisive=%v, čakám prázdne pri UNPROVEN", got.DecisiveEvidenceIDs)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
