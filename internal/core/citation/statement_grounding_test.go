package citation_test

// D13 (review finding phase-1) — unit testy statement groundingu
// groundovaný reálny statement (814e83c8), štyri TP tvary (vymyslené číslo,
// entita, IP, port/count), edge prípady (prázdny statement, prázdne
// evidence_ids, orezaná báza) a flip semantika (IBA PROVEN → UNRESOLVED).

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/citation"
)

// S1192 — literály opakované naprieč testom (Sonar prah 3×, dĺžka > 5).
const (
	groundStatementErrFmt = "GroundStatement: %v"
	groundedMismatchFmt   = "Grounded=%v (ungrounded=%v), čakám %v"
	missingEvidenceID     = "ev-404"
	minioAppSelector      = `{app="minio"}`
)

// groundingStore — in-memory citation.EvidenceStore pre fixture testy; Material
// sa stavia produkčnou cestou (BuildMaterial, default head strop).
type groundingStore map[string]citation.Material

func (s groundingStore) Get(_ context.Context, evidenceID string) (citation.Material, bool, error) {
	mat, ok := s[evidenceID]
	return mat, ok, nil
}

// GetGroundingRaw — review finding: fake nemá druhú vrstvu — plné uložené
// raw = Material.Raw (storageTruncated=false). Existujúce fixtures tak
// ostávajú bez orezania; fail-closed scenáre používajú groundingRawStore.
func (s groundingStore) GetGroundingRaw(_ context.Context, evidenceID string) ([]byte, bool, bool, error) {
	mat, ok := s[evidenceID]
	if !ok {
		return nil, false, false, nil
	}
	return mat.Raw, false, true, nil
}

// groundingRawStore — review finding: store s EXPLICITNÝM rozdielom medzi
// view (Get) a plným uloženým raw (GetGroundingRaw). views nesú
// Material.Truncated=true pre orezané bázy; full nesie plné raw (alebo DS-08
// obálku so storageTruncated=true). rawErr simuluje zlyhanie raw cesty.
type groundingRawStore struct {
	views            map[string]citation.Material
	full             map[string][]byte
	storageTruncated map[string]bool
	rawErr           error
}

func (s groundingRawStore) Get(_ context.Context, evidenceID string) (citation.Material, bool, error) {
	mat, ok := s.views[evidenceID]
	return mat, ok, nil
}

func (s groundingRawStore) GetGroundingRaw(_ context.Context, evidenceID string) ([]byte, bool, bool, error) {
	if s.rawErr != nil {
		return nil, false, false, s.rawErr
	}
	raw, ok := s.full[evidenceID]
	if !ok {
		return nil, false, false, nil
	}
	return raw, s.storageTruncated[evidenceID], true, nil
}

// groundingErrStore — store, ktorý vždy zlyhá (grounding sa nesmie aplikovať).
type groundingErrStore struct{}

func (groundingErrStore) Get(context.Context, string) (citation.Material, bool, error) {
	return citation.Material{}, false, errors.New("db down")
}

func (groundingErrStore) GetGroundingRaw(context.Context, string) ([]byte, bool, bool, error) {
	return nil, false, false, errors.New("db down")
}

// groundingFixture — jeden dôkaz v produkčnej material geometrii.
func groundingFixture(raw, tool, query string) citation.Material {
	return citation.BuildMaterial(raw, tool, query, 0)
}

// real814e83c8Evidence — text dvoch reálnych 814e83c8 dôkazov (MinIO
// GetObjectHandler reset/broken pipe + cluster seed anchory), skrátený na
// riadky nesúce čísla/entity zo statementu. Korpus je read-only vstup —
// fixture je venovaná kópia hodnôt, nie čítanie súboru v unit teste.
const real814e83c8Evidence = `2026-10-21T12:55:19.591330892Z | msg="time=\"2026-10-21T12:55:18Z\" level=error msg=\"Unable to write to client.\" cause=\"write tcp 203.0.113.183:9000->203.0.113.139:37120: write: connection reset by peer\" source=\"[object-handlers.go:187]\" stack=\"/q/.q/sources/gopath/src/github.com/minio/minio/cmd/fs-v1.go:450\""
cluster context: problem_instance anchors=[{"Type": "ip", "Value": "203.0.113.139:37120"}, {"Type": "ip", "Value": "203.0.113.183:9000"}] severity_median=high`

// real814e83c8Statement — skrátený statement zo 814e83c8 (reálne čísla: IP,
// porty 9000/37120, MinIO ako svc entita).
const real814e83c8Statement = `The problem cluster is a chronic, benign client-side disconnect pattern on the MinIO object-storage server at 203.0.113.183:9000. ` +
	`MinIO's GetObjectHandler repeatedly logs 'Unable to write to client' with cause 'write tcp 203.0.113.183:9000-><client>: write: connection reset by peer' / 'broken pipe' as clients abort downloads. ` +
	`The anchor 203.0.113.139:37120 is just one of many client endpoints; there is no server-side fault and no evidence of a service outage.`

// TestGroundStatementGroundedRealCase — reálny 814e83c8 statement nad jeho
// dôkazmi = grounded (žiadny flag); kontrola musí mať čo overovať.
func TestGroundStatementGroundedRealCase(t *testing.T) {
	store := groundingStore{"ev-1": groundingFixture(real814e83c8Evidence, "loki_query", `{app=~".+"} |= "203.0.113.183:9000"`)}
	g, err := citation.GroundStatement(context.Background(), real814e83c8Statement, []string{"ev-1"}, store)
	if err != nil {
		t.Fatalf(groundStatementErrFmt, err)
	}
	if !g.Evaluated {
		t.Fatal("Evaluated=false, čakám true (statement má čísla aj entity)")
	}
	if !g.Grounded() {
		t.Fatalf("Ungrounded=%v, čakám prázdne (dôkazy nesú IP:port aj MinIO)", g.Ungrounded)
	}
	if _, flipped := citation.ApplyStatementGrounding(agentloop.FinalReport{
		RootCause: agentloop.RootCause{Status: agentloop.StatusProven, Statement: real814e83c8Statement},
	}, g); flipped {
		t.Fatal("grounded statement sa flipol — čakám no-op")
	}
}

