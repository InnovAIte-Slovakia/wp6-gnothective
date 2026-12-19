package citation

// review finding — korpusové piny AbsenceKind klasifikátora nad REÁLNYMI
// uloženými evidence riadkami verzovaného korpusu tools/claim-audit/golden
// (ten istý korpus, ktorý číta internal/qualityreplay AK test suite).
//
// Piny sú zámerne EMBEDDED (nie čítané z disku): citation balík nesmie závisieť
// od cesty korpusu, test zostáva hermeticý. Provenance každého pinu (investigation
// + evidence ID) je v komentári; presnosť stringov overená `jq` nad korpusom
// (2026-10-31). Drift korpusu voči pinom odhalí qualityreplay AK suite, ktorá
// ten istý korpus číta priamo.

import "testing"

// TestAbsenceKindCorpusPins — komisia 3/3 rozhodla, ktoré
// absence-backed eliminácie zostávajú PROVEN (b9a233d9, dc5566b5, f05959e3) a
// ktoré demócie sú správne (9f81cd52, cd4d2a87). Pin meria PRESNE tú
// klasifikáciu, ktorá to rozhoduje — nič viac.
func TestAbsenceKindCorpusPins(t *testing.T) {
	cases := []struct {
		name      string
		raw       string
		ctx       AbsenceContext
		want      AbsenceKind
		wantRsn   string
		corpusRef string
	}{
		{
			// 9f81cd52: CSI snapshotter crashloop eliminovaný „0 series" na
			// restarts metrike, ktorá podmet vôbec nevidí (nie je čo vyvrátiť).
			// Corpus: 9f81cd52-…/evidence/01a15f74-ffb4-78f7-8a01-c737044723d3.
			name:      "9f81cd52 restarts 0 series bez pozorovaného podmetu → vacuous",
			raw:       `0 series for kube_pod_container_status_restarts_total{pod=~".*csi-snapshotter.*"}`,
			ctx:       AbsenceContext{Tool: akPinPromTool, Query: `kube_pod_container_status_restarts_total{pod=~".*csi-snapshotter.*"}`, HypothesisKind: HypothesisAbsenceOfFailure, EntityExists: false, DomainActive: true, WindowCovers: true},
			want:      AbsenceVacuous,
			wantRsn:   absenceReasonEntityMissing,
			corpusRef: "9f81cd52-…/01a15f74-ffb4",
		},
		{
			// b9a233d9: minio error-rate metrika nemá série, ALE minio ako
			// podmet je pozorovaný (logy) a prom doména je aktívna → absencia
			// existenciu vyvracia. Corpus:
			// b9a233d9-…/evidence/01a162ba-ac08-7410-accf-a547eaef3a6c.
			name:      "b9a233d9 minio metric 0 series + podmet pozorovaný → falsifies_existence",
			raw:       `0 series for sum(rate(minio_s3_requests_errors_total[5m])) by (api)`,
			ctx:       AbsenceContext{Tool: akPinPromTool, Query: `sum(rate(minio_s3_requests_errors_total[5m])) by (api)`, HypothesisKind: HypothesisExistence, EntityExists: true, DomainActive: true, WindowCovers: true},
			want:      AbsenceFalsifiesExistence,
			wantRsn:   absenceReasonExistenceObserved,
			corpusRef: "b9a233d9-…/01a162ba-ac08",
		},
		{
			// f05959e3 (komisia: PROVEN zostáva): „anchor IP appears in
			// application logs" eliminovaný 0 entries; podmet 198.51.100.12 JE
			// pozorovaný (pozitívny prom riadok na tú istú IP) → konkluzívna.
			// Corpus: f05959e3-…/evidence/01a15f99-2793-74cb-b978-6494614ce641.
			name:      "f05959e3 anchor IP 0 entries + IP pozorovaná → falsifies_existence",
			raw:       `0 entries for {app=~".+"} |= "198.51.100.12" in from 2026-10-21T14:15:00Z to 2026-10-21T17:55:00Z`,
			ctx:       AbsenceContext{Tool: akPinLokiTool, Query: `{app=~".+"} |= "198.51.100.12"`, HypothesisKind: HypothesisExistence, EntityExists: true, DomainActive: true, WindowCovers: true},
			want:      AbsenceFalsifiesExistence,
			wantRsn:   absenceReasonExistenceObserved,
			corpusRef: "f05959e3-…/01a15f99-2793",
		},
		{
			// closed_world pin: f05959e3 SÁM žiadnu zero-enumeráciu nemá —
			// jeho count by riadok (01a15f9c-3aeb) je POZITÍVNY (count=4),
			// loki label enumerácie (01a15f99-20be, 01a15f9a-6791) tiež vracajú
			// hodnoty. Skutočná nula v úplnej enumerácii je až v dd6a3188
			// (count by (job) nad opensearch menami = 0), preto pin stojí na
			// tom riadku: dd6a3188-…/evidence/01a15e86-662c-7dd4-8ba9-b9075c486323.
			name:      "dd6a3188 count by (job) 0 series → closed_world",
			raw:       `0 series for count by (job) ({__name__=~"opensearch.*"})`,
			ctx:       AbsenceContext{Tool: akPinPromTool, Query: `count by (job) ({__name__=~"opensearch.*"})`, HypothesisKind: HypothesisAbsenceOfFailure, EntityExists: false, DomainActive: true, WindowCovers: true},
			want:      AbsenceClosedWorld,
			wantRsn:   absenceReasonFullEnumeration,
			corpusRef: "dd6a3188-…/01a15e86-662c",
		},
		{
			// dc5566b5 (komisia: PROVEN zostáva): prázdna história behov flowu
			// vyvracia tvrdenie o zlyhaní behu (existencia flowu je pozorovaná
			// inými dôkazmi). Corpus:
			// dc5566b5-…/evidence/01a16126-00e7-751d-adb4-74bace44aa6b.
			name:      "dc5566b5 empty orbit run history pre failure hypotézu → falsifies_existence",
			raw:       AbsenceOrbitEmptyRunHistoryPrefix + "litellm",
			ctx:       AbsenceContext{Tool: akPinOrbitTool, Query: `{"flow":"litellm"}`, HypothesisKind: HypothesisAbsenceOfFailure, EntityExists: true, DomainActive: true, WindowCovers: true},
			want:      AbsenceFalsifiesExistence,
			wantRsn:   absenceReasonExistenceObserved,
			corpusRef: "dc5566b5-…/01a16126-00e7",
		},
		{
			// cd4d2a87: hľadanie NÁZVU NÁSTROJA (regex-error-scanner) v cudzích
			// komponentových logoch nemá zrkadlo tvrdenia „pôvod v komponente" —
			// absencia názvu nástroja nič nevyvracia. Corpus:
			// cd4d2a87-…/evidence/01a1611a-eb78-77d5-aafd-4589881d5c7e.
			name:      "cd4d2a87 loki |= tool-name literal pri origin hypotéze → vacuous",
			raw:       `0 entries for {app="gitlab-gitlab-runner"} |= "regex-error-scanner" in from 2026-10-21T12:20:00Z to 2026-10-22T01:00:00Z`,
			ctx:       AbsenceContext{Tool: akPinLokiTool, Query: `{app="gitlab-gitlab-runner"} |= "regex-error-scanner"`, HypothesisKind: HypothesisOrigin, EntityExists: true, DomainActive: true, WindowCovers: true},
			want:      AbsenceVacuous,
			wantRsn:   absenceReasonToolNameLiteral,
			corpusRef: "cd4d2a87-…/01a1611a-eb78",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, reason := ClassifyAbsence(akEnvelope(tc.raw), tc.ctx)
			if got != tc.want || reason != tc.wantRsn {
				t.Fatalf("pin %s: kind=%q reason=%q, čakám %q/%q", tc.corpusRef, got, reason, tc.want, tc.wantRsn)
			}
			if have := IsConclusiveAbsenceKind(got); have != IsConclusiveAbsenceKind(tc.want) {
				t.Fatalf("pin %s: conclusive=%v, čakám konzistentné s triedou %q", tc.corpusRef, have, tc.want)
			}
		})
	}
}

