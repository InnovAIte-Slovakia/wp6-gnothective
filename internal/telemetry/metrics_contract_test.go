package telemetry

// Metrický kontrakt (§2.8 "Metriky"): prefix gnothective_ pre business
// metriky, framework metriky BEZ prefixu, durations = HISTOGRAM (nie Summary),
// counters _total. Overuje sa cez ManualReader + metricdata — teda nad
// skutočnými inštrumentmi SDK, nie len nad konštantami. Transport metrík
// (Prometheus reader / OTLP metrics) je requirement, nie súčasť tohto balíka.

import (
	"context"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

// flatMetric — plochý pohľad na vycollectovanú metriku.
type flatMetric struct {
	name string
	unit string
	data any
}

// tierLabelForTest — hodnota labelu `tier` použitá v kontraktovom teste.
// Reťazcová kópia notify.Tier1 (telemetry nesmie importovať notify —
// vrstvenie §4.5, rovnaká úvaha ako pri Result* notifikačných
// konštantách).
const tierLabelForTest = "tier1"

// collect — ManualReader kolekt na ResourceMetrics.
func collect(t *testing.T, reader *sdkmetric.ManualReader) metricdata.ResourceMetrics {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(t.Context(), &rm); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	return rm
}

func flatten(t *testing.T, rm metricdata.ResourceMetrics) []flatMetric {
	t.Helper()
	var out []flatMetric
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			out = append(out, flatMetric{name: m.Name, unit: m.Unit, data: m.Data})
		}
	}
	if len(out) == 0 {
		t.Fatal("reader nevrátil žiadnu metriku (inštrumenty sa nezaznamenali)")
	}
	return out
}

func namesOf(all []flatMetric) []string {
	out := make([]string, 0, len(all))
	for _, m := range all {
		out = append(out, m.name)
	}
	return out
}

func lookup(t *testing.T, all []flatMetric, name string) flatMetric {
	t.Helper()
	for _, m := range all {
		if m.name == name {
			return m
		}
	}
	t.Fatalf("metrika %q chýba v exporte, máme %v", name, namesOf(all))
	return flatMetric{}
}

func hasMetric(all []flatMetric, name string) bool {
	for _, m := range all {
		if m.name == name {
			return true
		}
	}
	return false
}

// attrSetString — labelset ako reťazec (asserty na bounded labely).
func attrSetString(set attribute.Set) string {
	var b strings.Builder
	for _, kv := range set.ToSlice() {
		b.WriteString(string(kv.Key))
		b.WriteString("=")
		b.WriteString(kv.Value.String())
		b.WriteString(",")
	}
	return b.String()
}

