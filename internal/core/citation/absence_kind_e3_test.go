package citation

// E3 (review finding) — klasifikátor live-stream absencie
// `falsifies_observable_behavior` / reason `live_stream_no_matching_records`.
//
// Design: §E3 (requirement). Pravidlo je 5-konjunkčné — každá konjunkcia
// vypnutá samostatne musí vrátiť DNEŠNÚ klasifikáciu (5 negatívnych fixtures).
// Pozitívna fixture je meraný webservice prípad z §1.4: hypotéza nemá
// DeriveHypothesisKind marker (`hypothesis_kind_undetermined`), hoci signál v
// texte JE — presne preto predikát nerozhoduje HypothesisKind (b82a8c6).

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/textutil"
)

const (
	// e3WebserviceQuery — meraný dopyt z §1.4 (loki error search).
	e3WebserviceQuery = `{app="webservice"} |= "ERROR"`
	// e3WebserviceText — kanonický absence text s echo okna.
	e3WebserviceText = AbsenceLokiZeroRowsPrefix + e3WebserviceQuery +
		" in from 2026-11-02T18:00:00Z to 2026-11-02T18:30:00Z"
	// e3WebserviceHypothesis — text hypotézy z merania (kind = "" — žiadny
	// marker, žiadne „error"/„failure" slovo v kind zozname).
	e3WebserviceHypothesis = "The webservice (Rails) application is emitting errors / is unhealthy."
)

// e3WebserviceContext — kontext pozitívneho prípadu: živý stream, entita
// pozorovaná, okno pokrýva.
func e3WebserviceContext() AbsenceContext {
	return AbsenceContext{
		Tool:           "loki_query",
		Query:          e3WebserviceQuery,
		HypothesisKind: DeriveHypothesisKind(e3WebserviceHypothesis),
		HypothesisText: e3WebserviceHypothesis,
		EntityExists:   true,
		DomainActive:   true,
		WindowCovers:   true,
		StreamLive:     true,
	}
}

// TestClassifyAbsenceObservableBehaviorDemotedWithoutComparison — §1.4
// webservice prípad po #274 (review finding): živý stream + pomenovaný signál + exact
// entita UŽ NESTAČIA. Prázdny/jednobodový výsledok bez meraného porovnania je
// SLABÁ absencia → partial + empty_without_comparison (pred #274 tu bola
// konkluzívna trieda; zúženie je zámer #274 Zadanie 1/2 — W3 repro).
func TestClassifyAbsenceObservableBehaviorDemotedWithoutComparison(t *testing.T) {
	ctx := e3WebserviceContext()
	if ctx.HypothesisKind != "" {
		t.Fatalf("fixture drift: kind=%q, meraný prípad má neurčený kind", ctx.HypothesisKind)
	}
	// Predikát E3 je stále splnený — demóciu drží VÝHRADNE chýbajúce meranie.
	if !absenceObservableBehaviorFalsified(ctx, e3WebserviceText, akEnvelope(e3WebserviceText)) {
		t.Fatal("fixture drift: E3 predikát musí byť splnený, inak test nedokazuje #274 carve-out")
	}
	kind, reason := ClassifyAbsence(akEnvelope(e3WebserviceText), ctx)
	if kind != AbsencePartial {
		t.Fatalf("kind=%q, čakám %q (#274: bez porovnania nie je konkluzívna)", kind, AbsencePartial)
	}
	if reason != absenceReasonEmptyWithoutComparison {
		t.Fatalf("reason=%q, čakám %q", reason, absenceReasonEmptyWithoutComparison)
	}
	if IsConclusiveAbsenceKind(kind) {
		t.Fatalf("%q nesmie byť konkluzívna trieda (vyradila by rivala pre PROVEN)", kind)
	}
}