// TestGroundStatementFabrications — TP meranie: štyri tvary vymysleného
// obsahu musia byť flagnuté (≥3/4 TP gate; tu 4/4).
func TestGroundStatementFabrications(t *testing.T) {
	store := groundingStore{"ev-1": groundingFixture(real814e83c8Evidence, "loki_query", `{app=~".+"} |= "203.0.113.183:9000"`)}
	cases := []struct {
		name      string
		statement string
		wantToken string
	}{
		{
			name:      "fabricated number",
			statement: "MinIO GetObjectHandler failed 93.7% of reads at 203.0.113.183:9000.",
			wantToken: "93.7%",
		},
		{
			name:      "fabricated entity",
			statement: "The MinIO server at 203.0.113.183:9000 is saturated by the opensearch bulk ingest.",
			wantToken: "svc:opensearch",
		},
		{
			name:      "fabricated ip",
			statement: "The MinIO server at 203.0.113.183:9000 aborts reads from 10.99.99.99.",
			wantToken: "ip:10.99.99.99",
		},
		{
			name:      "fabricated port",
			statement: "The MinIO server endpoint 203.0.113.183:37121 is resetting connections.",
			wantToken: "ip:203.0.113.183:37121",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g, err := citation.GroundStatement(context.Background(), tc.statement, []string{"ev-1"}, store)
			if err != nil {
				t.Fatalf(groundStatementErrFmt, err)
			}
			if g.Grounded() {
				t.Fatalf("Ungrounded prázdne, čakám flag %q", tc.wantToken)
			}
			if !strings.Contains(g.Detail(), tc.wantToken) {
				t.Fatalf("Detail=%q, čakám token %q", g.Detail(), tc.wantToken)
			}
		})
	}
}

// TestGroundStatementEdges — edge prípady: prázdny statement, prázdne
// evidence_ids (nie je proti čomu groundovať), token-less statement (vacuus
// PASS), chýbajúce evidence_id, orezaná báza (fail-open) a store chyba.
func TestGroundStatementEdges(t *testing.T) {
	ctx := context.Background()
	store := groundingStore{"ev-1": groundingFixture(real814e83c8Evidence, "loki_query", `{app=~".+"}`)}
	truncated := groundingFixture(real814e83c8Evidence, "loki_query", `{app=~".+"}`)
	truncated.Truncated = true
	cases := []struct {
		name          string
		statement     string
		ids           []string
		store         citation.EvidenceStore
		wantEvaluated bool
		wantGrounded  bool
		wantTruncated bool
		wantTruncPath int
	}{
		{"empty statement", "   ", []string{"ev-1"}, store, false, true, false, 0},
		{"no tokens vacuus pass", "The connection was reset by the client.", []string{"ev-1"}, store, false, true, false, 0},
		{"empty evidence ids", "MinIO reset 37120 connections to 203.0.113.183:9000.", nil, store, true, false, false, 0},
		{"missing evidence id", "MinIO reset 37120 connections.", []string{missingEvidenceID}, store, true, false, false, 0},
		// review finding: pôvodne "truncated basis fails open" — orezaná báza
		// sa už nepreskakuje; plné raw (tu zhodné s view, fake bez druhej vrstvy)
		// token neobsahuje → statement je NEPODLOŽENÝ (fail-closed).
		{"truncated basis fails closed", "MinIO failed 93.7% of reads.", []string{"ev-1"}, groundingStore{"ev-1": truncated}, true, false, true, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g, err := citation.GroundStatement(ctx, tc.statement, tc.ids, tc.store)
			if err != nil {
				t.Fatalf(groundStatementErrFmt, err)
			}
			if g.Evaluated != tc.wantEvaluated || g.Grounded() != tc.wantGrounded || g.BasisTruncated != tc.wantTruncated {
				t.Fatalf("g=%+v, čakám evaluated=%v grounded=%v basisTruncated=%v", g, tc.wantEvaluated, tc.wantGrounded, tc.wantTruncated)
			}
			if g.TruncatedBasisStatements != tc.wantTruncPath {
				t.Fatalf("TruncatedBasisStatements=%d, čakám %d", g.TruncatedBasisStatements, tc.wantTruncPath)
			}
		})
	}
	t.Run("store error propagates", func(t *testing.T) {
		if _, err := citation.GroundStatement(ctx, "MinIO failed 93.7% of reads.", []string{"ev-1"}, groundingErrStore{}); err == nil {
			t.Fatal("err=nil, čakám store chybu (grounding sa nesmie aplikovať naslepo)")
		}
	})
	t.Run("raw fetch error propagates", func(t *testing.T) {
		rawErrStore := groundingRawStore{
			views:  map[string]citation.Material{"ev-1": truncated},
			rawErr: errors.New("raw db down"),
		}
		if _, err := citation.GroundStatement(ctx, "MinIO failed 93.7% of reads.", []string{"ev-1"}, rawErrStore); err == nil {
			t.Fatal("err=nil, čakám chybu GetGroundingRaw (grounding sa nesmie aplikovať naslepo)")
		}
	})
}

// review finding fixtures — view (to, čo Get vráti) vs plné uložené raw.
// Fixture je venovaná kópia hodnôt, nie čítanie súboru v unit teste; čísla
// zámerne mimo view (46081622016, IP:port) a mimo plného raw (93.7%, 9999).
const (
	er36ViewRaw     = "2026-10-21T12:55:19Z | MinIO reset 6712 connections"
	er36FullRaw     = er36ViewRaw + "\n2026-10-21T12:55:20Z | write tcp 203.0.113.180:46268: buffered 46081622016 bytes"
	er36EnvelopeRaw = `{"_truncated":true,"original_bytes":104857600,"payload_head":"2026-10-21T12:55:19Z | MinIO reset 6712 connections"}`
)

// er36TruncatedView — view-orezaná báza (Get) pre dané plné raw.
func er36TruncatedView(view string) citation.Material {
	return citation.Material{Raw: []byte(view), SourceQuery: minioAppSelector, SourceTool: "loki_query", Truncated: true}
}

// er36RawStore — jeden dôkaz: orezaný view + plné uložené raw (resp. obálka).
func er36RawStore(full string, storageTruncated bool) groundingRawStore {
	return groundingRawStore{
		views:            map[string]citation.Material{"ev-1": er36TruncatedView(er36ViewRaw)},
		full:             map[string][]byte{"ev-1": []byte(full)},
		storageTruncated: map[string]bool{"ev-1": storageTruncated},
	}
}

