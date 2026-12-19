package qualityreplay

// review finding — riadok→rola snapshot (evidence-role taxonómia).
//
// PREČO: päť starých množín (absence.all/conclusive/seeds/toolErrors +
// gate-verified os) a sedem predikátov interpretovalo „čo tento riadok je" po
// svojom. Po #264 je jediný klasifikačný core citation.PayloadRoleOf (payload
// rola) + citation.ResolveRole (pozícia/verifikácia kompozícia). Tento test
// pinuje VÝSTUP core-u na úrovni jednotlivých riadkov pre tri zmrazené
// korpusy (golden, corpus-v2, corpus-v3) — akákoľvek zmena klasifikácie alebo
// resolver kompozície je viditeľný drift, ktorý musí byť vysvetlený po prípade.
//
// SNAPSHOT: testdata/runtime_roles/<corpus>.json, schema_version=1. Generuje
// sa VÝHRADNE explicitne (GNOT_ROLES_BASELINE_UPDATE=1) — zmena súboru je
// potom viditeľný git diff, rovnako ako runtime_baseline (R-47 disciplína).
// Bez premennej bežný `go test ./...` nikdy nezapisuje.
//
// CO-PIN: každý riadok, ktorý má pin v runtime_baseline absence_kinds, musí mať
// v role snapshote ROVNAKÚ triedu; posun triedy musí mať presne zodpovedajúci
// záznam v produkčnom akRuntimeAllowliste (rovnaké pole `absence_kind:<id>`,
// before/after, odôvodnenie). Reason baseline nepinnuje (snapshot nesie len
// kind), preto je reason pinovaný v TOMTO snapshote — dvojitá kontrola drží
// obe vrstvy zosynchronizované.
//
// SCOPE: klasifikované riadky per investigácia = kandidáti (eliminated_by ∪
// evidence_ids eliminovaných/surviving hypotéz) ∪ seeds (META) ∪ toolErrors
// (ERROR). Resolved rola sa NIKDY nerovná internej RolePositive.

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
)

// akRolesSchemaVersion — verzia formátu snapshotu (drift = fail-loud).
const akRolesSchemaVersion = 1

// akRolesBaselineDir — commitnutý snapshot rolí (relatívne k package).
const akRolesBaselineDir = "testdata/runtime_roles"

// akRolesBaseline — snapshot riadok→rola jedného korpusu.
type akRolesBaseline struct {
	SchemaVersion  int                `json:"schema_version"`
	Corpus         string             `json:"corpus"`
	CorpusDigest   string             `json:"corpus_digest"`
	Investigations []akRolesSnapEntry `json:"investigations"`
}

// akRolesSnapEntry — riadky jednej investigácie (zoradené podľa evidence ID).
type akRolesSnapEntry struct {
	InvestigationID string           `json:"investigation_id"`
	Rows            []akRolesSnapRow `json:"rows"`
}

// akRolesSnapRow — jeden klasifikovaný riadok: resolved rola + kind/reason
// z jediného core-u (kind/reason prázdne pre META/ERROR/POSITIVE).
type akRolesSnapRow struct {
	EvidenceID string `json:"evidence_id"`
	Role       string `json:"role"`
	Kind       string `json:"kind"`
	Reason     string `json:"reason"`
}

// akRolesCorpusView — jeden beh mirroru: snapshot entries + distribúcie pre
// coverage assertions (payload rola sa do snapshotu neukladá — je interná).
type akRolesCorpusView struct {
	Entries  []akRolesSnapEntry
	Payload  map[agentloop.Role]int
	Resolved map[agentloop.Role]int
	Rows     int
}

