package qualityreplay

// AK-1/AK-2/AK-6 runtime semantika (review finding, S3.6) — permanentný
// korpusový regresný test PLNÉHO runtime mirroru `applySurvivorRepair`
// (`cmd/gnothective/investigate_adapters.go`): gateReport → gate-verified
// množina → ApplyDowngrade → B8 repair pass (backing = zdieľaný
// agentloop.IsEliminationBacked, S3.6) → cielený GateEvidenceIDs pass →
// DeriveSurvivorVerdict → zúžujúci gate na root_cause.status.
//
// PREČO: S3.5 ukázal, že AK-2 test (in-loop `known` set) NIE je runtime
// semantika — cmd adaptér stavia verified z D12 gate verdiktov a aplikuje
// repair pass. Tento test preto meria presne to, čo sa stane s korpusovým
// reportom pri novom gate behu:
//
//   - 10 reportov (S2/S3.5) → UNPROVEN (≥2 efektívne survivory, všetky podložené),
//   - 2 reporty (97d2592a, d5960a43; #204-r2) → UNRESOLVED: repair pass z nich
//     spraví zero-evidence survivora, ktorý nie je podložený (IsSurvivorBacked),
//   - 25 reportov (currentBehaviorAbsenceFlips; #204 rezíduum 1a + review finding) →
//     UNPROVEN: nekonkluzívna absencia (vacuous/partial) nesmie podložiť
//     elimináciu, po repair passe padá PROVEN na UNPROVEN,
//   - 15 reportov → UNPROVEN ako RC-F trieda (runtimeRCFEliminationFlips):
//     review finding (§E2.7) zrušil legacy fallback IsEliminationBacked
//     pre status eliminated. Všetkých 15 malo eliminácie BEZ `eliminated_by`
//     (korpus: 54/54 eliminácií bez poľa) a boli „podložené" iba fallbackom
//     evidence_ids ∩ verified — teda cudzím overeným záznamom, ktorý
//     protidôkazom nie je. Po RC-F sa každá taká eliminácia vráti medzi
//     survivorov → ≥2 efektívni survivori → UNPROVEN. Trojica komisiou
//     adjudikovaných PROVEN (b9a233d9, dc5566b5, f05959e3) a false-positive
//     guard 814e83c8 sú v tej istej triede: ich PROVEN stál presne na
//     fallbacku (probe: každá eliminovaná hypotéza mala elim_by=0 a všetky
//     evidence_ids overené) — allowlist podľa §5.1 s odôvodnením po prípade,
//     nie tichá regenerácia baseline,
//   - 275b15a2: AK-3 fantómová výnimka MENÍ PIN z UNRESOLVED na UNPROVEN —
//     RC-F ho zbaví eliminácií skôr, než sa uplatní phantom hard reject
//     (root_cause stále cituje neexistujúce `01a160fe-6650-74ee-ad01-615372350eb9`,
//     takže citation failure ostáva; AK-3 hard reject je krytý
//     quorum_truth_table_a4_test.go cell5 + surface_gate_test.go, tento pin
//     je runtime-partition dôsledok, nie kalibrácia fantómu),
//   - všetky ostatné reporty zero-diff.
//
// Test je bez build tagu (rovnako ako AK-2): číta verzovaný korpus, v CI beží
// vždy; bez korpusu sa graceful-skipne.

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/citation"
)

// akRuntimeCorpusDir — verzovaný korpus (cesta v package).
const akRuntimeCorpusDir = "../../tools/claim-audit/golden"

