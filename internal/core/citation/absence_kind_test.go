package citation

// review finding — rozhodovacia tabuľka AbsenceKind klasifikátora
// každý riadok tabuľky (absence_kind.go komentár) má dedicated test, plus
// hranice (non-absence obsah, prázdny stamp, konkluzívny slovník).

import (
	"encoding/json"
	"fmt"
	"testing"
)

const (
	akPromRestartsQuery  = `kube_pod_container_status_restarts_total{pod=~".*csi-snapshotter.*"}`
	akPromMetricQuery    = `sum(rate(minio_s3_requests_errors_total[5m])) by (api)`
	akPromCountByQuery   = `count by (job) ({__name__=~"opensearch.*"})`
	akOrbitEmptyRunText  = AbsenceOrbitEmptyRunHistoryPrefix + "litellm"
	akLokiToolNameQuery  = `{app="gitlab-gitlab-runner"} |= "regex-error-scanner"`
	akLokiWindowAbsence  = `0 entries for {app="event-exporter"} in from 2026-10-21T14:20:00Z to 2026-10-21T16:55:00Z`
	akPromRestartsAbsent = AbsencePromZeroSeriesPrefix + akPromRestartsQuery
)

// akEnvelope — kanonický uložený tvar absence (storage choke point).
func akEnvelope(text string) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"text":%q,"empty":true}`, text))
}

// TestClassifyAbsenceDecisionTable — riadky rozhodovacej tabuľky.
func TestClassifyAbsenceDecisionTable(t *testing.T) {
	cases := []struct {
		name string
		raw  json.RawMessage
		ctx  AbsenceContext
		want AbsenceKind
	}{
		{
			name: "row1_existence_metric_domain_active",
			raw:  akEnvelope(AbsencePromZeroSeriesPrefix + akPromMetricQuery),
			ctx: AbsenceContext{
				Tool: "prom_query", Query: akPromMetricQuery,
				HypothesisKind: HypothesisExistence,
				EntityExists:   true, DomainActive: true, WindowCovers: true,
			},
			want: AbsenceFalsifiesExistence,
		},
		{
			name: "row2_orbit_empty_run_history_failure_hypothesis",
			raw:  akEnvelope(akOrbitEmptyRunText),
			ctx: AbsenceContext{
				Tool: "orbit_executions", Query: `{"flow":"litellm"}`,
				HypothesisKind: HypothesisAbsenceOfFailure,
				EntityExists:   true, DomainActive: true, WindowCovers: true,
			},
			want: AbsenceFalsifiesExistence,
		},
		{
			name: "row3_prom_count_by_full_enumeration",
			raw:  akEnvelope(AbsencePromZeroSeriesPrefix + akPromCountByQuery),
			ctx: AbsenceContext{
				Tool: "prom_query", Query: akPromCountByQuery,
				HypothesisKind: HypothesisExistence,
				EntityExists:   false, DomainActive: true, WindowCovers: true,
			},
			want: AbsenceClosedWorld,
		},
		{
			name: "row3_loki_label_values_full_enumeration",
			raw:  akEnvelope(fmt.Sprintf(AbsenceLokiLabelNoValuesFmt, "app")),
			ctx: AbsenceContext{
				Tool: "loki_label_values", Query: `{"label":"app"}`,
				HypothesisKind: HypothesisExistence,
				EntityExists:   false, DomainActive: true, WindowCovers: true,
			},
			want: AbsenceClosedWorld,
		},
		{
			name: "row4_prom_restarts_entity_missing",
			raw:  akEnvelope(akPromRestartsAbsent),
			ctx: AbsenceContext{
				Tool: "prom_query", Query: akPromRestartsQuery,
				HypothesisKind: HypothesisAbsenceOfFailure,
				EntityExists:   false, DomainActive: true, WindowCovers: true,
			},
			want: AbsenceVacuous,
		},
		{
			name: "row5_loki_tool_name_literal_origin",
			raw:  akEnvelope("0 entries for " + akLokiToolNameQuery + " in from 2026-10-21T12:20:00Z to 2026-10-22T01:00:00Z"),
			ctx: AbsenceContext{
				Tool: "loki_query", Query: akLokiToolNameQuery,
				HypothesisKind: HypothesisOrigin,
				EntityExists:   true, DomainActive: true, WindowCovers: true,
			},
			want: AbsenceVacuous,
		},
		{
			name: "row6_window_does_not_cover",
			raw:  akEnvelope(akLokiWindowAbsence),
			ctx: AbsenceContext{
				Tool: "loki_query", Query: `{app="event-exporter"}`,
				HypothesisKind: HypothesisExistence,
				EntityExists:   true, DomainActive: true, WindowCovers: false,
			},
			want: AbsencePartial,
		},
		{
			name: "row7_canonical_text_without_context",
			raw:  akEnvelope(akPromRestartsAbsent),
			ctx:  AbsenceContext{WindowCovers: true},
			want: AbsencePartial,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, reason := ClassifyAbsence(tc.raw, tc.ctx)
			if got != tc.want {
				t.Fatalf("kind=%q reason=%q, čakám %q", got, reason, tc.want)
			}
			if reason == "" {
				t.Fatal("reason je prázdny — diagnostika report.absence_kinds[] vyžaduje stabilný marker")
			}
		})
	}
}

// TestClassifyAbsenceNonAbsence — hranice: reálny obsah → AbsenceNone, prázdny
// stamp (bez textu) → AbsencePartial (nedá sa vyvrátiť, tvrdenie chýba),
// nástrojová chyba → AbsenceNone (tool_error nie je absencia, rieši E15 vetva).
func TestClassifyAbsenceNonAbsence(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want AbsenceKind
	}{
		{"real_content", `{"text":"glm-5.3-flash | state=1 | success=3"}`, AbsenceNone},
		{"real_content_with_absence_text_inside", `checked litellm logs: 0 entries for {app="x"}`, AbsenceNone},
		{"blank_stamp", EmptyEvidenceStamp, AbsencePartial},
		{"tool_error_envelope", `{"error":"connection refused by upstream"}`, AbsenceNone},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := ClassifyAbsence(json.RawMessage(tc.raw), AbsenceContext{
				Tool: "prom_query", Query: "up", HypothesisKind: HypothesisExistence,
				EntityExists: true, DomainActive: true, WindowCovers: true,
			})
			if got != tc.want {
				t.Fatalf("kind=%q, čakám %q", got, tc.want)
			}
		})
	}
}

// TestIsConclusiveAbsenceKind — jediný slovník konkluzívnych tried.
func TestIsConclusiveAbsenceKind(t *testing.T) {
	for kind, want := range map[AbsenceKind]bool{
		AbsenceNone:                        false,
		AbsenceFalsifiesExistence:          true,
		AbsenceClosedWorld:                 true,
		AbsenceFalsifiesObservableBehavior: true,
		AbsenceVacuous:                     false,
		AbsencePartial:                     false,
	} {
		if got := IsConclusiveAbsenceKind(kind); got != want {
			t.Errorf("%q: conclusive=%v, čakám %v", kind, got, want)
		}
	}
}

// TestDeriveHypothesisKind — keyword pravidlá nad reálnymi textami korpusových
// hypotéz (pins 9f81cd52/b9a233d9/f05959e3/cd4d2a87/dc5566b5).
func TestDeriveHypothesisKind(t *testing.T) {
	cases := map[string]HypothesisKind{
		"The CSI snapshotter pod is crashing/restarting (resource exhaustion or crashloop) rather than failing on a missing API.": HypothesisAbsenceOfFailure,
		"MinIO metrics expose the error rate":                                           HypothesisExistence,
		"The anchor IP appears in application logs as a connection error.":              HypothesisExistence,
		"litellm application logs contain the error signature for this cluster":         HypothesisExistence,
		"The scanner errors originate in the gitlab-gitlab-runner component.":           HypothesisOrigin,
		"A single downstream client (e.g. gitaly/sidekiq) is the sole source of resets": HypothesisOrigin,
		"An Orbit flow execution failure explains the cluster":                          HypothesisAbsenceOfFailure,
		"api.github.com is unreachable / DNS failure causing the network anchor":        HypothesisAbsenceOfFailure,
		"The scrape interval is misconfigured for the minio target":                     HypothesisConfig,
		"":                "",
		"The value is 42": "",
	}
	for text, want := range cases {
		if got := DeriveHypothesisKind(text); got != want {
			t.Errorf("%q: kind=%q, čakám %q", text, got, want)
		}
	}
}

// TestClassifyAbsenceTightenedRules — review finding P4: konkluzívna
// absencia vyžaduje explicitný mirror tvrdenia. Prom filter echo nedokazuje
// neexistenciu podmetu (séria sa vrátila, filter reťazec nesedel) a
// absence_of_failure bez orbit run-history (error search v logoch, chýbajúca
// metrika) je konzistentná s tvrdením „X je down/failing", preto partial —
// inak runtime partition un-flipne reporty, ktoré komisia nepotvrdila.
func TestClassifyAbsenceTightenedRules(t *testing.T) {
	cases := []struct {
		name    string
		raw     json.RawMessage
		ctx     AbsenceContext
		want    AbsenceKind
		wantRsn string
	}{
		{
			name: "prom_filter_no_match_is_partial",
			raw:  akEnvelope("query litellm_deployment_state returned 1496 series, none matched filter 192.0.2.62"),
			ctx: AbsenceContext{
				Tool: "prom_query", Query: "litellm_deployment_state",
				HypothesisKind: HypothesisExistence,
				EntityExists:   true, DomainActive: true, WindowCovers: true,
			},
			want: AbsencePartial, wantRsn: absenceReasonFilterNoMatch,
		},
		{
			name: "loki_error_search_absence_of_failure_is_partial",
			raw:  akEnvelope(`0 entries for {app="tekton"} |= "error" in from 2026-10-21T21:15:00Z to 2026-10-21T21:35:00Z`),
			ctx: AbsenceContext{
				Tool: "loki_query", Query: `{app="tekton"} |= "error"`,
				HypothesisKind: HypothesisAbsenceOfFailure,
				EntityExists:   true, DomainActive: true, WindowCovers: true,
			},
			want: AbsencePartial, wantRsn: absenceReasonNoSignal,
		},
		{
			name: "prom_metric_absence_of_failure_is_partial",
			raw:  akEnvelope("0 series for minio_node_disk_free_bytes"),
			ctx: AbsenceContext{
				Tool: "prom_query", Query: "minio_node_disk_free_bytes",
				HypothesisKind: HypothesisAbsenceOfFailure,
				EntityExists:   true, DomainActive: true, WindowCovers: true,
			},
			want: AbsencePartial, wantRsn: absenceReasonNoSignal,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, reason := ClassifyAbsence(tc.raw, tc.ctx)
			if got != tc.want || reason != tc.wantRsn {
				t.Fatalf("kind=%q reason=%q, čakám %q/%q", got, reason, tc.want, tc.wantRsn)
			}
			if IsConclusiveAbsenceKind(got) {
				t.Fatalf("%q nesmie byť konkluzívna (tightened rule)", got)
			}
		})
	}
}

// TestAbsenceSelectorNameLokiServiceName — review finding AK-1: service_name
// je dominantný Loki label tohto klastra; absenceSelectorName ho musí vrátiť
// ako selector (inak je StreamLive vždy false). Precedencia: skorší label v
// absenceAnchorPriorityLabels vyhráva; filter literál sa do selectora neberie.
func TestAbsenceSelectorNameLokiServiceName(t *testing.T) {
	cases := []struct {
		name  string
		query string
		want  string
	}{
		{"ak1_service_name_only", `{service_name="litellm"}`, "litellm"},
		{"precedence_service_over_service_name", `{service="api", service_name="litellm"}`, "api"},
		{"filter_literal_not_anchor", `{service_name="litellm"} |~ "error"`, "litellm"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := absenceSelectorName("loki_query", tc.query, ""); got != tc.want {
				t.Fatalf("selector=%q, čakám %q", got, tc.want)
			}
		})
	}
}

// Modified by AI Kilo, used model gti-litellm/ornith-1.5 (review finding: AK-1 pin — service_name selector extrakcia)
// Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
// Modified by AI Kilo, used model gti-litellm/ornith-1.5 (review finding P4: TestClassifyAbsenceTightenedRules — prom filter echo a absence_of_failure mimo orbit run-history sú partial s reason pinom; chráni komisné verdikty pred rozšírením konkluzívnych tried)