// akRolesViewFor — spočíta snapshot entries a distribúcie z toho istého behu
// mirroru (akRuntimeOutcomeFor), takže test neplatí gate replay dvakrát.
func akRolesViewFor(t *testing.T, corpus *Corpus) akRolesCorpusView {
	t.Helper()
	view := akRolesCorpusView{
		Entries:  make([]akRolesSnapEntry, 0, len(corpus.Investigations)),
		Payload:  make(map[agentloop.Role]int),
		Resolved: make(map[agentloop.Role]int),
	}
	for _, inv := range corpus.Investigations {
		if inv.Report == nil {
			continue
		}
		res := akRuntimeOutcomeFor(t, corpus, inv)
		rows := make([]akRolesSnapRow, 0, len(res.Roles))
		for _, r := range res.Roles {
			rows = append(rows, akRolesSnapRow{
				EvidenceID: r.EvidenceID,
				Role:       string(r.Role),
				Kind:       string(r.Kind),
				Reason:     r.Reason,
			})
			view.Payload[r.Payload]++
			view.Resolved[r.Role]++
			view.Rows++
		}
		view.Entries = append(view.Entries, akRolesSnapEntry{InvestigationID: inv.InvestigationID, Rows: rows})
	}
	return view
}

// TestRuntimeRoleSnapshot — hlavný gate: recompute role snapshotu a porovnanie
// s commitnutým snapshotom + co-pin proti runtime_baseline absence_kinds.
func TestRuntimeRoleSnapshot(t *testing.T) {
	for _, tc := range akRuntimeGateCorpora {
		t.Run(tc.Label, func(t *testing.T) {
			corpus := akRuntimeGateCorpusLoad(t, tc)
			baseline, err := akRolesBaselineRead(tc.Label)
			if err != nil {
				t.Fatalf("%s: %v", tc.Label, err)
			}
			if baseline.SchemaVersion != akRolesSchemaVersion {
				t.Fatalf("%s: snapshot schema_version=%d, chcem %d", tc.Label, baseline.SchemaVersion, akRolesSchemaVersion)
			}
			if baseline.CorpusDigest != corpus.Digest() {
				t.Fatalf("%s: baseline corpus_digest=%s ≠ korpus %s (snapshot patrí inému korpusu)",
					tc.Label, baseline.CorpusDigest, corpus.Digest())
			}
			view := akRolesViewFor(t, corpus)
			drifts := akRolesCompare(baseline.Investigations, view.Entries)
			t.Logf("%s: %d riadkov, %d driftov voči snapshotu, payload=%v resolved=%v",
				tc.Label, view.Rows, len(drifts), view.Payload, view.Resolved)
			akRolesAssertDrifts(t, tc.Label, drifts)
			akRolesCoPin(t, tc.Label, corpus, view)
			akRolesAssertCoverage(t, tc.Label, view, baseline)
		})
	}
}

// TestRuntimeRoleBaselineWrite — explicitný generátor snapshotu (NIE súčasť
// gate behu). Len s GNOT_ROLES_BASELINE_UPDATE=1; zmena je viditeľný diff.
func TestRuntimeRoleBaselineWrite(t *testing.T) {
	if os.Getenv("GNOT_ROLES_BASELINE_UPDATE") != "1" {
		t.Skip("snapshot sa generuje len explicitne: GNOT_ROLES_BASELINE_UPDATE=1")
	}
	for _, tc := range akRuntimeGateCorpora {
		t.Run(tc.Label, func(t *testing.T) {
			corpus := akRuntimeGateCorpusLoad(t, tc)
			view := akRolesViewFor(t, corpus)
			snap := akRolesBaseline{
				SchemaVersion:  akRolesSchemaVersion,
				Corpus:         tc.Label,
				CorpusDigest:   corpus.Digest(),
				Investigations: view.Entries,
			}
			if err := akRolesBaselineWrite(tc.Label, snap); err != nil {
				t.Fatalf("%s: zápis snapshotu: %v", tc.Label, err)
			}
			t.Logf("%s: snapshot zapísaný (%d investigácií, %d riadkov)", tc.Label, len(snap.Investigations), view.Rows)
		})
	}
}