// TestGroundStatementTruncatedBasisFailClosed — review finding: orezaná
// báza už NIE je fail-open. Plné uložené raw sa dotiahne portom a grounding
// rozhoduje nad ním: token mimo view ale v plnom raw = podložený (recovery,
// žiadny FP), token mimo plného raw = NEPODLOŽENÝ (3522efb1 typ, AK-1).
// DS-08 obálka (originál nezvratne preč): token v obálke = podložený, absencia
// = unverified (žiadny flip). TruncatedBasisStatements = 1 pre každý
// statement, ktorý vošiel do truncation cesty (volajúci sčíta pre metriku).
func TestGroundStatementTruncatedBasisFailClosed(t *testing.T) {
	mixedStore := groundingRawStore{
		views: map[string]citation.Material{
			"ev-1": {Raw: []byte(er36ViewRaw), SourceQuery: minioAppSelector, SourceTool: "loki_query"},
			"ev-2": er36TruncatedView(er36ViewRaw),
		},
		full:             map[string][]byte{"ev-2": []byte(er36EnvelopeRaw)},
		storageTruncated: map[string]bool{"ev-2": true},
	}
	cases := []struct {
		name          string
		statement     string
		ids           []string
		store         citation.EvidenceStore
		wantGrounded  bool
		wantToken     string
		wantUnverif   []string
		wantTruncPath int
		wantMissing   []string
	}{
		{
			name:          "number outside view but in full raw recovers",
			statement:     "MinIO buffered 46081622016 bytes on 203.0.113.180:46268.",
			ids:           []string{"ev-1"},
			store:         er36RawStore(er36FullRaw, false),
			wantGrounded:  true,
			wantTruncPath: 1,
		},
		{
			name:          "fabricated number absent from full raw fails closed",
			statement:     "MinIO failed 93.7% of reads.",
			ids:           []string{"ev-1"},
			store:         er36RawStore(er36FullRaw, false),
			wantGrounded:  false,
			wantToken:     "93.7%",
			wantTruncPath: 1,
		},
		{
			name:          "number absent from full raw is not excused by truncation",
			statement:     "MinIO reset 9999 connections.",
			ids:           []string{"ev-1"},
			store:         er36RawStore(er36FullRaw, false),
			wantGrounded:  false,
			wantToken:     "9999",
			wantTruncPath: 1,
		},
		{
			name:          "envelope absent token is unverified not ungrounded",
			statement:     "MinIO failed 93.7% of reads.",
			ids:           []string{"ev-1"},
			store:         er36RawStore(er36EnvelopeRaw, true),
			wantGrounded:  true,
			wantUnverif:   []string{"93.7%"},
			wantTruncPath: 1,
		},
		{
			name:          "envelope token in stored head is grounded",
			statement:     "MinIO reset 6712 connections.",
			ids:           []string{"ev-1"},
			store:         er36RawStore(er36EnvelopeRaw, true),
			wantGrounded:  true,
			wantTruncPath: 1,
		},
		{
			name:          "mixed complete and envelope base yields unverified",
			statement:     "MinIO reset 6712 connections with 9999 failures.",
			ids:           []string{"ev-1", "ev-2"},
			store:         mixedStore,
			wantGrounded:  true,
			wantUnverif:   []string{"9999"},
			wantTruncPath: 1,
		},
		{
			name:          "raw fetch not found mirrors rule A",
			statement:     "MinIO reset 6712 connections.",
			ids:           []string{"ev-1"},
			store:         groundingRawStore{views: map[string]citation.Material{"ev-1": er36TruncatedView(er36ViewRaw)}},
			wantGrounded:  false,
			wantToken:     "6712",
			wantTruncPath: 1,
			wantMissing:   []string{"ev-1"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g, err := citation.GroundStatement(context.Background(), tc.statement, tc.ids, tc.store)
			if err != nil {
				t.Fatalf(groundStatementErrFmt, err)
			}
			if g.Grounded() != tc.wantGrounded {
				t.Fatalf(groundedMismatchFmt, g.Grounded(), g.Ungrounded, tc.wantGrounded)
			}
			if tc.wantToken != "" && !strings.Contains(g.Detail(), tc.wantToken) {
				t.Fatalf("Detail=%q, čakám nepodložený token %q", g.Detail(), tc.wantToken)
			}
			if tc.wantToken == "" && len(g.Ungrounded) != 0 {
				t.Fatalf("Ungrounded=%v, čakám prázdne", g.Ungrounded)
			}
			if strings.Join(g.Unverified, ",") != strings.Join(tc.wantUnverif, ",") {
				t.Fatalf("Unverified=%v, čakám %v", g.Unverified, tc.wantUnverif)
			}
			if g.TruncatedBasisStatements != tc.wantTruncPath {
				t.Fatalf("TruncatedBasisStatements=%d, čakám %d", g.TruncatedBasisStatements, tc.wantTruncPath)
			}
			if !g.BasisTruncated {
				t.Fatal("BasisTruncated=false, čakám true (statement mal orezanú bázu)")
			}
			if strings.Join(g.MissingBasis, ",") != strings.Join(tc.wantMissing, ",") {
				t.Fatalf("MissingBasis=%v, čakám %v", g.MissingBasis, tc.wantMissing)
			}
			// Unverified NIKDY neflipuje; ungrounded flipuje (enforce).
			rep := agentloop.FinalReport{RootCause: agentloop.RootCause{Status: agentloop.StatusProven, Statement: tc.statement}}
			_, flipped := citation.ApplyStatementGrounding(rep, g)
			if flipped != !tc.wantGrounded {
				t.Fatalf("flipped=%v, čakám %v (grounded=%v)", flipped, !tc.wantGrounded, tc.wantGrounded)
			}
		})
	}
}

// TestGroundStatementNumericConventions — k/M/B suffix, percento a timestamp
// sa porovnávajú podľa existujúcich konvencií normalize.go (suffix sa
// neporovnáva, číslice áno; % ostáva súčasťou tokenu; fraction-prefix časov).
func TestGroundStatementNumericConventions(t *testing.T) {
	ctx := context.Background()
	store := groundingStore{"ev-1": groundingFixture(
		"rate 10k req/s, cpu 93%, reset at 2026-10-21T12:55:19.591330892Z", "prom_query", "rate(http_requests_total)", //nolint:lll // fixture text
	)}
	cases := []struct {
		name      string
		statement string
		grounded  bool
	}{
		{"k suffix same digits", "Throughput reached 10k req/s.", true},
		{"percent same", "CPU was 93% during the reset.", true},
		{"timestamp reduced precision", "The reset happened at 2026-10-21T12:55:19Z.", true},
		{"k suffix different digits", "Throughput reached 20k req/s.", false},
		{"percent different", "CPU was 94% during the reset.", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g, err := citation.GroundStatement(ctx, tc.statement, []string{"ev-1"}, store)
			if err != nil {
				t.Fatalf(groundStatementErrFmt, err)
			}
			if g.Grounded() != tc.grounded {
				t.Fatalf(groundedMismatchFmt, g.Grounded(), g.Ungrounded, tc.grounded)
			}
		})
	}
}

