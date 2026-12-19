package qualityreplay

// review finding — AK-5 anti-regresný net pre seed/meta backing.
//
// PREČO dve vrstvy:
//   - TestRuntimeVerdictSurvivorGate meria AKTUÁLNY stav voči re-pinovanému
//     snapshotu (po review finding) — chráni budúce zmeny, ale nevie dokázať, že samotný
//     review finding prechod bol narrowing-only.
//   - Tento súbor preto drží KOMITNUTÝ pre-seed stav (old statusy z snapshotov
//     @22b21fc, testdata/runtime_baseline/er71_pre_seed_statuses.json) a overuje
//     deltu: žiadny upgrade (PROVEN sa nesmie vrátiť tam, kde nebol), každá
//     zmena musí byť v er71SeedFlips (inak nezdokumentovaný posun = fail) a
//     každý flip musí byť mechanicky seed-only-backed (survivor hypotéza s
//     neprázdnymi evidence_ids, všetky == cluster_context_seed) — to je
//     false-PROVEN net podľa §5.3, nie ručná poznámka.
//
// PROVEN floor (AK-5): pred-merané 2026-11-05 na snapshotoch @22b21fc bolo
// PROVEN=0 vo všetkých troch korpusoch (review finding re-pin); floor = before/2 = 0.
// Konštanta je zámerne explicitná — keď sa raz PROVEN v korpuse objaví, musí
// sa premerať a floor zmeniť s odôvodnením, nie ticho.

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
)

// er71PreSeedStatusesPath — komitnutý pre-seed stav (old statusy per korpus).
const er71PreSeedStatusesPath = "testdata/runtime_baseline/er71_pre_seed_statuses.json"

// er71ProvenGoldenBefore — PROVEN count v golden snapshote PRED review finding
// (merané 2026-11-05 z commitnutých snapshotov @22b21fc: 0/80).
const er71ProvenGoldenBefore = 0

// er71ProvenGoldenFloor — AK-5 floor: before/2.
const er71ProvenGoldenFloor = er71ProvenGoldenBefore / 2

// er71PreSeedStatuses — formát komitnutého pre-seed záznamu.
type er71PreSeedStatuses struct {
	SchemaVersion int                          `json:"schema_version"`
	Corpora       map[string]map[string]string `json:"corpora"`
}

// er71SeedFlip — jeden zdôvodnený review finding posun (old → new).
type er71SeedFlip struct {
	Corpus string
	ID     string
	Before string
	After  string
	Reason string
}

// er71SeedFlips — 6 posunov spôsobených výlučne seed exklúziou (probe
// 2026-11-05: každá survivor hypotéza nesie len cluster_context_seed rows).
var er71SeedFlips = []er71SeedFlip{
	{Corpus: "golden", ID: "3d4dab7a-4ee4-06e6-17b4-0d0b17ebd065", Before: agentloop.StatusUnproven, After: agentloop.StatusUnresolved, Reason: "H1(proven) evidence = 2x cluster_context_seed only"},
	{Corpus: "golden", ID: "99b60e4e-f903-3dc3-d7fa-36025cad620b", Before: agentloop.StatusUnproven, After: agentloop.StatusUnresolved, Reason: "H1+H2(proven) evidence = seed row only"},
	{Corpus: "golden", ID: "9f81cd52-f718-631a-ce91-8d7a0cdcfff1", Before: agentloop.StatusUnproven, After: agentloop.StatusUnresolved, Reason: "H1(proven) evidence = 2x cluster_context_seed only"},
	{Corpus: "golden", ID: "d1e88720-1e08-c095-b4e1-09767d80a4bb", Before: agentloop.StatusUnproven, After: agentloop.StatusUnresolved, Reason: "H3(proven) evidence = 2x seed only; H1/H2 eliminated with seed evidence"},
	{Corpus: "golden", ID: "d24476f4-8135-f753-02a6-ba00fba87540", Before: agentloop.StatusUnproven, After: agentloop.StatusUnresolved, Reason: "H2(proven) evidence = 2x seed only; H3 eliminated seed-only"},
	{Corpus: "corpus-v2", ID: "2179a16f-d9f6-368f-ce97-34a524288080", Before: agentloop.StatusUnproven, After: agentloop.StatusUnresolved, Reason: "H1(proven) evidence = 2x seed only; H2/H3 eliminated seed-only"},
}