// akRolesCompare — porovnanie snapshot ↔ aktuálny stav po riadkoch. Poradie
// driftov: snapshot poradie investigácií, potom zoradené evidence ID.
func akRolesCompare(baseline, current []akRolesSnapEntry) []akRuntimeDrift {
	got := make(map[string]akRolesSnapEntry, len(current))
	for _, entry := range current {
		got[entry.InvestigationID] = entry
	}
	seen := make(map[string]bool, len(baseline))
	drifts := make([]akRuntimeDrift, 0, 8)
	for _, want := range baseline {
		seen[want.InvestigationID] = true
		entry, ok := got[want.InvestigationID]
		if !ok {
			drifts = append(drifts, akRuntimeDrift{
				InvestigationID: want.InvestigationID,
				Field:           "investigation",
				Before:          fmt.Sprintf("%d rows", len(want.Rows)),
				After:           "<missing>",
			})
			continue
		}
		drifts = append(drifts, akRolesEntryDrifts(want, entry)...)
	}
	for _, entry := range current {
		if seen[entry.InvestigationID] {
			continue
		}
		drifts = append(drifts, akRuntimeDrift{
			InvestigationID: entry.InvestigationID,
			Field:           "investigation",
			Before:          "<absent>",
			After:           fmt.Sprintf("%d rows", len(entry.Rows)),
		})
	}
	return drifts
}

// akRolesEntryDrifts — posuny jednej investigácie (prítomnosť riadku, rola,
// kind, reason).
func akRolesEntryDrifts(want, got akRolesSnapEntry) []akRuntimeDrift {
	byID := make(map[string]akRolesSnapRow, len(got.Rows))
	for _, row := range got.Rows {
		byID[row.EvidenceID] = row
	}
	drifts := make([]akRuntimeDrift, 0, 2)
	for _, w := range want.Rows {
		g, ok := byID[w.EvidenceID]
		if !ok {
			drifts = append(drifts, akRuntimeDrift{
				InvestigationID: want.InvestigationID,
				Field:           "role_row:" + w.EvidenceID,
				Before:          akRolesRowKey(w),
				After:           "<missing>",
			})
			continue
		}
		drifts = append(drifts, akRolesRowDrifts(want.InvestigationID, w, g)...)
	}
	seen := make(map[string]bool, len(want.Rows))
	for _, w := range want.Rows {
		seen[w.EvidenceID] = true
	}
	for _, g := range got.Rows {
		if seen[g.EvidenceID] {
			continue
		}
		drifts = append(drifts, akRuntimeDrift{
			InvestigationID: want.InvestigationID,
			Field:           "role_row:" + g.EvidenceID,
			Before:          "<absent>",
			After:           akRolesRowKey(g),
		})
	}
	return drifts
}

// akRolesRowDrifts — porovnanie jedného riadku po poliach.
func akRolesRowDrifts(invID string, want, got akRolesSnapRow) []akRuntimeDrift {
	drifts := make([]akRuntimeDrift, 0, 3)
	if got.Role != want.Role {
		drifts = append(drifts, akRuntimeDrift{InvestigationID: invID, Field: "role:" + want.EvidenceID, Before: want.Role, After: got.Role})
	}
	if got.Kind != want.Kind {
		drifts = append(drifts, akRuntimeDrift{InvestigationID: invID, Field: "role_kind:" + want.EvidenceID, Before: want.Kind, After: got.Kind})
	}
	if got.Reason != want.Reason {
		drifts = append(drifts, akRuntimeDrift{InvestigationID: invID, Field: "role_reason:" + want.EvidenceID, Before: want.Reason, After: got.Reason})
	}
	return drifts
}

// akRolesRowKey — kompaktný kľúč riadku pre drift správy.
func akRolesRowKey(row akRolesSnapRow) string {
	return row.Role + "/" + row.Kind + "/" + row.Reason
}

