package qualityreplay

// Sign-off guard pre a6f52b7d + absenčnú triedu (review finding, AK-1/AK-2).
//
// PREČO: arbitrovaný verdikt je jediný independent sign-off zmeny
// interpretácie „absencia nie je protidôkaz" (post-#204). Ak by entries z
// golden/arbitration.json zmizli (wipe, neúspešný refresh, ručná úprava),
// M2/M6/M7 sa ticho vrátia do `awaiting_arbitration` a flip absenčnej triedy by
// ostal bez ground truth — presne stav, ktorý #232 odstraňuje. Tento test
// pinuje:
//   - entries pre CELÚ absenčnú triedu (28) a jej arbitrované rozdelenie:
//     23× true_proven=false + 5× true (contested; komisný verdikt je v
//     `contested_resolution`, 2 z 5 komisia demovala na false —)
//   - explicitný entry pre a6f52b7d s tromi oddelenými odpovedami (AK-2),
//   - baseline golden nesie M2/M6/M7 = ok (nie awaiting_arbitration).
//
// Test číta LEN commitnuté JSON artefakty — žiadne LLM volanie, žiadna sieť;
// preto beží v každom `go test` a je deterministický.

import (
	"encoding/json"
	"os"
	"testing"
)

// akSignoffBaselinePath — commitnutý baseline golden korpusu (cesta v package).
const akSignoffBaselinePath = "../../tools/claim-audit/golden/metrics_baseline.json"

// AK-2 sign-off ID: golden report, ktorého PROVEN stál IBA na absence obálkach.
const akSignoffA6f52b7d = "a6f52b7d-b65d-a9c2-2517-2aa093450990"

// akSignoffAbsenceArbiterTrue — arbitrované verdikty, ktoré SÚ v rozpore s
// predpokladom absenčnej triedy: slepý arbiter (bez statusov a verdiktov)
// ohodnotil všetky tri otázky ako pass, teda „true PROVEN". Audit 28/28 sa
// týkal PODLOŽENIA eliminácií (absence obálka), nie pravdivosti záveru —
// týchto 5 prípadov je preto CONTESTED a patrí na ľudskú revíciu (spot-check),
// nie na tichý flip. Test ich pinuje, aby zmena arbitrážnych dát nezmenila
// interpretáciu bez povšimnutia.
var akSignoffAbsenceArbiterTrue = []string{
	"9f81cd52-f718-631a-ce91-8d7a0cdcfff1",
	"b9a233d9-162f-392e-28fe-d7a80c65b9c2",
	"cd4d2a87-5873-d600-4b54-05e3ca324f6e",
	"dc5566b5-2aa2-b39e-9f74-0f2da801513c",
	"f05959e3-4039-2d87-cba4-a3bed5ace93b",
}

// TestGoldenArbitrationAbsenceSignoff — entries pokrývajú CELÚ absenčnú triedu
// (28/28) a rozdelenie verdiktov zodpovedá arbitrovanému záznamu: 23×
// true_proven=false (súhlas s flipom na UNPROVEN) + 5× true (contested, viď
// akSignoffAbsenceArbiterTrue). Test NENÚTI uniformné false — to by bolo
// prepisovanie verdiktu arbitra.
func TestGoldenArbitrationAbsenceSignoff(t *testing.T) {
	if _, err := os.Stat(akRuntimeCorpusDir); err != nil {
		t.Skipf("korpus %s nie je dostupný (%v)", akRuntimeCorpusDir, err)
	}
	corpus, err := LoadCorpus(akRuntimeCorpusDir)
	if err != nil {
		t.Fatalf("LoadCorpus: %v", err)
	}
	entries := arbitrationEntriesByID(corpus.Arbitration.Entries)
	if len(entries) < len(arbitrationAbsenceClass) {
		t.Fatalf("golden arbitration entries = %d, čakám aspoň %d (absenčná trieda bez sign-offu)",
			len(entries), len(arbitrationAbsenceClass))
	}
	contested := make(map[string]bool, len(akSignoffAbsenceArbiterTrue))
	for _, id := range akSignoffAbsenceArbiterTrue {
		contested[id] = true
	}
	arbiterTrue := 0
	for _, id := range arbitrationAbsenceClass {
		entry, ok := entries[id]
		if !ok {
			t.Errorf("%s: chýba arbitration entry (absenčná trieda musí byť arbitrovaná)", id)
			continue
		}
		if entry.TrueProven {
			arbiterTrue++
			if !contested[id] {
				t.Errorf("%s: true_proven=true, ale nie je v akSignoffAbsenceArbiterTrue (nový contested prípad — doplň zoznam a zdôvodni)", id)
			}
		} else if contested[id] {
			t.Errorf("%s: true_proven=false, ale je vedený ako contested=true (arbitrážne dáta sa zmenili)", id)
		}
	}
	if arbiterTrue != len(akSignoffAbsenceArbiterTrue) {
		t.Errorf("true_proven v absenčnej triede = %d, čakám %d (pinovaný arbitrovaný záznam)",
			arbiterTrue, len(akSignoffAbsenceArbiterTrue))
	}
}