// TestBusinessMetricNamesComply — každé kontraktove meno má prefix, tvar
// a §2.8 príponu (_total counter, _seconds duration).
func TestBusinessMetricNamesComply(t *testing.T) {
	for _, name := range BusinessMetricNames() {
		if !strings.HasPrefix(name, MetricPrefix) {
			t.Errorf("business metrika %q nezačína prefixom %s (§2.8 Rule 1)", name, MetricPrefix)
		}
		if !IsBusinessMetricName(name) {
			t.Errorf("IsBusinessMetricName(%q) = false, kontraktove meno musí prejsť", name)
		}
		if strings.HasPrefix(name, legacyMetricPrefix) {
			t.Errorf("metrika %q používa zrušený prefix gnot_ (§2.8 mandated renames)", name)
		}
		if strings.Contains(name, ".") {
			t.Errorf("metrika %q obsahuje bodku, konvencia je snake_case", name)
		}
	}
	for _, name := range []string{MetricInvestigationDuration, MetricInvE2EDuration} {
		if !strings.HasSuffix(name, "_seconds") {
			t.Errorf("duration metrika %q nekončí _seconds (§2.8 konvencia)", name)
		}
	}
	for _, name := range []string{MetricInvestigationsTotal, MetricInvestigationsFailedTotal,
		MetricToolErrorsTotal, MetricIngestTruncatedLinesTotal,
		// funnel L1→L4 (requirement, decision record)
		MetricFunnelL1RoutedTotal, MetricFunnelL1ConditionTotal,
		MetricFunnelL1BlacklistTotal, MetricFunnelL3MergedTotal,
		MetricFunnelL4BandsTotal,
		// notify tier engine (requirement, decision record D8) — counter
		MetricNotifyTierTotal,
		// notify GUI odkazy (#359) — counter s bounded kind
		MetricNotifyLinksTotal,
		// notify routing (requirement) — counter
		MetricNotifyRouteTotal,
		// verifier verdicts + ingest dedup (requirement #53, D1/D2) — počítadlá
		MetricVerifierVerdictsTotal, MetricIngestDuplicatesTotal,
		MetricIngestEventsTotal,
		// report save failures (review finding S-M2) — counter
		MetricReportSaveFailuresTotal,
		// review finding (requirement I3) — counter
		MetricCitationQuoteSupportFlagsTotal,
		// review finding (AK-4) — counter
		MetricAbsenceUnflaggedTotal,
		// review finding (AK-4) — counter
		MetricVerifierFeedTruncatedTotal,
		// review finding (S6, owner addendum) — memory/evidence counters
		MetricMemoryFactsTotal, MetricMemoryFactsWithFullEvidenceTotal,
		MetricEvidenceTruncatedRendersTotal, MetricEvidenceBytesTotal,
		MetricEvidenceDownsizedBytesTotal,
		// (IA audit 2026-11-26) — tool payload cap + chunk refill
		MetricToolResultTruncatedTotal, MetricToolResultChunkRequestsTotal,
		// (D3) — protokol parse failed + XML konverzia (success)
		MetricProtocolParseFailedTotal, MetricProtocolXMLConvertedTotal,
		// (AC2) — DSML konverzia (success)
		MetricProtocolDSMLConvertedTotal} {
		if !strings.HasSuffix(name, "_total") {
			t.Errorf("counter %q nekončí _total (§2.8 konvencia)", name)
		}
	}
	// funnel mená musia byť v kontraktovom zozname (testy v cmd iterujú
	// BusinessMetricNames — meno mimo zoznamu by sa nikde neošetrovalo)
	for _, want := range []string{MetricFunnelL1RoutedTotal, MetricFunnelL1ConditionTotal,
		MetricFunnelL1BlacklistTotal, MetricFunnelL3MergedTotal, MetricFunnelL4BandsTotal} {
		if !hasMetricStr(BusinessMetricNames(), want) {
			t.Errorf("kontraktový zoznam neobsahuje %s (funnel counter, ADR-2026-0001)", want)
		}
	}
	// dva oddelené koncepty (§2.8): per-attempt ≠ end-to-end
	if MetricInvestigationDuration == MetricInvE2EDuration {
		t.Error("per-attempt a end-to-end metriky musia mať rozdielne mená (F-302)")
	}
	// notify tier engine (requirement): obe mená musia byť v kontraktovom
	// zozname — testy v cmd nad BusinessMetricNames() iterujú, meno mimo
	// zoznamu by sa nikde neošetrovalo (rovnaká úvaha ako pri funnel menách).
	for _, want := range []string{MetricNotifyTierTotal, MetricNotifyDigestEntries,
		MetricNotifyRouteTotal, MetricNotifyRecipients, MetricNotifyLinksTotal} {
		if !hasMetricStr(BusinessMetricNames(), want) {
			t.Errorf("kontraktový zoznam neobsahuje %s (notify T-501/T-502/#359)", want)
		}
	}
	// retention cleanup (requirement): všetky tri mená musia byť v
	// kontraktovom zozname — testy v cmd nad BusinessMetricNames() iterujú, meno
	// mimo zoznamu by sa nikde neošetrovalo (rovnaká úvaha ako pri notify menách).
	for _, want := range []string{MetricRetentionDeletedTotal, MetricRetentionErrorsTotal,
		MetricRetentionDurationSeconds} {
		if !hasMetricStr(BusinessMetricNames(), want) {
			t.Errorf("kontraktový zoznam neobsahuje %s (retention T-806 #88)", want)
		}
	}
	// fast-path TTFA (requirement S4): meno musí byť v kontraktovom zozname
	// — testy v cmd nad BusinessMetricNames() iterujú, meno mimo zoznamu by sa
	// nikde neošetrovalo (rovnaká úvaha ako pri retention/notify menách).
	for _, want := range []string{MetricFastPathTTFASeconds} {
		if !hasMetricStr(BusinessMetricNames(), want) {
			t.Errorf("kontraktový zoznam neobsahuje %s (fast-path TTFA T-207 S4)", want)
		}
	}
	// verifier verdicts + ingest dedup/events (requirement #53, D1/D2): všetky tri
	// mená musia byť v kontraktovom zozname — testy v cmd nad
	// BusinessMetricNames() iterujú, meno mimo zoznamu by sa nikde neošetrovalo
	// (rovnaká úvaha ako pri retention/notify menách).
	for _, want := range []string{MetricVerifierVerdictsTotal,
		MetricIngestDuplicatesTotal, MetricIngestEventsTotal} {
		if !hasMetricStr(BusinessMetricNames(), want) {
			t.Errorf("kontraktový zoznam neobsahuje %s (verifier/ingest T-706 #53)", want)
		}
	}
	// report save failures (review finding S-M2, AK-2): meno musí byť
	// v kontraktovom zozname — testy v cmd nad BusinessMetricNames() iterujú,
	// meno mimo zoznamu by sa nikde neošetrovalo (rovnaká úvaha ako vyššie).
	for _, want := range []string{MetricReportSaveFailuresTotal} {
		if !hasMetricStr(BusinessMetricNames(), want) {
			t.Errorf("kontraktový zoznam neobsahuje %s (report save failures #199 S-M2)", want)
		}
	}
	// mandated renames musia byť prítomné v kontraktovom zozname
	for _, want := range []string{MetricDepsState, MetricIngestTruncatedLinesTotal, MetricInvE2EDuration} {
		if !hasMetricStr(BusinessMetricNames(), want) {
			t.Errorf("kontraktový zoznam neobsahuje %s (mandated rename)", want)
		}
	}
	// review finding (requirement I3): quote-support flag counter musí byť
	// v kontraktovom zozname — cmd testy nad BusinessMetricNames() iterujú,
	// meno mimo zoznamu by sa nikde neošetrovalo (rovnaká úvaha ako vyššie).
	for _, want := range []string{MetricCitationQuoteSupportFlagsTotal} {
		if !hasMetricStr(BusinessMetricNames(), want) {
			t.Errorf("kontraktový zoznam neobsahuje %s (quote-support flags #215 I3)", want)
		}
	}
	// review finding (AK-4): absence_unflagged counter musí byť
	// v kontraktovom zozname — cmd testy nad BusinessMetricNames() iterujú,
	// meno mimo zoznamu by sa nikde neošetrovalo (rovnaká úvaha ako vyššie).
	for _, want := range []string{MetricAbsenceUnflaggedTotal} {
		if !hasMetricStr(BusinessMetricNames(), want) {
			t.Errorf("kontraktový zoznam neobsahuje %s (absence unflagged #234 AK-4)", want)
		}
	}
	// review finding (AK-4): verifier feed truncation counter musí byť
	// v kontraktovom zozname — cmd testy nad BusinessMetricNames() iterujú,
	// meno mimo zoznamu by sa nikde neošetrovalo (rovnaká úvaha ako vyššie).
	for _, want := range []string{MetricVerifierFeedTruncatedTotal} {
		if !hasMetricStr(BusinessMetricNames(), want) {
			t.Errorf("kontraktový zoznam neobsahuje %s (verifier feed truncation #235 AK-4)", want)
		}
	}
	// review finding (S6, owner addendum merateľnosť): pamäť investigácie +
	// retencia dôkazov — všetkých päť mien musí byť v kontraktovom zozname
	// (cmd testy nad BusinessMetricNames() iterujú, meno mimo zoznamu by sa
	// nikde neošetrovalo; rovnaká úvaha ako vyššie). Ratio
	// evidence_full_retained_ratio NIE je inštrument — odvodzuje sa v PromQL.
	for _, want := range []string{MetricMemoryFactsTotal,
		MetricMemoryFactsWithFullEvidenceTotal, MetricEvidenceTruncatedRendersTotal,
		MetricEvidenceBytesTotal, MetricEvidenceDownsizedBytesTotal} {
		if !hasMetricStr(BusinessMetricNames(), want) {
			t.Errorf("kontraktový zoznam neobsahuje %s (memory/evidence #254 S6)", want)
		}
	}
	// (IA audit 2026-11-26): tool payload cap + chunk refill —
	// obe mená musia byť v kontraktovom zozname (cmd testy nad
	// BusinessMetricNames() iterujú, meno mimo zoznamu by sa nikde
	// neošetrovalo; rovnaká úvaha ako vyššie). Refill rate sa odvodzuje
	// v PromQL, nie ďalším inštrumentom.
	for _, want := range []string{MetricToolResultTruncatedTotal,
		MetricToolResultChunkRequestsTotal} {
		if !hasMetricStr(BusinessMetricNames(), want) {
			t.Errorf("kontraktový zoznam neobsahuje %s (tool payload #329)", want)
		}
	}
	// (D3): protokol parse failed + XML konverzia — obe mená musia
	// byť v kontraktovom zozname (cmd testy nad BusinessMetricNames() iterujú,
	// meno mimo zoznamu by sa nikde neošetrovalo). XML konverzia je success
	// counter, preto NIE je class hodnotou parse_failed counteru.
	for _, want := range []string{MetricProtocolParseFailedTotal,
		MetricProtocolXMLConvertedTotal, MetricProtocolDSMLConvertedTotal,
		MetricProtocolAliasHitTotal, MetricProtocolUnknownActionTotal,
		MetricProtocolDidacticRepairSuccessTotal} {
		if !hasMetricStr(BusinessMetricNames(), want) {
			t.Errorf("kontraktový zoznam neobsahuje %s (protokol #330 D3 / #332 AC2 / #333 AC3+požiadavka 2)", want)
		}
	}
	// (AC5): closure repair slučka — tri mená musia byť v
	// kontraktovom zozname (cmd testy nad BusinessMetricNames() iterujú, meno
	// mimo zoznamu by sa nikde neošetrovalo; rovnaká úvaha ako vyššie). Ratio
	// success/rounds sa počíta v PromQL, nie ďalším inštrumentom.
	for _, want := range []string{MetricClosureRepairRoundsTotal,
		MetricHypothesesUndecidedAtFinalTotal, MetricClosureRepairSuccessTotal} {
		if !hasMetricStr(BusinessMetricNames(), want) {
			t.Errorf("kontraktový zoznam neobsahuje %s (closure repair #334 AC5)", want)
		}
	}
}