// TestAbsenceObservableBehaviorOutcomeMeasuredStrength — #274 (review finding) kontrakt
// carve-outu na úrovni outcome helpera (mapovanie absenceMeasuredStrength):
// konkluzívna absencia pozorovateľného správania je prípustná VÝHRADNE
// s meraným COUNTER porovnaním v TOM ISTOM payloade — kontrolné okno overuje
// formuláciu dotazu (N>0) a incidentné okno je meraná nula s významnou
// odchýlkou („0 of N s overeným N", #274 Zadanie 1; ruling 2026-11-10).
// verdict_hint=SUPPORT (žiadny významný rozdiel) ani `none` (neporovnateľné)
// absenciu nepodopierajú — slabá forma s vlastným reason markerom.
//
// Poznámka k dosiahnuteľnosti: v produkčnej ceste review finding skladá meraný payload
// ako `<baseline: …>\n<kanonické absence telo>` — taký payload klasifikuje
// PayloadRoleOf (role.go), ktorý COUNTER drží ako POSITIVE (resolver ho
// v eliminated_by mapuje na COUNTER rolu). Tento pin drží kontrakt carve-outu
// pre prípad, že meraná hlavička vstúpi do kanonického absence tela.
func TestAbsenceObservableBehaviorOutcomeMeasuredStrength(t *testing.T) {
	const headFmt = "baseline: 2026-11-02T12:00:00Z..2026-11-02T12:30:00Z series=%q delta=%s z=%s n=12 verdict_hint="
	cases := []struct {
		name       string
		raw        []byte
		wantKind   AbsenceKind
		wantReason string
	}{
		{
			name:       "measured_counter_confirms",
			raw:        []byte(fmt.Sprintf(headFmt, "{app=\"webservice\"} |= \"ERROR\"", "-6.000", "-4.47") + absenceBaselineVerdictCounter + "\n" + e3WebserviceText),
			wantKind:   AbsenceFalsifiesObservableBehavior,
			wantReason: absenceReasonLiveStreamNoMatch,
		},
		{
			name:       "measured_support_does_not_confirm",
			raw:        []byte(fmt.Sprintf(headFmt, "{app=\"webservice\"} |= \"ERROR\"", "+0.000", "+0.10") + absenceBaselineVerdictSupport + "\n" + e3WebserviceText),
			wantKind:   AbsencePartial,
			wantReason: absenceReasonBaselineNotSignificant,
		},
		{
			name:       "measured_not_comparable_does_not_confirm",
			raw:        []byte(fmt.Sprintf(headFmt, "{app=\"webservice\"} |= \"ERROR\"", "n/a", "n/a") + absenceBaselineVerdictNone + "\n" + e3WebserviceText),
			wantKind:   AbsencePartial,
			wantReason: absenceReasonBaselineNotComparable,
		},
		{
			name:       "no_measurement",
			raw:        akEnvelope(e3WebserviceText),
			wantKind:   AbsencePartial,
			wantReason: absenceReasonEmptyWithoutComparison,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			kind, reason, decided := absenceObservableBehaviorOutcome(e3WebserviceContext(), e3WebserviceText, tc.raw)
			if !decided {
				t.Fatal("E3 vetva nerozhodla — fixture musí spĺňať predikát")
			}
			if kind != tc.wantKind || reason != tc.wantReason {
				t.Fatalf("kind/reason=%q/%q, čakám %q/%q", kind, reason, tc.wantKind, tc.wantReason)
			}
		})
	}
}

// TestAbsenceBaselineVerdictProducerShapePin — #274 (review finding): detekcia meranej
// baseline hlavičky je single-sourced (absenceBaselineHeadLine) a musí sedieť
// na PRODUKČNÝ tvar ingest.ObsBaselineStat.Line() (obe vetvy: porovnateľná
// aj neporovnateľná). Slovo v texte, ktoré není hlavičkový riadok, sa nesmie
// chytiť.
func TestAbsenceBaselineVerdictProducerShapePin(t *testing.T) {
	measured := "baseline: 2026-11-02T12:00:00Z..2026-11-02T12:30:00Z series=\"up{job=\\\"api\\\"}\" delta=+0.500 z=+3.40 n=6 verdict_hint=COUNTER"
	if verdict, ok := absenceBaselineVerdict([]byte(measured)); !ok || verdict != "COUNTER" {
		t.Fatalf("verdict=%q ok=%v, čakám COUNTER/true (produkčný tvar)", verdict, ok)
	}
	notComparable := "baseline: 2026-11-02T12:00:00Z..2026-11-02T12:30:00Z series=\"x\" delta=n/a z=n/a n=0 verdict_hint=none"
	if verdict, ok := absenceBaselineVerdict([]byte(notComparable)); !ok || verdict != absenceBaselineVerdictNone {
		t.Fatalf("verdict=%q ok=%v, čakám none/true", verdict, ok)
	}
	if _, ok := absenceBaselineVerdict([]byte("some text mentioning baseline: not a header line")); ok {
		t.Fatal("nehlavičkový text nesmie byť detegovaný ako meraná baseline")
	}
	if _, ok := absenceBaselineVerdict(akEnvelope(e3WebserviceText)); ok {
		t.Fatal("čistá absencia nemá meranú baseline hlavičku")
	}
}