// TestApplyStatementGroundingStatusMatrix — flip semantika: IBA PROVEN →
// UNRESOLVED + elimination_reason; UNRESOLVED/ELIMINATED_ALL/prázdny status
// ostávajú nedotknuté (vrátane grounded PROVEN).
func TestApplyStatementGroundingStatusMatrix(t *testing.T) {
	ungrounded := citation.Grounding{Evaluated: true, Ungrounded: []string{"93.7%"}}
	grounded := citation.Grounding{Evaluated: true}
	// review finding: unverified (DS-08 obálka, absencia tokenu) — signál
	// je v Grounding, report sa NEMENÍ (žiadny flip); flag nastaví S2 adaptér.
	unverified := citation.Grounding{Evaluated: true, Unverified: []string{"93.7%"}, BasisTruncated: true, TruncatedBasisStatements: 1}
	cases := []struct {
		name   string
		status string
		g      citation.Grounding
		want   string
		flip   bool
	}{
		{"proven ungrounded flips", agentloop.StatusProven, ungrounded, agentloop.StatusUnresolved, true},
		{"proven grounded stays", agentloop.StatusProven, grounded, agentloop.StatusProven, false},
		{"proven unverified stays", agentloop.StatusProven, unverified, agentloop.StatusProven, false},
		{"unresolved untouched", agentloop.StatusUnresolved, ungrounded, agentloop.StatusUnresolved, false},
		{"unresolved unverified untouched", agentloop.StatusUnresolved, unverified, agentloop.StatusUnresolved, false},
		{"eliminated_all untouched", agentloop.StatusEliminatedAll, ungrounded, agentloop.StatusEliminatedAll, false},
		{"eliminated_all unverified untouched", agentloop.StatusEliminatedAll, unverified, agentloop.StatusEliminatedAll, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rep := agentloop.FinalReport{RootCause: agentloop.RootCause{Status: tc.status, Statement: "x", EvidenceIDs: []string{"ev-1"}}}
			out, flipped := citation.ApplyStatementGrounding(rep, tc.g)
			assertGroundingFlip(t, flipped, tc.flip, out, tc.want)
			if len(tc.g.Unverified) > 0 && len(out.RootCause.EvidenceIDs) != 1 {
				t.Fatalf("evidence_ids=%v, čakám zachované pri unverified", out.RootCause.EvidenceIDs)
			}
		})
	}
	// Signál ostáva EXPONOVANÝ v Grounding (core ho nekonzumuje do reportu).
	if len(unverified.Unverified) != 1 || unverified.TruncatedBasisStatements != 1 {
		t.Fatalf("unverified signal sa stratil: %+v", unverified)
	}
}

// TestApplyStatementGroundingAppliesConfidencePenalty — review finding
// AK-4): D13 flip je PROVEN → UNRESOLVED downgrade, takže musí znížiť
// modelom pridelenú confidence a zapísať dôvod (predtým cesta obišla
// applyConfidencePenalty — rozpor s review finding AK-6). Bez flippu sa nepenalizuje.
func TestApplyStatementGroundingAppliesConfidencePenalty(t *testing.T) {
	const penaltyReason = "downgrade: D13 statement not grounded"
	ungrounded := citation.Grounding{Evaluated: true, Ungrounded: []string{"93.7%"}}
	grounded := citation.Grounding{Evaluated: true}

	t.Run("ungrounded PROVEN → penalizácia + dôvod", func(t *testing.T) {
		rep := agentloop.FinalReport{RootCause: agentloop.RootCause{
			Status: agentloop.StatusProven, Statement: "x", EvidenceIDs: []string{"ev-1"}, Confidence: 0.9,
		}}
		out, flipped := citation.ApplyStatementGrounding(rep, ungrounded)
		if !flipped {
			t.Fatal("flipped=false, čakám true")
		}
		if out.RootCause.Status != agentloop.StatusUnresolved {
			t.Fatalf("status=%q, čakám %q", out.RootCause.Status, agentloop.StatusUnresolved)
		}
		if !out.ConfidenceAdjusted {
			t.Fatal("confidence_adjusted=false, čakám true (downgrade penalizuje)")
		}
		if want := 0.9 * 0.85; math.Abs(out.RootCause.Confidence-want) > 1e-9 {
			t.Fatalf("confidence=%v, čakám %v", out.RootCause.Confidence, want)
		}
		if !strings.Contains(out.ConfidenceReason, penaltyReason) {
			t.Fatalf("confidence_reason=%q neobsahuje %q", out.ConfidenceReason, penaltyReason)
		}
	})

	t.Run("grounded PROVEN → bez penalizácie", func(t *testing.T) {
		rep := agentloop.FinalReport{RootCause: agentloop.RootCause{
			Status: agentloop.StatusProven, Statement: "x", EvidenceIDs: []string{"ev-1"}, Confidence: 0.9,
		}}
		out, flipped := citation.ApplyStatementGrounding(rep, grounded)
		if flipped {
			t.Fatal("flipped=true, čakám false")
		}
		if out.ConfidenceAdjusted || out.RootCause.Confidence != 0.9 || out.ConfidenceReason != "" {
			t.Fatalf("grounded penalizoval: adjusted=%v confidence=%v reason=%q",
				out.ConfidenceAdjusted, out.RootCause.Confidence, out.ConfidenceReason)
		}
	})
}