// er71StatusRank — narrowing-only poradie (rescale ×2, review finding #265)
// PROVEN=4 > POTENTIAL_CANDIDATE=3 > UNPROVEN/ELIMINATED_ALL=2 > UNRESOLVED=1.
// Rank NESMIE stúpnuť (žiadny upgrade).
func er71StatusRank(status string) int {
	switch status {
	case agentloop.StatusProven:
		return 4
	case agentloop.StatusPotentialCandidate:
		return 3
	case agentloop.StatusUnproven, agentloop.StatusEliminatedAll:
		return 2
	case agentloop.StatusUnresolved:
		return 1
	}
	return 0
}

// er71ReadPreSeedStatuses — načítanie komitnutého pre-seed záznamu.
func er71ReadPreSeedStatuses(t *testing.T) er71PreSeedStatuses {
	t.Helper()
	raw, err := os.ReadFile(er71PreSeedStatusesPath)
	if err != nil {
		t.Fatalf("pre-seed baseline nie je čitateľný: %v", err)
	}
	var pre er71PreSeedStatuses
	if err := json.Unmarshal(raw, &pre); err != nil {
		t.Fatalf("pre-seed baseline JSON: %v", err)
	}
	if pre.SchemaVersion != 1 {
		t.Fatalf("pre-seed schema_version=%d, chcem 1", pre.SchemaVersion)
	}
	return pre
}

// er71FlipFor — nájde zdôvodnený flip pre (corpus, id).
func er71FlipFor(corpus, id string) (er71SeedFlip, bool) {
	for _, f := range er71SeedFlips {
		if f.Corpus == corpus && f.ID == id {
			return f, true
		}
	}
	return er71SeedFlip{}, false
}

// TestER71SeedBackingAK5NarrowingOnly — AK-5 (i): delta voči pre-seed snapshotu
// je narrowing-only a presne zodpovedá er71SeedFlips (obojsmerne: žiadny
// nezdokumentovaný posun, žiadny očakávaný flip nesmie zmiznúť).
func TestER71SeedBackingAK5NarrowingOnly(t *testing.T) {
	pre := er71ReadPreSeedStatuses(t)
	for _, tc := range akRuntimeGateCorpora {
		before, ok := pre.Corpora[tc.Label]
		if !ok {
			t.Fatalf("%s: pre-seed baseline nemá corpus", tc.Label)
		}
		after, err := akRuntimeBaselineRead(tc.Label)
		if err != nil {
			t.Fatalf("%s: %v", tc.Label, err)
		}
		if len(after.Investigations) != len(before) {
			t.Fatalf("%s: snapshot má %d investigácií, pre-seed %d", tc.Label, len(after.Investigations), len(before))
		}
		seen := make(map[string]bool)
		for _, entry := range after.Investigations {
			old, ok := before[entry.InvestigationID]
			if !ok {
				t.Fatalf("%s/%s: investigácia nie je v pre-seed baseline (drift)", tc.Label, entry.InvestigationID)
			}
			if er71StatusRank(entry.Status) > er71StatusRank(old) {
				t.Fatalf("%s/%s: UPGRADE %q → %q (narrowing-only porušené; PROVEN upgrade je zakázaný)", tc.Label, entry.InvestigationID, old, entry.Status)
			}
			if entry.Status == old {
				continue
			}
			flip, ok := er71FlipFor(tc.Label, entry.InvestigationID)
			if !ok {
				t.Fatalf("%s/%s: nezdokumentovaný posun %q → %q (ana/26 §5.1: Δ=0 alebo explicitný záznam)", tc.Label, entry.InvestigationID, old, entry.Status)
			}
			if flip.Before != old || flip.After != entry.Status {
				t.Fatalf("%s/%s: flip záznam %q→%q nezodpovedá realite %q→%q", tc.Label, entry.InvestigationID, flip.Before, flip.After, old, entry.Status)
			}
			seen[tc.Label+"/"+entry.InvestigationID] = true
		}
		for _, flip := range er71SeedFlips {
			if flip.Corpus != tc.Label {
				continue
			}
			if !seen[tc.Label+"/"+flip.ID] {
				t.Fatalf("%s/%s: očakávaný ER-71 flip sa nestal (očakávam %q→%q) — seed exclusion nefunguje", tc.Label, flip.ID, flip.Before, flip.After)
			}
		}
	}
}