// TestCitationQuoteSupportFlagsCounterExported — review finding (requirement I3)
// counter sa registruje v NewMetrics a prežije preklad do série s bounded
// labelom kind (jediná hodnota quote_does_not_support — reťazcové zrkadlo
// citation.QuoteSupportKindDoesNotSupport; telemetry nesmie importovať
// citation, vrstvenie §4.5).
func TestCitationQuoteSupportFlagsCounterExported(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	tel, err := Init(t.Context(), testConfig(),
		WithMetricReader(reader),
		WithoutGlobalRegistration(),
	)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	defer func() { _ = tel.Shutdown(t.Context()) }()

	m, err := NewMetrics(tel.Meter())
	if err != nil {
		t.Fatalf("NewMetrics: %v", err)
	}
	if m.CitationQuoteSupportFlagsTotal == nil {
		t.Fatal("CitationQuoteSupportFlagsTotal sa nezaregistroval (nil inštrument)")
	}
	m.CitationQuoteSupportFlagsTotal.Add(t.Context(), 1,
		metric.WithAttributes(attribute.String("kind", "quote_does_not_support")))

	all := flatten(t, collect(t, reader))
	fm := lookup(t, all, MetricCitationQuoteSupportFlagsTotal)
	s, ok := fm.data.(metricdata.Sum[int64])
	if !ok {
		t.Fatalf("%s: dátový typ %T, očakávam Sum[int64]", MetricCitationQuoteSupportFlagsTotal, fm.data)
	}
	if !s.IsMonotonic {
		t.Errorf("%s: counter nie je monotónny — rate() by bol nepoužiteľný", MetricCitationQuoteSupportFlagsTotal)
	}
	if len(s.DataPoints) != 1 || s.DataPoints[0].Value != 1 {
		t.Fatalf("%s: datapointy=%v, čakám 1× hodnota 1", MetricCitationQuoteSupportFlagsTotal, s.DataPoints)
	}
	if got := attrSetString(s.DataPoints[0].Attributes); got != "kind=quote_does_not_support," {
		t.Errorf("%s: labely=%q, čakám kind=quote_does_not_support", MetricCitationQuoteSupportFlagsTotal, got)
	}
}

func hasMetricStr(hay []string, needle string) bool {
	for _, h := range hay {
		if h == needle {
			return true
		}
	}
	return false
}

// Framework metriky MUSIA byť bez prefixu — identita ide do labelov série.
func TestFrameworkMetricNamesHaveNoPrefix(t *testing.T) {
	for _, name := range FrameworkMetricNames() {
		if strings.HasPrefix(name, MetricPrefix) {
			t.Errorf("framework metrika %q nesmie mať business prefix %s (§2.8 Rule 1)", name, MetricPrefix)
		}
		if IsBusinessMetricName(name) {
			t.Errorf("IsBusinessMetricName(%q) = true, framework metrika nepatrí do business rodiny", name)
		}
	}
}

// BusinessMetricName — stráž mien: doplní prefix, odmietne zrušený gnot_ a
// akékoľvek neplatné meno.
func TestBusinessMetricNameGuard(t *testing.T) {
	if got, err := BusinessMetricName("deps_state"); err != nil || got != MetricDepsState {
		t.Errorf("BusinessMetricName(deps_state) = %q, %v", got, err)
	}
	if got, err := BusinessMetricName(MetricQueueDepth); err != nil || got != MetricQueueDepth {
		t.Errorf("BusinessMetricName s hotovým prefixom = %q, %v (nesmie duplovať prefix)", got, err)
	}
	cases := []struct {
		in   string
		want string // podstring očakávanej chyby
	}{
		{"gnot_deps_state", "zrušený"},
		{"gnothective_GNOTHECTIVE_x", "neplatné"},
		{"gnothective_inv-e2e", "neplatné"},
		{"", "prázdny"},
		{"gnothective_", "neplatné"},
		{"gnothective_1x", "neplatné"},
		{"gnothective_raw query", "neplatné"},
	}
	for _, tc := range cases {
		_, err := BusinessMetricName(tc.in)
		if err == nil {
			t.Errorf("BusinessMetricName(%q) prešla, musí zlyhať", tc.in)
			continue
		}
		if !strings.Contains(err.Error(), tc.want) {
			t.Errorf("BusinessMetricName(%q) chyba %q neobsahuje %q", tc.in, err, tc.want)
		}
	}
	// chyba pri zrušenom prefixe musí ponúknuť cieľové meno (mandated rename)
	if _, err := BusinessMetricName("gnot_ingest_truncated_lines_total"); err == nil ||
		!strings.Contains(err.Error(), MetricIngestTruncatedLinesTotal) {
		t.Errorf("rename chyba neponúka cieľové meno: %v", err)
	}
}