// assertGroundingFlip — tvrdenia jedného riadku status matrice: flipped/status
// pár, elimination_reason podľa flippu a zachované evidence_ids.
func assertGroundingFlip(t *testing.T, flipped, wantFlip bool, out agentloop.FinalReport, wantStatus string) {
	t.Helper()
	if flipped != wantFlip || out.RootCause.Status != wantStatus {
		t.Fatalf("flipped=%v status=%q, čakám flipped=%v status=%q", flipped, out.RootCause.Status, wantFlip, wantStatus)
	}
	if wantFlip && out.RootCause.EliminationReason != citation.ReasonStatementNotGrounded {
		t.Fatalf("EliminationReason=%q, čakám %q", out.RootCause.EliminationReason, citation.ReasonStatementNotGrounded)
	}
	if !wantFlip && out.RootCause.EliminationReason != "" {
		t.Fatalf("EliminationReason=%q, čakám prázdny", out.RootCause.EliminationReason)
	}
	if len(out.RootCause.EvidenceIDs) != 1 {
		t.Fatalf("evidence_ids=%v, čakám zachované (grounding ich nečistí)", out.RootCause.EvidenceIDs)
	}
}

// calibrationCases — S1b: tabuľka (statement → grounded?) proti jednému store;
// každá sada obsahuje OBE strany pravidla (podložený príklad AJ
// fabrikácii-blízky analóg, ktorý musí ostať flagnutý).
type calibrationCases struct {
	name  string
	store groundingStore
	cases []struct {
		statement string
		grounded  bool
		token     string // očakávaný flag pri grounded=false
	}
}

// run — spoločný runner kalibračných sád.
func (cc calibrationCases) run(t *testing.T) {
	t.Helper()
	for _, tc := range cc.cases {
		t.Run(cc.name+"/"+tc.statement, func(t *testing.T) {
			g, err := citation.GroundStatement(context.Background(), tc.statement, []string{"ev-1"}, cc.store)
			if err != nil {
				t.Fatalf(groundStatementErrFmt, err)
			}
			if g.Grounded() != tc.grounded {
				t.Fatalf(groundedMismatchFmt, g.Grounded(), g.Ungrounded, tc.grounded)
			}
			if !tc.grounded && tc.token != "" && !strings.Contains(g.Detail(), tc.token) {
				t.Fatalf("Detail=%q, čakám token %q", g.Detail(), tc.token)
			}
		})
	}
}

// TestGroundStatementCalibrationA — A pravidlo: chýbajúce basis evidence_id sa
// preskočí (fail-open, MissingBasis) a statement sa kvôli nemu NEflaguje; ale
// fail-open NIE je slepý: skutočne chýbajúci token sa flaguje ďalej a pri
// žiadnej použiteľnej báze sa flaguje všetko.
// calibrationACase — jeden riadok A pravidla (missing basis id fail-open).
type calibrationACase struct {
	name         string
	statement    string
	ids          []string
	wantGrounded bool
	wantToken    string
	wantMissing  []string
}

func TestGroundStatementCalibrationA(t *testing.T) {
	ctx := context.Background()
	store := groundingStore{"ev-1": groundingFixture(
		"2026-10-21T12:55:19Z | MinIO reset 6712 connections to 203.0.113.183:9000", "loki_query", minioAppSelector, //nolint:lll // fixture text
	)}
	cases := []calibrationACase{
		{"missing basis id skips contribution", "MinIO reset 6712 connections.", []string{"ev-1", missingEvidenceID}, true, "", []string{missingEvidenceID}},
		{"missing basis id does not excuse fabrication", "MinIO reset 9999 connections.", []string{"ev-1", missingEvidenceID}, false, "9999", nil},
		{"no usable basis flags everything", "MinIO reset 6712 connections.", []string{missingEvidenceID}, false, "", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g, err := citation.GroundStatement(ctx, tc.statement, tc.ids, store)
			if err != nil {
				t.Fatalf(groundStatementErrFmt, err)
			}
			assertCalibrationACase(t, g, tc)
		})
	}
}

// assertCalibrationACase — tvrdenia jedného riadku A pravidla.
func assertCalibrationACase(t *testing.T, g citation.Grounding, tc calibrationACase) {
	t.Helper()
	if g.Grounded() != tc.wantGrounded {
		t.Fatalf(groundedMismatchFmt, g.Grounded(), g.Ungrounded, tc.wantGrounded)
	}
	if tc.wantToken != "" && !strings.Contains(g.Detail(), tc.wantToken) {
		t.Fatalf("Detail=%q, čakám token %q (fail-open len pre chýbajúcu bázu)", g.Detail(), tc.wantToken)
	}
	if len(tc.wantMissing) > 0 && (len(g.MissingBasis) != len(tc.wantMissing) || g.MissingBasis[0] != tc.wantMissing[0]) {
		t.Fatalf("MissingBasis=%v, čakám %v", g.MissingBasis, tc.wantMissing)
	}
}

// TestGroundStatementCalibrationB — B pravidlo: doménový suffix na hranici
// bodky podloží statement kotvu (`a.b.c` podloží `b.c`), ale NIE cudziu doménu
// ani čiastočný label; holé kotvy bez bodky ostávajú exact-only.
func TestGroundStatementCalibrationB(t *testing.T) {
	calibrationCases{
		name: "B domain suffix",
		store: groundingStore{"ev-1": groundingFixture(
			"2026-10-21T12:55:19Z | resolver insight.hq.example.com -> 198.51.100.108 | svc=minio", "loki_query", minioAppSelector, //nolint:lll // fixture text
		)},
		cases: []struct {
			statement string
			grounded  bool
			token     string
		}{
			{"The record insight.hq.example.com resolves.", true, ""},
			{"The parent zone hq.example.com exists.", true, ""},
			{"The apex example.com exists.", true, ""},
			{"The host evil.example.com resolves.", false, "host:evil.example.com"},
			{"The host sight.example.com resolves.", false, "host:sight.example.com"},
			{"The svc minio serves it.", true, ""},
			{"The svc opensearch serves it.", false, "svc:opensearch"},
		},
	}.run(t)
}

// TestGroundStatementCalibrationC — C pravidlo: bázový endpoint `host:port` sa
// rozdelí na host (alias) aj port (číslo); oktetová skratka `.202` je
// podložená len plnou IP s tým posledným oktetom v báze. IP sa NIKDY
// nepodkladá substringom — susedná IP aj iný port ostávajú flagnuté.
func TestGroundStatementCalibrationC(t *testing.T) {
	calibrationCases{
		name: "C endpoint host",
		store: groundingStore{"ev-1": groundingFixture(
			"2026-10-21T12:55:19Z | write tcp 203.0.113.210:40010->203.0.113.180:46268: connection reset by peer", "loki_query", minioAppSelector, //nolint:lll // fixture text
		)},
		cases: []struct {
			statement string
			grounded  bool
			token     string
		}{
			{"The client 203.0.113.210 aborted the read.", true, ""},
			{"The client endpoint 203.0.113.210:40010 aborted.", true, ""},
			{"The client port 40010 aborted.", true, ""},
			{"The peer list ends with .180.", true, ""},
			{"The client 203.0.113.211 aborted the read.", false, "ip:203.0.113.211"},
			{"The client port 40011 aborted.", false, "40011"},
			{"The peer list ends with .202.", false, "202"},
		},
	}.run(t)
}