// arbitrationAbsenceClass — DÁTOVÁ trieda (28), ktorú arbitráž pokrýva:
// pôvodných 28 absence-backed flipov. Používa ju sign-off guard a marker test
// (23× true_proven=false + 5× true); runtime behaviorálna trieda je menšia
// (currentBehaviorAbsenceFlips) — dáta sa nesmú zamieňať s aktuálnym
// správaním klasifikátora.
var arbitrationAbsenceClass = []string{
	"14b63cef-7dfc-17e5-c72c-e9750a32f71c",
	"1d7d927b-b9f9-4cb8-8d88-145e839cb004",
	"20c31fbf-36cd-18dc-ebff-d70ff1abdf4e",
	"2210ae68-702f-46f1-2d3d-991c5d108877",
	"3b65062c-9eef-e4d4-94a0-e301d0f18359",
	"4a85808d-64e1-2cf8-30a3-0f0edb15319c",
	"4fd7c464-cbbf-9141-485e-5409d24d556b",
	"53a25171-2f10-c3a1-2f83-a2237966f154",
	"63b81c14-6939-a1c3-86e4-cd02bd4e6bda",
	"6fd2100e-4b95-8177-cd30-06b3c5a10f6d",
	"70f5bcb8-3272-48ea-2fb1-70b6d2e18979",
	"78c2b116-6e0d-21e9-b395-fd4407db0d29",
	"9e7d999d-c842-d6fe-b418-196c07738649",
	"9f81cd52-f718-631a-ce91-8d7a0cdcfff1",
	"a6f52b7d-b65d-a9c2-2517-2aa093450990",
	"a779bbf6-8bfd-abde-3796-954c81942eb3",
	"a890e85c-7c50-bba0-118d-7bb3194a9827",
	"aad0e206-2a25-b758-acaa-28317a7b0f4f",
	"b3961ac0-b8d2-b7d2-b2e0-eeaaa8afb143",
	"b9a233d9-162f-392e-28fe-d7a80c65b9c2",
	"c2ea63ea-ef0b-3ae2-d055-21fbe4d79e15",
	"c6038c86-0f5b-c4e7-f456-b29ecfcc1639",
	"cd4d2a87-5873-d600-4b54-05e3ca324f6e",
	"d61cd934-a72e-cff2-b8a6-9df8c3e2b897",
	"dc5566b5-2aa2-b39e-9f74-0f2da801513c",
	"ef0d9dbc-bd2f-8070-9aa2-0c897c02044b",
	"f05959e3-4039-2d87-cba4-a3bed5ace93b",
	"f1bc6f7d-08a7-69f4-626e-1f963ff1e0a1",
}

// akRuntimeOutcome — verdiktový výsledok runtime mirroru jednej investigácie:
// root_cause status + efektívna survivorská množina (hypothesis IDs po repair
// passe) + triedy absence per evidence ID (replayový analóg report.absence_kinds[]).
// requirement: gate porovnáva práve tieto tri polia, nie byte digest.
type akRuntimeOutcome struct {
	Status       string
	Survivors    []string
	AbsenceKinds map[string]string
	// Roles — review finding: riadok→rola projekcia klasifikovaných riadkov
	// (kandidáti ∪ seeds ∪ toolErrors), resolved cez citation.ResolveRole.
	// Gate porovnáva prvé tri polia; role snapshot má vlastný test.
	Roles []akRuntimeRoleRow
}

// akRuntimeOutcomeFor — plný verdiktový outcome (status + survivors + triedy
// absence) toho istého mirroru.
func akRuntimeOutcomeFor(t *testing.T, corpus *Corpus, inv Investigation) akRuntimeOutcome {
	t.Helper()
	report := inv.Report.Final
	if len(report.Claims) == 0 {
		// Runtime short-circuit: gateDraftVerdicts vráti report pred GateReport
		// (investigate_adapters.go) — žiadny gate, žiadny repair.
		return akRuntimeOutcome{Status: report.RootCause.Status}
	}
	store := corpus.EvidenceStore()
	// review finding: klasifikácia absence sa počíta RAZ pred gate-om
	// (rovnaké poradie ako cmd adaptér gateDraftVerdicts): kontext z reálnych
	// korpusových evidence riadkov (tool/query/raw), decider pre gate a obe
	// množiny (all + conclusive) pre repair/recompute.
	absence := akRuntimeAbsence(report.Hypotheses, inv.Evidence)
	// review finding + review finding, review finding: seed/meta aj
	// tool_error množiny sú PROJEKCIE rolovej taxonómie (META/ERROR rola) toho
	// istého jediného core — žiadny druhý výklad typu v replayi ani v produkcii.
	seeds := akRuntimeSeeds(absence.payloads)
	toolErrors := akRuntimeToolErrors(absence.payloads)
	gate, err := citation.GateReport(context.Background(), report, store, citation.DefaultThreshold)
	if err != nil {
		t.Fatalf("%s: GateReport: %v", inv.InvestigationID, err)
	}

	verified := akRuntimeVerified(report, gate)
	// review finding: riadok→rola projekcia (pozícia + verifikácia) sa
	// počíta z toho istého behu — role snapshot má vlastný gate test.
	roles := akRuntimeRoleRows(report, absence, verified)
	// review finding: identita claimov, nad ktorými gate bežal — snapshot
	// pred ApplyDowngrade (ClaimIndex verdiktov je index do tohto claims[]).
	gatedClaims := report.Claims
	report, _ = citation.ApplyDowngrade(report, gate.Claims)
	failures := akRuntimeFailures(report, gatedClaims, gate)

	// B8 repair pass: nepodložené eliminácie → cielený D12 pass → survived.
	report.Hypotheses = slices.Clone(report.Hypotheses)
	failures = akRuntimeRepair(t, inv, report.Hypotheses, verified, absence, seeds, store, failures)

	verdict := agentloop.DeriveSurvivorVerdict(report.Hypotheses, verified, failures, absence.all, absence.conclusive, seeds, toolErrors)
	return akRuntimeOutcome{
		Status:       akRuntimeNarrow(report.RootCause.Status, verdict),
		Survivors:    akRuntimeSurvivorIDs(report.Hypotheses),
		AbsenceKinds: akRuntimeAbsenceKindStrings(absence.kinds),
		Roles:        roles,
	}
}