// HLAVNÝ test: prefix + TYP na výstupe zo SDK. Histogram (nie Summary, nie
// sum-only) vyžaduje §2.8 — overuje sa na dátach tesne pred exportom.
func TestMetricsExportPrefixAndHistogramKind(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	tel, err := Init(t.Context(), testConfig(),
		WithMetricReader(reader),
		WithoutGlobalRegistration(),
	)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	defer func() { _ = tel.Shutdown(t.Context()) }()

	m, err := NewMetrics(tel.Meter())
	if err != nil {
		t.Fatalf("NewMetrics: %v", err)
	}
	toolAttr := metric.WithAttributes(attribute.String("tool", "loki_query"))

	m.InvestigationDuration.Record(t.Context(), 12.5)
	m.InvestigationDuration.Record(t.Context(), 48.0)
	m.InvE2EDuration.Record(t.Context(), 61.0)
	m.InvestigationsTotal.Add(t.Context(), 3)
	m.InvestigationsFailedTotal.Add(t.Context(), 1)
	m.ToolErrorsTotal.Add(t.Context(), 2, toolAttr)
	m.IngestTruncatedLinesTotal.Add(t.Context(), 7)
	// Funnel L1→L4 (requirement, decision record): produkciu emituje cmd
	// tu kotvíme existenciu inštrumentov a to, že bounded label band prežije
	// celú cestu SDK (kardinalita série = 4 bandy, nie voľný reťazec).
	m.FunnelL1RoutedTotal.Add(t.Context(), 4)
	m.FunnelL1ConditionTotal.Add(t.Context(), 2)
	m.FunnelL1BlacklistTotal.Add(t.Context(), 1)
	m.FunnelL3MergedTotal.Add(t.Context(), 3)
	m.FunnelL4BandsTotal.Add(t.Context(), 1, metric.WithAttributes(attribute.String("band", "P1")))
	m.FunnelL4BandsTotal.Add(t.Context(), 2, metric.WithAttributes(attribute.String("band", "P4")))
	// Notify tier engine (requirement, decision record D8): produkciu
	// emituje cmd adaptér (notifyMetrics.Tier/DigestEntries), tu kotvíme
	// existenciu inštrumentov a to, že OBA bounded labely (tier aj result)
	// prežijú cestu SDK — kardinalita série je 3×6, nie voľný reťazec.
	m.NotifyTierTotal.Add(t.Context(), 1, metric.WithAttributes(
		attribute.String("tier", tierLabelForTest), attribute.String("result", "emitted")))
	m.NotifyTierTotal.Add(t.Context(), 1, metric.WithAttributes(
		attribute.String("tier", "digest"), attribute.String("result", "suppressed_digest")))
	m.NotifyDigestEntries.Record(t.Context(), 7)
	// #359: priame GUI odkazy v notifikačnom obsahu — produkciu emituje cmd
	// adaptér (notifyMetrics.Link z insertOutbox); tu kotvíme existenciu
	// inštrumentu a bounded kind slovník {investigation, problem,
	// review_queue, evidence} — kardinalita série = 4, nikdy URL/UUID.
	m.NotifyLinksTotal.Add(t.Context(), 1, metric.WithAttributes(attribute.String("kind", "investigation")))
	m.NotifyLinksTotal.Add(t.Context(), 1, metric.WithAttributes(attribute.String("kind", "problem")))
	m.NotifyLinksTotal.Add(t.Context(), 1, metric.WithAttributes(attribute.String("kind", "review_queue")))
	m.NotifyLinksTotal.Add(t.Context(), 1, metric.WithAttributes(attribute.String("kind", "evidence")))
	// Retention cleanup (requirement): produkciu emituje cmd adaptér
	// (retention.go), tu kotvíme existenciu inštrumentov a to, že OBA bounded
	// labely kind prežijú cestu SDK — deleted{evidence,event} +
	// errors{enumerate,materialize,delete_evidence,delete_event}.
	m.RetentionDeletedTotal.Add(t.Context(), 6, metric.WithAttributes(attribute.String("kind", "evidence")))
	m.RetentionDeletedTotal.Add(t.Context(), 5, metric.WithAttributes(attribute.String("kind", "event")))
	m.RetentionErrorsTotal.Add(t.Context(), 1, metric.WithAttributes(attribute.String("kind", "delete_evidence")))
	m.RetentionDurationSeconds.Record(t.Context(), 0.42)
	// Fast-path TTFA (requirement S4, AC1): čas zrod known-critical kopy →
	// jej Tier-1 emit. Tu kotvíme existenciu inštrumentu + že prežije cestu SDK
	// ako histogram v sekundách (nie minútach). Produkciu emituje cmd adaptér.
	m.FastPathTTFASeconds.Record(t.Context(), 42.0)

	// (D3): protokol metrika — parse failure s bounded class
	// trojicou a XML konverzia (success counter, bez class) prežijú SDK cestu.
	m.ProtocolParseFailedTotal.Add(t.Context(), 1, metric.WithAttributes(
		attribute.String("model", "deepseek-v4.1-flash"), attribute.String("role", "lead"),
		attribute.String("class", ProtocolParseClassFreeText)))
	m.ProtocolXMLConvertedTotal.Add(t.Context(), 1, metric.WithAttributes(
		attribute.String("model", "deepseek-v4.1-flash"), attribute.String("role", "lead")))
	// (AC2): DSML konverzia (success counter, bez class) prežije
	// SDK cestu rovnako ako XML counter.
	m.ProtocolDSMLConvertedTotal.Add(t.Context(), 1, metric.WithAttributes(
		attribute.String("model", "deepseek-v4.1-flash"), attribute.String("role", "lead")))
	// (AC3): alias resolve (success counter) — jediný bounded label
	// alias prežije SDK cestu.
	m.ProtocolAliasHitTotal.Add(t.Context(), 1, metric.WithAttributes(
		attribute.String("alias", ProtocolAliasInvoke)))
	// (požiadavka 2 / AC2): neznáma akcia {action} a úspech
	// didaktického repairu (bez labelov) prežijú SDK cestu.
	m.ProtocolUnknownActionTotal.Add(t.Context(), 1, metric.WithAttributes(
		attribute.String("action", UnknownActionMemoryWrite)))
	m.ProtocolDidacticRepairSuccessTotal.Add(t.Context(), 1)
	// (AC5): closure repair countery (bez labelov) prežijú SDK
	// cestu — odoslané kolá, disciplinárny dlh pri final_report, úspech.
	m.ClosureRepairRoundsTotal.Add(t.Context(), 1)
	m.HypothesesUndecidedAtFinalTotal.Add(t.Context(), 2)
	m.ClosureRepairSuccessTotal.Add(t.Context(), 1)

	if _, err := RegisterGauge(tel.Meter(), MetricDepsState, "Stav závislostí",
		func(context.Context) ([]GaugeSample, error) {
			return []GaugeSample{{Value: 0, Attrs: []attribute.KeyValue{
				attribute.String("dep", "smtp"), attribute.String("state", "down"),
			}}}, nil
		}); err != nil {
		t.Fatalf("RegisterGauge: %v", err)
	}

	rm := collect(t, reader)
	all := flatten(t, rm)

	// --- 1) prefix compliance na KAŽDEJ emitovanej metrike --------------------
	for _, fm := range all {
		if !IsBusinessMetricName(fm.name) {
			t.Errorf("emitovaná metrika %q nie je v business tvare %s[a-z][a-z0-9_]* (§2.8)", fm.name, MetricPrefix)
		}
		if strings.HasPrefix(fm.name, legacyMetricPrefix) {
			t.Errorf("emitovaná metrika %q používa zrušený gnot_ prefix", fm.name)
		}
	}
	// kontraktové mená musia byť všetky prítomné (žiadna metrika sa nestratila)
	for _, want := range []string{MetricInvestigationDuration, MetricInvE2EDuration,
		MetricInvestigationsTotal, MetricInvestigationsFailedTotal, MetricToolErrorsTotal,
		MetricIngestTruncatedLinesTotal, MetricDepsState,
		// (D3) — protokol parse failed + XML konverzia
		MetricProtocolParseFailedTotal, MetricProtocolXMLConvertedTotal,
		// (AC2) — DSML konverzia (success)
		MetricProtocolDSMLConvertedTotal,
		// (AC3) — alias resolve (success)
		MetricProtocolAliasHitTotal,
		// (požiadavka 2) — neznáma akcia + didaktický repair
		MetricProtocolUnknownActionTotal, MetricProtocolDidacticRepairSuccessTotal,
		// (AC5) — closure repair kolá + disciplinárny dlh + success
		MetricClosureRepairRoundsTotal, MetricHypothesesUndecidedAtFinalTotal,
		MetricClosureRepairSuccessTotal,
		// funnel L1→L4 (requirement, decision record)
		MetricFunnelL1RoutedTotal, MetricFunnelL1ConditionTotal,
		MetricFunnelL1BlacklistTotal, MetricFunnelL3MergedTotal,
		MetricFunnelL4BandsTotal} {
		if !hasMetric(all, want) {
			t.Errorf("metrika %q chýba v exporte, máme %v", want, namesOf(all))
		}
	}

	// --- 2) durations MUSIA byť histogram (§2.8: histogram, nie Summary) -----
	for _, name := range []string{MetricInvestigationDuration, MetricInvE2EDuration} {
		fm := lookup(t, all, name)
		h, ok := fm.data.(metricdata.Histogram[float64])
		if !ok {
			t.Errorf("%s: dátový typ %T, očakávam metricdata.FloatHistogram (Summary je §2.8 zakázaný)", name, fm.data)
			continue
		}
		if fm.unit != "s" {
			t.Errorf("%s: unit = %q, očakávam s", name, fm.unit)
		}
		if len(h.DataPoints) == 0 {
			t.Errorf("%s: žiadne datapointy", name)
			continue
		}
		dp := h.DataPoints[0]
		if len(dp.BucketCounts) < 2 || len(dp.Bounds) == 0 {
			t.Errorf("%s: histogram bez bucketov (%d bucketov, %d boundary) — to je sum-only, nie histogram",
				name, len(dp.BucketCounts), len(dp.Bounds))
		}
		if dp.Count < 1 {
			t.Errorf("%s: histogram Count = %d, pozorovania sa nezachytili", name, dp.Count)
		}
		if dp.Sum <= 0 {
			t.Errorf("%s: histogram Sum = %v, očakávam kladný súčet pozorovaní", name, dp.Sum)
		}
		for i := 1; i < len(dp.Bounds); i++ {
			if dp.Bounds[i] <= dp.Bounds[i-1] {
				t.Errorf("%s: explicit bounds nie sú rastúce na indexe %d", name, i)
			}
		}
		// §2.8 Q-108: SLO p50/p95 sa počítajú z histogramu, nie z priemeru
		if len(dp.BucketCounts) < 5 {
			t.Errorf("%s: len %d bucketov — príliš hrubé na p95 (Q-108 SLO)", name, len(dp.BucketCounts))
		}
	}

	// per-attempt a end-to-end musia byť dve nezávislé časové rady
	attemptH := lookup(t, all, MetricInvestigationDuration).data.(metricdata.Histogram[float64])
	e2eH := lookup(t, all, MetricInvE2EDuration).data.(metricdata.Histogram[float64])
	if attemptH.DataPoints[0].Sum == e2eH.DataPoints[0].Sum {
		t.Error("per-attempt a e2e sumy sa rovnajú — metriky musia byť nezávislé (F-302)")
	}
	if attemptH.DataPoints[0].Count != 2 {
		t.Errorf("per-attempt histogram Count = %d, očakávam 2 pozorovania", attemptH.DataPoints[0].Count)
	}

	// --- 3) countery: monotónny Sum, name s _total ---------------------------
	for _, name := range []string{MetricInvestigationsTotal, MetricInvestigationsFailedTotal,
		MetricToolErrorsTotal, MetricIngestTruncatedLinesTotal,
		// funnel L1→L4 (requirement, decision record) — počítadlá, nie gauge
		MetricFunnelL1RoutedTotal, MetricFunnelL1ConditionTotal,
		MetricFunnelL1BlacklistTotal, MetricFunnelL3MergedTotal,
		MetricFunnelL4BandsTotal} {
		fm := lookup(t, all, name)
		s, ok := fm.data.(metricdata.Sum[int64])
		if !ok {
			t.Errorf("%s: dátový typ %T, očakávam Sum[int64]", name, fm.data)
			continue
		}
		if !s.IsMonotonic {
			t.Errorf("%s: counter nie je monotónny — rate() by bol nepoužiteľný", name)
		}
		if len(s.DataPoints) == 0 || s.DataPoints[0].Value == 0 {
			t.Errorf("%s: counter neeviduje žiadne prírastky", name)
		}
	}

	// --- 4) gauge: Gauge[float64], nie Sum ----------------------------------
	if _, ok := lookup(t, all, MetricDepsState).data.(metricdata.Gauge[float64]); !ok {
		t.Errorf("%s: dátový typ %T, očakávam Gauge[float64]", MetricDepsState, lookup(t, all, MetricDepsState).data)
	}

	// --- 4b) notify tier engine (requirement): counter + histogram, bounded labely
	tier := lookup(t, all, MetricNotifyTierTotal).data.(metricdata.Sum[int64])
	if !tier.IsMonotonic || len(tier.DataPoints) != 2 {
		t.Errorf("%s: monotónny=%v, datapointov=%d (očakávam 2 série: tier1/digest)",
			MetricNotifyTierTotal, tier.IsMonotonic, len(tier.DataPoints))
	}
	tierLabels := map[string]string{}
	for _, dp := range tier.DataPoints {
		key := ""
		tierVal, _ := dp.Attributes.Value("tier")
		for _, kv := range dp.Attributes.ToSlice() {
			key += string(kv.Key) + "=" + kv.Value.AsString() + " "
		}
		tierLabels[tierVal.AsString()] = key
	}
	if _, ok := tierLabels[tierLabelForTest]; !ok {
		t.Errorf("%s: chýba séria tier=%s, máme %v", MetricNotifyTierTotal, tierLabelForTest, tierLabels)
	}
	if _, ok := tierLabels["digest"]; !ok {
		t.Errorf("%s: chýba séria tier=digest, máme %v", MetricNotifyTierTotal, tierLabels)
	}
	for name, key := range tierLabels {
		if !strings.Contains(key, "result=") {
			t.Errorf("%s{tier=%s}: séria bez labelu result (%q) — tier metrika je dimenzionálna 2×N", MetricNotifyTierTotal, name, key)
		}
	}
	digestH, ok := lookup(t, all, MetricNotifyDigestEntries).data.(metricdata.Histogram[float64])
	if !ok {
		t.Fatalf("%s: dátový typ %T, očakávam histogram (nie gauge/sum)",
			MetricNotifyDigestEntries, lookup(t, all, MetricNotifyDigestEntries).data)
	}
	if fm := lookup(t, all, MetricNotifyDigestEntries); fm.unit != "1" {
		t.Errorf("%s: unit = %q, očakávam 1 (počet záznamov nie sú sekundy)", MetricNotifyDigestEntries, fm.unit)
	}
	if len(digestH.DataPoints) == 0 || digestH.DataPoints[0].Count != 1 {
		t.Errorf("%s: pozorovania = %v, očakávam 1 záznam", MetricNotifyDigestEntries, digestH.DataPoints)
	}
	if got := digestH.DataPoints[0].Sum; got != 7 {
		t.Errorf("%s: súčet = %v, očakávam 7 (počet záznamov digestu)", MetricNotifyDigestEntries, got)
	}

	// --- 4e) notify GUI odkazy (#359): monotónny counter, bounded kind --------
	links := lookup(t, all, MetricNotifyLinksTotal).data.(metricdata.Sum[int64])
	if !links.IsMonotonic {
		t.Errorf("%s: counter nie je monotónny — rate() by bol nepoužiteľný", MetricNotifyLinksTotal)
	}
	if len(links.DataPoints) != 4 {
		t.Errorf("%s: datapointov = %d, očakávam 4 (bounded kind = 4 série)",
			MetricNotifyLinksTotal, len(links.DataPoints))
	}
	linkKinds := map[string]int64{}
	for _, dp := range links.DataPoints {
		k, _ := dp.Attributes.Value("kind")
		linkKinds[k.AsString()] = dp.Value
	}
	// Pin bounded slovníka: zmena LinkKind* v notify/links.go musí zmeniť AJ
	// tento test a registračný komentár (telemetry nesmie importovať notify —
	// vrstvenie §4.5, rovnaká úvaha ako pri Result*/tier labelech).
	for _, kind := range []string{"investigation", "problem", "review_queue", "evidence"} {
		if got, ok := linkKinds[kind]; !ok || got != 1 {
			t.Errorf("%s{kind=%s} = %d (prítomné=%v), očakávam 1",
				MetricNotifyLinksTotal, kind, got, ok)
		}
	}

	// --- 4c) retention cleanup (requirement): countery monotónne + bounded kind ----
	deleted := lookup(t, all, MetricRetentionDeletedTotal).data.(metricdata.Sum[int64])
	if !deleted.IsMonotonic || len(deleted.DataPoints) != 2 {
		t.Errorf("%s: monotónny=%v, datapointov=%d (očakávam 2 série: evidence/event)",
			MetricRetentionDeletedTotal, deleted.IsMonotonic, len(deleted.DataPoints))
	}
	deletedKinds := map[string]int64{}
	for _, dp := range deleted.DataPoints {
		k, _ := dp.Attributes.Value("kind")
		deletedKinds[k.AsString()] = dp.Value
	}
	if deletedKinds["evidence"] != 6 || deletedKinds["event"] != 5 {
		t.Errorf("%s: súčty podľa kind = %v, očakávam evidence=6 event=5", MetricRetentionDeletedTotal, deletedKinds)
	}
	errs := lookup(t, all, MetricRetentionErrorsTotal).data.(metricdata.Sum[int64])
	if !errs.IsMonotonic || len(errs.DataPoints) != 1 {
		t.Errorf("%s: monotónny=%v, datapointov=%d (očakávam 1 sériu: delete_evidence)",
			MetricRetentionErrorsTotal, errs.IsMonotonic, len(errs.DataPoints))
	}
	// duration je histogram (unit "s")
	rdur := lookup(t, all, MetricRetentionDurationSeconds).data.(metricdata.Histogram[float64])
	if rdur.DataPoints[0].Count < 1 {
		t.Errorf("%s: histogram bez datapointov (unit=%q)", MetricRetentionDurationSeconds,
			lookup(t, all, MetricRetentionDurationSeconds).unit)
	}

	// --- 4d) fast-path TTFA (requirement S4): histogram v sekundách, nie minútach --
	ttfa := lookup(t, all, MetricFastPathTTFASeconds).data.(metricdata.Histogram[float64])
	if ttfa.DataPoints[0].Count < 1 {
		t.Errorf("%s: histogram bez datapointov", MetricFastPathTTFASeconds)
	}
	if fm := lookup(t, all, MetricFastPathTTFASeconds); fm.unit != "s" {
		t.Errorf("%s: unit = %q, očakávam s (TTFA sú sekundy, nie minúty)",
			MetricFastPathTTFASeconds, fm.unit)
	}
	// AC1: sekundová TTFA — pozorovaná hodnota (42.0) sa zmestí do rozsahu
	// sekúnd, nie minút (histogram Sum == 42.0, nie 42.0*60).
	if got := ttfa.DataPoints[0].Sum; got != 42.0 {
		t.Errorf("%s: Sum = %v, očakávam 42.0 s (priame pozorovanie, nie konverzia)",
			MetricFastPathTTFASeconds, got)
	}

	// --- 5) bounded labely (tool z registry, dep/state) ---------------------
	toolErr := lookup(t, all, MetricToolErrorsTotal).data.(metricdata.Sum[int64])
	if len(toolErr.DataPoints) == 0 {
		t.Fatal("žiadne tool error datapointy")
	}
	if got := attrSetString(toolErr.DataPoints[0].Attributes); !strings.Contains(got, "tool=loki_query") {
		t.Errorf("label tool = %q, očakávam tool=loki_query (bounded zoznam z registry)", got)
	}
	deps := lookup(t, all, MetricDepsState).data.(metricdata.Gauge[float64])
	if len(deps.DataPoints) == 0 {
		t.Fatal("žiadne deps_state datapointy")
	}
	if got := attrSetString(deps.DataPoints[0].Attributes); !strings.Contains(got, "dep=smtp") ||
		!strings.Contains(got, "state=down") {
		t.Errorf("deps_state labely = %q, očakávam dep+state (bounded §2.8)", got)
	}
	// funnel L4 bands (requirement, decision record): label band je bounded množstvom
	// P1..P4 — dva rôzne bandy musia dať dva datapointy (nie splývanie do
	// jednej série bez labelu, ani voľný reťazec mimo množstva).
	bands := lookup(t, all, MetricFunnelL4BandsTotal).data.(metricdata.Sum[int64])
	if len(bands.DataPoints) != 2 {
		t.Errorf("%s: datapointov = %d, očakávam 2 (P1 a P4 — samostatné série)",
			MetricFunnelL4BandsTotal, len(bands.DataPoints))
	}
	seenBands := map[string]int64{}
	for _, dp := range bands.DataPoints {
		got := attrSetString(dp.Attributes)
		if !strings.HasPrefix(got, "band=P") {
			t.Errorf("%s: labely = %q, očakávam band=P<n> (bounded §2.8)", MetricFunnelL4BandsTotal, got)
		}
		seenBands[strings.TrimPrefix(strings.TrimSuffix(got, ","), "band=")] = dp.Value
	}
	if seenBands["P1"] != 1 || seenBands["P4"] != 2 {
		t.Errorf("%s: súčty podľa bandu = %v, očakávam P1=1 P4=2", MetricFunnelL4BandsTotal, seenBands)
	}

	// --- 6) identita je na metric resource (labely série, nie prefix) -------
	rmRes := resourceMap(rm.Resource)
	for _, k := range []string{"project", "service.namespace", "service.name",
		"service.version", "deployment.environment.name", "service.instance.id"} {
		if rmRes[k] == "" {
			t.Errorf("metrická resource postráda %s (§2.8: identita v labeloch každej série)", k)
		}
	}
	if rmRes["service.name"] != DefaultServiceName {
		t.Errorf("metrická resource service.name = %q, očakávam %q", rmRes["service.name"], DefaultServiceName)
	}
}