// TestAbsenceMeasuredHeadBodyRoleMapping — #274 (review finding) rolový kontrakt
// meranej baseline hlavičky (single source: absenceMeasuredHeadBody):
//   - verdict_hint=COUNTER → POSITIVE (review finding #269: kontrolné okno overuje
//     formuláciu dotazu, resolver ho v eliminated_by mapuje na COUNTER rolu —
//     smie podložiť elimináciu, „0 of N s overeným N"),
//   - verdict_hint=SUPPORT → ABSENCE_WEAK + baseline_no_significant_deviation
//     (žiadny významný rozdiel; formulácia nesedela ani v kontrolnom okne),
//   - verdict_hint=none → ABSENCE_WEAK + baseline_not_comparable (chýba
//     overené N).
//
// Hlavička s reálnym obsahom (nie kanonické absence telo) sa NIKDY
// nepreklasifikuje.
func TestAbsenceMeasuredHeadBodyRoleMapping(t *testing.T) {
	const head = "baseline: 2026-11-02T12:00:00Z..2026-11-02T12:30:00Z series=\"q\" delta=-6.000 z=-4.47 n=6 verdict_hint="
	weakCases := []struct{ verdict, wantReason string }{
		{absenceBaselineVerdictSupport, absenceReasonBaselineNotSignificant},
		{absenceBaselineVerdictNone, absenceReasonBaselineNotComparable},
	}
	for _, tc := range weakCases {
		raw := []byte(head + tc.verdict + "\n" + e3WebserviceText)
		role, kind, reason := PayloadRoleOf(raw, "loki_query", e3WebserviceQuery, nil, e3WebserviceHypothesis)
		if role != agentloop.RoleAbsenceWeak {
			t.Fatalf("verdict=%s: role=%q, čakám %q", tc.verdict, role, agentloop.RoleAbsenceWeak)
		}
		if kind != AbsencePartial || reason != tc.wantReason {
			t.Fatalf("verdict=%s: kind/reason=%q/%q, čakám %q/%q", tc.verdict, kind, reason,
				AbsencePartial, tc.wantReason)
		}
	}
	counterRaw := []byte(head + absenceBaselineVerdictCounter + "\n" + e3WebserviceText)
	if role, _, _ := PayloadRoleOf(counterRaw, "loki_query", e3WebserviceQuery, nil, e3WebserviceHypothesis); role != agentloop.RolePositive {
		t.Fatalf("COUNTER: role=%q, čakám %q (ER-84 meraný dôkaz, resolver → COUNTER)", role, agentloop.RolePositive)
	}
	positive := []byte(head + absenceBaselineVerdictSupport + "\nreal log line that is evidence")
	if role, _, _ := PayloadRoleOf(positive, "loki_query", e3WebserviceQuery, nil, ""); role != agentloop.RolePositive {
		t.Fatalf("hlavička + reálny obsah: role=%q, čakám %q (žiadna preklasifikácia)", role, agentloop.RolePositive)
	}
}