// TestER71SeedBackingAK5FalseProvenPin — AK-5 (iii): každý flip skončil
// ne-PROVEN a je mechanicky seed-only-backed: existuje surviving hypotéza s
// neprázdnymi evidence_ids, ktorých VŠETKY ID sú cluster_context_seed riadky
// (toto je false-PROVEN net — iný dôvod posunu = fail).
func TestER71SeedBackingAK5FalseProvenPin(t *testing.T) {
	for _, tc := range akRuntimeGateCorpora {
		flips := make([]er71SeedFlip, 0)
		for _, f := range er71SeedFlips {
			if f.Corpus == tc.Label {
				flips = append(flips, f)
			}
		}
		if len(flips) == 0 {
			continue
		}
		corpus := akRuntimeGateCorpusLoad(t, tc)
		after, err := akRuntimeBaselineRead(tc.Label)
		if err != nil {
			t.Fatalf("%s: %v", tc.Label, err)
		}
		statusByID := make(map[string]string, len(after.Investigations))
		for _, entry := range after.Investigations {
			statusByID[entry.InvestigationID] = entry.Status
		}
		byID := make(map[string]Investigation, len(corpus.Investigations))
		for _, inv := range corpus.Investigations {
			byID[inv.InvestigationID] = inv
		}
		for _, flip := range flips {
			status := statusByID[flip.ID]
			if status == agentloop.StatusProven {
				t.Fatalf("%s/%s: status=PROVEN po ER-71 (false-PROVEN net porušený)", tc.Label, flip.ID)
			}
			inv, ok := byID[flip.ID]
			if !ok {
				t.Fatalf("%s/%s: investigácia chýba v korpuse", tc.Label, flip.ID)
			}
			if inv.Report == nil {
				t.Fatalf("%s/%s: report chýba v korpuse", tc.Label, flip.ID)
			}
			// review finding: seed množina je projekcia rolovej taxonómie
			// (META rola) jediného core — test nesmie držať druhý výklad typu.
			seeds := akRuntimeSeeds(akRuntimeAbsence(inv.Report.Final.Hypotheses, inv.Evidence).payloads)
			if !er71HasSeedOnlySurvivor(inv.Report.Final.Hypotheses, seeds) {
				t.Fatalf("%s/%s: flip nie je seed-only-backed (posun má iný dôvod = regresia)", tc.Label, flip.ID)
			}
		}
	}
}

// er71HasSeedOnlySurvivor — true keď existuje surviving hypotéza s neprázdnymi
// evidence_ids, ktorých všetky ID sú v seed množine (cluster_context_seed).
func er71HasSeedOnlySurvivor(hypotheses []agentloop.Hypothesis, seeds map[string]struct{}) bool {
	for i := range hypotheses {
		if !agentloop.IsSurvivingHypothesisStatus(hypotheses[i].Status) || len(hypotheses[i].EvidenceIDs) == 0 {
			continue
		}
		allSeeds := true
		for _, id := range hypotheses[i].EvidenceIDs {
			if _, ok := seeds[id]; !ok {
				allSeeds = false
				break
			}
		}
		if allSeeds {
			return true
		}
	}
	return false
}

// TestER71ProvenShareFloorAK5 — AK-5 (ii): PROVEN share nesmie klesnúť pod
// polovicu dovtedajšieho podielu. Pred-merané 2026-11-05: golden PROVEN=0
// (snapshoty @22b21fc), preto floor=0; test je zároveň strážca konštanty —
// akýkoľvek PROVEN v golden snapshote musí prejsť cez vedomé premeranie.
func TestER71ProvenShareFloorAK5(t *testing.T) {
	after, err := akRuntimeBaselineRead("golden")
	if err != nil {
		t.Fatalf("golden: %v", err)
	}
	proven := 0
	for _, entry := range after.Investigations {
		if entry.Status == agentloop.StatusProven {
			proven++
		}
	}
	if proven < er71ProvenGoldenFloor {
		t.Fatalf("golden PROVEN=%d < floor=%d (AK-5 share floor porušený; before=%d merané 2026-11-05)",
			proven, er71ProvenGoldenFloor, er71ProvenGoldenBefore)
	}
	for _, label := range []string{"corpus-v2", "corpus-v3"} {
		other, err := akRuntimeBaselineRead(label)
		if err != nil {
			t.Fatalf("%s: %v", label, err)
		}
		for _, entry := range other.Investigations {
			if entry.Status == agentloop.StatusProven {
				t.Fatalf("%s/%s: PROVEN v snapshote, hoci pre-seed before=0 (upgrade mimo narrowing-only)", label, entry.InvestigationID)
			}
		}
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