// NewMetrics s nil meter musí vrátiť chybu (nie panic).
func TestNewMetricsNilMeter(t *testing.T) {
	if _, err := NewMetrics(nil); err == nil {
		t.Error("NewMetrics(nil) musí vrátiť chybu")
	}
	if _, err := RegisterGauge(nil, MetricQueueDepth, "x",
		func(context.Context) ([]GaugeSample, error) { return nil, nil }); err == nil {
		t.Error("RegisterGauge s nil meter musí vrátiť chybu")
	}
}

// RegisterGauge musí odmietnuť meno mimo kontraktu (predíde legacy alebo
// voľným menám).
func TestRegisterGaugeRejectsNonContractName(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	tel, err := Init(t.Context(), testConfig(), WithMetricReader(reader), WithoutGlobalRegistration())
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	defer func() { _ = tel.Shutdown(t.Context()) }()

	fn := func(context.Context) ([]GaugeSample, error) { return nil, nil }
	for _, bad := range []string{"gnot_queue_depth", "queue_depth", "gnothective-queue", "GNOTHECTIVE_QUEUE", ""} {
		if _, err := RegisterGauge(tel.Meter(), bad, "popis", fn); err == nil {
			t.Errorf("RegisterGauge(%q) prešla — mene mimo §2.8 kontraktu sa nesmie vytvoriť", bad)
		}
	}
	if _, err := RegisterGauge(tel.Meter(), MetricQueueDepth, "Hĺbka fronty P1-P4",
		func(context.Context) ([]GaugeSample, error) {
			return []GaugeSample{{Value: 4, Attrs: []attribute.KeyValue{attribute.String("priority", "P1")}}}, nil
		}); err != nil {
		t.Fatalf("RegisterGauge s platným menom: %v", err)
	}
	all := flatten(t, collect(t, reader))
	if !hasMetric(all, MetricQueueDepth) {
		t.Errorf("%s nie v exporte, máme %v", MetricQueueDepth, namesOf(all))
	}
}