// akRuntimeSeeds — review finding, review finding: seed/meta množina
// je PROJEKCIA rolovej taxonómie — ID riadkov s payload rolou META
// (Tool == agentloop.ClusterContextSeedTool), ktorú počíta jediný core
// citation.PayloadRoleOf. Replay tak nedrží druhý výklad meta typu.
func akRuntimeSeeds(payloads map[string]akRuntimeRolePayload) map[string]struct{} {
	seeds := make(map[string]struct{})
	for id, p := range payloads {
		if p.role == agentloop.RoleMeta {
			seeds[id] = struct{}{}
		}
	}
	return seeds
}

// akRuntimeToolErrors — review finding, review finding: tool_error
// množina je PROJEKCIA rolovej taxonómie — ID riadkov s payload rolou ERROR
// (diskriminátor citation.IsToolErrorEnvelope v jedinom core). Skladá sa
// z TOHO ISTÉHO snapshotu ako absence a seeds (jeden inv.Evidence zdroj).
func akRuntimeToolErrors(payloads map[string]akRuntimeRolePayload) map[string]struct{} {
	toolErrors := make(map[string]struct{})
	for id, p := range payloads {
		if p.role == agentloop.RoleError {
			toolErrors[id] = struct{}{}
		}
	}
	return toolErrors
}

// akRuntimeSurvivorIDs — efektívna survivorská množina po repair passe
// (poradie reportu = deterministické). Hypotéza bez ID (staršie reporty) sa
// identifikuje ordálom, aby množina zostala porovnateľná bez kolízií.
func akRuntimeSurvivorIDs(hypotheses []agentloop.Hypothesis) []string {
	out := make([]string, 0, len(hypotheses))
	for i := range hypotheses {
		if !agentloop.IsSurvivingHypothesisStatus(hypotheses[i].Status) {
			continue
		}
		id := hypotheses[i].ID
		if id == "" {
			id = fmt.Sprintf("#%d", i)
		}
		out = append(out, id)
	}
	return out
}

// akRuntimeAbsenceKindStrings — triedy absence per evidence ID (nil = žiadna
// klasifikovaná absencia; prázdna mapa by v snapshote bola šum).
func akRuntimeAbsenceKindStrings(kinds map[string]citation.AbsenceKind) map[string]string {
	if len(kinds) == 0 {
		return nil
	}
	out := make(map[string]string, len(kinds))
	for id, kind := range kinds {
		out[id] = string(kind)
	}
	return out
}

// akRuntimeRoleRow — jeden riadok→rola záznam (review finding): payload
// rola (interná, nikdy sa neukladá), RESOLVED rola (pozícia + verifikácia) a
// kind/reason z jediného klasifikačného core.
type akRuntimeRoleRow struct {
	EvidenceID string
	Payload    agentloop.Role
	Role       agentloop.Role
	Kind       citation.AbsenceKind
	Reason     string
}