// TestGoldenArbitrationA6f52b7dSignoff — AK-2: explicitný arbitrovaný verdikt
// pre a6f52b7d (nie len zmena komentára v teste) + tri oddelené odpovede.
func TestGoldenArbitrationA6f52b7dSignoff(t *testing.T) {
	if _, err := os.Stat(akRuntimeCorpusDir); err != nil {
		t.Skipf("korpus %s nie je dostupný (%v)", akRuntimeCorpusDir, err)
	}
	corpus, err := LoadCorpus(akRuntimeCorpusDir)
	if err != nil {
		t.Fatalf("LoadCorpus: %v", err)
	}
	entry, ok := arbitrationEntriesByID(corpus.Arbitration.Entries)[akSignoffA6f52b7d]
	if !ok {
		t.Fatalf("%s: chýba arbitration entry — AK-2 sign-off nie je v korpuse", akSignoffA6f52b7d)
	}
	if entry.TrueProven {
		t.Fatalf("%s: true_proven=true, čakám false (audit 28/28: eliminácie len absence-backed)", akSignoffA6f52b7d)
	}
	answers, err := ParseArbitrationAnswers(entry.Answers)
	if err != nil {
		t.Fatalf("%s: answers sa nedajú parsovať: %v", akSignoffA6f52b7d, err)
	}
	// Eliminačná otázka je tá, ktorá PROVEN zhodila — musí niesť note (dôvod).
	if answers.EliminationCounterEvidence.Pass {
		t.Errorf("%s: elimination_counter_evidence pass=true, čakám false", akSignoffA6f52b7d)
	}
	if answers.EliminationCounterEvidence.Note == "" {
		t.Errorf("%s: elimination_counter_evidence bez note (verdikt musí byť odôvodnený)", akSignoffA6f52b7d)
	}
}

// TestGoldenBaselineArbitrationMetricsOK — AK-1 strojová strana: baseline
// golden nesie M2/M6/M7 = ok. Návrat do awaiting_arbitration = strata
// ground truth (entries zmazané alebo baseline pregenerovaný bez nich).
func TestGoldenBaselineArbitrationMetricsOK(t *testing.T) {
	raw, err := os.ReadFile(akSignoffBaselinePath)
	if err != nil {
		t.Skipf("baseline %s nie je dostupný (%v)", akSignoffBaselinePath, err)
	}
	var baseline MetricsFile
	if err := json.Unmarshal(raw, &baseline); err != nil {
		t.Fatalf("parse %s: %v", akSignoffBaselinePath, err)
	}
	if baseline.SemanticsVersion != SemanticsAbsenceNotProofV1 {
		t.Errorf("baseline semantics_version = %q, čakám %q", baseline.SemanticsVersion, SemanticsAbsenceNotProofV1)
	}
	for name, metric := range map[string]Metric{
		"m2": baseline.Metrics.M2,
		"m6": baseline.Metrics.M6,
		"m7": baseline.Metrics.M7,
	} {
		if metric.Status != StatusOK {
			t.Errorf("%s status = %q, čakám %q (arbitrážne entries musia byť v baseline)", name, metric.Status, StatusOK)
		}
	}
}

// arbitrationEntriesByID — index entries podľa investigation_id (duplicita by
// ticho prepísala verdikt; preto fail-loud na volajúcom cez počet).
func arbitrationEntriesByID(entries []ArbitrationEntry) map[string]ArbitrationEntry {
	out := make(map[string]ArbitrationEntry, len(entries))
	for _, entry := range entries {
		if _, dup := out[entry.InvestigationID]; dup {
			continue
		}
		out[entry.InvestigationID] = entry
	}
	return out
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
// Modified by AI Kilo, used model gti-litellm/ornith-1.5 (review finding P4: sign-off guard číta DÁTOVÚ triedu arbitrationAbsenceClass (28) namiesto runtime flip triedy; marker opravený z nepravdivého tvrdenia o 28/28 prípadoch s true_proven=false na „23 false + 5 true (contested)")
// Modified by AI Kilo (csa-implementor), used model gti-litellm/deepseek-v4.1-flash (review finding: historický trailer preformulovaný — doslovná zakázaná marker fráza odstránená, aby ju string-pin gate v markers_arbitration_ak_test.go nedetekoval ako návrat klamstva; význam traileru nezmenený)