// Chýbajúci reader = MeterProvider nikam nezbiera (transport je requirement)
// inštrumentácia musí fungovať aj bez neho (žiadna panika, žiadne dáta).
func TestMetricsWithoutReaderAreNoop(t *testing.T) {
	tel, err := Init(t.Context(), testConfig(), WithoutGlobalRegistration())
	if err != nil {
		t.Fatalf("Init bez readera: %v", err)
	}
	defer func() { _ = tel.Shutdown(t.Context()) }()

	m, err := NewMetrics(tel.Meter())
	if err != nil {
		t.Fatalf("NewMetrics: %v", err)
	}
	m.InvestigationsTotal.Add(t.Context(), 1)
	m.InvestigationDuration.Record(t.Context(), 1.0)
}

// registrationCountingMeter — meter, ktorý počíta registrácie inštrumentov
// podľa mena (review finding F3). SDK meter pri opakovanej registrácii
// toho istého mena vráti existujúci inštrument bez chyby, takže duplicitu nie
// je vidieť v exporte — vidno ju len na počte Create* volaní.
type registrationCountingMeter struct {
	metric.Meter
	counters map[string]int
	hists    map[string]int
}

func newRegistrationCountingMeter(base metric.Meter) *registrationCountingMeter {
	return &registrationCountingMeter{Meter: base, counters: map[string]int{}, hists: map[string]int{}}
}