// TestClassifyAbsenceObservableBehaviorNegatives — 5 konjunkcií, každá
// vypnutá samostatne → dnešná klasifikácia (NIE nový druh). Šiesty a siedmy
// prípad pinujú zámerne úzke hranice z designu: „unreachable" (sieťové ticho)
// a nepozorovaný podmet.
func TestClassifyAbsenceObservableBehaviorNegatives(t *testing.T) {
	cases := []struct {
		name string
		raw  json.RawMessage
		ctx  func() AbsenceContext
		want AbsenceKind
	}{
		{
			name: "stream_not_live",
			raw:  akEnvelope(e3WebserviceText),
			ctx: func() AbsenceContext {
				c := e3WebserviceContext()
				c.StreamLive = false
				return c
			},
			want: AbsencePartial, // kind neurčený → dnešný fallback
		},
		{
			name: "signal_absent_in_hypothesis",
			raw:  akEnvelope(e3WebserviceText),
			ctx: func() AbsenceContext {
				c := e3WebserviceContext()
				c.HypothesisText = "The webservice (Rails) application is unhealthy."
				c.HypothesisKind = DeriveHypothesisKind(c.HypothesisText)
				return c
			},
			want: AbsencePartial,
		},
		{
			name: "entity_mismatch",
			raw:  akEnvelope(e3WebserviceText),
			ctx: func() AbsenceContext {
				c := e3WebserviceContext()
				c.HypothesisText = "The payments-billing service is emitting errors."
				c.HypothesisKind = DeriveHypothesisKind(c.HypothesisText)
				return c
			},
			want: AbsencePartial,
		},
		{
			name: "limit_truncated",
			raw:  akEnvelope(e3WebserviceText + " … truncated"),
			ctx:  e3WebserviceContext,
			want: AbsencePartial,
		},
		{
			name: "window_not_covering",
			raw:  akEnvelope(e3WebserviceText),
			ctx: func() AbsenceContext {
				c := e3WebserviceContext()
				c.WindowCovers = false
				return c
			},
			want: AbsencePartial,
		},
		{
			name: "entity_not_observed",
			raw:  akEnvelope(e3WebserviceText),
			ctx: func() AbsenceContext {
				c := e3WebserviceContext()
				c.HypothesisText = "The webservice application is failing."
				c.HypothesisKind = DeriveHypothesisKind(c.HypothesisText)
				c.EntityExists = false
				return c
			},
			want: AbsenceVacuous, // dnešné pravidlo: chýbajúci podmet → vacuous
		},
		{
			name: "unreachable_stays_non_conclusive",
			raw: akEnvelope(AbsenceLokiZeroRowsPrefix + `{app="payments-billing"} |= "error"` +
				" in from 2026-11-02T18:00:00Z to 2026-11-02T18:30:00Z"),
			ctx: func() AbsenceContext {
				hyp := "The payments-billing service is unreachable."
				return AbsenceContext{
					Tool: "loki_query", Query: `{app="payments-billing"} |= "error"`,
					HypothesisKind: DeriveHypothesisKind(hyp),
					HypothesisText: hyp,
					EntityExists:   true, DomainActive: true,
					WindowCovers: true, StreamLive: true,
				}
			},
			want: AbsencePartial, // §E3 test: „X is unreachable" → NIE conclusive
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			kind, _ := ClassifyAbsence(tc.raw, tc.ctx())
			if kind != tc.want {
				t.Fatalf("kind=%q, čakám %q (nový druh sa nesmie uplatniť)", kind, tc.want)
			}
			if kind == AbsenceFalsifiesObservableBehavior {
				t.Fatalf("negatívna fixture klasifikovaná ako %q", kind)
			}
		})
	}
}

// TestClassifyAbsenceObservableBehaviorDeterminism — determinizmus 100×:
// rovnaký vstup → rovnaký druh AJ reason (čistá funkcia, žiadny stav).
func TestClassifyAbsenceObservableBehaviorDeterminism(t *testing.T) {
	raw := akEnvelope(e3WebserviceText)
	ctx := e3WebserviceContext()
	wantKind, wantReason := ClassifyAbsence(raw, ctx)
	for i := 0; i < 100; i++ {
		kind, reason := ClassifyAbsence(raw, ctx)
		if kind != wantKind || reason != wantReason {
			t.Fatalf("iterácia %d: (%q,%q) != (%q,%q)", i, kind, reason, wantKind, wantReason)
		}
	}
}

