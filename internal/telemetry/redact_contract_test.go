package telemetry

// Redakcia dotazov (§2.8: db.query.summary, nie raw SQL/LogQL
// F-702 redakcia Q-311/C-9). Kontraktová guarancia: na span sa nikdy
// nedostane raw dotaz — test to skúša priamo na citlivých hodnotách.

import (
	"strings"
	"testing"
)

func TestQuerySummaryRedactsValues(t *testing.T) {
	cases := []struct {
		name       string
		in         string
		leaks      []string // tieto reťazce NESMÚ byť vo výstupe
		wantPieces []string // tieto MUSIA zostať (štruktúra)
	}{
		{
			name:       "logql s label hodnotami a retazcovym filtrom",
			in:         `{app="checkout",env="prod"} |= "tok-9f2c-very-secret" | json`,
			leaks:      []string{"checkout", "prod", "tok-9f2c-very-secret"},
			wantPieces: []string{"app=", "env=", "|=", "json"},
		},
		{
			name:       "sql s PII",
			in:         `SELECT * FROM users WHERE email='pacient@clinic.cz' AND ssn=42`,
			leaks:      []string{"pacient@clinic.cz", "42"},
			wantPieces: []string{"SELECT", "FROM users", "WHERE email=?", "AND ssn=?"},
		},
		{
			name:       "promql s instance/label hodnotami",
			in:         `up{instance="198.51.100.195:5004",job="vllm"} offset 24h`,
			leaks:      []string{"198.51.100.195", "5004", "vllm", "24h"},
			wantPieces: []string{"up{instance=", "job="},
		},
		{
			name:       "komentáre sú preč",
			in:         "SELECT 1 -- token=heslo123\n/* secret block */",
			leaks:      []string{"heslo123", "secret block"},
			wantPieces: []string{"SELECT"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := QuerySummary(tc.in)
			for _, leak := range tc.leaks {
				if strings.Contains(got, leak) {
					t.Errorf("súhrn %q odhalil citlivú hodnotu %q", got, leak)
				}
			}
			for _, piece := range tc.wantPieces {
				if !strings.Contains(got, piece) {
					t.Errorf("súhrn %q stratil štruktúru %q", got, piece)
				}
			}
		})
	}
}

func TestQuerySummaryLengthBound(t *testing.T) {
	long := `{app="a"} |~ "` + strings.Repeat("x", 4000) + `" | json`
	got := QuerySummary(long)
	if len(got) > MaxQuerySummaryLen+len("...") {
		t.Fatalf("dĺžka %d > strop %d", len(got), MaxQuerySummaryLen)
	}
	if strings.Contains(got, strings.Repeat("x", 20)) {
		t.Errorf("dlhý retazec netiekol do súhrnu: %q", got)
	}
}

// Normalizácia je idempotentná — dvojitá aplikácia nesmie nič pridať/odobrať.
// (Inak by redakcia bola závislá na počte volaní, čo je škodlivé pri
// opätovnom zapísaní atribútu.)
func TestQuerySummaryIdempotent(t *testing.T) {
	for _, in := range []string{
		`{app="x"} |= "y"`,
		`SELECT a FROM b WHERE id=7`,
		`rate(http_requests_total{status="500"}[5m])`,
	} {
		once := QuerySummary(in)
		if twice := QuerySummary(once); twice != once {
			t.Errorf("nie je idempotentné: %q → %q → %q", in, once, twice)
		}
	}
}

// Koniec koncov: na span putuje iba db.query.summary, nikdy raw dotaz.
func TestSetDBQueryWritesOnlySummaryAttr(t *testing.T) {
	cap := &captureExporter{}
	tel, err := Init(t.Context(), testConfig(),
		WithSpanProcessor(newSimpleProcessor(cap)),
		WithoutGlobalRegistration(),
	)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	const secret = "heslo-nikdy-nezapisovat"
	ctx, span := tel.Start(t.Context(), SpanToolLokiQuery)
	SetDBQuery(span, `{app="checkout"} |= "`+secret+`" | json`)
	span.End()
	_ = ctx

	ro := cap.last()
	if ro == nil {
		t.Fatal("žiadny span")
	}
	attrs := attrMap(ro.Attributes())
	sum, ok := attrs[string(AttrDBQuerySummary)]
	if !ok {
		t.Fatalf("atribút %s chýba, mame %v", AttrDBQuerySummary, attrs)
	}
	if strings.Contains(sum, secret) || strings.Contains(sum, "checkout") {
		t.Errorf("db.query.summary obsahuje raw hodnoty: %q", sum)
	}
	for _, a := range ro.Attributes() {
		if strings.Contains(a.Value.String(), secret) {
			t.Errorf("span ma atribút %s s raw dotazom: %q", a.Key, a.Value.String())
		}
	}
	if ro.Name() != SpanToolLokiQuery {
		t.Errorf("meno spanu = %q", ro.Name())
	}
}

// Poistka: raw dotaz nesmie uniesť ani cez iný atribút spanu.
func TestQuerySummaryDoesNotRevealByEncoding(t *testing.T) {
	in := `{app="heslo"} |~ "a-b-c-d"`
	got := QuerySummary(in)
	for _, piece := range []string{"heslo", "a-b-c-d"} {
		if strings.Contains(strings.ToLower(got), piece) {
			t.Errorf("súhrn %q odhalil %q", got, piece)
		}
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