// akRolesAllowlist — zámerné posuny rolovej vrstvy (explain-per-case, rovnaká
// disciplína ako akRuntimeAllowlist). Prázdny pri vzniku #264: snapshot je
// generovaný z toho istého core-u, ktorý ho overuje; každý budúci posun musí
// byť vymenovaný.
//
// #274 (review finding): E3 carve-out mení rolu aj diagnostiku troch korpusových
// riadkov (absence_strong → absence_weak, falsifies_observable_behavior →
// partial, live_stream_no_matching_records → empty_without_comparison).
// Príčina je rovnaká vo všetkých: prázdny výsledok bez meraného baseline
// COUNTER porovnania nie je konkluzívna absencia — taká eliminácia nesmie
// vyradiť rivala pre PROVEN (W3 repro).
var akRolesAllowlist = []akRuntimeAllowEntry{
	{Corpus: "corpus-v2", InvestigationID: "79f0a74d-529c-3130-4973-d3391af43145", Field: "role:01a16d22-c414-787b-a167-ff4c68b42e95", Before: "absence_strong", After: "absence_weak", Justification: "#274 (ER-88): E3 bez meraného COUNTER porovnania → slabá absencia (nemôže podložiť elimináciu)"},
	{Corpus: "corpus-v2", InvestigationID: "79f0a74d-529c-3130-4973-d3391af43145", Field: "role_kind:01a16d22-c414-787b-a167-ff4c68b42e95", Before: "falsifies_observable_behavior", After: "partial", Justification: "#274 (ER-88): E3 carve-out — partial/empty_without_comparison"},
	{Corpus: "corpus-v2", InvestigationID: "79f0a74d-529c-3130-4973-d3391af43145", Field: "role_reason:01a16d22-c414-787b-a167-ff4c68b42e95", Before: "live_stream_no_matching_records", After: "empty_without_comparison", Justification: "#274 (ER-88): reason pomenúva chýbajúce merané porovnanie"},
	{Corpus: "corpus-v3", InvestigationID: "4a7baf90-53a3-3cbe-fdc3-999cd8d24242", Field: "role:01a17d37-8cca-74c0-b55b-e4e379ed141b", Before: "absence_strong", After: "absence_weak", Justification: "#274 (ER-88): E3 bez meraného COUNTER porovnania → slabá absencia"},
	{Corpus: "corpus-v3", InvestigationID: "4a7baf90-53a3-3cbe-fdc3-999cd8d24242", Field: "role_kind:01a17d37-8cca-74c0-b55b-e4e379ed141b", Before: "falsifies_observable_behavior", After: "partial", Justification: "#274 (ER-88): E3 carve-out — partial/empty_without_comparison"},
	{Corpus: "corpus-v3", InvestigationID: "4a7baf90-53a3-3cbe-fdc3-999cd8d24242", Field: "role_reason:01a17d37-8cca-74c0-b55b-e4e379ed141b", Before: "live_stream_no_matching_records", After: "empty_without_comparison", Justification: "#274 (ER-88): reason pomenúva chýbajúce merané porovnanie"},
	{Corpus: "corpus-v3", InvestigationID: "ea60ea3c-9aa2-aeef-2f9e-6a31887fe9eb", Field: "role:01a17cfc-a49a-7dc4-85c9-7d60a7592499", Before: "absence_strong", After: "absence_weak", Justification: "#274 (ER-88): E3 bez meraného COUNTER porovnania → slabá absencia"},
	{Corpus: "corpus-v3", InvestigationID: "ea60ea3c-9aa2-aeef-2f9e-6a31887fe9eb", Field: "role_kind:01a17cfc-a49a-7dc4-85c9-7d60a7592499", Before: "falsifies_observable_behavior", After: "partial", Justification: "#274 (ER-88): E3 carve-out — partial/empty_without_comparison"},
	{Corpus: "corpus-v3", InvestigationID: "ea60ea3c-9aa2-aeef-2f9e-6a31887fe9eb", Field: "role_reason:01a17cfc-a49a-7dc4-85c9-7d60a7592499", Before: "live_stream_no_matching_records", After: "empty_without_comparison", Justification: "#274 (ER-88): reason pomenúva chýbajúce merané porovnanie"},
}