func (m *registrationCountingMeter) Int64Counter(name string, opts ...metric.Int64CounterOption) (metric.Int64Counter, error) {
	m.counters[name]++
	return m.Meter.Int64Counter(name, opts...)
}

func (m *registrationCountingMeter) Float64Histogram(name string, opts ...metric.Float64HistogramOption) (metric.Float64Histogram, error) {
	m.hists[name]++
	return m.Meter.Float64Histogram(name, opts...)
}

// TestNotifyInstrumentsSingleRegistration — AK-3 (review finding F3)
// každé notify meno sa registruje PRÁVE RAZ, a to v telemetrii (NewMetrics →
// newNotifyInstruments); cmd adaptér (newNotifyMetrics) inštrumenty len
// konzumuje. Pôvodná chyba: tie isté mená registrovala aj cmd sada, ktorá ich
// zároveň inkrementovala — telemetry inštrumenty ostali bez produkčného
// inkrementu a vznikli dve registrácie na meno.
func TestNotifyInstrumentsSingleRegistration(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })

	counting := newRegistrationCountingMeter(provider.Meter("registration"))
	if _, err := NewMetrics(counting); err != nil {
		t.Fatalf("NewMetrics: %v", err)
	}
	for _, name := range []string{MetricNotifyRouteTotal, MetricNotifyTierTotal} {
		if got := counting.counters[name]; got != 1 {
			t.Errorf("%s: registrácií countera = %d, očakávam práve 1 (ER-46 F3)", name, got)
		}
	}
	for _, name := range []string{MetricNotifyRecipients, MetricNotifyDigestEntries} {
		if got := counting.hists[name]; got != 1 {
			t.Errorf("%s: registrácií histogramu = %d, očakávam práve 1 (ER-46 F3)", name, got)
		}
	}
}