// akRuntimeRoleRows — riadok→rola projekcia jednej investigácie (review finding
// Scope = klasifikované riadky (kandidáti ∪ seeds ∪ toolErrors)
// resolved rola = citation.ResolveRole(payload, citedAsCounter, verified),
// kde citedAsCounter = ID je v eliminated_by ktorejkoľvek hypotézy a verified
// = gate-verified množina mirroru. Poradie = sorted evidence ID.
func akRuntimeRoleRows(report agentloop.FinalReport, absence akRuntimeAbsenceSet, verified map[string]bool) []akRuntimeRoleRow {
	counter := akRuntimeCounterIDs(report.Hypotheses)
	ids := make([]string, 0, len(absence.payloads))
	for id, p := range absence.payloads {
		if _, isCandidate := absence.candidates[id]; !isCandidate {
			if p.role != agentloop.RoleMeta && p.role != agentloop.RoleError {
				continue // non-cited POSITIVE riadky nie sú v scope snapshotu
			}
		}
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]akRuntimeRoleRow, 0, len(ids))
	for _, id := range ids {
		p := absence.payloads[id]
		kind, reason := "", ""
		if p.role == agentloop.RoleAbsenceStrong || p.role == agentloop.RoleAbsenceWeak {
			// Kind/reason nesie LEN absenčná rola; META/ERROR/POSITIVE majú
			// prázdne polia (AbsenceNone = "none" sa do snapshotu neukladá).
			kind, reason = string(p.kind), p.reason
		}
		out = append(out, akRuntimeRoleRow{
			EvidenceID: id,
			Payload:    p.role,
			Role:       citation.ResolveRole(p.role, counter[id], verified[id]),
			Kind:       citation.AbsenceKind(kind),
			Reason:     reason,
		})
	}
	return out
}

// akRuntimeCounterIDs — ID citované v eliminated_by ktorejkoľvek hypotézy
// (pozícia protidôkazu pre ResolveRole; status hypotézy nerozhoduje — po
// repair passe sa mení, deklarácia protidôkazu nie).
func akRuntimeCounterIDs(hypotheses []agentloop.Hypothesis) map[string]bool {
	out := make(map[string]bool)
	for i := range hypotheses {
		for _, id := range hypotheses[i].EliminatedBy {
			if id != "" {
				out[id] = true
			}
		}
	}
	return out
}

// akRuntimeRolePayload — payload rola jedného evidence riadku + kind/reason
// z jediného klasifikačného core (citation.PayloadRoleOf, review finding).
type akRuntimeRolePayload struct {
	role   agentloop.Role
	kind   citation.AbsenceKind
	reason string
}

// akRuntimeAbsenceSet — mirror cmd eliminationAbsence: všetky absence ID
// (all), podmnožina konkluzívnych, per-ID trieda pre gate decider a payload
// roly všetkých riadkov (projekcie seeds/toolErrors/role snapshotu).
// Jeden beh klasifikátora obsluhuje gate, repair aj recompute.
type akRuntimeAbsenceSet struct {
	all        map[string]struct{}
	conclusive map[string]struct{}
	kinds      map[string]citation.AbsenceKind
	payloads   map[string]akRuntimeRolePayload
	candidates map[string]struct{}
}

// akRuntimeEvidenceIndex — kontextový index investigácie nad jej evidence
// riadkami (rovnaké mapovanie Tool/Query/RawResult ako produkčný adaptér).
// Jeden konštruktor pre runtime mirror aj FD-4 syntetické piny: druhý zápis
// mapovania by bol drift (pattern).
func akRuntimeEvidenceIndex(evidence []Evidence) citation.AbsenceEvidenceIndex {
	rows := make([]citation.AbsenceEvidenceRow, 0, len(evidence))
	for _, ev := range evidence {
		rows = append(rows, citation.AbsenceEvidenceRow{Tool: ev.Tool, Query: ev.Query, Raw: ev.RawResult})
	}
	return citation.NewAbsenceEvidenceIndex(rows)
}