// akRolesAssertDrifts — každý drift musí mať presne zodpovedajúci záznam
// v akRolesAllowliste; nepoužitý záznam = stale allowlist → fail.
func akRolesAssertDrifts(t *testing.T, corpus string, drifts []akRuntimeDrift) {
	t.Helper()
	used := make(map[int]bool, len(akRolesAllowlist))
	for _, drift := range drifts {
		idx := akRuntimeAllowIndexIn(akRolesAllowlist, corpus, drift)
		if idx < 0 {
			t.Errorf("%s: NEZDÔVODNENÝ rolový posun %s/%s: %q → %q",
				corpus, drift.InvestigationID, drift.Field, drift.Before, drift.After)
			continue
		}
		used[idx] = true
	}
	for i, entry := range akRolesAllowlist {
		if entry.Corpus != corpus || used[i] {
			continue
		}
		if entry.Justification == "" {
			t.Errorf("rolový allowlist[%d] %s/%s nemá odôvodnenie", i, entry.InvestigationID, entry.Field)
		}
		t.Errorf("rolový allowlist[%d] %s/%s (%q→%q) nebol pozorovaný — stale záznam sa musí odstrániť",
			i, entry.InvestigationID, entry.Field, entry.Before, entry.After)
	}
}

// akRolesCoPin — mutual audit rolovej vrstvy a runtime_baseline absence_kinds:
// každý riadok s baseline pinom musí mať ROVNAKÚ triedu (posun triedy musí mať
// záznam v produkčnom akRuntimeAllowliste — rovnaké pole `absence_kind:<id>`).
// Nové klasifikácie (ID bez baseline pinu) sa len spočítajú (diagnostika).
func akRolesCoPin(t *testing.T, label string, corpus *Corpus, view akRolesCorpusView) {
	t.Helper()
	baseline, err := akRuntimeBaselineRead(label)
	if err != nil {
		t.Fatalf("%s: co-pin: %v", label, err)
	}
	rowsByInv := akRolesRowsByInvestigation(view)
	pinned, explained := akRolesCoPinBaseline(t, label, baseline, rowsByInv)
	newRows := akRolesCountNewAbsenceRows(baseline, view)
	t.Logf("%s: co-pin %d baseline pinov (%d kind posunov vysvetlených allowlistom), %d nových absence riadkov v role snapshote",
		label, pinned, explained, newRows)
}

// akRolesRowsByInvestigation — index snapshot riadkov investigation → evidence ID.
func akRolesRowsByInvestigation(view akRolesCorpusView) map[string]map[string]akRolesSnapRow {
	rowsByInv := make(map[string]map[string]akRolesSnapRow, len(view.Entries))
	for _, entry := range view.Entries {
		byID := make(map[string]akRolesSnapRow, len(entry.Rows))
		for _, row := range entry.Rows {
			byID[row.EvidenceID] = row
		}
		rowsByInv[entry.InvestigationID] = byID
	}
	return rowsByInv
}

// akRolesCoPinBaseline — každý baseline absence pin musí mať riadok v role
// snapshote s rovnakou triedou; posun triedy musí byť vysvetlený produkčným
// akRuntimeAllowlistom (rovnaké pole `absence_kind:<id>`).
func akRolesCoPinBaseline(t *testing.T, label string, baseline akRuntimeBaseline, rowsByInv map[string]map[string]akRolesSnapRow) (int, int) {
	t.Helper()
	pinned, explained := 0, 0
	for _, want := range baseline.Investigations {
		byID := rowsByInv[want.InvestigationID]
		for eid, baseKind := range want.AbsenceKinds {
			pinned++
			row, ok := byID[eid]
			if !ok {
				t.Errorf("%s/%s: co-pin: baseline pin %s chýba v role snapshote", label, want.InvestigationID, eid)
				continue
			}
			if row.Kind == baseKind {
				continue
			}
			if akRuntimeAllowIndex(label, akRuntimeDrift{InvestigationID: want.InvestigationID, Field: "absence_kind:" + eid, Before: baseKind, After: row.Kind}) < 0 {
				t.Errorf("%s/%s: co-pin: kind %s: %q ≠ baseline %q bez allowlist záznamu",
					label, want.InvestigationID, eid, row.Kind, baseKind)
				continue
			}
			explained++
		}
	}
	return pinned, explained
}