// Modified by AI Kilo, used model litellm/glm-5.3-flash (requirement S7: kontraktové asserty notify_tier_total + notify_digest_entries — monotónnosť, bounded labely tier+result, unit "1")

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement S4: fastpath_ttfa_seconds record + presence/histogram/unit/count aserty)

// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (review finding S6: TestBusinessMetricNamesComply — päť nových mien v _total zozname aj v kontrakovej prítomnostnej kontrole (memory_facts_total, memory_facts_with_full_evidence_total, evidence_truncated_renders_total, evidence_bytes_total, evidence_downsized_bytes_total))
// Modified by AI Kilo (csa-implementor), used model gti-litellm/deepseek-v4.1-flash (TestBusinessMetricNamesComply — obe nové mená (tool_result_truncated_total, tool_result_chunk_requests_total) v _total zozname aj v kontrakovej prítomnostnej kontrole)

// TestProtocolParseClassVocabulary — (D3): bounded class slovník pre
// gnothective_protocol_parse_failed_total musí byť PRESNE trojica
// {free_text, malformed_json, truncated} (XML tu zámerne nie je — konverzia je
// success, nie failure class) a projekcia neznámej hodnoty nesmie rozšíriť
// kardinalitu (§2.8). Reťazcové hodnoty sú súčasťou kontraktu (dashboard/label
// stabilita) — zmena vyžaduje zmenu tohto testu aj pin testu v cmd.
func TestProtocolParseClassVocabulary(t *testing.T) {
	for _, tc := range []struct{ name, got, want string }{
		{"free_text", ProtocolParseClassFreeText, "free_text"},
		{"malformed_json", ProtocolParseClassMalformedJSON, "malformed_json"},
		{"truncated", ProtocolParseClassTruncated, "truncated"},
	} {
		if tc.got != tc.want {
			t.Errorf("class %s: literál = %q, očakávam %q", tc.name, tc.got, tc.want)
		}
		if got := ProtocolParseClassBounded(tc.got); got != tc.got {
			t.Errorf("bounded projekcia známej class %q → %q", tc.got, got)
		}
	}
	if got := ProtocolParseClassBounded("xml"); got != ProtocolParseClassMalformedJSON {
		t.Errorf("neznáma class 'xml' projektuje na %q, čakám %q (XML nie je failure trieda)", got, ProtocolParseClassMalformedJSON)
	}
}

// TestProtocolAliasVocabulary — (AC3): bounded alias slovník pre
// gnothective_protocol_alias_hit_total je PRESNE uzavretá štvorica
// {invoke, call, call_tool, tool}; projekcia neznámej hodnoty vracia ""
// (adaptér observáciu zahodí, kardinalita §2.8 zostáva 4). Literály sú
// súčasťou kontraktu (dashboard/label stabilita) — zmena vyžaduje zmenu tohto
// testu aj pin testu v cmd.
func TestProtocolAliasVocabulary(t *testing.T) {
	for _, tc := range []struct{ name, got, want string }{
		{"invoke", ProtocolAliasInvoke, "invoke"},
		{"call", ProtocolAliasCall, "call"},
		{"call_tool", ProtocolAliasCallTool, "call_tool"},
		{"tool", ProtocolAliasTool, "tool"},
	} {
		if tc.got != tc.want {
			t.Errorf("alias %s: literál = %q, očakávam %q", tc.name, tc.got, tc.want)
		}
		if got := ProtocolAliasBounded(tc.got); got != tc.got {
			t.Errorf("bounded projekcia známeho aliasu %q → %q", tc.got, got)
		}
	}
	for _, unknown := range []string{"memory_write", "remember", "note", "invoke_tool"} {
		if got := ProtocolAliasBounded(unknown); got != "" {
			t.Errorf("neznámy alias %q projektuje na %q, čakám \"\"", unknown, got)
		}
	}
}

// TestProtocolUnknownActionVocabulary — (požiadavka 2 / AC2)
// bounded slovník labelu action pre gnothective_protocol_unknown_action_total
// je uzavretá množina kľúčov intent tabuľky {memory_write, remember, note} +
// "other"; kanonické akcie prechádzajú bez zmeny a každá neznáma hodnota sa
// projektuje na "other" (fail-closed catch-all, kardinalita §2.8 zostáva 8).
// Literály sú súčasťou kontraktu (dashboard/label stabilita) — pin proti
// agentloop emitentovi je v cmd.
func TestProtocolUnknownActionVocabulary(t *testing.T) {
	for _, tc := range []struct{ name, got, want string }{
		{"memory_write", UnknownActionMemoryWrite, "memory_write"},
		{"remember", UnknownActionRemember, "remember"},
		{"note", UnknownActionNote, "note"},
		{"other", UnknownActionOther, "other"},
	} {
		if tc.got != tc.want {
			t.Errorf("action %s: literál = %q, očakávam %q", tc.name, tc.got, tc.want)
		}
		if got := UnknownActionBounded(tc.got); got != tc.got {
			t.Errorf("bounded projekcia známej hodnoty %q → %q", tc.got, got)
		}
	}
	for _, canonical := range []string{"plan", "tool_call", "finding", "final_report"} {
		if got := UnknownActionBounded(canonical); got != canonical {
			t.Errorf("kanonická akcia %q projektuje na %q (projekcia drží kanonické mená)", canonical, got)
		}
	}
	for _, unknown := range []string{"florb", "", "memory_write_x", "invoke"} {
		if got := UnknownActionBounded(unknown); got != UnknownActionOther {
			t.Errorf("neznáma akcia %q projektuje na %q, čakám %q", unknown, got, UnknownActionOther)
		}
	}
}

// Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash (#359: MetricNotifyLinksTotal v _total zozname aj BusinessMetricNames kontrole; export fixture emituje 4 bounded kind a sekcia 4e pinuje monotónnosť + presný slovník)
// Generated/modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash
