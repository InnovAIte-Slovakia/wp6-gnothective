package citation

// review finding — testy kontextovej assembly pre AbsenceKind klasifikátor.
//
// Pokrýva exportovaný kontrakt (AbsenceEvidenceIndex, BuildAbsenceContext) aj
// deterministické anchor/window helpery, ktoré presunul P4 z cmd adaptéra do
// citation (jediný zdroj pre produkciu aj qualityreplay runtime partition).
// Dôvod vzniku: sonar new-coverage gate (55 % < 80 %) — absence_context.go
// nemal testy, hoci je súčasťou nového kódu MR.

import (
	"testing"
)

// akIndexRows — fixtures indexu: pozitívny prom riadok + tri nepozitívne tvary
// (absence-like, prázdny stamp, kanonická absence), aby FamilyActive/
// AnchorActive videli obe vetvy.
func akIndexRows() []AbsenceEvidenceRow {
	return []AbsenceEvidenceRow{
		{Tool: "prometheus", Query: `up{pod="api-1"}`, Raw: []byte(`{"text":"up=1 for api-1"}`)},
		{Tool: "loki", Query: `{app="event-exporter"}`, Raw: []byte(`{"text":"0 entries for {app=\"event-exporter\"}"}`)},
		{Tool: "tempo_trace", Query: `{}`, Raw: []byte(EmptyEvidenceStamp)},
		{Tool: "orbit_executions", Query: `{"flow":"litellm"}`, Raw: []byte(`{"text":"empty run history for litellm"}`)},
	}
}

func TestAbsenceEvidenceIndexPositivity(t *testing.T) {
	ix := NewAbsenceEvidenceIndex(akIndexRows())
	if len(ix.rows) != 4 {
		t.Fatalf("index rows = %d, čakám 4", len(ix.rows))
	}
	cases := []struct {
		name     string
		positive bool
	}{
		{"prometheus", true},
		{"loki", false},
		{"tempo_trace", false},
		{"orbit_executions", false},
	}
	for i, c := range cases {
		if ix.rows[i].positive != c.positive {
			t.Fatalf("row %d (%s) positive = %v, čakám %v", i, c.name, ix.rows[i].positive, c.positive)
		}
	}
	if ix.rows[2].tool != "tempo_trace" || ix.rows[2].query != "{}" {
		t.Fatalf("tool/query stopa sa nezachovala: %+v", ix.rows[2])
	}
}

func TestAbsenceEvidenceIndexFamilyActive(t *testing.T) {
	ix := NewAbsenceEvidenceIndex(akIndexRows())
	if !ix.FamilyActive(absenceFamilyProm) {
		t.Fatal("prom rodina má pozitívny riadok → FamilyActive musí byť true")
	}
	if ix.FamilyActive(absenceFamilyLoki) {
		t.Fatal("loki riadok je absence-like → FamilyActive musí byť false")
	}
	if ix.FamilyActive(absenceFamilyOrbit) {
		t.Fatal("orbit riadok je kanonická absence → FamilyActive musí byť false")
	}
}

func TestAbsenceEvidenceIndexAnchorActive(t *testing.T) {
	ix := NewAbsenceEvidenceIndex(akIndexRows())
	if ix.AnchorActive("") {
		t.Fatal("prázdna kotva nikdy nie je aktívna")
	}
	if !ix.AnchorActive("API-1") {
		t.Fatal("kotva v query pozitívneho riadku (case-insensitive) musí byť aktívna")
	}
	if !ix.AnchorActive("PROMETHEUS") {
		t.Fatal("kotva v tool mene pozitívneho riadku musí byť aktívna")
	}
	if ix.AnchorActive("litellm") {
		t.Fatal("kotva v nepozitívnom (absence) riadku nesmie byť aktívna")
	}
}

func TestAbsenceEvidenceIndexEmptyIndex(t *testing.T) {
	var ix AbsenceEvidenceIndex
	if ix.FamilyActive(absenceFamilyProm) || ix.AnchorActive("x") {
		t.Fatal("prázdny index nesmie hlásiť aktivitu")
	}
}

func TestBuildAbsenceContextWiring(t *testing.T) {
	ix := NewAbsenceEvidenceIndex(akIndexRows())

	ctx := BuildAbsenceContext(
		[]byte(`{"text":"0 series for up{pod=\"api-1\"}"}`),
		"prometheus", `up{pod="api-1"}`, "the metric appears for api-1", ix,
	)
	if ctx.Tool != "prometheus" || ctx.Query != `up{pod="api-1"}` {
		t.Fatalf("tool/query sa nezachovali: %+v", ctx)
	}
	if ctx.HypothesisKind != HypothesisExistence {
		t.Fatalf("HypothesisKind = %q, čakám %q", ctx.HypothesisKind, HypothesisExistence)
	}
	if !ctx.EntityExists {
		t.Fatal("podmet api-1 je pozorovaný pozitívnym dôkazom → EntityExists true")
	}
	if !ctx.DomainActive {
		t.Fatal("prom doména je aktívna → DomainActive true")
	}
	if !ctx.WindowCovers {
		t.Fatal("bez okna v query/texte → WindowCovers true")
	}

	// Neznámy nástroj bez akéhokoľvek pozitívneho dôkazu: kotva z textu,
	// žiadna entita/doména, neznámy typ tvrdenia.
	ctx = BuildAbsenceContext(
		[]byte(AbsencePromZeroSeriesPrefix+"metricY"),
		"zabbix", "custom query", "", AbsenceEvidenceIndex{},
	)
	if ctx.HypothesisKind != "" {
		t.Fatalf("HypothesisKind = %q, čakám \"\"", ctx.HypothesisKind)
	}
	if ctx.EntityExists || ctx.DomainActive {
		t.Fatalf("bez pozitívnych dôkazov nesmie byť entita/doména aktívna: %+v", ctx)
	}
	if !ctx.WindowCovers {
		t.Fatal("query bez time args → WindowCovers true")
	}
}

func TestAbsencePrimaryAnchor(t *testing.T) {
	cases := []struct {
		name  string
		tool  string
		query string
		text  string
		want  string
	}{
		{
			name:  "orbit JSON flow",
			tool:  "orbit_executions",
			query: `{"flow":"litellm","from":"1h"}`,
			want:  "litellm",
		},
		{
			name: "orbit fallback z textu",
			tool: "orbit_executions",
			text: AbsenceOrbitEmptyRunHistoryPrefix + "checkout",
			want: "checkout",
		},
		{
			name:  "prom prioritný label pod",
			tool:  "prometheus",
			query: `kube_pod_container_status_restarts_total{pod=~".*csi-snapshotter.*",container="csi"}`,
			want:  "csi-snapshotter",
		},
		{
			name:  "prom metric prefix fallback",
			tool:  "prometheus",
			query: `sum(rate(minio_s3_requests_errors_total[5m])) by (api)`,
			want:  "minio",
		},
		{
			name:  "loki literal filter",
			tool:  "loki",
			query: `{app="gitlab-gitlab-runner"} |= "regex-error-scanner"`,
			want:  "regex-error-scanner",
		},
		{
			name:  "loki ne-meno literál preskočený",
			tool:  "loki",
			query: `|= ".*"`,
			want:  "",
		},
		{
			name:  "tempo tag s hodnotou po =",
			tool:  "tempo_trace",
			query: `{"tag":"service.name=insight"}`,
			want:  "insight",
		},
		{
			name:  "tempo tag bez hodnoty",
			tool:  "tempo_trace",
			query: `{"tag":"insight"}`,
			want:  "insight",
		},
		{
			name: "tempo text fallback",
			tool: "tempo_search",
			text: "tag service.name has no values",
			want: "service.name",
		},
		{
			name: "tempo text bez tag prefixu → text anchor",
			tool: "tempo_search",
			text: AbsenceTempoZeroSpansPrefix + "checkout",
			want: "checkout",
		},
		{
			// review finding: kotva litellmu je PER-RESOURCE (rodinné
			// "litellm" by aktivovalo doménu zo zdravotného riadku) — bez
			// resource argumentu ostáva prázdny resource v kľúči domény.
			name: "litellm rodina bez resource",
			tool: "litellm_api",
			want: "litellm:",
		},
		{
			name:  "litellm per-resource kotva",
			tool:  "litellm_api",
			query: `{"limit":50,"resource":"logs"}`,
			want:  "litellm:logs",
		},
		{
			name: "loki bez literálu a bez labelov → prázdna kotva",
			tool: "loki",
			text: "neznamy text",
			want: "",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := absencePrimaryAnchor(c.tool, c.query, c.text); got != c.want {
				t.Fatalf("anchor = %q, čakám %q", got, c.want)
			}
		})
	}
}

func TestAbsenceTextPrefixValue(t *testing.T) {
	cases := []struct {
		text, prefix, want string
	}{
		{"0 series for metricY", AbsencePromZeroSeriesPrefix, "metricY"},
		{"0 series for .*foo.*", AbsencePromZeroSeriesPrefix, "foo"},
		{"0 series for   ", AbsencePromZeroSeriesPrefix, ""},
		{"0 entries for x", AbsencePromZeroSeriesPrefix, ""},
	}
	for _, c := range cases {
		if got := absenceTextPrefixValue(c.text, c.prefix); got != c.want {
			t.Fatalf("absenceTextPrefixValue(%q) = %q, čakám %q", c.text, got, c.want)
		}
	}
}

func TestAbsenceQueryJSONValue(t *testing.T) {
	cases := []struct {
		query, key, want string
	}{
		{`{"flow":"litellm"}`, "flow", "litellm"},
		{`{"flow":"a|b"}`, "flow", "a"},
		{`{"flow":""}`, "flow", ""},
		{"plain LogQL {app=\"x\"}", "flow", ""},
	}
	for _, c := range cases {
		if got := absenceQueryJSONValue(c.query, c.key); got != c.want {
			t.Fatalf("absenceQueryJSONValue(%q) = %q, čakám %q", c.query, got, c.want)
		}
	}
}

func TestAbsenceLabelValues(t *testing.T) {
	vals := absenceLabelValues(`{pod="a",container="b",pod="c",app=~".+"}`)
	if len(vals) != 2 {
		t.Fatalf("labelov = %d (%v), čakám 2 (prvý výskyt + žiadne divoké)", len(vals), vals)
	}
	if vals["pod"] != "a" {
		t.Fatalf("pod = %q, čakám prvý výskyt \"a\"", vals["pod"])
	}
	if vals["container"] != "b" {
		t.Fatalf("container = %q, čakám \"b\"", vals["container"])
	}
	if _, ok := vals["app"]; ok {
		t.Fatal("divoká hodnota app=~\".+\" sa nesmie dostať do mapy")
	}
}

func TestAbsenceMetricPrefix(t *testing.T) {
	cases := []struct{ query, want string }{
		{"", ""},
		{"_hidden", ""},
		{"foo", "foo"},
		{"sum(rate(foo_bar_total[5m])) by (baz)", "foo"},
		{"longname x_y", "longname"},
	}
	for _, c := range cases {
		if got := absenceMetricPrefix(c.query); got != c.want {
			t.Fatalf("absenceMetricPrefix(%q) = %q, čakám %q", c.query, got, c.want)
		}
	}
}

func TestAbsenceRegexLiteral(t *testing.T) {
	cases := []struct{ in, want string }{
		{"a|b", "a"},
		{".*csi-snapshotter.*", "csi-snapshotter"},
		{"^foo$", "foo"},
		{"  x  ", "x"},
	}
	for _, c := range cases {
		if got := absenceRegexLiteral(c.in); got != c.want {
			t.Fatalf("absenceRegexLiteral(%q) = %q, čakám %q", c.in, got, c.want)
		}
	}
}

func TestAbsenceWindowCovers(t *testing.T) {
	cases := []struct {
		name, query, text string
		want              bool
	}{
		{"echo okna v texte", "", "0 entries for {app=\"x\"} in the last 1h", true},
		{"explicitné time args query", `{"time_from":"2026-10-21T14:20:00Z"}`, "0 entries for {app=\"x\"}", false},
		{"bez okna", "", "", true},
		{"echo vyhráva nad args", `{"from":"x"}`, "0 series for up in from 2026-10-21T14:20:00Z", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := absenceWindowCovers(c.query, c.text); got != c.want {
				t.Fatalf("absenceWindowCovers = %v, čakám %v", got, c.want)
			}
		})
	}
}