// TestGroundStatementCalibrationD — D pravidlo: číslo v cadence kontexte
// (cue every/interval/~ + jednotka) je podložené párovým delta timestampov
// bázy (± numericInstantTolerance = ±2 s). Bez takej delty sa flaguje; číslo
// bez cadence cue sa cadence pravidlom NEpodkladá (vracia sa na verbatim
// univerzum — "serving 200s" nie je kadencia, hoci báza 200 s delta má).
func TestGroundStatementCalibrationD(t *testing.T) {
	evidence := `2026-10-21T12:00:00Z | SSE send failed for loki
2026-10-21T12:00:15Z | SSE send failed for loki
2026-10-21T12:00:30Z | SSE send failed for loki
2026-10-21T12:03:50Z | SSE send failed for loki
2026-10-21T12:04:05Z | SSE send failed for loki`
	calibrationCases{
		name:  "D derived cadence",
		store: groundingStore{"ev-1": groundingFixture(evidence, "loki_query", `{app="orbit-backend"}`)},
		cases: []struct {
			statement string
			grounded  bool
			token     string
		}{
			{"SSE send failures recur roughly every 15s.", true, ""},
			{"SSE send failures recur every 16s.", true, ""}, // ±2 s tolerancia
			{"SSE send failures recur every 200s.", true, ""},
			{"SSE send failures recur every 99s.", false, "99"},
			{"SSE send failures recur every 18s.", false, "18"},
			{"The backend is serving 200s.", false, "200"}, // bez cue = nie kadencia
		},
	}.run(t)
}

// s3CalibrationCase — S3 (review finding #216) kalibračný riadok: presné (nie
// substringové) tvrdenie na zoznam nepodložených tokenov; podložený riadok
// musí mať zoznam PRÁZDNY (aditívne pravidlo nesmie nič flagovať).
type s3CalibrationCase struct {
	name      string
	statement string
	grounded  bool
	tokens    []string
}

// s3Calibration — jedna fixture + jej riadky; každá sada nesie POZITÍVNY
// prípad (reziduálna trieda z korpusu S1) AJ fabrikačný analóg rovnakého
// tvaru, ktorý musí ostať flagnutý (S1b disciplina).
type s3Calibration struct {
	name  string
	store citation.EvidenceStore
	cases []s3CalibrationCase
}

// run — spoločný runner S3 sád; číselné tokeny sa porovnávajú PRESNE (holé
// číslo sa nesmie "podložiť" tým, že je podreťazcom iného tokenu).
func (c s3Calibration) run(t *testing.T) {
	t.Helper()
	for _, tc := range c.cases {
		t.Run(c.name+"/"+tc.name, func(t *testing.T) {
			g, err := citation.GroundStatement(context.Background(), tc.statement, []string{"ev-1"}, c.store)
			if err != nil {
				t.Fatalf(groundStatementErrFmt, err)
			}
			if g.Grounded() != tc.grounded {
				t.Fatalf(groundedMismatchFmt, g.Grounded(), g.Ungrounded, tc.grounded)
			}
			if tc.grounded && len(g.Ungrounded) != 0 {
				t.Fatalf("Ungrounded=%v, čakám prázdne", g.Ungrounded)
			}
			for _, want := range tc.tokens {
				if !hasUngroundedToken(g.Ungrounded, want) {
					t.Fatalf("Ungrounded=%v, čakám presný token %q", g.Ungrounded, want)
				}
			}
		})
	}
}

// hasUngroundedToken — presná zhoda tokenu v zozname (nie Contains).
func hasUngroundedToken(tokens []string, want string) bool {
	for _, tok := range tokens {
		if tok == want {
			return true
		}
	}
	return false
}

// TestGroundStatementCalibrationE — E: interval `37-39` je podložený len ak
// OBA okraje sú samostatné quantity tokeny bázy (korpus 03351c8d: báza nesie
// findings=37/38/39). Fabrikácia: chýbajúci okraj aj okraj ukrytý v inom
// čísle (`1937`) sa flagujú ďalej.
func TestGroundStatementCalibrationE(t *testing.T) {
	evidence := `2026-10-22T00:44:39Z | ANOMALIES_FOUND | findings=37
2026-10-22T00:44:40Z | ANOMALIES_FOUND | findings=38
2026-10-22T00:44:41Z | ANOMALIES_FOUND | findings=39`
	s3Calibration{
		name:  "E interval bounds",
		store: groundingStore{"ev-1": groundingFixture(evidence, "loki_query", `{app="checkout-canary-injection"}`)},
		cases: []s3CalibrationCase{
			{"both bounds present", "Every injection run ended with findings 37-39.", true, nil},
			{"upper bound absent", "Every injection run ended with findings 37-41.", false, []string{"37-41"}},
			{"lower bound absent", "Every injection run ended with findings 35-39.", false, []string{"35-39"}},
		},
	}.run(t)
	s3Calibration{
		name:  "E no substring grounding",
		store: groundingStore{"ev-1": groundingFixture("2026-10-22T00:44:39Z | total=1937 series=39", "loki_query", minioAppSelector)},
		cases: []s3CalibrationCase{
			{"bound only as substring", "Every injection run ended with findings 37-39.", false, []string{"37-39"}},
		},
	}.run(t)
}

// TestGroundStatementCalibrationF — F: druhá zložka compound duration je
// podložená duration bázy s rovnakými minútami/sekundami a fraction-prefix
// pravidlom (korpus 3b65062c: `1m17s` proti `1m17.965764s`). Fabrikácia: iné
// sekundy, iné minúty aj iný zlomok sa flagujú ďalej.
func TestGroundStatementCalibrationF(t *testing.T) {
	evidence := "2026-10-21T22:24:57.691036672Z | litellm | router | 1m17.965764s | G3qWvLLRSHU= | STATUS_CODE_OK"
	s3Calibration{
		name:  "F reduced-precision duration",
		store: groundingStore{"ev-1": groundingFixture(evidence, "litellm_api", "litellm health")},
		cases: []s3CalibrationCase{
			{"reduced precision seconds", "Requests took 1m17s.", true, nil},
			{"fraction prefix", "Requests took 1m17.9s.", true, nil},
			{"other seconds", "Requests took 1m18s.", false, []string{"18"}},
			{"other minutes", "Requests took 2m17s.", false, []string{"17"}},
			{"other fraction", "Requests took 1m17.8s.", false, []string{"17.8"}},
		},
	}.run(t)
}