// TestAbsenceKindCorpusTightenedPins — review finding P4: reálne korpusové
// riadky, kde starý klasifikátor (pred tightened pravidlami) un-flipl reporty,
// ktoré komisia NEschválila. Prom filter echo a loki error search pod
// absence_of_failure nesmú byť konkluzívne — inak by runtime vrátil PROVEN
// pre 9 reportov s arbitrovaným true_proven=false.
func TestAbsenceKindCorpusTightenedPins(t *testing.T) {
	cases := []struct {
		name      string
		raw       string
		ctx       AbsenceContext
		want      AbsenceKind
		wantRsn   string
		corpusRef string
	}{
		{
			// a779bbf6: prom filter echo nad litellm_deployment_state — séria
			// sa vrátila (1496), filter IP nesedel; neexistenciu podmetu to
			// nedokazuje. Corpus: a779bbf6-…/evidence/01a16123-2a2a.
			name:      "a779bbf6 prom filter echo → partial",
			raw:       "query litellm_deployment_state returned 1496 series, none matched filter 192.0.2.62",
			ctx:       AbsenceContext{Tool: akPinPromTool, Query: "litellm_deployment_state", HypothesisKind: HypothesisExistence, EntityExists: true, DomainActive: true, WindowCovers: true},
			want:      AbsencePartial,
			wantRsn:   absenceReasonFilterNoMatch,
			corpusRef: "a779bbf6-…/01a16123-2a2a",
		},
		{
			// a890e85c: loki error search pod failure hypotézou — absencia
			// chybových logov v aktívnej doméne je konzistentná s tvrdením
			// „Tekton zlyháva", nie protidôkaz. Corpus:
			// a890e85c-…/evidence/01a1605e-14f9.
			name:      "a890e85c loki error search + absence_of_failure → partial",
			raw:       `0 entries for {app="tekton"} |= "error" in from 2026-10-21T21:15:00Z to 2026-10-21T21:35:00Z`,
			ctx:       AbsenceContext{Tool: akPinLokiTool, Query: `{app="tekton"} |= "error"`, HypothesisKind: HypothesisAbsenceOfFailure, EntityExists: true, DomainActive: true, WindowCovers: true},
			want:      AbsencePartial,
			wantRsn:   absenceReasonNoSignal,
			corpusRef: "a890e85c-…/01a1605e-14f9",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, reason := ClassifyAbsence(akEnvelope(tc.raw), tc.ctx)
			if got != tc.want || reason != tc.wantRsn {
				t.Fatalf("pin %s: kind=%q reason=%q, čakám %q/%q", tc.corpusRef, got, reason, tc.want, tc.wantRsn)
			}
		})
	}
}