// akRuntimeAbsence — mirror cmd classifyEliminationAbsence nad KORPUSOVÝMI
// evidence riadkami: kandidáti = eliminated_by ∪ evidence_ids ELIMINOVANÝCH
// hypotéz (z pôvodných statusov); payload roly všetkých riadkov počíta jediný
// core citation.PayloadRoleOf (review finding — žiadny druhý mirror
// klasifikácie). Absencia, ktorá nie je konkluzívna, nesmie podložiť
// elimináciu (invariant I1); konkluzívna áno (komisia 3/3, #236).
func akRuntimeAbsence(hypotheses []agentloop.Hypothesis, evidence []Evidence) akRuntimeAbsenceSet {
	out := akRuntimeAbsenceSet{
		all:        make(map[string]struct{}),
		conclusive: make(map[string]struct{}),
		kinds:      make(map[string]citation.AbsenceKind),
		payloads:   make(map[string]akRuntimeRolePayload, len(evidence)),
		candidates: make(map[string]struct{}),
	}
	index := akRuntimeEvidenceIndex(evidence)
	texts := akRuntimeCandidateHypothesisTexts(hypotheses)
	byID := make(map[string]Evidence, len(evidence))
	for _, ev := range evidence {
		if ev.ID == "" {
			continue
		}
		byID[ev.ID] = ev
		role, kind, reason := citation.PayloadRoleOf(ev.RawResult, ev.Tool, ev.Query, &index, texts[ev.ID])
		out.payloads[ev.ID] = akRuntimeRolePayload{role: role, kind: kind, reason: reason}
	}
	for _, id := range akRuntimeAbsenceBackingCandidates(hypotheses) {
		out.candidates[id] = struct{}{}
		if _, found := byID[id]; !found {
			continue // neexistencia nemá payload (rovnaké ako produkcia)
		}
		p := out.payloads[id]
		if p.role != agentloop.RoleAbsenceStrong && p.role != agentloop.RoleAbsenceWeak {
			continue // META/ERROR/POSITIVE — mimo absence projekcií
		}
		out.all[id] = struct{}{}
		out.kinds[id] = p.kind
		if p.role == agentloop.RoleAbsenceStrong {
			out.conclusive[id] = struct{}{}
		}
	}
	return out
}

// akRuntimeAbsenceBackingCandidates — mirror cmd absenceBackingCandidates:
// deterministické (sorted unique) evidence ID vstupujúce do absence
// klasifikácie — eliminated_by ∪ evidence_ids ELIMINOVANÝCH hypotéz +
// evidence_ids SURVIVING hypotéz (review finding: absencia citovaná len
// survivorom musí byť klasifikovaná, inak ju anyPositiveID počíta ako
// pozitívny dôkaz).
func akRuntimeAbsenceBackingCandidates(hypotheses []agentloop.Hypothesis) []string {
	seen := make(map[string]struct{}, len(hypotheses))
	ids := make([]string, 0, len(hypotheses))
	add := func(candidates []string) {
		for _, id := range candidates {
			if id == "" {
				continue
			}
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			ids = append(ids, id)
		}
	}
	for i := range hypotheses {
		switch {
		case agentloop.IsEliminatedHypothesisStatus(hypotheses[i].Status):
			add(hypotheses[i].EliminatedBy)
			add(hypotheses[i].EvidenceIDs)
		case agentloop.IsSurvivingHypothesisStatus(hypotheses[i].Status):
			add(hypotheses[i].EvidenceIDs)
		}
	}
	sort.Strings(ids)
	return ids
}

// akRuntimeCandidateHypothesisTexts — mirror cmd
// absenceCandidateHypothesisTexts: mapa evidence ID → text hypotézy
// (deterministicky prvý výskyt v poradí reportu; eliminované hypotézy majú
// prednosť pred surviving — rovnaké poradie ako produkcia).
func akRuntimeCandidateHypothesisTexts(hypotheses []agentloop.Hypothesis) map[string]string {
	out := make(map[string]string)
	for _, status := range []func(string) bool{
		agentloop.IsEliminatedHypothesisStatus,
		agentloop.IsSurvivingHypothesisStatus,
	} {
		for i := range hypotheses {
			h := hypotheses[i]
			if !status(h.Status) {
				continue
			}
			for _, id := range append(append([]string{}, h.EliminatedBy...), h.EvidenceIDs...) {
				if id == "" {
					continue
				}
				if _, seen := out[id]; !seen {
					out[id] = h.Text
				}
			}
		}
	}
	return out
}