// akRolesCountNewAbsenceRows — absence riadky v role snapshote, ktoré baseline
// ešte nemá (nová klasifikácia; diagnostika, nie drift).
func akRolesCountNewAbsenceRows(baseline akRuntimeBaseline, view akRolesCorpusView) int {
	byInv := make(map[string]map[string]string, len(baseline.Investigations))
	for _, want := range baseline.Investigations {
		byInv[want.InvestigationID] = want.AbsenceKinds
	}
	newRows := 0
	for _, entry := range view.Entries {
		base := byInv[entry.InvestigationID]
		for _, row := range entry.Rows {
			if row.Kind == "" {
				continue
			}
			if _, ok := base[row.EvidenceID]; !ok {
				newRows++
			}
		}
	}
	return newRows
}

// akRolesAssertCoverage — pokrytie taxonómie: kde korpus poskytuje riadky,
// musí byť aspoň jeden. ERROR má vo všetkých korpusoch 0 riadkov (merané
// #264) — ERROR rolu preto pinujú syntetické unit testy v citation
// (TestPayloadRoleOfSyntheticPins), nie korpusový snapshot.
func akRolesAssertCoverage(t *testing.T, label string, view akRolesCorpusView, baseline akRolesBaseline) {
	t.Helper()
	if view.Payload[agentloop.RoleMeta] < 1 {
		t.Errorf("%s: chýba META riadok (seeds) — korpus poskytuje seed riadky", label)
	}
	if view.Payload[agentloop.RoleAbsenceWeak] < 1 {
		t.Errorf("%s: chýba ABSENCE_WEAK riadok — korpus poskytuje nekonkluzívne absencie", label)
	}
	if view.Payload[agentloop.RoleAbsenceStrong] < 1 {
		t.Errorf("%s: chýba ABSENCE_STRONG riadok — korpus poskytuje konkluzívne absencie", label)
	}
	if view.Payload[agentloop.RoleError] != 0 {
		t.Errorf("%s: korpus má %d ERROR riadkov, meranie #264 hovorí 0 (snapshot by potreboval nový pin)",
			label, view.Payload[agentloop.RoleError])
	}
	if view.Resolved[agentloop.RoleMeta] < 1 {
		t.Errorf("%s: chýba resolved META rola", label)
	}
	if view.Rows < len(baseline.Investigations) {
		t.Errorf("%s: riadkov=%d < investigácií=%d", label, view.Rows, len(baseline.Investigations))
	}
}

// akRolesBaselinePath — cesta snapshotu pre korpus (testdata, commitnuté).
func akRolesBaselinePath(label string) string {
	return filepath.Join(akRolesBaselineDir, label+".json")
}

// akRolesBaselineRead — načítanie snapshotu (fail-loud: chýbajúci súbor je
// chyba, nie tichý skip — gate bez snapshotu nemá čo porovnávať).
func akRolesBaselineRead(label string) (akRolesBaseline, error) {
	var snap akRolesBaseline
	data, err := os.ReadFile(akRolesBaselinePath(label))
	if err != nil {
		return snap, fmt.Errorf("role snapshot %s: %w", label, err)
	}
	if err := json.Unmarshal(data, &snap); err != nil {
		return snap, fmt.Errorf("role snapshot %s: parse: %w", label, err)
	}
	if len(snap.Investigations) == 0 {
		return snap, fmt.Errorf("role snapshot %s: prázdny zoznam investigácií", label)
	}
	return snap, nil
}

// akRolesBaselineWrite — zápis snapshotu (deterministické odsadenie + \n).
func akRolesBaselineWrite(label string, snap akRolesBaseline) error {
	data, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if err := os.MkdirAll(akRolesBaselineDir, 0o750); err != nil {
		return err
	}
	return os.WriteFile(akRolesBaselinePath(label), data, 0o600)
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