// TestAbsenceEvidenceIndexStreamLive — pravidlo „stream žil" na indexe:
// iný NEPRÁZDNY dôkaz rovnakého nástroja a selectora; cudzí nástroj, cudzí
// selector, prázdny riadok a užšie okno stream nepreukazujú.
func TestAbsenceEvidenceIndexStreamLive(t *testing.T) {
	positiveRow := AbsenceEvidenceRow{
		Tool:  "loki_query",
		Query: `{app="webservice"}`,
		Raw:   []byte(`{"stream":"webservice","line":"started"}`),
	}
	cases := []struct {
		name string
		rows []AbsenceEvidenceRow
		want bool
	}{
		{
			name: "same_tool_same_selector_positive",
			rows: []AbsenceEvidenceRow{positiveRow},
			want: true,
		},
		{
			name: "only_empty_rows",
			rows: []AbsenceEvidenceRow{{
				Tool: "loki_query", Query: `{app="webservice"}`,
				Raw: akEnvelope(AbsenceLokiZeroRowsPrefix + `{app="webservice"}`),
			}},
			want: false,
		},
		{
			name: "different_tool",
			rows: []AbsenceEvidenceRow{{
				Tool: "prom_query", Query: `{app="webservice"}`,
				Raw: []byte(`{"metric":"up","value":"1"}`),
			}},
			want: false,
		},
		{
			name: "different_selector",
			rows: []AbsenceEvidenceRow{{
				Tool: "loki_query", Query: `{app="payments-billing"}`,
				Raw: []byte(`{"stream":"payments-billing","line":"started"}`),
			}},
			want: false,
		},
		{
			name: "narrower_explicit_window",
			rows: []AbsenceEvidenceRow{{
				Tool: "loki_query", Query: `{app="webservice","time_from":"2026-11-02T18:00:00Z"}`,
				Raw: []byte(`{"stream":"webservice","line":"started"}`),
			}},
			want: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ix := NewAbsenceEvidenceIndex(tc.rows)
			got := ix.StreamLive("loki_query", `{app="webservice"} |= "ERROR"`, "")
			if got != tc.want {
				t.Fatalf("StreamLive=%v, čakám %v", got, tc.want)
			}
		})
	}
}

// TestAbsenceResultLimitTruncated — tri deterministické detektory orezania
// (DS-08 obálka, tail-keep hlavička, textový marker) a čistý text.
func TestAbsenceResultLimitTruncated(t *testing.T) {
	cases := []struct {
		name string
		raw  []byte
		text string
		want bool
	}{
		{
			name: "storage_head_envelope",
			raw:  []byte(`{"_truncated":true,"original_bytes":10,"payload_head":"x"}`),
			want: true,
		},
		{
			name: "text_marker",
			text: e3WebserviceText + " … truncated",
			want: true,
		},
		{
			name: "tail_keep_header",
			text: "[limit: zobrazených posledných 2 z 9 riadkov, 7 najstarších orezaných]\nfoo",
			want: true,
		},
		{
			name: "clean_text",
			text: e3WebserviceText,
			want: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := tc.raw
			if raw == nil {
				raw = akEnvelope(tc.text)
			}
			if got := absenceResultLimitTruncated(raw, tc.text); got != tc.want {
				t.Fatalf("truncated=%v, čakám %v", got, tc.want)
			}
		})
	}
}

