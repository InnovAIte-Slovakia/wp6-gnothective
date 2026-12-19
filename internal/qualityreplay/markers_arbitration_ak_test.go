package qualityreplay

// review finding P4, rozšírené review finding — marker truthfulness
// gate: tvrdenia v komentároch AK testov musia sedieť s commitnutými
// arbitrážnymi dátami. Test je string-pin v oboch smeroch nad zdrojmi marker
// komentárov (akMarkerScanFiles):
//   - zakazuje nepravdivé marker frázy (akForbiddenMarkerPhrases: pôvodné
//     klamstvá o 28/28 s true_proven=false, o arbitrovanom PROVEN
//     false-positive guardovi, o chránenom survivore a hodnotový súd),
//   - vyžaduje opravené marker frázy (akRequiredMarkerPhrases).
//
// Vrátenie zakázanej frázy alebo odstránenie opravenej frázy → test FAIL
// (mutácia doložená v MR k). Súbor tohto testu sa neskenuje
// zámerne — drží zakázané frázy ako dáta gate-u.
//
// Zdroje pravdy:
//   - tools/claim-audit/golden/arbitration.json (raw arbiter labels + komisné
//     contested_resolution),
//   - komisia 3/3 note 8584 (zapísaná v contested_resolution, nie v komentári).

import (
	"os"
	"strings"
	"testing"
)

// akMarkerCommission — komisné verdikty contested prípadov (note 8584,
// 3/3 jednohlasne). Presne 3 true + 2 false; agreement musí byť unanimous.
var akMarkerCommission = map[string]bool{
	"9f81cd52-f718-631a-ce91-8d7a0cdcfff1": false,
	"b9a233d9-162f-392e-28fe-d7a80c65b9c2": true,
	"cd4d2a87-5873-d600-4b54-05e3ca324f6e": false,
	"dc5566b5-2aa2-b39e-9f74-0f2da801513c": true,
	"f05959e3-4039-2d87-cba4-a3bed5ace93b": true,
}

// akMarkerFalsePositiveGuard — 814e83c8 je známy false positive (arbiter
// true_proven=false) držaný v AK-2 ako behaviorálny guard, NIE arbitrovaný
// PROVEN. Pinuje opravené tvrdenie.
const akMarkerFalsePositiveGuard = "814e83c8-707f-e2ca-cb80-288f8dca3842"

// akMarkerScanFiles — zdroje marker komentárov, ktoré gate skenuje
// pôvodný survivor_ak2_test.go bol v #266 konsolidovaný do
// parity_verdict_test.go, preto gate skenuje existujúce súbory).
var akMarkerScanFiles = []string{
	"parity_verdict_test.go",
	"arbitration_signoff_ak_test.go",
	"runtime_partition_ak_test.go",
}

// akForbiddenMarkerPhrases — nepravdivé marker frázy (review finding)
// výskyt ktorejkoľvek v skenovanom zdroji test zhodí.
var akForbiddenMarkerPhrases = []string{
	"28/28 s true_proven=false",
	"arbitrovaný PROVEN 814e83c8",
	"chránené PROVEN (single survivor",
	"je správne",
}

// akRequiredMarkerPhrases — opravené marker frázy (review finding): každá
// musí byť aspoň raz prítomná v skenovaných zdrojoch (union), inak test zhodí.
var akRequiredMarkerPhrases = []string{
	"známy false positive",
	"23× true_proven=false + 5× true",
	"v tomto modeli vychádza PROVEN",
}