func TestAbsenceToolFamilyMapping(t *testing.T) {
	cases := []struct{ tool, want string }{
		{"prom_query", absenceFamilyProm},
		{"loki_label_values", absenceFamilyLoki},
		{"tempo_search", absenceFamilyTempo},
		{"orbit_env_summary", absenceFamilyOrbit},
		{"litellm_api", absenceFamilyLiteLLM},
		{"zabbix", absenceFamilyOther},
		{"", absenceFamilyOther},
	}
	for _, c := range cases {
		if got := AbsenceToolFamily(c.tool); got != c.want {
			t.Fatalf("AbsenceToolFamily(%q) = %q, čakám %q", c.tool, got, c.want)
		}
	}
}

func TestAbsencePayloadTextShapes(t *testing.T) {
	cases := []struct {
		name     string
		raw      []byte
		wantText string
		wantOK   bool
	}{
		{"textová obálka", []byte(`{"text":"0 series for x"}`), "0 series for x", true},
		{"JSON string", []byte(`"0 entries for y"`), "0 entries for y", true},
		{"plain text", []byte("malformed {not json"), "malformed {not json", true},
		{"prázdne bajty", []byte("   "), "", false},
		{"null", []byte(`null`), "", false},
		{"pole", []byte(`[1]`), "", false},
		{"číslo", []byte(`5`), "", false},
		{"objekt bez text", []byte(`{"kind":"x"}`), "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			text, ok := AbsencePayloadText(c.raw)
			if text != c.wantText || ok != c.wantOK {
				t.Fatalf("AbsencePayloadText = (%q,%v), čakám (%q,%v)", text, ok, c.wantText, c.wantOK)
			}
		})
	}
}

func TestFullEnumerationFamilyBranches(t *testing.T) {
	cases := []struct {
		name string
		ctx  AbsenceContext
		want bool
	}{
		{"loki label enumeration", AbsenceContext{Tool: "loki_label_values", Query: `{}`}, true},
		{"orbit nie je enumerácia", AbsenceContext{Tool: "orbit_executions", Query: `{"flow":"x"}`}, false},
		{"iný nástroj nie je enumerácia", AbsenceContext{Tool: "zabbix", Query: "count by (x)"}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := isFullEnumeration(c.ctx); got != c.want {
				t.Fatalf("isFullEnumeration = %v, čakám %v", got, c.want)
			}
		})
	}
}

func TestToolNameLiteralSearchBranches(t *testing.T) {
	cases := []struct {
		name string
		ctx  AbsenceContext
		want bool
	}{
		{"kind nie je origin", AbsenceContext{Tool: "loki", Query: `{app="x"} |= "tool"`, HypothesisKind: HypothesisExistence}, false},
		{"rodina nie je loki", AbsenceContext{Tool: "prometheus", Query: `{app="x"} |= "tool"`, HypothesisKind: HypothesisOrigin}, false},
		{"bez loki literálu", AbsenceContext{Tool: "loki", Query: `{app="x"}`, HypothesisKind: HypothesisOrigin}, false},
		{"literál nie je meno", AbsenceContext{Tool: "loki", Query: `|= "error|reset"`, HypothesisKind: HypothesisOrigin}, false},
		{"meno-tvar literálu", AbsenceContext{Tool: "loki", Query: `|= "regex-error-scanner"`, HypothesisKind: HypothesisOrigin}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := isToolNameLiteralSearch(c.ctx); got != c.want {
				t.Fatalf("isToolNameLiteralSearch = %v, čakám %v", got, c.want)
			}
		})
	}
}

func TestClassifyAbsenceDomainInactiveAndUnknownKind(t *testing.T) {
	raw := []byte(`{"text":"0 series for up{pod=\"api-1\"}"}`)
	base := AbsenceContext{
		Tool:           "prometheus",
		Query:          `up{pod="api-1"}`,
		HypothesisKind: HypothesisExistence,
		EntityExists:   true,
		DomainActive:   false,
		WindowCovers:   true,
	}
	if kind, reason := ClassifyAbsence(raw, base); kind != AbsencePartial || reason != absenceReasonDomainInactive {
		t.Fatalf("domain inactive = (%s,%s), čakám (%s,%s)", kind, reason, AbsencePartial, absenceReasonDomainInactive)
	}

	cfg := base
	cfg.DomainActive = true
	cfg.HypothesisKind = HypothesisConfig
	if kind, reason := ClassifyAbsence(raw, cfg); kind != AbsencePartial || reason != absenceReasonNoSignal {
		t.Fatalf("config kind = (%s,%s), čakám (%s,%s)", kind, reason, AbsencePartial, absenceReasonNoSignal)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