// TestAbsenceKindCorpusHypothesisKinds — typ tvrdenia z REÁLNYCH textov
// eliminovaných hypotéz korpusu (rovnaké riadky ako piny vyššie). Markery
// musia na komisijných prípadoch vrátiť presne tie triedy, o ktoré sa opiera
// klasifikácia — inak by pin meral inú cestu, než runtime.
func TestAbsenceKindCorpusHypothesisKinds(t *testing.T) {
	cases := map[string]HypothesisKind{
		"The CSI snapshotter pod is crashing/restarting (resource exhaustion or crashloop) rather than failing on a missing API.": HypothesisAbsenceOfFailure,
		"MinIO metrics expose the error rate":                                 HypothesisExistence,
		"The anchor IP appears in application logs as a connection error.":    HypothesisExistence,
		"opensearch service is down/unreachable causing the net incident":     HypothesisAbsenceOfFailure,
		"An Orbit flow execution failure explains the cluster":                HypothesisAbsenceOfFailure,
		"The scanner errors originate in the gitlab-gitlab-runner component.": HypothesisOrigin,
	}
	for text, want := range cases {
		if got := DeriveHypothesisKind(text); got != want {
			t.Errorf("%q: kind=%q, čakám %q", text, got, want)
		}
	}
}

// Pin tool names — kanonické mená nástrojov z korpusových riadkov (jeden zdroj
// pre obe tabuľky; S1192).
const (
	akPinPromTool  = "prom_query"
	akPinLokiTool  = "loki_query"
	akPinOrbitTool = "orbit_executions"
)

// Modified by AI Kilo, used model gti-litellm/ornith-1.5 (review finding P4: TestAbsenceKindCorpusTightenedPins — reálne korpusové riadky a779bbf6 (prom filter echo) a a890e85c (loki error search + absence_of_failure) pinujú partial; chránia komisné verdikty pred rozšírením konkluzívnych tried)
// Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