// TestGroundStatementCalibrationG — G: odvodený health total (precedent D —
// derived): total v kontexte `X of N` je podložený len párom
// healthy=H unhealthy=U bázy s H+U == N (korpus 4c705c95/5a9e07af: 61+10=71).
// Fabrikácia: iný total, iný pár aj total bez kontextu `of` sa flagujú ďalej.
func TestGroundStatementCalibrationG(t *testing.T) {
	s3Calibration{
		name:  "G derived health total",
		store: groundingStore{"ev-1": groundingFixture("2026-10-21T13:37:00Z | litellm health healthy=61 unhealthy=10", "litellm_api", "litellm health")},
		cases: []s3CalibrationCase{
			{"derived total endpoints", "10 of 71 model endpoints are unhealthy.", true, nil},
			{"derived total deployments", "10 of 71 model deployments reported unhealthy.", true, nil},
			{"total mismatch", "10 of 72 model endpoints are unhealthy.", false, []string{"72"}},
			{"total without of context", "71 endpoints were cooled down.", false, []string{"71"}},
		},
	}.run(t)
	s3Calibration{
		name:  "G constituent mismatch",
		store: groundingStore{"ev-1": groundingFixture("2026-10-21T13:37:00Z | litellm health healthy=60 unhealthy=10", "litellm_api", "litellm health")},
		cases: []s3CalibrationCase{
			{"pair sums elsewhere", "10 of 71 model endpoints are unhealthy.", false, []string{"71"}},
		},
	}.run(t)
}

// TestGroundStatementCalibrationH — H: redukovaná presnosť IP `198.51.100.x`
// podloží len prefix s plnou IPv4 bázy s TÝMI ISTÝMI tromi oktetmi (korpus
// 53a25171: báza `198.51.100.6`). Fabrikácia: susedný prefix, číselne blízky
// prefix (203.0.113) aj holý prefix bez `.x` sa flagujú ďalej.
func TestGroundStatementCalibrationH(t *testing.T) {
	evidence := "2026-10-22T09:24:43Z | metallb speaker service has IP, announcing ip=198.51.100.6 pool=primary protocol=layer2"
	s3Calibration{
		name:  "H wildcard IP prefix",
		store: groundingStore{"ev-1": groundingFixture(evidence, "loki_query", `{app="metallb"}`)},
		cases: []s3CalibrationCase{
			{"prefix present in base", "The LoadBalancer VIPs (198.51.100.x) are not announced.", true, nil},
			{"adjacent prefix absent", "The LoadBalancer VIPs (192.0.2.x) are not announced.", false, []string{"192.0.2"}},
			{"longer prefix is not a match", "The LoadBalancer VIPs (203.0.113.x) are not announced.", false, []string{"203.0.113"}},
			{"bare prefix without wildcard", "The LoadBalancer VIPs 203.0.113 are not announced.", false, []string{"203.0.113"}},
		},
	}.run(t)
}

// TestGroundStatementCalibrationI — I: err kotva `HTTP 500` je podložená len
// HTTP-status assignmentom bázy s tým istým kódom (korpus 5a9e07af: báza
// `exception_status="500"`, žiadny literál "HTTP 500"). Fabrikácia: iný kód aj
// port `:5003` (holé číslo v URL) sa flagujú ďalej.
func TestGroundStatementCalibrationI(t *testing.T) {
	evidence := `2026-10-21T12:37:00Z | litellm_deployment_cooled_down_total{api_base="http://198.51.100.8:5014/v1",exception_status="500",litellm_model_name="Gemma4-31b"} 3` //nolint:lll // fixture text
	s3Calibration{
		name:  "I http status assignment",
		store: groundingStore{"ev-1": groundingFixture(evidence, "prom_query", "litellm_deployment_cooled_down_total")},
		cases: []s3CalibrationCase{
			{"assignment grounds status anchor", "Gemma4-31b at http://198.51.100.8:5014/v1 returns HTTP 500.", true, nil},
			{"other status code", "Gemma4-31b at http://198.51.100.8:5014/v1 returns HTTP 503.", false, []string{"err:HTTP 503"}},
		},
	}.run(t)
	s3Calibration{
		name:  "I port is not a status",
		store: groundingStore{"ev-1": groundingFixture(`2026-10-21T12:37:00Z | api_base="http://198.51.100.194:5003/v1" 3 series`, "prom_query", "litellm_deployment_cooled_down_total")},
		cases: []s3CalibrationCase{
			{"no assignment in base", "agent_omnicoder-9b at http://198.51.100.194:5003/v1 returns HTTP 500.", false, []string{"err:HTTP 500"}},
		},
	}.run(t)
}

// TestGroundStatementCalibrationJ — J: numerický fragment identifikátora je
// podložený len keď CELÝ identifikátor statementu je v báze na hranici `-`
// (korpus d1f0aa1e: `2qm67`/`6p8wq` z pod mien). Fabrikácia: zmenený
// identifikátor aj ten istý text použitý ako HOLÉ číslo sa flagujú ďalej.
func TestGroundStatementCalibrationJ(t *testing.T) {
	evidence := `2026-10-21T12:30:11Z | pod_template_hash=58ea54f7ea pod_name=istio-ingressgateway-58ea54f7ea-2qm67
2026-10-21T12:30:10Z | pod_name=istio-ingressgateway-58ea54f7ea-6p8wq
2026-10-21T12:30:09Z | pod_name=istio-ingressgateway-58ea54f7ea-5r2k8` //nolint:lll // fixture text
	s3Calibration{
		name:  "J identifier fragment",
		store: groundingStore{"ev-1": groundingFixture(evidence, "loki_query", `{app="istio-ingressgateway"}`)},
		cases: []s3CalibrationCase{
			{"identifiers present in base", "The pods (replicaset 58ea54f7ea: 5r2k8, 2qm67, 6p8wq) drained.", true, nil},
			{"fabricated suffix", "The pods (replicaset 58ea54f7ea: 5r2k8, 2qm68, 6p8wq) drained.", false, []string{"68"}},
			{"identifier absent from base", "The pods (replicaset 58ea54f7ea: 5r2k8, 2qm67, 6p8wx) drained.", false, []string{"6"}},
			{"same text as bare number", "The pods (replicaset 58ea54f7ea: 5r2k8, 2qm67, 6p8wq) drained after 6 retries.", false, []string{"6"}},
		},
	}.run(t)
}