// akRuntimeVerified — gateVerifiedEvidenceIDs: PASS claim evidence_ids
// (ClaimIndex do pôvodného claims[]) ∪ PASS povrchové verdikty.
func akRuntimeVerified(report agentloop.FinalReport, gate citation.GateResult) map[string]bool {
	verified := make(map[string]bool, len(report.Claims))
	akRuntimeVerifiedClaims(report, gate.Claims, verified)
	akRuntimeVerifiedSurfaces(gate.Surfaces, verified)
	return verified
}

// akRuntimeVerifiedClaims — PASS claim → všetky jeho evidence_ids sú overené
// (ClaimIndex ukazuje do pôvodného claims[], nie do downgradovaného).
func akRuntimeVerifiedClaims(report agentloop.FinalReport, verdicts []citation.Verdict, verified map[string]bool) {
	for _, v := range verdicts {
		if !v.Pass || v.ClaimIndex < 0 || v.ClaimIndex >= len(report.Claims) {
			continue
		}
		for _, id := range report.Claims[v.ClaimIndex].EvidenceIDs {
			if id != "" {
				verified[id] = true
			}
		}
	}
}

// akRuntimeVerifiedSurfaces — PASS povrchový verdikt → jeho evidence_id overené.
func akRuntimeVerifiedSurfaces(verdicts []citation.SurfaceVerdict, verified map[string]bool) {
	for _, v := range verdicts {
		if v.Pass && v.EvidenceID != "" {
			verified[v.EvidenceID] = true
		}
	}
}

// akRuntimeFailures — citation failures pre DeriveSurvivorVerdict: povrchové
// FAILy (surviving/root_cause) + LIVE claim failures. review finding
// claim failures sú viazané na identitu claimu a prečistené voči FINÁLNYM
// claims[] — rovnaké citation helpery ako produkčný adaptér (žiadny druhý
// výklad identitného pravidla); failure pre odstránený/prepísaný claim sa
// nezapočíta.
func akRuntimeFailures(report agentloop.FinalReport, gatedClaims []agentloop.Claim, gate citation.GateResult) []string {
	failures := akRuntimeSurfaceFailures(report, gate)
	live := citation.LiveClaimFailures(citation.ClaimFailures(gate.Claims, gatedClaims), report.Claims)
	return append(failures, citation.ClaimFailureDetails(live)...)
}

// akRuntimeRepair — B8 repair pass: nepodložené eliminácie → cielený D12 pass
// → survived (mutuje hypotheses in-place, rovnako ako cmd adaptér na klone).
// review finding: backing rozhoduje dvojica (absence.all, absence.conclusive) — presne
// ako produkčný applySurvivorRepair (konkluzívna absencia elimináciu podloží).
func akRuntimeRepair(t *testing.T, inv Investigation, hypotheses []agentloop.Hypothesis,
	verified map[string]bool, absence akRuntimeAbsenceSet, seeds map[string]struct{},
	store citation.EvidenceStore, failures []string) []string {
	t.Helper()
	for _, idx := range akRuntimeUnbacked(hypotheses, verified, absence, seeds) {
		h := hypotheses[idx]
		verdicts, err := citation.GateEvidenceIDs(context.Background(), citation.SurfaceHypothesis, idx, h.ID, h.EvidenceIDs, store)
		if err != nil {
			t.Fatalf("%s: targeted GateEvidenceIDs: %v", inv.InvestigationID, err)
		}
		failures = akRuntimeRepairVerdicts(verdicts, verified, failures)
		hypotheses[idx].Status = "SURVIVED"
	}
	return failures
}

// akRuntimeRepairVerdicts — PASS → verified evidence_id; FAIL → failures detail.
func akRuntimeRepairVerdicts(verdicts []citation.SurfaceVerdict, verified map[string]bool, failures []string) []string {
	for _, v := range verdicts {
		if !v.Pass {
			failures = append(failures, v.Detail())
			continue
		}
		if v.EvidenceID != "" {
			verified[v.EvidenceID] = true
		}
	}
	return failures
}

// akRuntimeSurfaceFailures — gateSurfaceCitationFailures: root_cause FAILy +
// surviving hypothesis FAILy (eliminated_by FAIL nie je citation_failure).
func akRuntimeSurfaceFailures(report agentloop.FinalReport, gate citation.GateResult) []string {
	out := make([]string, 0)
	for _, v := range gate.Surfaces {
		if v.Pass {
			continue
		}
		switch v.Surface {
		case citation.SurfaceRootCause:
			out = append(out, v.Detail())
		case citation.SurfaceHypothesis:
			if v.HypothesisIndex >= 0 && v.HypothesisIndex < len(report.Hypotheses) &&
				agentloop.IsSurvivingHypothesisStatus(report.Hypotheses[v.HypothesisIndex].Status) {
				out = append(out, v.Detail())
			}
		}
	}
	return out
}