// TestClassifyAbsenceSpecificRulesPrecedeE3 — (oprava po pipeline
// 4020): keď sú splnené VŠETKY kontextové konjunkcie E3 (živý stream, pomenovaný
// signál v hypotéze AJ v dopyte, pozorovaná entita, okno, žiadne orezanie),
// špecifické pravidlá si verdikt podržia — vacuous (názov nástroja v cudzích
// logoch nemá zrkadlo tvrdenia) a closed_world (úplná enumerácia je
// konkluzívna sama o sebe). Fixtúry preto NIE sú „E3 vypnuté": test najprv
// overí, že E3 predikát by bez gardy zasiahol, aj že špecifické pravidlo je
// aktívne — inak by test nepinoval precedenciu.
func TestClassifyAbsenceSpecificRulesPrecedeE3(t *testing.T) {
	const (
		toolNameQuery = `{app="gitlab-gitlab-runner"} |= "regex-error-scanner"`
		enumQuery     = `count by (pod) (kube_pod_container_status_restarts_total{pod="payments-api-0",reason="crash"})`
	)
	cases := []struct {
		name       string
		text       string
		ctx        AbsenceContext
		want       AbsenceKind
		wantReason string
	}{
		{
			// cd4d2a87-shape: origin hypotéza + loki literál = meno nástroja.
			name: "tool_name_literal_stays_vacuous",
			text: AbsenceLokiZeroRowsPrefix + toolNameQuery +
				" in from 2026-10-21T12:20:00Z to 2026-10-22T01:00:00Z",
			ctx: AbsenceContext{
				Tool:           "loki_query",
				Query:          toolNameQuery,
				HypothesisKind: HypothesisOrigin,
				HypothesisText: "The scanner errors originate in the gitlab-gitlab-runner component",
				EntityExists:   true,
				DomainActive:   true,
				WindowCovers:   true,
				StreamLive:     true,
			},
			want:       AbsenceVacuous,
			wantReason: absenceReasonToolNameLiteral,
		},
		{
			// Úplná enumerácia (count by) s pomenovaným crash signálom a entitou.
			name: "full_enumeration_stays_closed_world",
			text: AbsencePromZeroSeriesPrefix + enumQuery,
			ctx: AbsenceContext{
				Tool:           "prom_query",
				Query:          enumQuery,
				HypothesisKind: HypothesisAbsenceOfFailure,
				HypothesisText: "The payments-api-0 pod is crash-looping.",
				EntityExists:   true,
				DomainActive:   true,
				WindowCovers:   true,
				StreamLive:     true,
			},
			want:       AbsenceClosedWorld,
			wantReason: absenceReasonFullEnumeration,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := []byte(akEnvelope(tc.text))
			if got := DeriveHypothesisKind(tc.ctx.HypothesisText); got != tc.ctx.HypothesisKind {
				t.Fatalf("fixture drift: kind=%q, čakám %q", got, tc.ctx.HypothesisKind)
			}
			if !absenceSpecificKindRule(tc.ctx) {
				t.Fatal("špecifické pravidlo nie je aktívne — fixtúra nedokazuje precedenciu")
			}
			if !absenceObservableBehaviorFalsified(tc.ctx, tc.text, raw) {
				t.Fatal("E3 predikát nie je splnený — fixtúra nedokazuje precedenciu")
			}
			kind, reason := ClassifyAbsence(raw, tc.ctx)
			if kind != tc.want {
				t.Fatalf("kind=%q reason=%q, čakám %q", kind, reason, tc.want)
			}
			if reason != tc.wantReason {
				t.Fatalf("reason=%q, čakám %q", reason, tc.wantReason)
			}
		})
	}
}

// Modified by AI Kilo, used model gti-litellm/ornith-1.5 (review finding: AK-2/AK-3 — service_name fixture, liveness recept pin)
// E3 fixtúry s service_name selectorom (review finding). Kanonický loki
// label tohto klastra je service_name — pred review finding
// nebol v absenceAnchorPriorityLabels, takže absenceSelectorName vrátil ""
// a StreamLive bol vždy false. AK-2/AK-3 pinujú obe strany: s nefiltrovaným
// riadkom toho istého selectora je absencia konkluzívna; bez neho ostáva
// partial (žiadny overshoot).
const (
	// e3ServiceNameQuery — absence kandidát so signal-named filtrom. R1: issue
	// literál `|~ " 5[0-9][0-9]"` signál nemenuje (žiadne slovo error/failure),
	// preto nie je E3-eligible; scénár issue je zachovaný cez "error".
	e3ServiceNameQuery = `{service_name="litellm"} |~ "error|fatal"`
	// e3ServiceNameLiveQuery — liveness riadok: TEN ISTÝ selector BEZ filtra;
	// kotvu "error" nesie tiež, lebo AnchorActive skenuje tool+query, nie payload.
	e3ServiceNameLiveQuery = `{service_name="litellm"} |= "error"`
	// e3ServiceNameHypothesis — pomenovaný signál ("errors") + exact-token
	// entita ("litellm"); kind = existence (E3 je kind-nezávislý).
	e3ServiceNameHypothesis = "The litellm proxy returns errors"
	// e3ServiceNameText — kanonický absence text s echo okna.
	e3ServiceNameText = AbsenceLokiZeroRowsPrefix + e3ServiceNameQuery +
		" in from 2026-11-02T18:00:00Z to 2026-11-02T18:30:00Z"
)