// TestGroundStatementStorageTruncatedReachability — OOFS-216-2 (S3, issue
// #216): jednoriadková DS-08 obálka je pre view KOMPLETNE pokrytá
// (Material.Truncated=false), takže GetGroundingRaw sa nezavolá. Storage
// orezanie preto musí niesť Material už z build času — inak by sa neprítomný
// token flagoval ako nepodložený (FP smer na nedokázateľnú neprítomnosť).
// Zero-value (fake bez príznaku) ostáva fail-closed: neprítomný token je
// nepodložený.
func TestGroundStatementStorageTruncatedReachability(t *testing.T) {
	ctx := context.Background()
	envelope := groundingFixture(er36EnvelopeRaw, "litellm_api", "litellm health")
	if !envelope.StorageTruncated {
		t.Fatal("BuildMaterial neoznačil DS-08 obálku (StorageTruncated=false)")
	}
	if envelope.Truncated {
		t.Fatal("jednoriadková obálka nemá view-orezanie — test by nemeral OOFS-216-2 cestu")
	}
	s3Calibration{
		name:  "storage-truncated reachability",
		store: groundingStore{"ev-1": envelope},
		cases: []s3CalibrationCase{
			{"absent token is unverified", "MinIO failed 93.7% of reads.", true, nil},
			{"token in stored head is grounded", "MinIO reset 6712 connections.", true, nil},
		},
	}.run(t)
	store := groundingStore{"ev-1": envelope}
	g, err := citation.GroundStatement(ctx, "MinIO failed 93.7% of reads.", []string{"ev-1"}, store)
	if err != nil {
		t.Fatalf(groundStatementErrFmt, err)
	}
	if len(g.Unverified) != 1 || g.Unverified[0] != "93.7%" {
		t.Fatalf("Unverified=%v, čakám [93.7%%] (obálka bez view-orezania)", g.Unverified)
	}
	if !g.Grounded() || g.TruncatedBasisStatements != 0 {
		t.Fatalf("g=%+v, čakám grounded bez truncation cesty (view nebol orezaný)", g)
	}
	if _, flipped := citation.ApplyStatementGrounding(agentloop.FinalReport{
		RootCause: agentloop.RootCause{Status: agentloop.StatusProven, Statement: "MinIO failed 93.7% of reads."},
	}, g); flipped {
		t.Fatal("unverified statement sa flipol — čakám no-op")
	}
	// Zero-value StorageTruncated (fake bez príznaku) = kompletné uložené raw:
	// neprítomný token sa flaguje (fail-closed default).
	zeroValue := groundingStore{"ev-1": {Raw: []byte(er36ViewRaw), SourceQuery: minioAppSelector, SourceTool: "loki_query"}}
	zg, err := citation.GroundStatement(ctx, "MinIO failed 93.7% of reads.", []string{"ev-1"}, zeroValue)
	if err != nil {
		t.Fatalf(groundStatementErrFmt, err)
	}
	if zg.Grounded() || len(zg.Unverified) != 0 {
		t.Fatalf("g=%+v, čakám nepodložený token bez unverified (zero-value = kompletné raw)", zg)
	}
	if !hasUngroundedToken(zg.Ungrounded, "93.7%") {
		t.Fatalf("Ungrounded=%v, čakám presný token 93.7%%", zg.Ungrounded)
	}
}

// TestGroundStatementEntityComponentsB2 — B2 (review finding): statement
// grounding rozširuje dekompozíciu anchor hodnôt za IP rodinu — k8s
// `ns/name` je podložený holým menom objektu bázy (a naopak), `user@host` sa
// redukuje na host. Cudzí objekt ostáva statement_not_grounded (aditívne
// pravidlo nesmie prepustiť inú entitu).
func TestGroundStatementEntityComponentsB2(t *testing.T) {
	cases := []struct {
		name         string
		statement    string
		base         string
		wantGrounded bool
		wantToken    string
	}{
		{
			name:         "k8s ns/name statement ↔ holé meno bázy",
			statement:    `pod="prod/web-worker" keeps crashlooping.`,
			base:         `2026-10-27T11:00:00Z pod="web-worker" keeps crashlooping on node-a`,
			wantGrounded: true,
		},
		{
			name:         "k8s holé meno statement ↔ ns/name bázy",
			statement:    `pod="web-worker" keeps crashlooping.`,
			base:         `2026-10-27T11:00:00Z pod="prod/web-worker" keeps crashlooping`,
			wantGrounded: true,
		},
		{
			name:         "user@host statement ↔ ip:port báza",
			statement:    "ssh from deploy@203.0.113.64 was refused.",
			base:         "2026-10-27T11:00:00Z 203.0.113.64:22 refused the connection",
			wantGrounded: true,
		},
		{
			name:         "cudzí k8s objekt ostáva flagovaný",
			statement:    `pod="prod/other-worker" keeps crashlooping.`,
			base:         `2026-10-27T11:00:00Z pod="prod/web-worker" keeps crashlooping`,
			wantGrounded: false,
			wantToken:    "k8s:prod/other-worker",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := groundingStore{"ev-b2": groundingFixture(tc.base, "loki_query", `{app="web"}`)}
			g, err := citation.GroundStatement(context.Background(), tc.statement, []string{"ev-b2"}, store)
			if err != nil {
				t.Fatalf(groundStatementErrFmt, err)
			}
			if !g.Evaluated {
				t.Fatal("Evaluated=false, čakám true (statement má entity)")
			}
			if g.Grounded() != tc.wantGrounded {
				t.Fatalf(groundedMismatchFmt, g.Grounded(), g.Ungrounded, tc.wantGrounded)
			}
			if !tc.wantGrounded && !strings.Contains(g.Detail(), tc.wantToken) {
				t.Fatalf("Detail=%q, čakám token %q", g.Detail(), tc.wantToken)
			}
		})
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