// akRuntimeUnbacked — unbackedEliminationIndexes: backing je ZDIEĽANÝ s
// agentloop (IsEliminationBacked) — eliminated_by autoritatívne, legacy
// fallback evidence_ids ∩ verified; #204 rezíduum 1a + review finding: nekonkluzívna
// absencia nepodloží elimináciu v žiadnej vetve, konkluzívna podloží.
func akRuntimeUnbacked(hypotheses []agentloop.Hypothesis, verified map[string]bool, absence akRuntimeAbsenceSet, seeds map[string]struct{}) []int {
	out := make([]int, 0)
	for i := range hypotheses {
		if !agentloop.IsEliminatedHypothesisStatus(hypotheses[i].Status) {
			continue
		}
		if agentloop.IsEliminationBacked(hypotheses[i], verified, absence.all, absence.conclusive, seeds) {
			continue
		}
		out = append(out, i)
	}
	return out
}

// akRuntimeNarrow — applyDerivedSurvivorVerdict: PROVEN → derived; UNPROVEN →
// UNRESOLVED len ak derived UNRESOLVED; inak bez zmeny (nikdy upgrade).
func akRuntimeNarrow(declared string, verdict agentloop.SurvivorVerdict) string {
	// review finding: narrowing NIE je druhý výklad — replay použije ten
	// istý write-path helper ako produkčný adaptér (refine UNPROVEN→PC, rank
	// odmietnutia, laterálne zápisy). Hypotézy helper nepotrebuje.
	rep := agentloop.FinalReport{RootCause: agentloop.RootCause{Status: declared}}
	agentloop.ApplySurvivorVerdictToReport(&rep, verdict)
	return rep.RootCause.Status
}

// Modified by AI Kilo, used model gti-litellm/ornith-1.5 (S5b: akRuntimeFinalStatus split na mirror helpery — gocognit 30 → <15, správanie nezmenené)
// Modified by AI Kilo, used model gti-litellm/ornith-1.5 (review finding P4: runtime partition zapína REÁLNU AbsenceKind klasifikáciu s kontextom z korpusových evidence riadkov (rovnaké citation helpery ako produkcia, žiadne conclusive=nil); 3 contested prípady (b9a233d9/dc5566b5/f05959e3) pinované PROVEN podľa komisie 3/3, absence trieda je 25 behaviorálnych flipov + 814e83c8 false-positive guard; pôvodná 28-členná dátová trieda je arbitrationAbsenceClass)
// Modified by AI Kilo, used model gti-litellm/glm-5.3 (review finding requirement: akRuntimeOutcomeFor — verdiktový outcome mirroru rozšírený o survivorskú množinu (hypothesis IDs po repair passe) a triedy absencie per evidence ID; akRuntimeFinalStatus ostáva statusová projekcia, partition pin bez zmeny)
// Modified by AI Kilo, used model gti-litellm/ornith-1.5 (review finding S1: DeriveSurvivorVerdict/IsEliminationBacked call sites — seeds=nil, mirror behavior unchanged (seed extraction is step 5))
// Modified by AI Kilo, used model gti-litellm/glm-5.3 (review finding S1: volania DeriveSurvivorVerdict doplnené o 7. argument nil — mechanická kompatibilita signatúry; správanie nezmenené)
// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (review finding S2: runtime mirror akRuntimeOutcomeFor skladá akRuntimeToolErrors z toho istého inv.Evidence snapshotu cez zdieľaný citation.IsToolErrorEnvelope a odovzdáva ho do DeriveSurvivorVerdict (parita s produkčným adaptérom); FD-4 syntetické piny ponechávajú nil (žiadne tool_error riadky); nový TestRuntimePartitionToolErrorOnlySurvivorNotProven pinuje UNPROVEN + evidence_is_tool_error cez plný mirror)
// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (review finding: mechanický rename SurvivorVerdict.UnprovenReason→Reason v reason assertoch; mirror semantika aj očakávané kódy bez zmeny)

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