// Modified by AI Kilo, used model gti-litellm/ornith-1.5 (review finding: AK-2/AK-3 — service_name fixture, liveness recept pin)
// TestAbsenceKindE3ServiceNameStreamLiveDemotedWithoutComparison — AK-2
// fixture zo scénára po #274 (review finding): service_name selector litellm
// filtrovaný dopyt bez záznamov + NEFILTROVANÝ riadok toho istého nástroja a
// selectora. Všetky E3 konjunkcie sú splnené, ale výsledok je prázdny a BEZ
// meraného porovnania → slabá absencia (partial + empty_without_comparison);
// taká absencia nesmie vyradiť rivala pre PROVEN.
func TestAbsenceKindE3ServiceNameStreamLiveDemotedWithoutComparison(t *testing.T) {
	rows := []AbsenceEvidenceRow{
		{
			Tool:  "loki_query",
			Query: e3ServiceNameLiveQuery,
			Raw:   []byte(`{"timestamp":"2026-11-02T18:05:00Z","level":"error","message":"boom","service_name":"litellm"}`),
		},
		{
			Tool:  "loki_query",
			Query: e3ServiceNameQuery,
			Raw:   akEnvelope(e3ServiceNameText),
		},
	}
	ix := NewAbsenceEvidenceIndex(rows)
	raw := akEnvelope(e3ServiceNameText)
	ctx := BuildAbsenceContext(raw, "loki_query", e3ServiceNameQuery, e3ServiceNameHypothesis, ix)

	if got := absenceSelectorName("loki_query", e3ServiceNameQuery, e3ServiceNameText); got != "litellm" {
		t.Fatalf("selector=%q, čakám %q (ER-66)", got, "litellm")
	}
	if ctx.HypothesisKind != HypothesisExistence {
		t.Fatalf("fixture drift: kind=%q, čakám %q", ctx.HypothesisKind, HypothesisExistence)
	}
	if !ctx.StreamLive || !ctx.EntityExists || !ctx.DomainActive || !ctx.WindowCovers {
		t.Fatalf("E3 konjunkcie: stream=%v entity=%v domain=%v window=%v",
			ctx.StreamLive, ctx.EntityExists, ctx.DomainActive, ctx.WindowCovers)
	}
	if absenceSpecificKindRule(ctx) {
		t.Fatal("špecifické pravidlo je aktívne — fixtúra nedokazuje E3 vetvu")
	}
	if !absenceObservableBehaviorFalsified(ctx, e3ServiceNameText, raw) {
		t.Fatal("E3 predikát nie je splnený pred klasifikáciou")
	}

	kind, reason := ClassifyAbsence(raw, ctx)
	// #274 (review finding): prázdny výsledok bez meraného porovnania → slabá absencia
	// konkluzívna trieda sa už neuplatní (pred #274 tu bola).
	if kind != AbsencePartial || reason != absenceReasonEmptyWithoutComparison {
		t.Fatalf("kind=%q reason=%q, čakám %q/%q (#274 carve-out)", kind, reason,
			AbsencePartial, absenceReasonEmptyWithoutComparison)
	}
	if IsConclusiveAbsenceKind(kind) {
		t.Fatalf("%q nesmie byť konkluzívna trieda", kind)
	}
}

// Modified by AI Kilo, used model gti-litellm/ornith-1.5 (review finding: AK-2/AK-3 — service_name fixture, liveness recept pin)
// TestAbsenceKindE3ServiceNameNoLivenessStaysPartial — AK-3: ten istý absence
// fixture BEZ nefiltrovaného riadku toho istého selectora. Entita litellm je
// pozorovaná inde (prom riadok), takže partial nesmie vzniknúť z
// nepozorovaného podmetu — drží ho chýbajúci live stream a E3 sa nesmie
// uplatniť (žiadny overshoot).
func TestAbsenceKindE3ServiceNameNoLivenessStaysPartial(t *testing.T) {
	rows := []AbsenceEvidenceRow{
		{
			Tool:  "prom_query",
			Query: `{service_name="litellm"}`,
			Raw:   []byte(`{"metric":"litellm_requests_total","value":"42"}`),
		},
		{
			Tool:  "loki_query",
			Query: e3ServiceNameQuery,
			Raw:   akEnvelope(e3ServiceNameText),
		},
	}
	ix := NewAbsenceEvidenceIndex(rows)
	raw := akEnvelope(e3ServiceNameText)
	ctx := BuildAbsenceContext(raw, "loki_query", e3ServiceNameQuery, e3ServiceNameHypothesis, ix)

	if !ix.AnchorActive("litellm") {
		t.Fatal("fixtúra musí mať entitu litellm pozorovanú v dôkazoch")
	}
	if ctx.StreamLive {
		t.Fatal("bez nefiltrovaného riadku nesmie byť stream live")
	}
	if absenceSpecificKindRule(ctx) {
		t.Fatal("špecifické pravidlo je aktívne — fixtúra nedokazuje E3 vetvu")
	}
	if absenceObservableBehaviorFalsified(ctx, e3ServiceNameText, raw) {
		t.Fatal("E3 predikát nesmie byť splnený bez live streamu")
	}

	kind, reason := ClassifyAbsence(raw, ctx)
	// FD-2 (addendum 2026-11-06): reason sa mení na
	// selector_never_returned_data — loki selector `litellm` nikdy nevrátil
	// žiadny neprázdny LOKI dôkaz (prom riadok je iná tool identita), takže
	// guard má prednosť pred doménovým dôvodom. Kind ostáva partial
	// (nekonkluzívna) — pôvodný pin „žiadny overshoot" platí.
	if kind != AbsencePartial || reason != absenceReasonSelectorNeverReturnedData {
		t.Fatalf("kind=%q reason=%q, čakám %q/%q", kind, reason,
			AbsencePartial, absenceReasonSelectorNeverReturnedData)
	}
	if IsConclusiveAbsenceKind(kind) {
		t.Fatalf("%q nesmie byť konkluzívna (overshoot)", kind)
	}
}