// TestMarkersMatchArbitrationData — komentárové marker strings sa musia
// zhodovať s dátami: absenčná trieda (28) = 23× false + 5× true (raw arbiter),
// 5 true == contested_resolution keys, komisné hodnoty presne podľa note 8584,
// 814e83c8 = false; string-pin v oboch smeroch: zakázané marker frázy sa
// nesmú vrátiť a opravené musia byť v zdrojoch testov prítomné.
func TestMarkersMatchArbitrationData(t *testing.T) {
	if _, err := os.Stat(akRuntimeCorpusDir); err != nil {
		t.Skipf("korpus %s nie je dostupný (%v)", akRuntimeCorpusDir, err)
	}
	corpus, err := LoadCorpus(akRuntimeCorpusDir)
	if err != nil {
		t.Fatalf("LoadCorpus: %v", err)
	}
	entries := arbitrationEntriesByID(corpus.Arbitration.Entries)

	// (a)+(b): absenčná trieda sa rozkladá na 23 false + 5 true a práve tých
	// 5 raw-true entries je kľúčmi contested_resolution.
	arbiterTrue := make(map[string]bool, len(akMarkerCommission))
	falseCount := 0
	for _, id := range arbitrationAbsenceClass {
		entry, ok := entries[id]
		if !ok {
			t.Errorf("%s: chýba arbitration entry (absenčná trieda)", id)
			continue
		}
		if entry.TrueProven {
			arbiterTrue[id] = true
			continue
		}
		falseCount++
	}
	if falseCount != 23 || len(arbiterTrue) != 5 {
		t.Fatalf("absenčná trieda = %d false + %d true, čakám 23 false + 5 true (contested)", falseCount, len(arbiterTrue))
	}
	if len(corpus.Arbitration.ContestedResolution) != len(akMarkerCommission) {
		t.Fatalf("contested_resolution = %d entries, čakám %d (komisia 3/3)", len(corpus.Arbitration.ContestedResolution), len(akMarkerCommission))
	}
	for id := range arbiterTrue {
		if _, ok := corpus.Arbitration.ContestedResolution[id]; !ok {
			t.Errorf("%s: raw arbiter true, ale chýba v contested_resolution (komisný verdikt sa nesmie stratiť)", id)
		}
	}
	for id := range corpus.Arbitration.ContestedResolution {
		if !arbiterTrue[id] {
			t.Errorf("%s: contested_resolution mimo raw-true triedy (dáta sa rozišli)", id)
		}
	}

	// (c): komisné hodnoty presne podľa note 8584, agreement unanimous.
	for id, wantTrue := range akMarkerCommission {
		got, ok := corpus.Arbitration.ContestedResolution[id]
		if !ok {
			t.Errorf("%s: chýba contested_resolution záznam", id)
			continue
		}
		if got.TrueProven != wantTrue {
			t.Errorf("%s: contested true_proven=%v, čakám %v (komisia 3/3)", id, got.TrueProven, wantTrue)
		}
		if got.Agreement != "unanimous" {
			t.Errorf("%s: agreement=%q, čakám %q", id, got.Agreement, "unanimous")
		}
		if len(got.ResolvedBy) == 0 || got.Reason == "" {
			t.Errorf("%s: contested záznam bez resolved_by/reason (verdikt musí byť odôvodnený)", id)
		}
	}

	// (d): 814e83c8 je false positive guard, nie arbitrovaný PROVEN.
	guard, ok := entries[akMarkerFalsePositiveGuard]
	if !ok {
		t.Fatalf("%s: chýba arbitration entry", akMarkerFalsePositiveGuard)
	}
	if guard.TrueProven {
		t.Fatalf("%s: true_proven=true, čakám false (známy false positive guard)", akMarkerFalsePositiveGuard)
	}

	// (e): opravené marker strings musia v zdrojoch testov existovať (string
	// pin — vrátenie nepravdivého komentára test zhodí).
	assertMarkerString(t, "parity_verdict_test.go",
		"známy false positive držaný ako behaviorálny guard; arbitráž: true_proven=false (814e83c8)")
	assertMarkerString(t, "parity_verdict_test.go",
		"v tomto modeli vychádza PROVEN (absence=nil)")
	assertMarkerString(t, "arbitration_signoff_ak_test.go",
		"23 false + 5 true (contested)")

	// (f): string-pin v oboch smeroch — zakázané frázy (review finding §1) nesmú byť v
	// žiadnom marker zdroji a opravené frázy musia byť prítomné (AK-2/AK-3).
	assertMarkerPhrases(t)
}

// assertMarkerString — súbor v package priečinku musí obsahovať marker string.
func assertMarkerString(t *testing.T, file, marker string) {
	t.Helper()
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatalf("%s: %v", file, err)
	}
	if !contains(string(raw), marker) {
		t.Fatalf("%s: chýba marker %q (nepravdivý komentár sa vrátil?)", file, marker)
	}
}

// assertMarkerPhrases — string-pin marker komentárov v oboch smeroch: zakázané
// frázy nesmú byť v žiadnom skenovanom zdroji, opravené musia byť aspoň raz
// prítomné (union cez akMarkerScanFiles).
func assertMarkerPhrases(t *testing.T) {
	t.Helper()
	required := make(map[string]bool, len(akRequiredMarkerPhrases))
	for _, file := range akMarkerScanFiles {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		text := string(raw)
		for _, phrase := range akRequiredMarkerPhrases {
			if contains(text, phrase) {
				required[phrase] = true
			}
		}
		assertNoForbiddenPhrases(t, file, text)
	}
	for _, phrase := range akRequiredMarkerPhrases {
		if !required[phrase] {
			t.Errorf("chýba opravená marker fráza %q v žiadnom zo zdrojov %v", phrase, akMarkerScanFiles)
		}
	}
}

// assertNoForbiddenPhrases — riadok skenovaného zdroja nesmie obsahovať žiadnu
// zakázanú marker frázu (line-aware, aby failure ukázal presné miesto).
func assertNoForbiddenPhrases(t *testing.T, file, text string) {
	t.Helper()
	for i, line := range strings.Split(text, "\n") {
		for _, phrase := range akForbiddenMarkerPhrases {
			if contains(line, phrase) {
				t.Errorf("%s:%d: zakázaná marker fráza %q sa vrátila (nepravdivý komentár)", file, i+1, phrase)
			}
		}
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