// TestClassifyAbsenceStoredFullLokiEvidenceCompleteDataPath — review finding
// S5 checkpoint E3 konzumenta: loki_query ukladá PLNÝ dôkaz (render limit 0),
// takže raw_result absence riadku neobsahuje tail-keep hlavičku ani JSON
// príznak orezania. E3 detektor orezania (absenceResultLimitTruncated) je
// preto false a klasifikácia ide KOMPLETNOU-DÁTOVOU cestou →
// falsifies_observable_behavior / live_stream_no_matching_records.
//
// Druhá polovica pinuje CURRENT správanie bounded artefaktu (zmrazená
// hlavička ako PRVÝ riadok): text nie je kanonická absencia (prvý riadok
// nesedí so žiadnym absence tvarom) → AbsenceNone / not_absence. Gate ani
// klasifikačná logika sa NEMENIA — test je pin, nie nové pravidlo.
func TestClassifyAbsenceStoredFullLokiEvidenceCompleteDataPath(t *testing.T) {
	ctx := e3WebserviceContext()

	full := akEnvelope(e3WebserviceText)
	if absenceResultLimitTruncated(full, e3WebserviceText) {
		t.Fatal("plný uložený dôkaz nesmie byť detegovaný ako orezaný")
	}
	kind, reason := ClassifyAbsence(full, ctx)
	// #274 (review finding): kompletná-dátová cesta už nekončí konkluzívne — prázdny
	// výsledok bez meraného porovnania je slabá absencia (demócia E3 carve-outu).
	if kind != AbsencePartial || reason != absenceReasonEmptyWithoutComparison {
		t.Fatalf("plný dôkaz: kind=%q reason=%q, čakám %q/%q (#274 carve-out)",
			kind, reason, AbsencePartial, absenceReasonEmptyWithoutComparison)
	}
	if IsConclusiveAbsenceKind(kind) {
		t.Fatalf("%q nesmie byť konkluzívna trieda (#274)", kind)
	}

	boundedText := textutil.TailKeepMarkerPrefix + "2 z 9 riadkov, 7 najstarších orezaných]\n" + e3WebserviceText
	if !absenceResultLimitTruncated(akEnvelope(boundedText), boundedText) {
		t.Fatal("bounded artefakt (hlavička) musí byť detegovaný ako orezaný")
	}
	kind, reason = ClassifyAbsence(akEnvelope(boundedText), ctx)
	if kind != AbsenceNone || reason != absenceReasonNotAbsence {
		t.Fatalf("bounded artefakt: kind=%q reason=%q, čakám %q/%q (CURRENT správanie — hlavička prvý riadok nie je kanonická absencia)",
			kind, reason, AbsenceNone, absenceReasonNotAbsence)
	}
}

// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (review finding addendum S1: FD-2 anti-false-elimination guard selector_never_returned_data — demócia na partial pred oknom/kind, výnimky label-tool enumerácie a prom metric-name cesty, whole-investigation scope; replay allowlist 50 per-case entries, verdikt+survivors Δ=0)
// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
